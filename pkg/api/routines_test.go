package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// routineCall is one request a routine route received.
type routineCall struct {
	Method, Path, Query, Body string
}

// routineServer answers every request with answer at status and records each one.
func routineServer(t *testing.T, status int, answer string, calls *[]routineCall) *Fleet {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := r.Body.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				break
			}
		}
		*calls = append(*calls, routineCall{Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, Body: b.String()})
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("Authorization %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(ts.Close)
	return &Fleet{Base: ts.URL + "/api/device/fleet/teknoir-demo", Token: func(context.Context) (string, error) { return "tok", nil }}
}

// routineBadBody answers with a 4xx and its body for every request.
func routineBadBody(t *testing.T, body string) *Fleet {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	return &Fleet{Base: ts.URL + "/api/device/fleet/teknoir-demo", Token: func(context.Context) (string, error) { return "tok", nil }}
}

const routineRunJSON = `{"id":"run_1","trigger":"cron","slotAt":1794391881385,"missedBefore":0,"attempt":1,"retryOf":null,
"retryRunId":null,"state":"succeeded","turnState":null,"reason":null,"class":null,"partial":false,"error":null,
"turnId":"trn_1","tokens":41000,"calls":6,"createdAt":1794391881385,"dispatchedAt":1794391882000,"settledAt":1794392000000,
"durationMs":118000,"requestedBy":null,"waitGate":null,"roles":[]}`

const routineViewJSON = `{"id":"rout_1","name":"fleet-digest","displayName":"Fleet digest","state":"active",
"pausedReason":null,"pausedDetail":null,"owner":{"email":"a@x","displayName":"a"},"schedule":{"kind":"cron","cron":"0 6 * * 1-5",
"timeZone":"Europe/Stockholm","text":"Weekdays 06:00"},"council":{"roster":null,"members":null},"nextRunAt":1794400000000,
"lastRun":` + routineRunJSON + `,"consecutiveFailures":0,"consecutiveRunCaps":0,"tokens":{"lastRun":41000,"avg10":39000,"today":80000},
"budget":{"maxTokens":250000,"hardCap":266000},"expiresAt":0,"notify":"always","unread":0,"version":2,"canEdit":{"ok":true}}`

const routineDetailJSON = `{"id":"rout_1","name":"fleet-digest","displayName":"Fleet digest","state":"active",
"pausedReason":null,"pausedDetail":null,"owner":{"email":"a@x","displayName":"a"},"schedule":{"kind":"cron","cron":"0 6 * * 1-5",
"timeZone":"Europe/Stockholm","text":"Weekdays 06:00"},"council":{"roster":{"id":"tpl:standard","name":"standard","displayName":"Standard"},"members":["fleet"]},
"nextRunAt":1794400000000,"lastRun":null,"consecutiveFailures":0,"consecutiveRunCaps":0,"tokens":{"lastRun":null,"avg10":null,"today":0},
"budget":{"maxTokens":250000,"hardCap":266000},"expiresAt":0,"notify":"never","unread":2,"version":3,"canEdit":{"ok":true},
"prompt":"Summarize yesterday.","threadId":"thr_9","nextRuns":[1794400000000,1794486400000],"dstNote":null,
"versions":[{"version":3,"createdBy":"a@x","createdAt":1}],"createdBy":"a@x","updatedBy":"a@x","updatedAt":2,
"templateRef":{"name":"fleet-digest"},"warnings":[]}`

