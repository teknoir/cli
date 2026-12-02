package council

// Tests of C1, daemon hardening for routine turns (design section 8): the role and call headers,
// the proxy's budget refusals and turn-over answer, the unattended critique's own budget gate, and
// the limit and degraded fields K3 carries.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/teknoir/cli/pkg/council/hub"
	"github.com/teknoir/cli/pkg/council/model"
)

// proxyHeaderMap is an answer's headers, for proxyStatusError.
func proxyHeaderMap(kv ...string) map[string]string {
	out := make(map[string]string, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

// refusedRun is the proxy's 429 against the run's token budget.
func refusedRun(t *testing.T) error {
	t.Helper()
	return proxyStatusError(t, http.StatusTooManyRequests,
		`{"type":"error","error":{"type":"rate_limit_error","message":"This run reached its token limit."}}`,
		proxyHeaderMap(budgetHeader, "run", "x-should-retry", "false"))
}

// TestUnattendedSnapshotIsRefused: a snapshot that is unattended and could change the platform
// fails the turn bad_turn before any model call, on the existing refusal path (C1, item 2).
func TestUnattendedSnapshotIsRefused(t *testing.T) {
	s := stdSnapshot(t, "read")
	s.Thorough = true
	s.Unattended = true
	// The Standard read council still has its Coder member: unattended, it may not.
	work := newWork(kindAsk, "", "summarize the fleet")
	work.Options.Mode = modeCouncil
	work.Council = s
	h := newHarness(t, work)
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	res := p.result()
	if res.State != stateFailed || res.ErrCode != codeBadTurn {
		t.Fatalf("finish %q %q, want failed %s", res.State, res.ErrCode, codeBadTurn)
	}
	if !strings.Contains(res.ErrMsg, "unattended") {
		t.Errorf("the message %q does not say why", res.ErrMsg)
	}
	if n := h.model.count(); n != 0 {
		t.Errorf("%d model calls, want none: the council is refused before it runs", n)
	}
}

// TestCallAndRoleHeaders: every request of an attended council says which role and which kind of
// call it is (C1, items 1 and 6): the lead is "captain", a member its slug, the reviewer its slug;
// the route, the members and the synthesis' tool rounds are phase calls, and the answer is final.
func TestCallAndRoleHeaders(t *testing.T) {
	work := newWork(kindAsk, "", "why is r2 degraded?")
	work.Options.Mode = modeCouncil
	h := newHarness(t, work)
	h.model.push(roleRoute, toolStep("tool_use", conveneCall("tu_1", taskOf(slugFleet, "the facts", "x"))))
	h.model.push(roleFleet,
		toolStep("tool_use", apiCall{id: "tu_f1", name: "list_robots", input: map[string]any{}}),
		textStep(reportJSON("one robot is degraded", "tu_f1"), "end_turn"))
	h.model.push(roleCritic, textStep(critiqueAnswer(), "end_turn"))
	// Three synthesis tool rounds (phase calls), then the forced answer (a final call).
	h.model.push(roleAnswer,
		toolStep("tool_use", apiCall{id: "tu_a1", name: "list_robots", input: map[string]any{}}),
		toolStep("tool_use", apiCall{id: "tu_a2", name: "list_robots", input: map[string]any{}}),
		toolStep("tool_use", apiCall{id: "tu_a3", name: "list_robots", input: map[string]any{}}),
		textStep("the final", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)
	noLeftovers(t, h)

	for _, tc := range []struct {
		role  string
		calls []string
	}{
		{roleRoute, []string{model.CallPhase}},
		{roleFleet, []string{model.CallPhase, model.CallPhase}},
		{roleCritic, []string{model.CallPhase}},
		{roleAnswer, []string{model.CallPhase, model.CallPhase, model.CallPhase, model.CallFinal}},
	} {
		reqs := h.model.requests(tc.role)
		if len(reqs) != len(tc.calls) {
			t.Fatalf("%s: %d requests, want %d", tc.role, len(reqs), len(tc.calls))
		}
		for i, r := range reqs {
			if r.Call != tc.calls[i] {
				t.Errorf("%s request %d: call %q, want %q", tc.role, i, r.Call, tc.calls[i])
			}
			if r.Role == "" {
				t.Errorf("%s request %d: no role", tc.role, i)
			}
		}
	}
	for _, r := range h.model.requests(roleRoute) {
		if r.Role != memberCaptain {
			t.Errorf("the route's role is %q, want %q", r.Role, memberCaptain)
		}
	}
	for _, r := range h.model.requests(roleAnswer) {
		if r.Role != memberCaptain {
			t.Errorf("the answer's role is %q, want %q", r.Role, memberCaptain)
		}
	}
	for _, r := range h.model.requests(roleFleet) {
		if r.Role != slugFleet {
			t.Errorf("Fleet's role is %q, want %q", r.Role, slugFleet)
		}
	}
	if got := h.model.requests(roleCritic)[0].Role; got != "critic" {
		t.Errorf("the Critic's role is %q, want critic", got)
	}
	if res := p.result(); res.State != stateDone {
		t.Errorf("finish %q", res.State)
	}
}

// TestUnattendedCritiqueIsFinal: a routine's critique, and its one parse retry, are final calls;
// the attended critique is a phase call (C1, item 6).
func TestUnattendedCritiqueIsFinal(t *testing.T) {
	work := newWork(kindAsk, "", "summarize the fleet")
	work.Options.Mode = modeCouncil
	work.Council = unattendedSnapshot(t)
	h := newHarness(t, work)
	h.model.push(roleRoute, toolStep("tool_use", conveneCall("tu_1", taskOf(slugFleet, "the facts", "x"))))
	h.model.push(roleFleet,
		toolStep("tool_use", apiCall{id: "tu_f1", name: "list_robots", input: map[string]any{}}),
		textStep(reportJSON("one robot is degraded", "tu_f1"), "end_turn"))
	h.model.push(roleCritic,
		textStep("not a critique", "end_turn"),
		textStep(critiqueAnswer(), "end_turn"))
	h.model.push(roleAnswer, textStep("the summary", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)
	noLeftovers(t, h)

	critic := h.model.requests(roleCritic)
	if len(critic) != 2 {
		t.Fatalf("%d critic requests, want 2: the answer and its retry", len(critic))
	}
	for i, r := range critic {
		if r.Call != model.CallFinal {
			t.Errorf("critic request %d: call %q, want final", i, r.Call)
		}
		if r.Role != "critic" {
			t.Errorf("critic request %d: role %q, want critic", i, r.Role)
		}
	}
	if res := p.result(); res.State != stateDone || res.Final != "the summary" {
		t.Errorf("finish %q %q", res.State, res.Final)
	}
}

// TestMemberBudgetRefusal: the proxy's 429 against the run's budget stops the member like the
// daemon's own refusal, and the answer composed when the final call is refused too carries the
// Unverified marker; K3 reports the limit and the degraded cause (C1, items 4 and 8).
func TestMemberBudgetRefusal(t *testing.T) {
	work := newWork(kindAsk, "", "why is r2 degraded?")
	work.Options.Mode = modeCouncil
	work.Council = unattendedSnapshot(t)
	h := newHarness(t, work)
	h.model.push(roleRoute, toolStep("tool_use", conveneCall("tu_1", taskOf(slugFleet, "the facts", "x"))))
	h.model.push(roleFleet, &scriptStep{err: refusedRun(t)})
	h.model.push(roleCritic, textStep(critiqueAnswer(), "end_turn"))
	// The synthesis' first round and the answer after it are both refused.
	h.model.push(roleAnswer, &scriptStep{err: refusedRun(t), repeat: true})
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	res := p.result()
	if res.State != stateDone {
		t.Fatalf("state %q, want done with a composed answer", res.State)
	}
	for _, want := range []string{
		"The Captain could not write the answer (budget)",
		"Unverified: this run reached its token limit.",
		"Fleet stopped: budget.",
	} {
		if !strings.Contains(res.Final, want) {
			t.Errorf("the answer %q does not hold %q", res.Final, want)
		}
	}
	if res.Usage.Limit != "tokens" {
		t.Errorf("usage limit %q, want tokens", res.Usage.Limit)
	}
	if res.Usage.Degraded != "budget" {
		t.Errorf("usage degraded %q, want budget", res.Usage.Degraded)
	}
	budgets := p.ofType(hub.EventBudget)
	if len(budgets) != 1 || dataOf(t, budgets[0])["what"] != "tokens" {
		t.Errorf("budget events %v, want one with what=tokens", budgets)
	}
	// The member's report is the one that stopped.
	var summary string
	for _, e := range p.ofType(hub.EventMemberDone) {
		if rep, ok := dataOf(t, e)["report"].(map[string]any); ok {
			summary, _ = rep["summary"].(string)
		}
	}
	if !strings.Contains(summary, "stopped: budget") {
		t.Errorf("the member's report %q does not say it stopped on the budget", summary)
	}
}

// TestBudgetMarkerOnAModelAnswer: when the run's budget stopped a member but the model still wrote
// the answer, a routine's answer is marked Unverified (design 5.3) and K3 reports the limit with no
// degraded cause. Chat never gets a run refusal; if one came, it is a member's model error, not
// this turn's limit.
func TestBudgetMarkerOnAModelAnswer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		unattended bool
		want       string
		limit      string
	}{
		{"routine", true, "the summary\n\n" + msgBudgetUnverified, "tokens"},
		{"attended", false, "the summary", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := newWork(kindAsk, "", "why is r2 degraded?")
			work.Options.Mode = modeCouncil
			if tc.unattended {
				work.Council = unattendedSnapshot(t)
			}
			h := newHarness(t, work)
			h.model.push(roleRoute, toolStep("tool_use", conveneCall("tu_1", taskOf(slugFleet, "the facts", "x"))))
			h.model.push(roleFleet, &scriptStep{err: refusedRun(t)})
			h.model.push(roleCritic, textStep(critiqueAnswer(), "end_turn"))
			h.model.push(roleAnswer, textStep("the summary", "end_turn"))
			h.start(t)
			p := h.waitFinish(t)
			h.stop(t)

			res := p.result()
			if res.State != stateDone || res.Final != tc.want {
				t.Errorf("finish %q %q, want done %q", res.State, res.Final, tc.want)
			}
			if res.Usage.Limit != tc.limit || res.Usage.Degraded != "" {
				t.Errorf("usage limit %q degraded %q, want %q and none", res.Usage.Limit, res.Usage.Degraded, tc.limit)
			}
		})
	}
}

// TestDayBudget429: a 429 that names the bot's day budget, or an older hub's "tokens for today",
// is model_budget, not a budget refusal of the turn (C1, item 4).
func TestDayBudget429(t *testing.T) {
	const oldHub = "This bot used its 250000 tokens for today (UTC). It can continue tomorrow."
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"by its header", proxyStatusError(t, http.StatusTooManyRequests,
			`{"type":"error","error":{"type":"rate_limit_error","message":"This bot spent its daily budget."}}`,
			proxyHeaderMap(budgetHeader, "day", "x-should-retry", "false"))},
		{"an older hub's words", proxyStatusError(t, http.StatusTooManyRequests,
			`{"type":"error","error":{"type":"rate_limit_error","message":"`+oldHub+`"}}`,
			proxyHeaderMap("x-should-retry", "false"))},
		{"the teamspace cap of every source", proxyStatusError(t, http.StatusTooManyRequests,
			`{"type":"error","error":{"type":"rate_limit_error","message":"The teamspace has used its tokens for today (UTC). It can continue tomorrow."}}`,
			proxyHeaderMap(budgetHeader, "teamspace-day", "x-should-retry", "false"))},
		// R1's hub sends "teamspace" for that cap: chat reads it by its words, never as a run refusal.
		{"an R1 hub's teamspace cap in chat", proxyStatusError(t, http.StatusTooManyRequests,
			`{"type":"error","error":{"type":"rate_limit_error","message":"The teamspace has used its tokens for today (UTC). It can continue tomorrow."}}`,
			proxyHeaderMap(budgetHeader, "teamspace", "x-should-retry", "false"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, newWork(kindAsk, "", "what is a robot?"))
			h.model.push(roleRoute, &scriptStep{err: tc.err})
			h.start(t)
			p := h.waitFinish(t)
			h.stop(t)
			if res := p.result(); res.State != stateFailed || res.ErrCode != codeModelBudget {
				t.Fatalf("finish %q %q, want failed %s", res.State, res.ErrCode, codeModelBudget)
			}
		})
	}
}

