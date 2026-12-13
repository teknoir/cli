package council

import (
	"sync"

	"github.com/teknoir/cli/pkg/council/model"
)

// caps is what one turn may spend: orchestrator model calls and counted tokens.
type caps struct {
	calls  int
	tokens int64
}

// The caps of a turn. A quick turn is one answer; a council turn convenes its members first. An auto
// turn starts quick and is upgraded when it convenes.
var (
	capsQuick   = caps{calls: 8, tokens: 150_000}
	capsCouncil = caps{calls: 30, tokens: 500_000}
	capsMember  = caps{calls: 12, tokens: 200_000}
)

// reserveTokens is the most the phase calls leave for the answer call: 20 000, or a quarter of the
// cap when that is less.
const reserveTokens = 20_000

// budget is the spending of one turn. Members run in parallel, so every method locks.
type budget struct {
	mu     sync.Mutex
	c      caps
	roster int64 // the council's own token cap (snap.Budget.MaxTokens); 0 = none
	calls  int
	spent  int64
	use    model.Usage
	onces  map[string]bool
	// limit is what refused a call of this turn: "calls" or "tokens". K3 reports it, so the platform
	// can settle a partial run exactly (C1, design 8). "" while nothing was refused.
	limit string
	// degraded is why the answer was composed without the model: "model_error", "budget" or "time".
	// K3 reports it; "" while the model wrote the answer.
	degraded string
}

// newBudget returns the budget of a turn with the caps c.
func newBudget(c caps) *budget {
	return &budget{c: c}
}

// checkPhaseLocked reports whether one more phase call fits in the turn's caps without recording a refusal.
func (b *budget) checkPhaseLocked() (ok bool, what string) {
	if b.calls >= b.c.calls-1 {
		return false, "calls"
	}
	if b.spent >= b.c.tokens-b.reserveLocked() {
		return false, "tokens"
	}
	return true, ""
}

// begin asks for one orchestrator model call. A phase call (answer false) is allowed while
// calls < c.calls-1 and tokens < c.tokens minus the reserve (20 000, or a quarter of the cap when
// that is less); the answer call (answer true) while calls < c.calls (tokens are not checked for
// it). An allowed call is counted at once. When it is refused, what is "calls" or "tokens" (the
// first that refused), and the refusal is kept for K3's usage ("limit").
func (b *budget) begin(answer bool) (ok bool, what string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if answer {
		if b.calls >= b.c.calls {
			b.refusedLocked("calls")
			return false, "calls"
		}
	} else {
		if ok, what := b.checkPhaseLocked(); !ok {
			b.refusedLocked(what)
			return false, what
		}
	}
	b.calls++
	return true, ""
}

// beginCritique asks for the unattended Critic's call: allowed while calls < c.calls-1, so one call
// always stays for the answer, and tokens are not checked. A routine's critique is a final call
// that the proxy admits under the run's hard cap (design 5.3, gate check Y3): the daemon must not
// refuse it first. An attended turn keeps begin(false).
func (b *budget) beginCritique() (ok bool, what string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.calls >= b.c.calls-1 {
		b.refusedLocked("calls")
		return false, "calls"
	}
	b.calls++
	return true, ""
}

// beginOptional asks for an optional best-effort phase call (such as a lead-written thread title).
// When admitted, it is charged to the turn's call count and token budget just like any other phase
// call; when refused, it leaves the turn's `limit` untouched so a skipped optional call never marks
// the turn as budget-limited.
func (b *budget) beginOptional() (ok bool, what string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ok, what := b.checkPhaseLocked(); !ok {
		return false, what
	}
	b.calls++
	return true, ""
}

// refusedLocked records what refused a call of the turn, the first refusal: K3 reports it as
// "limit".
func (b *budget) refusedLocked(what string) {
	if b.limit == "" {
		b.limit = what
	}
}

// refused records a call the proxy refused against a budget ("tokens"): K3 reports it as "limit".
func (b *budget) refused(what string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refusedLocked(what)
}

// limitKind is what refused a call of the turn, "" when nothing did.
func (b *budget) limitKind() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.limit
}

// degrade records why the answer was composed without the model: K3 reports it as "degraded".
func (b *budget) degrade(cause string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.degraded = cause
}

// degradedCause is why the answer was composed without the model, "" when the model wrote it.
func (b *budget) degradedCause() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.degraded
}

// reserveLocked is what the phase calls leave for the answer call: 20 000 tokens, or a quarter of the
// cap when that is less, so a small council budget still leaves its route calls room (spec 7.4).
func (b *budget) reserveLocked() int64 {
	return min(int64(reserveTokens), b.c.tokens/4)
}

// add adds one model call's usage: counted tokens += Input + CacheWrite + Output, and the usage sum
// (all five fields) += u.
func (b *budget) add(u model.Usage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.spendLocked(u)
}

// step adds one coder step as add does and reports whether coder work may go on: tokens below the cap
// minus the reserve after adding (20 000, or a quarter of the cap when that is less).
func (b *budget) step(u model.Usage) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.spendLocked(u)
	return b.spent < b.c.tokens-b.reserveLocked()
}

// spendLocked adds one call's usage to the turn's.
func (b *budget) spendLocked(u model.Usage) {
	b.spent += u.Input + u.CacheWrite + u.Output
	b.use.Add(u)
}

// upgrade switches to c (an auto turn that convenes); spent calls and tokens stay, and the council's
// own token cap, when it has one, stays on the new caps too (spec 7.4: it lowers the turn's cap,
// never raises it).
func (b *budget) upgrade(c caps) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.c = c
	if b.roster > 0 && b.c.tokens > b.roster {
		b.c.tokens = b.roster
	}
}

// limitTokens lowers the token cap to limit, now and after every upgrade (spec 7.4: a council's own
// budget lowers the turn's cap, never raises it). limit <= 0 does nothing.
func (b *budget) limitTokens(limit int64) {
	if limit <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.roster = limit
	if b.c.tokens > limit {
		b.c.tokens = limit
	}
}

// limits is the turn's caps.
func (b *budget) limits() caps {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.c
}

// usage is the sum of every add and step.
func (b *budget) usage() model.Usage {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.use
}

// tokens is the counted tokens of the turn so far.
func (b *budget) tokens() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.spent
}

// once reports true the first time it is called with what, false after: one budget event per kind
// ("calls", "tokens", "time") per turn.
func (b *budget) once(what string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.onces == nil {
		b.onces = make(map[string]bool, 3)
	}
	if b.onces[what] {
		return false
	}
	b.onces[what] = true
	return true
}
