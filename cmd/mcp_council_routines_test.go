package cmd

// council_routines: the read-only routine tool of tnctl mcp --council.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// mcpRoutineView is one routine as the list answers it, without its prompt.
func mcpRoutineView(name, display, state string, unread int) string {
	return fmt.Sprintf(`{"id":"rtn_%s","name":%q,"displayName":%q,"state":%q,"pausedReason":null,"pausedDetail":null,`+
		`"owner":{"email":"anna@example.com","displayName":"Anna"},"schedule":{"kind":"cron","cron":"0 6 * * 1-5",`+
		`"timeZone":"Europe/Stockholm","text":"Weekdays 06:00"},"council":{"roster":null,"members":null},`+
		`"nextRunAt":1000,"lastRun":null,"consecutiveFailures":0,"consecutiveRunCaps":0,`+
		`"tokens":{"lastRun":12,"avg10":10,"today":30},"budget":{"maxTokens":250000,"hardCap":400000},`+
		`"expiresAt":2000,"notify":"always","mayChange":false,"mayChangeActive":{"on":false,"reason":null},`+
		`"unread":%d,"version":1,"canEdit":{"ok":true}}`, name, name, display, state, unread)
}

// mcpRoutinesList is the list's answer with the given routines and summary.
func mcpRoutinesList(routines []string, summary string) string {
	return `{"routines":[` + strings.Join(routines, ",") + `],"summary":` + summary + `,"templates":[],"canCreate":{"ok":true}}`
}

// mcpRoutineRun is one run of a routine.
func mcpRoutineRun(id, state, reason string) string {
	return fmt.Sprintf(`{"id":%q,"trigger":"cron","slotAt":900,"missedBefore":0,"attempt":1,"retryOf":null,`+
		`"retryRunId":null,"state":%q,"turnState":"done","reason":%s,"class":null,"partial":false,"error":null,`+
		`"turnId":null,"tokens":10,"calls":1,"createdAt":1000,"dispatchedAt":null,"settledAt":null,`+
		`"durationMs":1500,"requestedBy":null,"waitGate":null,"roles":null}`, id, state, jsonText(reason))
}

// mcpRoutineRuns is one page of a routine's runs.
func mcpRoutineRuns(runs []string) string {
	return `{"runs":[` + strings.Join(runs, ",") + `],"next":null}`
}