// TestRoutineRouteRefused: a routine whose first route call the proxy refuses against the run has
// learned nothing to answer with: the turn fails with the proxy's words, and R1 classes the run by
// the proxy's record (design 4.1: undersized or pool), never as a partial success.
func TestRoutineRouteRefused(t *testing.T) {
	work := newWork(kindAsk, "", "summarize the fleet")
	work.Options.Mode = modeCouncil
	work.Council = unattendedSnapshot(t)
	h := newHarness(t, work)
	h.model.push(roleRoute, &scriptStep{err: refusedRun(t)})
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	res := p.result()
	if res.State != stateFailed || res.ErrCode != codeModelBudget {
		t.Fatalf("finish %q %q, want failed %s", res.State, res.ErrCode, codeModelBudget)
	}
	if res.ErrMsg != "This run reached its token limit." {
		t.Errorf("message %q, want the proxy's", res.ErrMsg)
	}
	if res.Usage.Limit != "tokens" {
		t.Errorf("usage limit %q, want tokens", res.Usage.Limit)
	}
	if n := h.model.count(); n != 1 {
		t.Errorf("%d model calls, want only the refused route", n)
	}
}

// TestRoutineSynthesisDayBudget: chat spent the bot's day while a routine ran; the synthesis' 429
// fails the run model_budget (class budget_day), not a composed answer R1 would read as a model
// error that retries and counts. Chat keeps its composed answer.
func TestRoutineSynthesisDayBudget(t *testing.T) {
	day := func(t *testing.T) error {
		return proxyStatusError(t, http.StatusTooManyRequests,
			`{"type":"error","error":{"type":"rate_limit_error","message":"This bot used its tokens for today (UTC)."}}`,
			proxyHeaderMap(budgetHeader, "day", "x-should-retry", "false"))
	}
	for _, tc := range []struct {
		name       string
		unattended bool
		state      string
	}{
		{"routine", true, stateFailed},
		{"chat", false, stateDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := newWork(kindAsk, "", "why is r2 degraded?")
			work.Options.Mode = modeCouncil
			if tc.unattended {
				work.Council = unattendedSnapshot(t)
			}
			h := newHarness(t, work)
			h.model.push(roleRoute, toolStep("tool_use", conveneCall("tu_1", taskOf(slugFleet, "the facts", "x"))))
			h.model.push(roleFleet, textStep(reportJSON("one robot is degraded"), "end_turn"))
			h.model.push(roleCritic, textStep(critiqueAnswer(), "end_turn"))
			h.model.push(roleAnswer, &scriptStep{err: day(t)})
			h.start(t)
			p := h.waitFinish(t)
			h.stop(t)

			res := p.result()
			if res.State != tc.state {
				t.Fatalf("finish %q %q, want %s", res.State, res.ErrCode, tc.state)
			}
			if tc.unattended && res.ErrCode != codeModelBudget {
				t.Errorf("code %q, want %s", res.ErrCode, codeModelBudget)
			}
			if res.Usage.Degraded == "model_error" && tc.unattended {
				t.Errorf("a routine's day budget reported as degraded model_error")
			}
		})
	}
}

