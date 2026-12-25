package council

import (
	"slices"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/teknoir/cli/pkg/council/hub"
)

// The tests of the stop reason schema_enforcement_failed (the API could not make an answer follow
// its schema) and of JSON answers that are not one text block. An answer that stopped so is
// discarded: its tool calls never run and it is never sent back. Each test scripts the failed answer
// with a tool call, then a call of the same tool that the model really wants run: the tool runs
// once, for the second call only.

const stopSchema = "schema_enforcement_failed"

// failedStep is a schema-failed answer with a tool call and some text.
func failedStep(callID string) *scriptStep {
	return mixedStep(stopSchema, "not the answer", apiCall{id: callID, name: "list_robots", input: map[string]any{}})
}

// wantRunOnce checks that list_robots ran as often as the model really called it (calls), not for
// the failed answer, and that no request after the failed answer carries its call.
func wantRunOnce(t *testing.T, h *testHarness, role, failedID string, calls int) {
	t.Helper()
	if got := h.tools.called(); len(got) != calls {
		t.Errorf("the tools called are %v, want %d list_robots", got, calls)
	}
	for i, w := range h.model.wireRequests(role) {
		for _, m := range w.msgs {
			if strings.Contains(m, failedID) {
				t.Errorf("%s request %d holds the discarded answer's call %s", role, i, failedID)
			}
		}
	}
}

// wantSameRequest checks that request b is the unchanged request a.
func wantSameRequest(t *testing.T, a, b wireReq) {
	t.Helper()
	if a.system != b.system || a.tools != b.tools || !slices.Equal(a.msgs, b.msgs) {
		t.Errorf("the request changed from one call to the next: %d then %d messages", len(a.msgs), len(b.msgs))
	}
}

