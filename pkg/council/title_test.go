package council

import (
	"errors"
	"strings"
	"testing"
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
		{"strips_controls_collapses_spaces", "A\x00\x07  b\t\tc", "A b c"},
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

	// Verify title request constraints: lead model, low effort, MaxTokens 24, <= 2000 runes, no history/tools.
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
	if titleReq.Effort != "low" {
		t.Errorf("title effort = %q, want low", titleReq.Effort)
	}
	if titleReq.MaxTokens != 24 {
		t.Errorf("title MaxTokens = %d, want 24", titleReq.MaxTokens)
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

func TestWantTitleErrorIsSilentAndDoesNotFailTurn(t *testing.T) {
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
}