// TestMCPCouncilRoutines lists a bot's routines with their last runs and nothing else.
func TestMCPCouncilRoutines(t *testing.T) {
	p := newChatAPI(t)
	p.on("GET", "/bots/scout/routines", 200, mcpRoutinesList([]string{
		mcpRoutineView("morning-digest", "Morning digest", "active", 2),
		mcpRoutineView("paused-sweep", "Paused sweep", "paused", 0),
	}, `{"active":1,"activeLimit":5,"runsLastHour":2,"runsPerHourLimit":10,`+
		`"pool":{"tokensToday":120,"perDay":100000,"heldUntil":null},"nextRunAt":1000,"attention":2}`))
	p.on("GET", "/bots/scout/routines/morning-digest/runs", 200, mcpRoutineRuns([]string{
		mcpRoutineRun("run_2", "succeeded", ""),
		mcpRoutineRun("run_1", "failed", "the turn ended failed: model_error"),
	}))
	p.on("GET", "/bots/scout/routines/paused-sweep/runs", 200, mcpRoutineRuns(nil))
	cs := councilHarness(t, p)

	text := mcpText(t, mcpCall(t, cs, "council_routines", map[string]any{"bot": "scout"}))
	mcpAssertWhole(t, text, "routines", "summary")
	got := mcpMap(t, mcpCall(t, cs, "council_routines", map[string]any{"bot": "scout"}))
	routines, _ := got["routines"].([]any)
	if len(routines) != 2 {
		t.Fatalf("%d routines, want 2", len(routines))
	}
	first, _ := routines[0].(map[string]any)
	if first["name"] != "morning-digest" || first["displayName"] != "Morning digest" || first["state"] != "active" {
		t.Errorf("routine %v", first)
	}
	if schedule, _ := first["schedule"].(map[string]any); schedule["text"] != "Weekdays 06:00" {
		t.Errorf("schedule %v", first["schedule"])
	}
	if first["mayChange"] != false {
		t.Errorf("mayChange %v, want false", first["mayChange"])
	}
	if active, _ := first["mayChangeActive"].(map[string]any); active == nil || active["on"] != false {
		t.Errorf("mayChangeActive %v", first["mayChangeActive"])
	}
	runs, _ := first["runs"].([]any)
	if len(runs) != 2 {
		t.Fatalf("%d runs, want 2", len(runs))
	}
	if run, _ := runs[1].(map[string]any); run["id"] != "run_1" || run["state"] != "failed" {
		t.Errorf("run %v", runs[1])
	}
	second, _ := routines[1].(map[string]any)
	if runs, ok := second["runs"].([]any); !ok || len(runs) != 0 {
		t.Errorf("a routine with no runs carries %v, want []", second["runs"])
	}
	summary, _ := got["summary"].(map[string]any)
	if summary["active"] != float64(1) || summary["attention"] != float64(2) {
		t.Errorf("summary %v", summary)
	}
	if strings.Contains(text, `"prompt"`) {
		t.Errorf("the result carries a prompt: %.300q", text)
	}

	// It reads the list and each routine's runs, five at a time, and never a routine's detail.
	if seen := p.seen("GET", "/bots/scout/routines"); len(seen) != 2 {
		t.Errorf("%d list calls, want 2", len(seen))
	}
	seen := p.seen("GET", "/bots/scout/routines/morning-digest/runs")
	if len(seen) != 2 {
		t.Errorf("%d runs calls, want 2", len(seen))
	}
	for _, r := range seen {
		if r.Query != "limit=5" {
			t.Errorf("runs query %q, want limit=5", r.Query)
		}
	}
	p.mu.Lock()
	for _, r := range p.reqs {
		if r.Method != http.MethodGet {
			t.Errorf("%s %s: council_routines wrote", r.Method, r.Path)
		}
		if r.Path == "/bots/scout/routines/morning-digest" || r.Path == "/bots/scout/routines/paused-sweep" {
			t.Errorf("%s: council_routines read a routine's detail", r.Path)
		}
	}
	p.mu.Unlock()
}