func TestSchemaFailedRouteRunsNoTool(t *testing.T) {
	h := newHarness(t, newWork(kindAsk, "", "what is a robot?"))
	h.model.push(roleRoute,
		failedStep("tu_failed"),
		toolStep("tool_use", apiCall{id: "tu_real", name: "list_robots", input: map[string]any{}}),
		textStep("the answer", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	wire := h.model.wireRequests(roleRoute)
	if len(wire) != 3 {
		t.Fatalf("%d route requests, want 3", len(wire))
	}
	wantSameRequest(t, wire[0], wire[1])
	wantRunOnce(t, h, roleRoute, "tu_failed", 1)
	if res := p.result(); res.State != stateDone || res.Final != "the answer" {
		t.Errorf("finish %q %q", res.State, res.Final)
	}
}

func TestSchemaFailedRouteRepeatedEndsAtTheRoundLimit(t *testing.T) {
	h := newHarness(t, newWork(kindAsk, "", "what is a robot?"))
	step := failedStep("tu_failed")
	step.repeat = true
	h.model.push(roleRoute, step)
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	route := h.model.requests(roleRoute)
	// maxRouteRounds calls, then the one forced answer call.
	if len(route) != maxRouteRounds+1 {
		t.Fatalf("%d route requests, want %d", len(route), maxRouteRounds+1)
	}
	if route[maxRouteRounds-1].ToolChoiceNone || !route[maxRouteRounds].ToolChoiceNone {
		t.Error("only the last call forces an answer")
	}
	wire := h.model.wireRequests(roleRoute)
	for i := 1; i < len(wire); i++ {
		wantSameRequest(t, wire[0], wire[i])
	}
	if len(h.tools.called()) != 0 {
		t.Errorf("a discarded answer's tool ran: %v", h.tools.called())
	}
	if res := p.result(); res.State != stateDone || !strings.Contains(res.Final, "gave no answer") {
		t.Errorf("finish %q %q, want done with no answer", res.State, res.Final)
	}
}

// councilTurn scripts the route that convenes Fleet, so a test only scripts the phase it is about.
func councilTurn(t *testing.T) *testHarness {
	t.Helper()
	work := newWork(kindAsk, "", "why is the robot degraded?")
	work.Options.Mode = modeCouncil
	h := newHarness(t, work)
	h.model.push(roleRoute, toolStep("tool_use", conveneCall("tu_1", taskOf(slugFleet, "the facts", "x"))))
	return h
}

// readFirst is the data call Fleet makes before it reports: a data member that answers its first
// call without a tool is nudged to read first.
func readFirst() *scriptStep {
	return toolStep("tool_use", apiCall{id: "tu_first", name: "list_robots", input: map[string]any{}})
}

func TestSchemaFailedMemberRunsNoTool(t *testing.T) {
	h := councilTurn(t)
	h.model.push(roleFleet,
		failedStep("tu_failed"),
		toolStep("tool_use", apiCall{id: "tu_real", name: "list_robots", input: map[string]any{}}),
		textStep(reportJSON("the report"), "end_turn"))
	h.model.push(roleCritic, textStep(critiqueAnswer(), "end_turn"))
	h.model.push(roleAnswer, textStep("the final", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	wire := h.model.wireRequests(roleFleet)
	if len(wire) != 3 {
		t.Fatalf("%d fleet requests, want 3", len(wire))
	}
	wantSameRequest(t, wire[0], wire[1])
	wantRunOnce(t, h, roleFleet, "tu_failed", 1)
	done := dataOf(t, p.ofType(hub.EventMemberDone)[0])
	if rep := done["report"].(map[string]any); rep["summary"] != "the report" {
		t.Errorf("Fleet's report is %v", rep["summary"])
	}
}

// The failed answer counts as a round: a member that only ever fails reaches its forced call, its
// report retry, and ends as a stopped report. No tool runs.
func TestSchemaFailedMemberRepeatedEndsStopped(t *testing.T) {
	h := councilTurn(t)
	step := failedStep("tu_failed")
	step.repeat = true
	h.model.push(roleFleet, step)
	h.model.push(roleCritic, textStep(critiqueAnswer(), "end_turn"))
	h.model.push(roleAnswer, textStep("the final", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	fleet := h.model.requests(roleFleet)
	// standardFleetRounds failed calls, the forced one, and the one report retry.
	if len(fleet) != standardFleetRounds+2 {
		t.Fatalf("%d fleet requests, want %d", len(fleet), standardFleetRounds+2)
	}
	if fleet[standardFleetRounds-1].ToolChoiceNone || !fleet[standardFleetRounds].ToolChoiceNone {
		t.Error("the call after the round limit, and only it, is forced")
	}
	if len(h.tools.called()) != 0 {
		t.Errorf("a discarded answer's tool ran: %v", h.tools.called())
	}
	done := dataOf(t, p.ofType(hub.EventMemberDone)[0])
	rep := done["report"].(map[string]any)
	if s, _ := rep["summary"].(string); !strings.Contains(s, "stopped") || !strings.Contains(s, stopSchema) {
		t.Errorf("Fleet's report is %v", rep["summary"])
	}
	if res := p.result(); res.State != stateDone {
		t.Errorf("finish %q", res.State)
	}
}

// A failed forced last call goes to the report retry, which holds the history up to that call plus
// one user message, not the failed answer.
func TestSchemaFailedForcedMemberCallGoesToTheReportRetry(t *testing.T) {
	h := councilTurn(t)
	var steps []*scriptStep
	for i := 0; i < standardFleetRounds; i++ {
		steps = append(steps, toolStep("tool_use", apiCall{id: "tu_r" + string(rune('a'+i)), name: "list_robots", input: map[string]any{}}))
	}
	steps = append(steps, failedStep("tu_failed"), textStep(reportJSON("the retry"), "end_turn"))
	h.model.push(roleFleet, steps...)
	h.model.push(roleCritic, textStep(critiqueAnswer(), "end_turn"))
	h.model.push(roleAnswer, textStep("the final", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	wire := h.model.wireRequests(roleFleet)
	if len(wire) != standardFleetRounds+2 {
		t.Fatalf("%d fleet requests, want %d", len(wire), standardFleetRounds+2)
	}
	forced, retry := wire[standardFleetRounds], wire[standardFleetRounds+1]
	if len(retry.msgs) != len(forced.msgs)+1 || !slices.Equal(retry.msgs[:len(forced.msgs)], forced.msgs) {
		t.Errorf("the retry is not the forced request plus one message: %d then %d", len(forced.msgs), len(retry.msgs))
	}
	if !strings.Contains(retry.msgs[len(retry.msgs)-1], "That was not a valid report") {
		t.Errorf("the retry's last message is %s", retry.msgs[len(retry.msgs)-1])
	}
	if got := len(h.tools.called()); got != standardFleetRounds {
		t.Errorf("%d tool calls, want %d: the failed answer's call must not run", got, standardFleetRounds)
	}
	done := dataOf(t, p.ofType(hub.EventMemberDone)[0])
	if rep := done["report"].(map[string]any); rep["summary"] != "the retry" {
		t.Errorf("Fleet's report is %v", rep["summary"])
	}
}

func TestSchemaFailedSynthesisRunsNoTool(t *testing.T) {
	h := councilTurn(t)
	h.model.push(roleFleet, readFirst(), textStep(reportJSON("the report"), "end_turn"))
	h.model.push(roleCritic, textStep(critiqueAnswer(), "end_turn"))
	h.model.push(roleAnswer,
		failedStep("tu_failed"),
		toolStep("tool_use", apiCall{id: "tu_real", name: "list_robots", input: map[string]any{}}),
		textStep("the final", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	wire := h.model.wireRequests(roleAnswer)
	if len(wire) != 3 {
		t.Fatalf("%d synthesis requests, want 3", len(wire))
	}
	wantSameRequest(t, wire[0], wire[1])
	wantRunOnce(t, h, roleAnswer, "tu_failed", 2)
	if res := p.result(); res.State != stateDone || res.Final != "the final" {
		t.Errorf("finish %q %q", res.State, res.Final)
	}
}

func TestSchemaFailedSynthesisRepeatedEndsAsNoText(t *testing.T) {
	h := councilTurn(t)
	h.model.push(roleFleet, readFirst(), textStep(reportJSON("the report"), "end_turn"))
	h.model.push(roleCritic, textStep(critiqueAnswer(), "end_turn"))
	step := failedStep("tu_failed")
	step.repeat = true
	h.model.push(roleAnswer, step)
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	answer := h.model.requests(roleAnswer)
	// maxAnswerRounds calls, then the one forced answer call.
	if len(answer) != maxAnswerRounds+1 {
		t.Fatalf("%d synthesis requests, want %d", len(answer), maxAnswerRounds+1)
	}
	if answer[maxAnswerRounds-1].ToolChoiceNone || !answer[maxAnswerRounds].ToolChoiceNone {
		t.Error("only the last call forces an answer")
	}
	if got := h.tools.called(); len(got) != 1 {
		t.Errorf("the tools called are %v, want only Fleet's read", got)
	}
	if res := p.result(); res.State != stateDone || !strings.Contains(res.Final, "could not write the answer (no text)") {
		t.Errorf("finish %q %q", res.State, res.Final)
	}
}

// The Critic's one retry: the failed answer is left out, and the retry is the request plus one user
// message.
func TestSchemaFailedCritiqueUsesItsRetry(t *testing.T) {
	h := councilTurn(t)
	h.model.push(roleFleet, readFirst(), textStep(reportJSON("the report"), "end_turn"))
	h.model.push(roleCritic,
		&scriptStep{msg: apiMessage([]map[string]any{{"type": "text", "text": `{"issues":[`}}, stopSchema)},
		textStep(critiqueAnswer(), "end_turn"))
	h.model.push(roleAnswer, textStep("the final", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	wire := h.model.wireRequests(roleCritic)
	if len(wire) != 2 {
		t.Fatalf("%d critic requests, want 2", len(wire))
	}
	if len(wire[1].msgs) != len(wire[0].msgs)+1 || !slices.Equal(wire[1].msgs[:len(wire[0].msgs)], wire[0].msgs) {
		t.Errorf("the retry is not the request plus one message: %d then %d", len(wire[0].msgs), len(wire[1].msgs))
	}
	if !strings.Contains(wire[1].msgs[len(wire[1].msgs)-1], "That was not a valid critique") {
		t.Errorf("the retry's last message is %s", wire[1].msgs[len(wire[1].msgs)-1])
	}
	crit := dataOf(t, p.ofType(hub.EventCritique)[0])
	if issues, _ := crit["issues"].([]any); len(issues) != 1 {
		t.Errorf("the critique holds %v, want the retry's issue", crit["issues"])
	}
}

// A second failure ends the critique as unreadable: one retry only.
func TestSchemaFailedCritiqueTwiceIsUnreadable(t *testing.T) {
	h := councilTurn(t)
	h.model.push(roleFleet, readFirst(), textStep(reportJSON("the report"), "end_turn"))
	step := &scriptStep{msg: apiMessage([]map[string]any{{"type": "text", "text": critiqueAnswer()}}, stopSchema), repeat: true}
	h.model.push(roleCritic, step)
	h.model.push(roleAnswer, textStep("the final", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	if n := len(h.model.requests(roleCritic)); n != 2 {
		t.Errorf("%d critic requests, want 2", n)
	}
	crit := dataOf(t, p.ofType(hub.EventCritique)[0])
	if crit["note"] != "The critique could not be read." {
		t.Errorf("the critique note is %v", crit["note"])
	}
}

// max_tokens before a report retry: the cut answer is not replayed.
func TestMaxTokensReportRetryLeavesTheCutAnswerOut(t *testing.T) {
	h := councilTurn(t)
	h.model.push(roleFleet, readFirst(),
		&scriptStep{msg: apiMessage([]map[string]any{{"type": "text", "text": `{"summary": "cut`}}, "max_tokens")},
		textStep(reportJSON("the retry"), "end_turn"))
	h.model.push(roleCritic, textStep(critiqueAnswer(), "end_turn"))
	h.model.push(roleAnswer, textStep("the final", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	wire := h.model.wireRequests(roleFleet)
	// The read, the cut answer, the retry.
	if len(wire) != 3 {
		t.Fatalf("%d fleet requests, want 3", len(wire))
	}
	if len(wire[2].msgs) != len(wire[1].msgs)+1 || !slices.Equal(wire[2].msgs[:len(wire[1].msgs)], wire[1].msgs) {
		t.Errorf("the retry is not the request plus one message: %d then %d", len(wire[1].msgs), len(wire[2].msgs))
	}
	for _, m := range wire[2].msgs[len(wire[1].msgs):] {
		if strings.Contains(m, `"role":"assistant"`) || strings.Contains(m, `\"summary\": \"cut`) {
			t.Errorf("the retry replays the cut answer: %s", m)
		}
	}
	done := dataOf(t, p.ofType(hub.EventMemberDone)[0])
	if rep := done["report"].(map[string]any); rep["summary"] != "the retry" {
		t.Errorf("Fleet's report is %v", rep["summary"])
	}
}

// A JSON answer is the last text block: an earlier one is the model's own words.
func TestMemberReportIsTheLastTextBlock(t *testing.T) {
	h := councilTurn(t)
	h.model.push(roleFleet, readFirst(), &scriptStep{msg: apiMessage([]map[string]any{
		{"type": "text", "text": "Let me write the report now."},
		{"type": "text", "text": reportJSON("the report")},
	}, "end_turn")})
	h.model.push(roleCritic, &scriptStep{msg: apiMessage([]map[string]any{
		{"type": "text", "text": "The issues are:"},
		{"type": "text", "text": critiqueAnswer()},
	}, "end_turn")})
	h.model.push(roleAnswer, textStep("the final", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	if n := len(h.model.requests(roleFleet)); n != 2 {
		t.Errorf("%d fleet requests, want 2 (the read, the report): the report parsed", n)
	}
	if n := len(h.model.requests(roleCritic)); n != 1 {
		t.Errorf("%d critic requests, want 1: the critique parsed", n)
	}
	done := dataOf(t, p.ofType(hub.EventMemberDone)[0])
	if rep := done["report"].(map[string]any); rep["summary"] != "the report" {
		t.Errorf("Fleet's report is %v", rep["summary"])
	}
	crit := dataOf(t, p.ofType(hub.EventCritique)[0])
	if issues, _ := crit["issues"].([]any); len(issues) != 1 {
		t.Errorf("the critique holds %v", crit["issues"])
	}
}

func TestLastText(t *testing.T) {
	msg := &anthropic.Message{}
	if got := lastText(msg); got != "" {
		t.Errorf("lastText of nothing = %q", got)
	}
	msg.Content = []anthropic.ContentBlockUnion{{Type: "text", Text: "a"}, {Type: "tool_use"}, {Type: "text", Text: "b"}, {Type: "tool_use"}}
	if got := lastText(msg); got != "b" {
		t.Errorf("lastText = %q, want b", got)
	}
	if got := messageText(msg); got != "ab" {
		t.Errorf("messageText = %q, want ab: a chat answer keeps every block", got)
	}
}

// The 5.6 models refuse a request whose prefix changed: from one call of a role to the next, the
// system prompt, the tools and every earlier message are identical, in a route, a member and a
// synthesis that each take several rounds.
func TestRequestsKeepTheirPrefix(t *testing.T) {
	h := newHarness(t, newWork(kindAsk, "", "why is the robot degraded?"))
	call := func(id string) *scriptStep {
		return toolStep("tool_use", apiCall{id: id, name: "list_robots", input: map[string]any{}})
	}
	h.model.push(roleRoute, call("tu_r1"), call("tu_r2"),
		toolStep("tool_use", conveneCall("tu_1", taskOf(slugFleet, "the facts", "x"))))
	h.model.push(roleFleet, call("tu_f1"), failedStep("tu_failed"), call("tu_f2"), call("tu_f3"),
		textStep(reportJSON("the report"), "end_turn"))
	h.model.push(roleCritic, textStep(critiqueAnswer(), "end_turn"))
	h.model.push(roleAnswer, call("tu_a1"), failedStep("tu_failed2"), call("tu_a2"), textStep("the final", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	if res := p.result(); res.State != stateDone || res.Final != "the final" {
		t.Fatalf("finish %q %q", res.State, res.Final)
	}
	for role, want := range map[string]int{roleRoute: 3, roleFleet: 5, roleAnswer: 4} {
		wire := h.model.wireRequests(role)
		if len(wire) != want {
			t.Fatalf("%s: %d requests, want %d", role, len(wire), want)
		}
		for i := 1; i < len(wire); i++ {
			prev, next := wire[i-1], wire[i]
			if prev.system != next.system {
				t.Errorf("%s request %d: the system prompt changed", role, i)
			}
			if prev.tools != next.tools {
				t.Errorf("%s request %d: the tools changed", role, i)
			}
			if len(next.msgs) < len(prev.msgs) || !slices.Equal(next.msgs[:len(prev.msgs)], prev.msgs) {
				t.Errorf("%s request %d: an earlier message changed or went missing", role, i)
			}
		}
	}
}

// Tools run only at the stop reason tool_use: an answer that holds a tool call but stopped another
// way (a finished, paused or cut one) is taken as the answer it is, and its call never runs.
func TestToolsRunOnlyAtToolUse(t *testing.T) {
	call := apiCall{id: "tu_cut", name: "list_robots", input: map[string]any{}}
	for _, stop := range []string{"end_turn", "pause_turn", "stop_sequence", "model_context_window_exceeded"} {
		t.Run("route/"+stop, func(t *testing.T) {
			h := newHarness(t, newWork(kindAsk, "", "what is a robot?"))
			h.model.push(roleRoute, mixedStep(stop, "the answer", call))
			h.start(t)
			h.waitFinish(t)
			h.stop(t)
			if got := h.tools.called(); len(got) != 0 {
				t.Errorf("a %s answer's tool ran: %v", stop, got)
			}
		})
		t.Run("member/"+stop, func(t *testing.T) {
			h := newHarness(t, newWork(kindMember, slugFleet, "which robots are degraded?"))
			h.model.push(roleFleet, mixedStep(stop, reportJSON("the report"), call))
			h.start(t)
			h.waitFinish(t)
			h.stop(t)
			if got := h.tools.called(); len(got) != 0 {
				t.Errorf("a %s answer's tool ran: %v", stop, got)
			}
		})
		t.Run("synthesis/"+stop, func(t *testing.T) {
			h := councilTurn(t)
			h.model.push(roleFleet, readFirst(), textStep(reportJSON("the report"), "end_turn"))
			h.model.push(roleCritic, textStep(critiqueAnswer(), "end_turn"))
			h.model.push(roleAnswer, mixedStep(stop, "the final", call))
			h.start(t)
			h.waitFinish(t)
			h.stop(t)
			if got := h.tools.called(); len(got) != 1 {
				t.Errorf("the tools called are %v, want only the member's one read", got)
			}
		})
	}
}

// A schema-failed first call of a data member switches off no nudge: it read nothing, so its next
// tool-less answer is still sent back once with the nudge.
func TestSchemaFailedMemberIsStillNudged(t *testing.T) {
	h := councilTurn(t)
	h.model.push(roleFleet,
		failedStep("tu_failed"),
		textStep(reportJSON("no reading"), "end_turn"),
		readFirst(),
		textStep(reportJSON("after reading"), "end_turn"))
	h.model.push(roleCritic, textStep(critiqueAnswer(), "end_turn"))
	h.model.push(roleAnswer, textStep("the final", "end_turn"))
	h.start(t)
	p := h.waitFinish(t)
	h.stop(t)

	reqs := h.model.requests(roleFleet)
	if len(reqs) != 4 {
		t.Fatalf("%d fleet requests, want 4", len(reqs))
	}
	msgs := reqs[2].Messages
	if got := paramText(msgs[len(msgs)-1]); got != noToolNudge {
		t.Errorf("the third request does not end with the nudge: %q", got)
	}
	wantRunOnce(t, h, roleFleet, "tu_failed", 1)
	done := dataOf(t, p.ofType(hub.EventMemberDone)[0])
	if rep := done["report"].(map[string]any); rep["summary"] != "after reading" {
		t.Errorf("the report is %v, want the one after reading", rep["summary"])
	}
}