func TestRoutinesListRoute(t *testing.T) {
	var calls []routineCall
	body := `{"routines":[` + routineViewJSON + `],"summary":{"active":1,"activeLimit":10,"runsLastHour":2,"runsPerHourLimit":12,
"pool":{"tokensToday":80000,"perDay":1250000,"heldUntil":null},"nextRunAt":1794400000000,"attention":0},
"templates":[{"name":"fleet-digest","displayName":"Fleet digest","description":"d","schedule":{"kind":"cron","cron":"0 6 * * 1-5","timeZone":"Europe/Stockholm"},
"estimate":200000,"budget":250000}],"canCreate":{"ok":true}}`
	f := routineServer(t, 200, body, &calls)
	l, raw, err := f.Routines(context.Background(), "scout")
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].Method != "GET" || calls[0].Path != "/api/device/fleet/teknoir-demo/bots/scout/routines" || calls[0].Query != "" {
		t.Fatalf("requests %+v", calls)
	}
	if len(l.Routines) != 1 || l.Routines[0].Schedule.Cron != "0 6 * * 1-5" || l.Routines[0].Tokens.Avg10 == nil || *l.Routines[0].Tokens.Avg10 != 39000 {
		t.Errorf("routines %+v", l.Routines)
	}
	if l.Routines[0].LastRun == nil || l.Routines[0].LastRun.TurnID == nil || *l.Routines[0].LastRun.TurnID != "trn_1" {
		t.Errorf("last run %+v", l.Routines[0].LastRun)
	}
	if l.Summary.Pool.PerDay != 1250000 || l.Summary.ActiveLimit != 10 || l.Summary.NextRunAt == nil {
		t.Errorf("summary %+v", l.Summary)
	}
	if len(l.Templates) != 1 || l.Templates[0].Estimate != 200000 || !l.CanCreate.OK {
		t.Errorf("templates %+v, canCreate %+v", l.Templates, l.CanCreate)
	}
	if !json.Valid(raw) {
		t.Errorf("raw %s", raw)
	}
}

func TestRoutineGetRoute(t *testing.T) {
	var calls []routineCall
	f := routineServer(t, 200, `{"routine":`+routineDetailJSON+`}`, &calls)
	d, _, err := f.Routine(context.Background(), "scout", "fleet-digest")
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].Method != "GET" || calls[0].Path != "/api/device/fleet/teknoir-demo/bots/scout/routines/fleet-digest" {
		t.Fatalf("requests %+v", calls)
	}
	if d.Prompt == nil || *d.Prompt != "Summarize yesterday." || d.ThreadID != "thr_9" || len(d.NextRuns) != 2 {
		t.Errorf("%+v", d)
	}
	if d.Council.Roster == nil || d.Council.Roster.Name != "standard" || len(d.Council.Members) != 1 {
		t.Errorf("council %+v", d.Council)
	}
	if d.Unread != 2 || d.Notify != "never" || d.Version != 3 {
		t.Errorf("%+v", d.RoutineView)
	}
}

// TestRoutineMayChangeDecode checks "Can make changes" and whether it acts now: a hub that sends
// them, one that leaves them out (an older hub: false and nil), and an on setting that cannot act.
func TestRoutineMayChangeDecode(t *testing.T) {
	var calls []routineCall
	f := routineServer(t, 200, `{"routine":{"id":"rout_1","name":"fleet-digest","state":"active",`+
		`"mayChange":true,"mayChangeActive":{"on":false,"reason":"The bot is no longer at Act as me."}}}`, &calls)
	d, _, err := f.Routine(context.Background(), "scout", "fleet-digest")
	if err != nil {
		t.Fatal(err)
	}
	if !d.MayChange || d.MayChangeActive == nil || d.MayChangeActive.On {
		t.Fatalf("mayChange %v, active %+v", d.MayChange, d.MayChangeActive)
	}
	if d.MayChangeActive.Reason == nil || *d.MayChangeActive.Reason != "The bot is no longer at Act as me." {
		t.Errorf("reason %v", d.MayChangeActive.Reason)
	}

	// An older hub sends neither: false, and no active block.
	f = routineServer(t, 200, `{"routine":{"id":"rout_1","name":"fleet-digest","state":"active"}}`, &calls)
	d, _, err = f.Routine(context.Background(), "scout", "fleet-digest")
	if err != nil {
		t.Fatal(err)
	}
	if d.MayChange || d.MayChangeActive != nil {
		t.Errorf("an older hub gave mayChange %v, active %+v", d.MayChange, d.MayChangeActive)
	}

	// On and acting: the reason is null.
	f = routineServer(t, 200, `{"routine":{"id":"rout_1","name":"fleet-digest","state":"active",`+
		`"mayChange":true,"mayChangeActive":{"on":true,"reason":null}}}`, &calls)
	d, _, err = f.Routine(context.Background(), "scout", "fleet-digest")
	if err != nil {
		t.Fatal(err)
	}
	if !d.MayChange || d.MayChangeActive == nil || !d.MayChangeActive.On || d.MayChangeActive.Reason != nil {
		t.Errorf("mayChange %v, active %+v", d.MayChange, d.MayChangeActive)
	}
}