// TestTurnOverIsClosed: the proxy's 403 for a turn that is over ends the turn quietly as closed:
// no further model call, and no model_rejected finish that would fight the hub (C1, item 5).
func TestTurnOverIsClosed(t *testing.T) {
	h := newHarness(t, newWork(kindAsk, "", "why is r2 degraded?"))
	h.model.push(roleRoute, toolStep("tool_use", conveneCall("tu_1", taskOf(slugFleet, "the facts", "x"))))
	h.model.push(roleFleet, &scriptStep{err: proxyStatusError(t, http.StatusForbidden,
		`{"type":"error","error":{"type":"permission_error","message":"This council turn is over."}}`,
		proxyHeaderMap("x-should-retry", "false"))})
	h.model.push(roleCritic, textStep(critiqueAnswer(), "end_turn"))
	h.model.push(roleAnswer, textStep("the final", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	res := p.result()
	if res.State != stateFailed || res.ErrCode != codeTurnClosed {
		t.Fatalf("finish %q %q, want failed %s", res.State, res.ErrCode, codeTurnClosed)
	}
	if len(h.model.requests(roleCritic)) != 0 || len(h.model.requests(roleAnswer)) != 0 {
		t.Error("a closed turn made further model calls")
	}
	if len(p.ofType(hub.EventUsage)) != 0 {
		t.Error("a closed turn emitted usage")
	}
	if n := p.finishCount(); n != 1 {
		t.Errorf("Finish was called %d times", n)
	}
	if left := h.model.leftover(); left[roleCritic] != 1 || left[roleAnswer] != 1 {
		t.Errorf("scripted answers left %v, want the critic's and the answer's: the turn did not stop at the 403", left)
	}
}

// TestUnattendedCritiquePastTheTokenLine: with Unattended, the critique starts even though the
// finished spend is past the daemon's token line, and the answer keeps its call; an attended turn
// in the same state refuses the critique as today (C1, item 6; design 5.3, gate check Y3).
func TestUnattendedCritiquePastTheTokenLine(t *testing.T) {
	// Fleet's report spends past the council's 500 000 tokens less the 20 000 reserve: a phase call
	// like the attended critique is refused, and the answer call is still allowed.
	spent := func() *scriptStep {
		s := textStep(reportJSON("one robot is degraded", "tu_f1"), "end_turn")
		s.usage = model.Usage{Calls: 1, Input: 490_000}
		return s
	}
	t.Run("unattended", func(t *testing.T) {
		work := newWork(kindAsk, "", "summarize the fleet")
		work.Options.Mode = modeCouncil
		work.Council = unattendedSnapshot(t)
		h := newHarness(t, work)
		h.model.push(roleRoute, toolStep("tool_use", conveneCall("tu_1", taskOf(slugFleet, "the facts", "x"))))
		h.model.push(roleFleet,
			toolStep("tool_use", apiCall{id: "tu_f1", name: "list_robots", input: map[string]any{}}),
			spent())
		h.model.push(roleCritic, textStep(critiqueAnswer(), "end_turn"))
		h.model.push(roleAnswer, textStep("the summary", "end_turn"))
		h.start(t)
		p := h.waitFinish(t)
		h.stop(t)
		noLeftovers(t, h)

		if n := len(h.model.requests(roleCritic)); n != 1 {
			t.Fatalf("%d critic requests, want 1: the unattended critique must start past the token line", n)
		}
		// The synthesis' phase round was refused past the line, so the run is partial: K3 says so,
		// and so does the answer.
		res := p.result()
		if want := "the summary\n\n" + msgBudgetUnverified; res.State != stateDone || res.Final != want {
			t.Errorf("finish %q %q, want done %q", res.State, res.Final, want)
		}
		if res.Usage.Limit != "tokens" {
			t.Errorf("usage limit %q, want tokens", res.Usage.Limit)
		}
	})
	t.Run("attended", func(t *testing.T) {
		work := newWork(kindAsk, "", "why is r2 degraded?")
		work.Options.Mode = modeCouncil
		h := newHarness(t, work)
		h.model.push(roleRoute, toolStep("tool_use", conveneCall("tu_1", taskOf(slugFleet, "the facts", "x"))))
		h.model.push(roleFleet,
			toolStep("tool_use", apiCall{id: "tu_f1", name: "list_robots", input: map[string]any{}}),
			spent())
		h.model.push(roleAnswer, textStep("the summary", "end_turn"))
		h.start(t)
		p := h.waitFinish(t)
		h.stop(t)

		if n := len(h.model.requests(roleCritic)); n != 0 {
			t.Fatalf("%d critic requests, want 0: the attended critique is refused past the token line", n)
		}
		if res := p.result(); res.State != stateDone || res.Final != "the summary" {
			t.Errorf("finish %q %q, want the answer", res.State, res.Final)
		}
		// The synthesis still ran, on the reports and a note that the critique was skipped.
		answers := h.model.requests(roleAnswer)
		if len(answers) == 0 {
			t.Fatal("the synthesis did not run")
		}
		last := paramText(answers[0].Messages[len(answers[0].Messages)-1])
		if !strings.Contains(last, "critique was not run") {
			t.Errorf("the synthesis does not say the critique was skipped: %s", last)
		}
	})
}

// TestDegradedTime: an answer composed because the deadline forced it is degraded time (C1, item 8).
func TestDegradedTime(t *testing.T) {
	work := newWork(kindAsk, "", "why is r2 degraded?")
	work.Options.Mode = modeCouncil
	work.Deadline = time.Now().Add(1200 * time.Millisecond).UnixMilli()
	h := newHarness(t, work)
	h.cfg.WorkReserve = 100 * time.Millisecond
	h.cfg.AnswerGrace = 100 * time.Millisecond
	h.model.push(roleRoute, toolStep("tool_use", conveneCall("tu_1", taskOf(slugFleet, "the facts", "x"))))
	h.model.push(roleFleet,
		toolStep("tool_use", apiCall{id: "tu_f1", name: "list_robots", input: map[string]any{}}),
		textStep(reportJSON("one robot is degraded", "tu_f1"), "end_turn"))
	h.model.push(roleCritic, textStep(critiqueAnswer(), "end_turn"))
	h.model.push(roleAnswer, &scriptStep{
		msg:   apiMessage([]map[string]any{{"type": "text", "text": "too late"}}, "end_turn"),
		block: make(chan struct{}),
	})
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	res := p.result()
	if res.State != stateDone {
		t.Fatalf("state %q", res.State)
	}
	if res.Usage.Degraded != "time" {
		t.Errorf("usage degraded %q, want time", res.Usage.Degraded)
	}
	if !strings.Contains(res.Final, "(time)") {
		t.Errorf("the composed answer %q does not say why", res.Final)
	}
	if res.Usage.Limit != "" {
		t.Errorf("usage limit %q, want none: no call was refused", res.Usage.Limit)
	}
}

// TestUsageFieldsOnlyWhenTheyApply: a normal answer carries neither limit nor degraded, and they
// are absent from the JSON, not empty strings (C1, item 8).
func TestUsageFieldsOnlyWhenTheyApply(t *testing.T) {
	h := newHarness(t, newWork(kindAsk, "", "what is a robot?"))
	h.model.push(roleRoute, textStep("an edge computer", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	usage := p.result().Usage
	if usage.Limit != "" || usage.Degraded != "" {
		t.Fatalf("usage limit %q degraded %q, want neither", usage.Limit, usage.Degraded)
	}
	raw, err := json.Marshal(usage)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"limit"`, `"degraded"`} {
		if strings.Contains(string(raw), key) {
			t.Errorf("a normal answer's usage JSON has %s: %s", key, raw)
		}
	}
}