// A routine that may make changes carries mayChange and why it runs read-only now; the tool only
// reads them and offers no way to set one.
func TestMCPCouncilRoutinesMayChange(t *testing.T) {
	p := newChatAPI(t)
	view := strings.Replace(mcpRoutineView("replicas", "Replicas", "active", 0),
		`"mayChange":false,"mayChangeActive":{"on":false,"reason":null}`,
		`"mayChange":true,"mayChangeActive":{"on":false,"reason":"The bot is no longer at Act as me."}`, 1)
	p.on("GET", "/bots/scout/routines", 200, mcpRoutinesList([]string{view},
		`{"active":1,"activeLimit":5,"runsLastHour":0,"runsPerHourLimit":10,`+
			`"pool":{"tokensToday":0,"perDay":100000,"heldUntil":null},"nextRunAt":1000,"attention":0}`))
	p.on("GET", "/bots/scout/routines/replicas/runs", 200, mcpRoutineRuns(nil))
	cs := councilHarness(t, p)

	got := mcpMap(t, mcpCall(t, cs, "council_routines", map[string]any{"bot": "scout"}))
	routines, _ := got["routines"].([]any)
	if len(routines) != 1 {
		t.Fatalf("%d routines, want 1", len(routines))
	}
	r, _ := routines[0].(map[string]any)
	if r["mayChange"] != true {
		t.Errorf("mayChange %v, want true", r["mayChange"])
	}
	active, _ := r["mayChangeActive"].(map[string]any)
	if active == nil || active["on"] != false || active["reason"] != "The bot is no longer at Act as me." {
		t.Errorf("mayChangeActive %v", r["mayChangeActive"])
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, req := range p.reqs {
		if req.Method != http.MethodGet {
			t.Errorf("%s %s: council_routines wrote", req.Method, req.Path)
		}
	}
}

// A bot without routines answers an empty list and the summary.
func TestMCPCouncilRoutinesEmpty(t *testing.T) {
	p := newChatAPI(t)
	p.on("GET", "/bots/scout/routines", 200, mcpRoutinesList(nil,
		`{"active":0,"activeLimit":5,"runsLastHour":0,"runsPerHourLimit":10,`+
			`"pool":{"tokensToday":0,"perDay":100000,"heldUntil":null},"nextRunAt":null,"attention":0}`))
	cs := councilHarness(t, p)

	got := mcpMap(t, mcpCall(t, cs, "council_routines", map[string]any{"bot": "scout"}))
	if routines, ok := got["routines"].([]any); !ok || len(routines) != 0 {
		t.Errorf("routines %v, want []", got["routines"])
	}
	if summary, _ := got["summary"].(map[string]any); summary["active"] != float64(0) {
		t.Errorf("summary %v", got["summary"])
	}
}

// A long answer is cut at whole routines and says so, with the commands that read the rest.
func TestMCPCouncilRoutinesCut(t *testing.T) {
	long := strings.Repeat("r", 4000) // per run, five runs a routine: a few routines pass 48 KiB
	p := newChatAPI(t)
	var views []string
	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("routine-%d", i)
		views = append(views, mcpRoutineView(name, "Routine", "active", 0))
		runs := make([]string, 0, 5)
		for j := 1; j <= 5; j++ {
			runs = append(runs, mcpRoutineRun(fmt.Sprintf("run_%d_%d", i, j), "skipped", long))
		}
		p.on("GET", "/bots/scout/routines/"+name+"/runs", 200, mcpRoutineRuns(runs))
	}
	p.on("GET", "/bots/scout/routines", 200, mcpRoutinesList(views,
		`{"active":3,"activeLimit":5,"runsLastHour":0,"runsPerHourLimit":10,`+
			`"pool":{"tokensToday":0,"perDay":100000,"heldUntil":null},"nextRunAt":1000,"attention":0}`))
	cs := councilHarness(t, p)

	text := mcpText(t, mcpCall(t, cs, "council_routines", map[string]any{"bot": "scout"}))
	if len(text) > mcpMaxResult {
		t.Errorf("%d bytes, want at most %d", len(text), mcpMaxResult)
	}
	if !strings.Contains(text, `"truncated":true`) || !strings.Contains(text, `"totalItems":3`) {
		t.Errorf("the result does not say it was cut: %.300q", text)
	}
	if !strings.Contains(text, "tnctl routine list --bot scout") || !strings.Contains(text, "tnctl routine runs <name> --bot scout") {
		t.Errorf("the cut's hint does not name the read commands: %.600q", text)
	}
	var cut map[string]any
	if err := json.Unmarshal([]byte(text), &cut); err != nil {
		t.Fatalf("the cut is not one JSON object: %v", err)
	}
	if shown, _ := cut["shownItems"].(float64); shown >= 3 {
		t.Errorf("shownItems %v of 3: nothing was cut", cut["shownItems"])
	}
}

