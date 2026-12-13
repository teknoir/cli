package council

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/teknoir/cli/pkg/council/hub"
	"github.com/teknoir/cli/pkg/council/model"
)

func TestCleanLeadTitle(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"plain", "Inspect camera drift on bay-4", "Inspect camera drift on bay-4"},
		{"multiline_takes_first", "\n\n  \"Check k3s node memory\"\nExtra line ignored", "Check k3s node memory"},
		{"strips_quotes_and_markdown", "  **# `Fix Wi-Fi drops`**  ", "Fix Wi-Fi drops"},
		{"strips_title_prefix_curly_quotes_and_emphasis", "Title: “_Check GPU temp_”", "Check GPU temp"},
		{"title_prefix_on_own_line", "Title:\nInspect Wi-Fi drops", "Inspect Wi-Fi drops"},
		{"preserves_paired_inner_quotes", "'a' vs 'b'", "'a' vs 'b'"},
		{"keeps_issue_hash", "#42 build failure on arm64", "#42 build failure on arm64"},
		{"strips_controls_bidi_and_collapses_spaces", "A\x00\x07\u202e\u200b  b\t\tc", "A b c"},
		{"cuts_at_60_runes", strings.Repeat("å", 75), strings.Repeat("å", 60)},
		{"empty_only_noise", "  \n\"\"  \n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cleanLeadTitle(tc.raw); got != tc.want {
				t.Errorf("cleanLeadTitle(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestWantTitleEmitsParallelLowEffortTitleChargedToTurn(t *testing.T) {
	longPrompt := strings.Repeat("diagnose robot camera latency ", 100) // > 2000 runes
	w := newWork(kindAsk, "", longPrompt)
	w.WantTitle = true
	w.History = []hub.History{{Prompt: "OLD_HISTORY_PROMPT", Final: "OLD_HISTORY_ANSWER"}}

	h := newHarness(t, w)
	routeStep := textStep("Here is the answer.", "end_turn")
	routeStep.usage = model.Usage{Calls: 1, Input: 100, Output: 20}
	titleStep := textStep("\"Camera latency diagnosis\"", "end_turn")
	titleStep.usage = model.Usage{Calls: 1, Input: 50, Output: 6}

	h.model.push(roleRoute, routeStep)
	h.model.push(roleTitle, titleStep)
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	res := p.result()
	if res.State != stateDone || res.Final != "Here is the answer." {
		t.Fatalf("unexpected finish: %+v", res)
	}
	titleEvents := p.ofType(hub.EventTitle)
	if len(titleEvents) != 1 {
		t.Fatalf("got %d title events, want 1 (%v)", len(titleEvents), p.types())
	}
	if got := dataOf(t, titleEvents[0])["title"]; got != "Camera latency diagnosis" {
		t.Errorf("title event = %v, want %q", got, "Camera latency diagnosis")
	}
	// Title call must be charged to the turn's usage (100+50 input, 20+6 output, 2 calls).
	if res.Usage.Calls != 2 || res.Usage.Input != 150 || res.Usage.Output != 26 {
		t.Errorf("usage = %+v, want calls=2 input=150 output=26", res.Usage)
	}
	if res.Usage.Limit != "" {
		t.Errorf("usage.Limit = %q, want empty", res.Usage.Limit)
	}

	// Verify title request constraints: lead model, low effort, MaxTokens 24, NoThinking, <= 2000 runes, no history/tools.
	var titleReq *model.Request
	for i := range h.model.reqs {
		if roleOf(h.model.reqs[i]) == roleTitle {
			titleReq = &h.model.reqs[i]
			break
		}
	}
	if titleReq == nil {
		t.Fatal("title request was not captured")
	}
	if titleReq.Model != model.ModelSonnet {
		t.Errorf("title model = %q, want %q", titleReq.Model, model.ModelSonnet)
	}
	if titleReq.Effort != "low" {
		t.Errorf("title effort = %q, want low", titleReq.Effort)
	}
	if titleReq.MaxTokens != 24 {
		t.Errorf("title MaxTokens = %d, want 24", titleReq.MaxTokens)
	}
	if !titleReq.NoThinking {
		t.Error("title request did not set NoThinking")
	}
	if len(titleReq.Tools) != 0 {
		t.Errorf("title request carried %d tools, want 0", len(titleReq.Tools))
	}
	if len(titleReq.Messages) != 1 {
		t.Fatalf("title request carried %d messages, want 1", len(titleReq.Messages))
	}
	body := paramText(titleReq.Messages[0])
	if runes := utf8.RuneCountInString(body); runes != 2000 {
		t.Errorf("title prompt rune count = %d, want 2000", runes)
	}
	if strings.Contains(body, "OLD_HISTORY") {
		t.Error("title prompt leaked conversation history")
	}
}

func TestWantTitleDropsTruncatedMaxTokensTitle(t *testing.T) {
	w := newWork(kindAsk, "", "Please check why bay-4 robots dropped offline overnight.")
	w.WantTitle = true

	h := newHarness(t, w)
	h.model.push(roleRoute, textStep("All robots are back.", "end_turn"))
	h.model.push(roleTitle, textStep("Diagnosing overnight offline drops of bay-4 robots and", "max_tokens"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	if res := p.result(); res.State != stateDone {
		t.Fatalf("finish = %+v", res)
	}
	if n := len(p.ofType(hub.EventTitle)); n != 0 {
		t.Errorf("got %d title events for max_tokens stop reason, want 0", n)
	}
}

func TestWantTitleErrorAndBudgetRefusalAreSilent(t *testing.T) {
	// Model error on title call fails silently and never taints the turn.
	w := newWork(kindAsk, "", "Please check why bay-4 robots dropped offline overnight.")
	w.WantTitle = true

	h := newHarness(t, w)
	h.model.push(roleRoute, textStep("All robots are back.", "end_turn"))
	h.model.push(roleTitle, &scriptStep{err: errors.New("temporary 503")})
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	res := p.result()
	if res.State != stateDone || res.Final != "All robots are back." {
		t.Fatalf("finish = %+v", res)
	}
	if n := len(p.ofType(hub.EventTitle)); n != 0 {
		t.Errorf("got %d title events on error, want 0", n)
	}
	if res.Usage.Limit != "" || res.Usage.Degraded != "" {
		t.Errorf("usage tainted by title error: %+v", res.Usage)
	}

	// Budget refusal in callOptional: title is skipped silently, slot is released, and usage.Limit stays empty.
	w2 := newWork(kindAsk, "", "Please check why bay-4 robots dropped offline overnight.")
	w2.WantTitle = true
	w2.Council = stdSnapshot(t, "read")
	w2.Council.Budget = &hub.RosterBudget{MaxTokens: 10_000}
	h2 := newHarness(t, w2)
	h2.cfg.ModelSlots = 2
	d, err := New(h2.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	trn := d.newTurn(w2)
	trn.budget.limitTokens(10_000)
	// Spend past cap - reserve (10_000 - 2_500 = 7_500) so beginOptional refuses on tokens.
	trn.budget.add(model.Usage{Calls: 1, Input: 8_000, Output: 100})
	msg, err := trn.callOptional(trn.ctx, model.Request{
		Role:       memberCaptain,
		Call:       model.CallPhase,
		Model:      model.ModelSonnet,
		Effort:     "low",
		System:     titleSystemPrompt,
		MaxTokens:  titleMaxTokens,
		NoThinking: true,
	})
	if err != nil || msg != nil {
		t.Fatalf("callOptional under exhausted budget = (%v, %v), want (nil, nil)", msg, err)
	}
	if len(h2.model.reqs) != 0 {
		t.Errorf("expected 0 model calls when budget refused, got %d", len(h2.model.reqs))
	}
	if got := trn.budget.limitKind(); got != "" {
		t.Errorf("limitKind = %q after callOptional budget refusal, want empty", got)
	}
	if got := len(d.slots); got != 0 {
		t.Errorf("d.slots still holds %d tokens after callOptional refusal, want 0", got)
	}
}

func TestWantTitleMemberTurnUsesMemberModelAndRole(t *testing.T) {
	w := newWork(kindMember, slugFleet, "List every robot in bay-4 whose telemetry is stale.")
	w.WantTitle = true

	h := newHarness(t, w)
	h.model.push(roleFleet, textStep(reportJSON("Bay-4 telemetry is healthy."), "end_turn"))
	h.model.push(roleTitle, textStep("Bay-4 stale telemetry check", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	if res := p.result(); res.State != stateDone {
		t.Fatalf("member turn finish = %+v", res)
	}
	titleEvents := p.ofType(hub.EventTitle)
	if len(titleEvents) != 1 || dataOf(t, titleEvents[0])["title"] != "Bay-4 stale telemetry check" {
		t.Fatalf("titleEvents = %v", titleEvents)
	}
	var titleReq *model.Request
	for i := range h.model.reqs {
		if roleOf(h.model.reqs[i]) == roleTitle {
			titleReq = &h.model.reqs[i]
			break
		}
	}
	if titleReq == nil || titleReq.Role != slugFleet {
		t.Fatalf("member titleReq = %+v, want role %q", titleReq, slugFleet)
	}
}

func TestWantTitleSkippedWhenFalseOrUnattended(t *testing.T) {
	// WantTitle false -> zero title requests.
	w := newWork(kindAsk, "", "Please check why bay-4 robots dropped offline overnight.")
	h := newHarness(t, w)
	h.model.push(roleRoute, textStep("Done.", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)
	if len(p.ofType(hub.EventTitle)) != 0 {
		t.Errorf("unexpected title event when WantTitle=false")
	}
	for _, req := range h.model.reqs {
		if roleOf(req) == roleTitle {
			t.Errorf("unexpected title model call when WantTitle=false")
		}
	}

	// Unattended (routine) turn with WantTitle=true -> zero title requests.
	w2 := newWork(kindAsk, "", "Run nightly health sweep on all bay-4 robots and alert on errors.")
	w2.Options.Mode = modeCouncil
	w2.WantTitle = true
	w2.Council = unattendedSnapshot(t)
	h2 := newHarness(t, w2)
	h2.model.push(roleRoute, textStep("Sweep ok.", "end_turn"))
	h2.start(t)
	p2 := h2.waitFinish(t)
	h2.stop(t)
	if len(p2.ofType(hub.EventTitle)) != 0 {
		t.Errorf("unexpected title event on unattended turn")
	}
	for _, req := range h2.model.reqs {
		if roleOf(req) == roleTitle {
			t.Errorf("unexpected title model call on unattended turn")
		}
	}
}

func TestWantTitleNeverStarvesSingleSlotOrStallsTurn(t *testing.T) {
	// With ModelSlots=1 and a title call that would never return, the title call is skipped
	// and the turn finishes immediately with the real answer (never degraded).
	w := newWork(kindAsk, "", "Check why bay-4 robots stopped streaming telemetry overnight.")
	w.WantTitle = true
	h := newHarness(t, w)
	h.cfg.ModelSlots = 1
	h.model.push(roleRoute, textStep("Single-slot answer.", "end_turn"))
	h.model.push(roleTitle, &scriptStep{block: make(chan struct{})})
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	res := p.result()
	if res.State != stateDone || res.Final != "Single-slot answer." || res.Usage.Degraded != "" {
		t.Fatalf("single-slot finish = %+v", res)
	}
	if len(p.ofType(hub.EventTitle)) != 0 {
		t.Errorf("expected no title event with ModelSlots=1")
	}

	// With ModelSlots=2 and a stuck title call, waitTitle cancels it after titleWaitGrace (~500ms)
	// and the turn finishes cleanly with the real answer without hanging.
	w2 := newWork(kindAsk, "", "Check why bay-4 robots stopped streaming telemetry overnight.")
	w2.WantTitle = true
	h2 := newHarness(t, w2)
	h2.cfg.ModelSlots = 2
	h2.model.push(roleRoute, textStep("Two-slot answer.", "end_turn"))
	h2.model.push(roleTitle, &scriptStep{block: make(chan struct{})})
	started := time.Now()
	h2.start(t)
	p2 := h2.waitFinish(t)
	h2.stop(t)
	elapsed := time.Since(started)
	res2 := p2.result()
	if res2.State != stateDone || res2.Final != "Two-slot answer." || res2.Usage.Degraded != "" {
		t.Fatalf("two-slot stuck-title finish = %+v", res2)
	}
	if elapsed > 3*time.Second {
		t.Errorf("stuck title stalled finish for %v (want <= 3s)", elapsed)
	}
}

func TestWantTitleMemberTurnUsesFullHaikuModelID(t *testing.T) {
	w := newWork(kindMember, "fleet", "Check why bay-4 robots stopped streaming telemetry overnight and summarize.")
	w.WantTitle = true
	h := newHarness(t, w)
	h.model.push("fleet", textStep("Bay-4 robots are online.", "end_turn"))
	h.model.push(roleTitle, textStep("Bay-4 telemetry check", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	if res := p.result(); res.State != stateDone {
		t.Fatalf("unexpected finish: %+v", res)
	}
	titleEvents := p.ofType(hub.EventTitle)
	if len(titleEvents) != 1 || dataOf(t, titleEvents[0])["title"] != "Bay-4 telemetry check" {
		t.Fatalf("title events = %v", titleEvents)
	}
	var titleReq *model.Request
	for i := range h.model.reqs {
		if roleOf(h.model.reqs[i]) == roleTitle {
			titleReq = &h.model.reqs[i]
			break
		}
	}
	if titleReq == nil {
		t.Fatal("title request was not captured")
	}
	if titleReq.Model != model.ModelHaiku {
		t.Errorf("member title model = %q, want %q", titleReq.Model, model.ModelHaiku)
	}
}