// TestRoutinePathsAreEscaped checks a routine name with characters that need escaping in a path.
func TestRoutinePathsAreEscaped(t *testing.T) {
	var calls []routineCall
	f := routineServer(t, 200, `{"routine":`+routineViewJSON+`}`, &calls)
	if _, _, err := f.Routine(context.Background(), "scout", "a b"); err != nil {
		t.Fatal(err)
	}
	if calls[0].Path != "/api/device/fleet/teknoir-demo/bots/scout/routines/a%20b" {
		t.Errorf("path %q", calls[0].Path)
	}
}

func TestRoutineDraftBody(t *testing.T) {
	var calls []routineCall
	const body = `{"name":"fleet-digest","spec":{"displayName":"Fleet digest","prompt":"p","schedule":{"kind":"cron","cron":"0 6 * * 1-5","timeZone":"Europe/Stockholm","catchUp":"latest"},"budget":{"maxTokens":250000},"notify":"always","expiresInDays":30,"council":{"rosterId":null,"members":null},"templateRef":null},
"nextRuns":["2026-12-03T05:00:00Z"],"dstNote":"The clocks change on 2027-03-28.","estimate":{"tokensPerRun":200000,"perDay":200000,"poolShare":0.16,"source":"template"},"warnings":["fleet shares 06:00 with 2 routines"],"fields":[]}`
	f := routineServer(t, 200, body, &calls)
	d, _, err := f.DraftRoutine(context.Background(), "scout", RoutineDraftRequest{
		Template: "fleet-digest", Name: "fleet-digest", Prompt: "p",
		Schedule: &RoutineDraftSchedule{Kind: "cron", Cron: "0 6 * * 1-5", TimeZone: "Europe/Stockholm"},
		Budget:   &RoutineDraftBudget{MaxTokens: 250000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].Method != "POST" || calls[0].Path != "/api/device/fleet/teknoir-demo/bots/scout/routines/draft" {
		t.Fatalf("requests %+v", calls)
	}
	if !strings.Contains(calls[0].Body, `"template":"fleet-digest"`) || !strings.Contains(calls[0].Body, `"maxTokens":250000`) ||
		!strings.Contains(calls[0].Body, `"kind":"cron"`) {
		t.Errorf("body %s", calls[0].Body)
	}
	if d.Name != "fleet-digest" || len(d.NextRuns) != 1 || d.DSTNote == nil || d.Estimate.Source != "template" {
		t.Errorf("%+v", d)
	}
	if len(d.Warnings) != 1 || len(d.Fields) != 0 {
		t.Errorf("warnings %v, fields %v", d.Warnings, d.Fields)
	}
}

// TestRoutineDraftManualScheduleClearsTemplate checks a manual draft sends its cron and zone as null:
// the draft overlays what it is sent on the template's schedule, so a missing key would keep the
// template's cron on a manual routine.
func TestRoutineDraftManualScheduleClearsTemplate(t *testing.T) {
	var calls []routineCall
	f := routineServer(t, 200, `{"name":"x","spec":null,"nextRuns":[],"dstNote":null,"estimate":{"tokensPerRun":1,"perDay":1,"poolShare":0,"source":"budget"},"warnings":[],"fields":[]}`, &calls)
	_, _, err := f.DraftRoutine(context.Background(), "scout", RoutineDraftRequest{
		Template: "fleet-digest", Prompt: "p", Schedule: &RoutineDraftSchedule{Kind: "manual"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(calls[0].Body, `"schedule":{"kind":"manual","cron":null,"timeZone":null,"catchUp":null}`) {
		t.Errorf("body %s", calls[0].Body)
	}
}

func TestRoutineDraftOmitsEmptyFields(t *testing.T) {
	var calls []routineCall
	f := routineServer(t, 200, `{"name":"x","spec":null,"nextRuns":[],"dstNote":null,"estimate":{"tokensPerRun":1,"perDay":1,"poolShare":0,"source":"budget"},"warnings":[],"fields":[{"path":"spec.prompt","message":"A routine needs a prompt."}]}`, &calls)
	d, _, err := f.DraftRoutine(context.Background(), "scout", RoutineDraftRequest{Name: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(calls[0].Body, `"template"`) || strings.Contains(calls[0].Body, `"schedule"`) {
		t.Errorf("body sends an empty field: %s", calls[0].Body)
	}
	if len(d.Fields) != 1 || d.Fields[0].Path != "spec.prompt" {
		t.Errorf("fields %+v", d.Fields)
	}
}

func TestPutRoutineBody(t *testing.T) {
	var calls []routineCall
	f := routineServer(t, 200, `{"routine":`+routineDetailJSON+`,"action":"created"}`, &calls)
	one := 1
	s, _, err := f.PutRoutine(context.Background(), "scout", "fleet-digest", RoutinePut{Spec: json.RawMessage(`{"prompt":"p"}`), ExpectVersion: &one})
	if err != nil {
		t.Fatal(err)
	}
	if calls[0].Method != "PUT" || calls[0].Path != "/api/device/fleet/teknoir-demo/bots/scout/routines/fleet-digest" {
		t.Fatalf("requests %+v", calls)
	}
	if calls[0].Body != `{"spec":{"prompt":"p"},"expectVersion":1}` {
		t.Errorf("body %s", calls[0].Body)
	}
	if s.Action != "created" || s.Routine.Name != "fleet-digest" {
		t.Errorf("%+v", s)
	}
	// No expectVersion: the key is left out.
	_, _, _ = f.PutRoutine(context.Background(), "scout", "fleet-digest", RoutinePut{Spec: json.RawMessage(`{}`)})
	if strings.Contains(calls[1].Body, "expectVersion") {
		t.Errorf("body %s", calls[1].Body)
	}
}

func TestRoutineActions(t *testing.T) {
	var calls []routineCall
	answer := `{"routine":` + routineViewJSON + `}`
	f := routineServer(t, 200, answer, &calls)
	days := 30
	if _, _, err := f.PauseRoutine(context.Background(), "scout", "fleet-digest"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.ResumeRoutine(context.Background(), "scout", "fleet-digest"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.RenewRoutine(context.Background(), "scout", "fleet-digest", &days); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.TakeOverRoutine(context.Background(), "scout", "fleet-digest", 3); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"POST /api/device/fleet/teknoir-demo/bots/scout/routines/fleet-digest/pause",
		"POST /api/device/fleet/teknoir-demo/bots/scout/routines/fleet-digest/resume",
		"POST /api/device/fleet/teknoir-demo/bots/scout/routines/fleet-digest/renew",
		"POST /api/device/fleet/teknoir-demo/bots/scout/routines/fleet-digest/takeover",
	}
	for i, w := range want {
		if calls[i].Method+" "+calls[i].Path != w {
			t.Errorf("call %d: %s %s, want %s", i, calls[i].Method, calls[i].Path, w)
		}
	}
	if calls[2].Body != `{"days":30}` {
		t.Errorf("renew body %s", calls[2].Body)
	}
	if calls[3].Body != `{"expectVersion":3}` {
		t.Errorf("takeover body %s", calls[3].Body)
	}
}

func TestRunRoutineAndCancel(t *testing.T) {
	var calls []routineCall
	f := routineServer(t, 202, `{"run":`+routineRunJSON+`}`, &calls)
	r, _, err := f.RunRoutine(context.Background(), "scout", "fleet-digest")
	if err != nil {
		t.Fatal(err)
	}
	if calls[0].Method != "POST" || calls[0].Path != "/api/device/fleet/teknoir-demo/bots/scout/routines/fleet-digest/run" {
		t.Fatalf("requests %+v", calls)
	}
	if r.ID != "run_1" || r.TurnID == nil || *r.TurnID != "trn_1" || r.Tokens != 41000 {
		t.Errorf("run %+v", r)
	}
	_, _, _ = f.CancelRoutineRun(context.Background(), "scout", "fleet-digest", "run_1")
	if calls[1].Path != "/api/device/fleet/teknoir-demo/bots/scout/routines/fleet-digest/runs/run_1/cancel" {
		t.Errorf("cancel path %q", calls[1].Path)
	}
}

func TestRoutineRunsQuery(t *testing.T) {
	var calls []routineCall
	f := routineServer(t, 200, `{"runs":[`+routineRunJSON+`],"next":"run_0"}`, &calls)
	p, _, err := f.RoutineRuns(context.Background(), "scout", "fleet-digest", 10, "run_5")
	if err != nil {
		t.Fatal(err)
	}
	if calls[0].Path != "/api/device/fleet/teknoir-demo/bots/scout/routines/fleet-digest/runs" ||
		calls[0].Query != "before=run_5&limit=10" {
		t.Fatalf("request %+v", calls[0])
	}
	if len(p.Runs) != 1 || p.Next == nil || *p.Next != "run_0" {
		t.Errorf("%+v", p)
	}
	// No limit and no cursor: no query at all.
	_, _, _ = f.RoutineRuns(context.Background(), "scout", "fleet-digest", 0, "")
	if calls[1].Query != "" {
		t.Errorf("query %q", calls[1].Query)
	}
}

func TestRoutineExport(t *testing.T) {
	var calls []routineCall
	const yaml = "apiVersion: council.teknoir.org/v1alpha1\nkind: CouncilRoutine\nmetadata:\n  name: fleet-digest\n"
	f := routineServer(t, 200, yaml, &calls)
	b, err := f.RoutineExport(context.Background(), "scout", "fleet-digest", 2)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != yaml {
		t.Errorf("export %q", b)
	}
	if calls[0].Path != "/api/device/fleet/teknoir-demo/bots/scout/routines/fleet-digest/export" || calls[0].Query != "version=2" {
		t.Errorf("request %+v", calls[0])
	}
	if _, err := f.RoutineExport(context.Background(), "scout", "fleet-digest", 0); err != nil {
		t.Fatal(err)
	}
	if calls[1].Query != "" {
		t.Errorf("query %q", calls[1].Query)
	}
}

func TestPauseAllRoutines(t *testing.T) {
	var calls []routineCall
	f := routineServer(t, 200, `{"paused":3,"cancelled":1}`, &calls)
	r, _, err := f.PauseAllRoutines(context.Background(), "scout")
	if err != nil {
		t.Fatal(err)
	}
	if calls[0].Method != "POST" || calls[0].Path != "/api/device/fleet/teknoir-demo/bots/scout/routines/pause-all" {
		t.Fatalf("requests %+v", calls)
	}
	if r.Paused != 3 || r.Cancelled != 1 {
		t.Errorf("%+v", r)
	}
}

func TestRoutineNotices(t *testing.T) {
	var calls []routineCall
	body := `{"notices":[{"id":"not_1","topic":"run_failed","severity":"warning","title":"A run failed","description":null,
"link":null,"routineId":"rout_1","createdAt":1794391881385,"readAt":null,"savedAt":null}]}`
	f := routineServer(t, 200, body, &calls)
	list, _, err := f.RoutineNotices(context.Background(), "scout", true)
	if err != nil {
		t.Fatal(err)
	}
	if calls[0].Path != "/api/device/fleet/teknoir-demo/bots/scout/notices" || calls[0].Query != "unread=1" {
		t.Fatalf("request %+v", calls[0])
	}
	if len(list) != 1 || list[0].ReadAt != nil || list[0].RoutineID == nil || *list[0].RoutineID != "rout_1" {
		t.Errorf("%+v", list)
	}
	_, _, _ = f.RoutineNotices(context.Background(), "scout", false)
	if calls[1].Query != "" {
		t.Errorf("query %q", calls[1].Query)
	}
}

func TestMarkRoutineNoticesRead(t *testing.T) {
	var calls []routineCall
	f := routineServer(t, 204, "", &calls)
	if err := f.MarkRoutineNoticesRead(context.Background(), "scout", []string{"not_1"}, false); err != nil {
		t.Fatal(err)
	}
	if calls[0].Body != `{"ids":["not_1"]}` {
		t.Errorf("body %s", calls[0].Body)
	}
	if err := f.MarkRoutineNoticesRead(context.Background(), "scout", nil, true); err != nil {
		t.Fatal(err)
	}
	if calls[1].Body != `{"all":true}` {
		t.Errorf("body %s", calls[1].Body)
	}
}

func TestDeleteRoutineRoute(t *testing.T) {
	var calls []routineCall
	f := routineServer(t, 204, "", &calls)
	if err := f.DeleteRoutine(context.Background(), "scout", "fleet-digest"); err != nil {
		t.Fatal(err)
	}
	if calls[0].Method != "DELETE" || calls[0].Path != "/api/device/fleet/teknoir-demo/bots/scout/routines/fleet-digest" {
		t.Errorf("requests %+v", calls)
	}
}

// TestRoutineErrorExtraFields checks that a run_open keeps its run and a too_soon its next start.
func TestRoutineErrorExtraFields(t *testing.T) {
	f := routineBadBody(t, `{"code":"run_open","message":"A run of Fleet digest is in progress.","run":`+routineRunJSON+`, "error":{"name":"CouncilError","message":"x"}}`)
	_, _, err := f.RunRoutine(context.Background(), "scout", "fleet-digest")
	ce, ok := CouncilErrorOf(err)
	if !ok || ce.Code != "run_open" {
		t.Fatalf("%v", err)
	}
	if ce.Run == nil || ce.Run.ID != "run_1" || ce.Run.TurnID == nil || *ce.Run.TurnID != "trn_1" {
		t.Errorf("run %+v", ce.Run)
	}

	f = routineBadBody(t, `{"code":"too_soon","message":"It ran at 06:00; the next run can start at 06:15.","nextAt":1794392700000}`)
	_, _, err = f.RunRoutine(context.Background(), "scout", "fleet-digest")
	ce, ok = CouncilErrorOf(err)
	if !ok || ce.Code != "too_soon" || ce.NextAt == nil || *ce.NextAt != 1794392700000 {
		t.Fatalf("%v / %+v", err, ce)
	}
}

// TestRoutineErrorsKeepNoRunWhenAbsent checks a run_open without a run read as no run, not an empty one.
func TestRoutineErrorsKeepNoRunWhenAbsent(t *testing.T) {
	f := routineBadBody(t, `{"code":"run_open","message":"A run is in progress."}`)
	_, _, err := f.RunRoutine(context.Background(), "scout", "fleet-digest")
	ce, ok := CouncilErrorOf(err)
	if !ok || ce.Run != nil || ce.NextAt != nil {
		t.Errorf("%+v", ce)
	}
}