// routines_off is the hub's closed switch: one plain sentence, and no run read.
func TestMCPCouncilRoutinesOff(t *testing.T) {
	p := newChatAPI(t)
	p.on("GET", "/bots/scout/routines", 404, `{"code":"routines_off","message":"Routines are turned off on this platform."}`)
	cs := councilHarness(t, p)

	res := mcpCall(t, cs, "council_routines", map[string]any{"bot": "scout"})
	if got, want := mcpErr(t, res), "Routines are off on this hub."; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if n := p.countAll(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

// A problem routine carries its schedule in words, and a problem run how many problems started it.
func TestMCPCouncilRoutinesProblem(t *testing.T) {
	p := newChatAPI(t)
	view := `{"id":"rtn_crash","name":"crash-watch","displayName":"Crash watch","state":"active","pausedReason":null,
"pausedDetail":null,"owner":{"email":"anna@example.com","displayName":"Anna"},
"schedule":{"kind":"problem","kinds":["crash-loop","image-pull"],"minSeverity":"warning","robots":[],
"openForMinutes":10,"quietMinutes":30,"text":"When a problem opens (2 kinds, after 10 min)"},
"council":{"roster":null,"members":null},"nextRunAt":null,"lastRun":null,"consecutiveFailures":0,"consecutiveRunCaps":0,
"tokens":{"lastRun":12,"avg10":10,"today":30},"budget":{"maxTokens":250000,"hardCap":400000},"expiresAt":2000,
"notify":"always","mayChange":false,"mayChangeActive":{"on":false,"reason":null},
"watch":{"status":"watching","checkedAt":1500,"open":2,"beforeArmed":0,"droppedToday":1},
"unread":0,"version":1,"canEdit":{"ok":true}}`
	p.on("GET", "/bots/scout/routines", 200, mcpRoutinesList([]string{view},
		`{"active":1,"activeLimit":5,"runsLastHour":0,"runsPerHourLimit":10,`+
			`"pool":{"tokensToday":0,"perDay":100000,"heldUntil":null},"nextRunAt":null,"attention":0}`))
	run := `{"id":"run_9","trigger":"problem","slotAt":null,"missedBefore":0,"attempt":1,"retryOf":null,
"retryRunId":null,"state":"succeeded","turnState":"done","reason":null,"class":null,"partial":false,"error":null,
"turnId":"trn_9","tokens":9000,"calls":2,"createdAt":1000,"dispatchedAt":null,"settledAt":null,"durationMs":1500,
"requestedBy":null,"waitGate":null,"roles":[],
"problems":[{"ref":"3fa9c2d1","kind":"crash-loop","severity":"critical","robot":"vision-station-01"},
{"ref":"aa11bb22","kind":"image-pull","severity":"warning","robot":"vision-station-02"}]}`
	p.on("GET", "/bots/scout/routines/crash-watch/runs", 200, mcpRoutineRuns([]string{run}))
	cs := councilHarness(t, p)

	got := mcpMap(t, mcpCall(t, cs, "council_routines", map[string]any{"bot": "scout"}))
	routines, _ := got["routines"].([]any)
	if len(routines) != 1 {
		t.Fatalf("%d routines, want 1", len(routines))
	}
	r, _ := routines[0].(map[string]any)
	schedule, _ := r["schedule"].(map[string]any)
	if schedule["kind"] != "problem" || schedule["text"] != "When a problem opens (2 kinds, after 10 min)" {
		t.Errorf("schedule %v", r["schedule"])
	}
	if schedule["openForMinutes"] != float64(10) || schedule["quietMinutes"] != float64(30) {
		t.Errorf("schedule %v", schedule)
	}
	if watch, _ := r["watch"].(map[string]any); watch == nil || watch["status"] != "watching" || watch["open"] != float64(2) {
		t.Errorf("watch %v", r["watch"])
	}
	runs, _ := r["runs"].([]any)
	if len(runs) != 1 {
		t.Fatalf("%d runs, want 1", len(runs))
	}
	first, _ := runs[0].(map[string]any)
	if first["trigger"] != "problem" {
		t.Errorf("trigger %v", first["trigger"])
	}
	problems, _ := first["problems"].([]any)
	if len(problems) != 2 {
		t.Fatalf("%d problems, want 2", len(problems))
	}
	if prob, _ := problems[0].(map[string]any); prob["ref"] != "3fa9c2d1" || prob["severity"] != "critical" ||
		prob["robot"] != "vision-station-01" {
		t.Errorf("problem %v", problems[0])
	}
}
