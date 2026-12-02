package cmd

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// routineArgs runs a routine command against e.
func routineArgs(t *testing.T, e *cliEnv, args ...string) (string, string, error) {
	t.Helper()
	return runCLIWith(t, e, []*cobra.Command{newRoutineCmd(e)}, append([]string{"routine"}, args...)...)
}

const routineViewBody = `{"id":"rout_1","name":"fleet-digest","displayName":"Fleet digest","state":"active",
"pausedReason":null,"pausedDetail":null,"owner":{"email":"a@x","displayName":"a"},"schedule":{"kind":"cron","cron":"0 6 * * 1-5",
"timeZone":"Europe/Stockholm","text":"Weekdays 06:00"},"council":{"roster":null,"members":null},"nextRunAt":1893492000000,
"lastRun":null,"consecutiveFailures":0,"consecutiveRunCaps":0,"tokens":{"lastRun":null,"avg10":null,"today":0},
"budget":{"maxTokens":250000,"hardCap":266000},"expiresAt":1896084000000,"notify":"always","unread":0,"version":2,"canEdit":{"ok":true}}`

const routineDetailBody = `{"routine":{"id":"rout_1","name":"fleet-digest","displayName":"Fleet digest","state":"active",
"pausedReason":null,"pausedDetail":null,"owner":{"email":"a@x","displayName":"a"},"schedule":{"kind":"cron","cron":"0 6 * * 1-5",
"timeZone":"Europe/Stockholm","text":"Weekdays 06:00"},"council":{"roster":{"id":"tpl:standard","name":"standard","displayName":"Standard"},"members":["fleet"]},
"nextRunAt":1893492000000,"lastRun":null,"consecutiveFailures":0,"consecutiveRunCaps":0,"tokens":{"lastRun":null,"avg10":null,"today":0},
"budget":{"maxTokens":250000,"hardCap":266000},"expiresAt":1896084000000,"notify":"never","unread":0,"version":2,"canEdit":{"ok":true},
"prompt":"Summarize yesterday's fleet faults.","threadId":"thr_9","nextRuns":[1893492000000,1893574800000,1893661200000,1893747600000,1893834000000],
"dstNote":null,"versions":[{"version":2,"createdBy":"a@x","createdAt":1}],"createdBy":"a@x","updatedBy":"a@x","updatedAt":2,
"templateRef":null,"warnings":[]}}`

// routineDetailWith inserts hub fields the base detail body does not carry, before its unread count.
func routineDetailWith(extra string) string {
	return strings.Replace(routineDetailBody, `"notify":"never",`, `"notify":"never",`+extra+`,`, 1)
}

// A routine that may make changes sends mayChange in its spec PUT (the draft route does not take it);
// the draft itself carries no mayChange, and the dry run says the routine will make changes.
func TestRoutineCreateMayChange(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	p.on("POST", "/bots/scout/routines/draft", 200, `{"name":"fleet-digest","spec":{"displayName":"Fleet digest",
"prompt":"Raise the replicas to three.","schedule":{"kind":"cron","cron":"0 6 * * 1-5","timeZone":"Europe/Stockholm","catchUp":"latest"},
"budget":{"maxTokens":250000},"notify":"always","expiresInDays":30,"council":{"rosterId":null,"members":null},"templateRef":null},
"nextRuns":[],"dstNote":null,"estimate":{"tokensPerRun":250000,"perDay":250000,"poolShare":0.2,"source":"budget"},"warnings":[],"fields":[]}`)
	p.on("PUT", "/bots/scout/routines/fleet-digest", 200, `{"routine":`+routineViewBody+`,"action":"created"}`)
	out, errs, err := routineArgs(t, p.env(t), "create", "fleet-digest", "--bot", "scout",
		"--prompt", "Raise the replicas to three.", "--cron", "0 6 * * 1-5", "--may-change")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if !strings.Contains(out, "may change: yes\n") {
		t.Errorf("stdout %s", out)
	}
	draft := p.seen("POST", "/bots/scout/routines/draft")[0]
	if strings.Contains(draft.Body, "mayChange") {
		t.Errorf("the draft request carries mayChange: %s", draft.Body)
	}
	put := p.seen("PUT", "/bots/scout/routines/fleet-digest")[0]
	if !strings.Contains(put.Body, `"mayChange":true`) {
		t.Errorf("the PUT does not carry mayChange: %s", put.Body)
	}
	wantReqs(t, p, "POST /bots/scout/routines/draft", "PUT /bots/scout/routines/fleet-digest")
}

// A routine without --may-change sends no mayChange: the hub's own default is false.
func TestRoutineCreateWithoutMayChange(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	p.on("POST", "/bots/scout/routines/draft", 200, `{"name":"fleet-digest","spec":{"displayName":"Fleet digest",
"prompt":"Summarize yesterday.","schedule":{"kind":"cron","cron":"0 6 * * 1-5","timeZone":"Europe/Stockholm","catchUp":"latest"},
"budget":{"maxTokens":250000},"notify":"always","expiresInDays":30,"council":{"rosterId":null,"members":null},"templateRef":null},
"nextRuns":[],"dstNote":null,"estimate":{"tokensPerRun":250000,"perDay":250000,"poolShare":0.2,"source":"budget"},"warnings":[],"fields":[]}`)
	p.on("PUT", "/bots/scout/routines/fleet-digest", 200, `{"routine":`+routineViewBody+`,"action":"created"}`)
	out, errs, err := routineArgs(t, p.env(t), "create", "fleet-digest", "--bot", "scout",
		"--prompt", "Summarize yesterday.", "--cron", "0 6 * * 1-5")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if strings.Contains(out, "may change") {
		t.Errorf("stdout names may change: %s", out)
	}
	put := p.seen("PUT", "/bots/scout/routines/fleet-digest")[0]
	if strings.Contains(put.Body, "mayChange") {
		t.Errorf("the PUT carries mayChange: %s", put.Body)
	}
}

// A bot below Act as me may not run a routine that makes changes: the hub's needs_creator sentence,
// exit 5.
func TestRoutineCreateMayChangeNeedsCreator(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	p.on("POST", "/bots/scout/routines/draft", 200, `{"name":"fleet-digest","spec":{"displayName":"Fleet digest",
"prompt":"Raise the replicas.","schedule":{"kind":"cron","cron":"0 6 * * 1-5","timeZone":"Europe/Stockholm","catchUp":"latest"},
"budget":{"maxTokens":250000},"notify":"always","expiresInDays":30,"council":{"rosterId":null,"members":null},"templateRef":null},
"nextRuns":[],"dstNote":null,"estimate":{"tokensPerRun":250000,"perDay":250000,"poolShare":0.2,"source":"budget"},"warnings":[],"fields":[]}`)
	p.on("PUT", "/bots/scout/routines/fleet-digest", 422, `{"code":"needs_creator","message":"Only a bot at Act as me may run routines that make changes.",
"error":{"name":"needs_creator","message":"Only a bot at Act as me may run routines that make changes."}}`)
	_, _, err := routineArgs(t, p.env(t), "create", "fleet-digest", "--bot", "scout",
		"--prompt", "Raise the replicas.", "--cron", "0 6 * * 1-5", "--may-change")
	if err == nil {
		t.Fatal("the needs_creator refusal was accepted")
	}
	if code := exitCodeOf(err); code != codeRejected {
		t.Errorf("exit %d, want %d: %v", code, codeRejected, err)
	}
	if want := "Only a bot at Act as me may run routines that make changes."; err.Error() != want {
		t.Errorf("error %q, want %q", err.Error(), want)
	}
}

func TestRoutineNeedsBot(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	_, _, err := routineArgs(t, p.env(t), "list")
	if err == nil {
		t.Fatal("routine list ran without --bot")
	}
	if code := exitCodeOf(err); code != codeUsage {
		t.Errorf("exit %d, want %d: %v", code, codeUsage, err)
	}
	if len(p.reqs) != 0 {
		t.Errorf("requests sent: %+v", p.reqs)
	}
}

func TestRoutineRefusedInBotMode(t *testing.T) {
	noBotMode(t)
	t.Setenv(envBotAPI, "https://bot.example/api")
	t.Setenv(envBotKeyFile, "key.pem")
	t.Setenv(envBotNamespace, "teknoir-demo")
	e := &cliEnv{}
	_, _, err := routineArgs(t, e, "list", "--bot", "scout")
	if err == nil || !strings.Contains(err.Error(), "not available to a TeknoirBot") {
		t.Fatalf("%v", err)
	}
	if code := exitCodeOf(err); code != codeAuth {
		t.Errorf("exit %d, want %d", code, codeAuth)
	}
}

func TestRoutineList(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	body := `{"routines":[` + routineViewBody + `],"summary":{"active":1,"activeLimit":10,"runsLastHour":2,"runsPerHourLimit":12,
"pool":{"tokensToday":80000,"perDay":1250000,"heldUntil":null},"nextRunAt":1893492000000,"attention":0},
"templates":[],"canCreate":{"ok":true}}`
	p.on("GET", "/bots/scout/routines", 200, body)
	out, errs, err := routineArgs(t, p.env(t), "list", "--bot", "scout")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	want := "NAME          STATE   SCHEDULE        NEXT                  LAST  TOKENS  OWNER  CHANGES  ATTENTION\n" +
		"fleet-digest  active  Weekdays 06:00  2030-01-01 10:00 UTC  -     -/-     a@x    -        -\n"
	if out != want {
		t.Errorf("stdout:\n%q\nwant:\n%q", out, want)
	}
	noTrailingSpaces(t, out)
	wantErr := "· 1 of 10 active · next run 2030-01-01 10:00 UTC · 80k of 1.25M routine tokens today · 2 runs in the last hour of 12\n"
	if errs != wantErr {
		t.Errorf("stderr %q, want %q", errs, wantErr)
	}
	wantReqs(t, p, "GET /bots/scout/routines")
}

func TestRoutineListJSON(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	body := `{"routines":[` + routineViewBody + `],"summary":{"active":1,"activeLimit":10,"runsLastHour":2,"runsPerHourLimit":12,
"pool":{"tokensToday":0,"perDay":0,"heldUntil":null},"nextRunAt":null,"attention":0},"templates":[],"canCreate":{"ok":true}}`
	p.on("GET", "/bots/scout/routines", 200, body)
	out, _, err := routineArgs(t, p.env(t), "list", "--bot", "scout", "--json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"lastRun": null`) || !strings.Contains(out, `"name": "fleet-digest"`) {
		t.Errorf("stdout %s", out)
	}
	wantReqs(t, p, "GET /bots/scout/routines")
}

func TestRoutineExport(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	const yaml = "apiVersion: council.teknoir.org/v1alpha1\nkind: CouncilRoutine\nmetadata:\n  name: fleet-digest\n"
	p.on("GET", "/bots/scout/routines/fleet-digest/export", 200, yaml)
	out, errs, err := routineArgs(t, p.env(t), "export", "fleet-digest", "--bot", "scout")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if out != yaml {
		t.Errorf("stdout %q", out)
	}
	wantReqs(t, p, "GET /bots/scout/routines/fleet-digest/export")
}

// TestRoutineApplyAlias checks routine apply is council apply under another name.
func TestRoutineApplyAlias(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	p.on("POST", "/council/apply", 200, applyOK)
	out, errs, err := routineArgs(t, p.env(t), "apply", "-f", councilFile(t, "kind: CouncilRoutine\n"))
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if out != applyTable {
		t.Errorf("stdout:\n%q\nwant:\n%q", out, applyTable)
	}
	wantReqs(t, p, "POST /council/apply")
}

// TestRoutineCreateManualWithTemplate checks --manual clears a template's schedule rather than keeping it.
func TestRoutineCreateManualWithTemplate(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	p.on("POST", "/bots/scout/routines/draft", 200, `{"name":"fleet-digest","spec":{"displayName":"Fleet digest",
"prompt":"Summarize yesterday.","schedule":{"kind":"manual"},"budget":{"maxTokens":250000},"notify":"always","expiresInDays":30,
"council":{"rosterId":null,"members":null},"templateRef":{"name":"fleet-digest"}},"nextRuns":[],"dstNote":null,
"estimate":{"tokensPerRun":200000,"perDay":200000,"poolShare":0.16,"source":"template"},"warnings":[],"fields":[]}`)
	_, errs, err := routineArgs(t, p.env(t), "create", "fleet-digest", "--bot", "scout", "--template", "fleet-digest", "--manual", "--dry-run")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	req := p.seen("POST", "/bots/scout/routines/draft")[0]
	if !strings.Contains(req.Body, `"schedule":{"kind":"manual","cron":null,"timeZone":null,"catchUp":null}`) {
		t.Errorf("body %s", req.Body)
	}
	if strings.Contains(req.Body, `"prompt"`) {
		t.Errorf("body sends a prompt the template brings: %s", req.Body)
	}
}

// TestRoutineCreateTemplateSchedule checks a --template without --cron or --manual keeps the
// template's schedule: a cron one in the given zone, a manual one as it is.
func TestRoutineCreateTemplateSchedule(t *testing.T) {
	for _, tc := range []struct {
		kind, want string
	}{
		{"cron", `"schedule":{"kind":"cron","timeZone":"Europe/Stockholm"}`},
		{"manual", ""},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			noBotMode(t)
			p := newChatAPI(t)
			schedule := `{"kind":"manual"}`
			if tc.kind == "cron" {
				schedule = `{"kind":"cron","cron":"0 6 * * 1-5","catchUp":"latest"}`
			}
			p.on("GET", "/bots/scout/routines", 200, `{"routines":[],"summary":{"active":0,"activeLimit":10,"runsLastHour":0,
"runsPerHourLimit":12,"pool":{"tokensToday":0,"perDay":0,"heldUntil":null},"nextRunAt":null,"attention":0},
"templates":[{"name":"fleet-digest","displayName":"Fleet digest","description":"d","schedule":`+schedule+`,
"estimate":200000,"budget":250000}],"canCreate":{"ok":true}}`)
			p.on("POST", "/bots/scout/routines/draft", 200, `{"name":"fleet-digest","spec":{"displayName":"Fleet digest",
"prompt":"Summarize yesterday.","schedule":`+schedule+`,"budget":{"maxTokens":250000},"notify":"always","expiresInDays":30,
"council":{"rosterId":null,"members":null},"templateRef":{"name":"fleet-digest"}},"nextRuns":[],"dstNote":null,
"estimate":{"tokensPerRun":200000,"perDay":200000,"poolShare":0.16,"source":"template"},"warnings":[],"fields":[]}`)
			_, errs, err := routineArgs(t, p.env(t), "create", "fleet-digest", "--bot", "scout",
				"--template", "fleet-digest", "--tz", "Europe/Stockholm", "--dry-run")
			if err != nil {
				t.Fatalf("%v\n%s", err, errs)
			}
			req := p.seen("POST", "/bots/scout/routines/draft")[0]
			if tc.want != "" && !strings.Contains(req.Body, tc.want) {
				t.Errorf("body %s, want %s", req.Body, tc.want)
			}
			if tc.want == "" && strings.Contains(req.Body, `"schedule"`) {
				t.Errorf("body %s sends a schedule; the manual template's is kept", req.Body)
			}
		})
	}
}

func TestRoutineGet(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	p.on("GET", "/bots/scout/routines/fleet-digest", 200, routineDetailBody)
	out, errs, err := routineArgs(t, p.env(t), "get", "fleet-digest", "--bot", "scout")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	for _, want := range []string{
		"routine:    Fleet digest (fleet-digest)\n",
		"state:      active\n",
		"schedule:   Weekdays 06:00 (0 6 * * 1-5, Europe/Stockholm)\n",
		"council:    Standard · pinned: fleet\n",
		"may change: no\n",
		"budget:     250k tokens a run (hard cap 266k)\n",
		"prompt:     Summarize yesterday's fleet faults.\n",
		"2030-01-01 10:00 UTC\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout does not hold %q:\n%s", want, out)
		}
	}
	noTrailingSpaces(t, out)
	wantReqs(t, p, "GET /bots/scout/routines/fleet-digest")
}

func TestRoutineGetJSON(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	p.on("GET", "/bots/scout/routines/fleet-digest", 200, routineDetailBody)
	out, _, err := routineArgs(t, p.env(t), "get", "fleet-digest", "--bot", "scout", "-o", "json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"threadId": "thr_9"`) {
		t.Errorf("stdout %s", out)
	}
}

// routine get shows "Can make changes" as yes or no, and why a routine that may change runs read-only.
func TestRoutineGetMayChange(t *testing.T) {
	for _, tc := range []struct {
		name, extra, want string
	}{
		{"off", `"mayChange":false,"mayChangeActive":{"on":false,"reason":null}`, "may change: no\n"},
		{"on", `"mayChange":true,"mayChangeActive":{"on":true,"reason":null}`, "may change: yes\n"},
		{"inactive", `"mayChange":true,"mayChangeActive":{"on":false,"reason":"The bot is no longer at Act as me."}`,
			"may change: yes (runs read-only: The bot is no longer at Act as me.)\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			noBotMode(t)
			p := newChatAPI(t)
			p.on("GET", "/bots/scout/routines/fleet-digest", 200, routineDetailWith(tc.extra))
			out, errs, err := routineArgs(t, p.env(t), "get", "fleet-digest", "--bot", "scout")
			if err != nil {
				t.Fatalf("%v\n%s", err, errs)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("stdout does not hold %q:\n%s", tc.want, out)
			}
			noTrailingSpaces(t, out)
		})
	}
}

// routine list's CHANGES column: "-" for no, "yes", and "read-only" when the setting cannot act now.
func TestRoutineListMayChange(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	views := []string{
		strings.Replace(routineViewBody, `"notify":"always",`, `"notify":"always","mayChange":false,"mayChangeActive":{"on":false,"reason":null},`, 1),
		strings.Replace(routineViewBody, `"notify":"always",`, `"notify":"always","mayChange":true,"mayChangeActive":{"on":true,"reason":null},`, 1),
		strings.Replace(routineViewBody, `"notify":"always",`, `"notify":"always","mayChange":true,"mayChangeActive":{"on":false,"reason":"The bot's council is older and cannot make changes yet."},`, 1),
	}
	p.on("GET", "/bots/scout/routines", 200, `{"routines":[`+strings.Join(views, ",")+`],"summary":{"active":3,"activeLimit":10,
"runsLastHour":0,"runsPerHourLimit":12,"pool":{"tokensToday":0,"perDay":0,"heldUntil":null},"nextRunAt":null,"attention":0},
"templates":[],"canCreate":{"ok":true}}`)
	out, errs, err := routineArgs(t, p.env(t), "list", "--bot", "scout")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("stdout:\n%s", out)
	}
	if !strings.Contains(lines[0], "OWNER") || strings.Index(lines[0], "CHANGES") < strings.Index(lines[0], "OWNER") {
		t.Fatalf("the table has no CHANGES column after OWNER:\n%s", out)
	}
	// CHANGES is the cell right after OWNER, whichever way NEXT's time was split.
	for i, want := range []string{"-", "yes", "read-only"} {
		fields := strings.Fields(lines[i+1])
		at := -1
		for j, f := range fields {
			if f == "a@x" {
				at = j
			}
		}
		if at < 0 || at+1 >= len(fields) || fields[at+1] != want {
			t.Errorf("line %d's CHANGES, want %q in %v:\n%s", i+1, want, fields, out)
		}
	}
}

// An export keeps mayChange as the hub wrote it, and routine apply sends the file as it is.
func TestRoutineMayChangeExportAndApply(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	const yaml = "apiVersion: council.teknoir.org/v1alpha1\nkind: CouncilRoutine\nmetadata:\n  name: fleet-digest\nspec:\n" +
		"  bot: scout\n  prompt: Raise the replicas.\n  mayChange: true\n"
	p.on("GET", "/bots/scout/routines/fleet-digest/export", 200, yaml)
	out, errs, err := routineArgs(t, p.env(t), "export", "fleet-digest", "--bot", "scout")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if out != yaml {
		t.Errorf("stdout %q, want %q", out, yaml)
	}
	p.on("POST", "/council/apply", 200, applyOK)
	_, errs, err = routineArgs(t, p.env(t), "apply", "-f", councilFile(t, yaml))
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	req := p.seen("POST", "/council/apply")[0]
	if !strings.Contains(req.Body, "mayChange: true") {
		t.Errorf("apply body %s", req.Body)
	}
}

func TestRoutineCreateDryRun(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	p.on("POST", "/bots/scout/routines/draft", 200, `{"name":"fleet-digest","spec":{"displayName":"Fleet digest",
"prompt":"Summarize yesterday.","schedule":{"kind":"cron","cron":"0 6 * * 1-5","timeZone":"Europe/Stockholm","catchUp":"latest"},
"budget":{"maxTokens":250000},"notify":"always","expiresInDays":30,"council":{"rosterId":null,"members":null},"templateRef":null},
"nextRuns":["2026-12-03T05:00:00Z"],"dstNote":"The clocks change on 2027-03-28.","estimate":{"tokensPerRun":200000,
"perDay":200000,"poolShare":0.16,"source":"budget"},"warnings":[],"fields":[]}`)
	out, errs, err := routineArgs(t, p.env(t), "create", "fleet-digest", "--bot", "scout", "--prompt", "Summarize yesterday.",
		"--cron", "0 6 * * 1-5", "--tz", "Europe/Stockholm", "--dry-run")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	for _, want := range []string{
		"name:       fleet-digest\n",
		"schedule:   0 6 * * 1-5 (Europe/Stockholm)\n",
		"dst:        The clocks change on 2027-03-28.\n",
		"estimate:   ≈ 200k a run · ≈ 16% of the routine tokens a day\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout does not hold %q:\n%s", want, out)
		}
	}
	if errs != "· dry run: nothing was written\n" {
		t.Errorf("stderr %q", errs)
	}
	wantReqs(t, p, "POST /bots/scout/routines/draft")
}

func TestRoutineCreateSaves(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	p.on("POST", "/bots/scout/routines/draft", 200, `{"name":"fleet-digest","spec":{"displayName":"Fleet digest",
"prompt":"Summarize yesterday.","schedule":{"kind":"cron","cron":"0 6 * * 1-5","timeZone":"Europe/Stockholm","catchUp":"latest"},
"budget":{"maxTokens":250000},"notify":"always","expiresInDays":30,"council":{"rosterId":null,"members":null},"templateRef":null},
"nextRuns":[],"dstNote":null,"estimate":{"tokensPerRun":250000,"perDay":250000,"poolShare":0.2,"source":"budget"},"warnings":[],"fields":[]}`)
	p.on("PUT", "/bots/scout/routines/fleet-digest", 200, `{"routine":`+routineViewBody+`,"action":"created"}`)
	out, errs, err := routineArgs(t, p.env(t), "create", "fleet-digest", "--bot", "scout", "--prompt", "Summarize yesterday.",
		"--cron", "0 6 * * 1-5")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if !strings.Contains(out, "created routine fleet-digest (active)\n") {
		t.Errorf("stdout %s", out)
	}
	wantReqs(t, p, "POST /bots/scout/routines/draft", "PUT /bots/scout/routines/fleet-digest")
	put := p.seen("PUT", "/bots/scout/routines/fleet-digest")[0]
	if !strings.Contains(put.Body, `"expectVersion":0`) || !strings.Contains(put.Body, `"prompt":"Summarize yesterday."`) {
		t.Errorf("body %s", put.Body)
	}
}

func TestRoutineCreateCronAndManual(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	_, _, err := routineArgs(t, p.env(t), "create", "fleet-digest", "--bot", "scout", "--prompt", "p", "--cron", "0 6 * * *", "--manual")
	if err == nil {
		t.Fatal("--cron with --manual was accepted")
	}
	if code := exitCodeOf(err); code != codeUsage {
		t.Errorf("exit %d, want %d", code, codeUsage)
	}
	if len(p.reqs) != 0 {
		t.Errorf("requests sent: %+v", p.reqs)
	}
}

func TestRoutineCreateFields(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	p.on("POST", "/bots/scout/routines/draft", 200, `{"name":"fleet-digest","spec":null,"nextRuns":[],"dstNote":null,
"estimate":{"tokensPerRun":1,"perDay":1,"poolShare":0,"source":"budget"},"warnings":[],
"fields":[{"path":"spec.prompt","message":"A routine needs a prompt."},{"path":"spec.schedule.cron","message":"This schedule never runs."}]}`)
	_, _, err := routineArgs(t, p.env(t), "create", "fleet-digest", "--bot", "scout", "--cron", "0 0 30 2 *", "--template", "fleet-digest", "--dry-run")
	if err == nil {
		t.Fatal("the draft's fields were accepted")
	}
	if code := exitCodeOf(err); code != codeRejected {
		t.Errorf("exit %d, want %d", code, codeRejected)
	}
	want := "spec.prompt: A routine needs a prompt.\nspec.schedule.cron: This schedule never runs."
	if err.Error() != want {
		t.Errorf("error %q, want %q", err.Error(), want)
	}
}

func TestRoutineRunOpen(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	p.on("POST", "/bots/scout/routines/fleet-digest/run", 409, `{"code":"run_open","message":"A run of Fleet digest is in progress.",
"run":{"id":"run_7","trigger":"manual","slotAt":null,"missedBefore":0,"attempt":1,"retryOf":null,"retryRunId":null,
"state":"pending","turnState":null,"reason":null,"class":null,"partial":false,"error":null,"turnId":null,"tokens":0,"calls":0,
"createdAt":1,"dispatchedAt":null,"settledAt":null,"durationMs":null,"requestedBy":null,"waitGate":null,"roles":[]}}`)
	_, _, err := routineArgs(t, p.env(t), "run", "fleet-digest", "--bot", "scout")
	if err == nil {
		t.Fatal("the run_open refusal was accepted")
	}
	if code := exitCodeOf(err); code != codeRejected {
		t.Errorf("exit %d, want %d: %v", code, codeRejected, err)
	}
	if !strings.Contains(err.Error(), "The open run is run_7.") {
		t.Errorf("error %q", err)
	}
}

func TestRoutineRoutinesOff(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	p.on("GET", "/bots/scout/routines", 404, `{"code":"routines_off","message":"Routines are turned off on this platform."}`)
	_, _, err := routineArgs(t, p.env(t), "list", "--bot", "scout")
	if err == nil {
		t.Fatal("routines_off was accepted")
	}
	if code := exitCodeOf(err); code != codeNotFound {
		t.Errorf("exit %d, want %d", code, codeNotFound)
	}
	if !strings.Contains(err.Error(), "routines are off on this hub") {
		t.Errorf("error %q", err)
	}
}

func TestRoutineTakeOverSendsReadVersion(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	p.on("GET", "/bots/scout/routines/fleet-digest", 200, routineDetailBody)
	p.on("POST", "/bots/scout/routines/fleet-digest/takeover", 200, `{"routine":`+routineViewBody+`,"warnings":[]}`)
	out, errs, err := routineArgs(t, p.env(t), "takeover", "fleet-digest", "--bot", "scout")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if !strings.Contains(out, "took over routine fleet-digest (version 2)\n") {
		t.Errorf("stdout %s", out)
	}
	wantReqs(t, p, "GET /bots/scout/routines/fleet-digest", "POST /bots/scout/routines/fleet-digest/takeover")
	take := p.seen("POST", "/bots/scout/routines/fleet-digest/takeover")[0]
	if take.Body != `{"expectVersion":2}` {
		t.Errorf("body %s", take.Body)
	}
}

func TestRoutineDeleteRefusesWithoutTTY(t *testing.T) {
	noBotMode(t)
	setTTY(t, false, false)
	p := newChatAPI(t)
	_, _, err := routineArgs(t, p.env(t), "delete", "fleet-digest", "--bot", "scout")
	if err == nil {
		t.Fatal("delete asked without a terminal")
	}
	if code := exitCodeOf(err); code != codeUsage {
		t.Errorf("exit %d, want %d", code, codeUsage)
	}
	if len(p.reqs) != 0 {
		t.Errorf("requests sent: %+v", p.reqs)
	}
}

func TestRoutineDeleteYes(t *testing.T) {
	noBotMode(t)
	setTTY(t, false, false)
	p := newChatAPI(t)
	p.on("DELETE", "/bots/scout/routines/fleet-digest", 204, "")
	out, errs, err := routineArgs(t, p.env(t), "delete", "fleet-digest", "--bot", "scout", "--yes")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if !strings.Contains(out, "deleted routine fleet-digest of scout\n") {
		t.Errorf("stdout %s", out)
	}
	wantReqs(t, p, "DELETE /bots/scout/routines/fleet-digest")
}

func TestRoutinePauseAllRefusesWithoutYes(t *testing.T) {
	noBotMode(t)
	setTTY(t, true, true) // even on a terminal
	p := newChatAPI(t)
	_, _, err := routineArgs(t, p.env(t), "pause-all", "--bot", "scout")
	if err == nil {
		t.Fatal("pause-all ran without --yes")
	}
	if code := exitCodeOf(err); code != codeUsage {
		t.Errorf("exit %d, want %d", code, codeUsage)
	}
	if len(p.reqs) != 0 {
		t.Errorf("requests sent: %+v", p.reqs)
	}
}

func TestRoutinePauseAllYes(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	p.on("POST", "/bots/scout/routines/pause-all", 200, `{"paused":3,"cancelled":1}`)
	out, errs, err := routineArgs(t, p.env(t), "pause-all", "--bot", "scout", "--yes")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if out != "paused 3 routines and cancelled 1 runs of scout\n" {
		t.Errorf("stdout %q", out)
	}
	wantReqs(t, p, "POST /bots/scout/routines/pause-all")
}

func TestRoutineRuns(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	p.on("GET", "/bots/scout/routines/fleet-digest/runs", 200, `{"runs":[{"id":"run_1","trigger":"cron","slotAt":1893492000000,
"missedBefore":0,"attempt":1,"retryOf":null,"retryRunId":null,"state":"succeeded","turnState":null,"reason":"run_cap","class":null,
"partial":true,"error":null,"turnId":"trn_1","tokens":41000,"calls":6,"createdAt":1893492000000,"dispatchedAt":1,"settledAt":2,
"durationMs":118000,"requestedBy":null,"waitGate":null,"roles":[]}],"next":null}`)
	out, errs, err := routineArgs(t, p.env(t), "runs", "fleet-digest", "--bot", "scout", "--limit", "10")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	want := "WHEN                  TRIGGER  STATE                REASON   TOKENS  DURATION  TURN\n" +
		"2030-01-01 10:00 UTC  cron     succeeded (partial)  run_cap  41k     1m58s     trn_1\n"
	if out != want {
		t.Errorf("stdout:\n%q\nwant:\n%q", out, want)
	}
	noTrailingSpaces(t, out)
	wantReqs(t, p, "GET /bots/scout/routines/fleet-digest/runs?limit=10")
}

func TestRoutineNotices(t *testing.T) {
	noBotMode(t)
	p := newChatAPI(t)
	p.on("GET", "/bots/scout/notices", 200, `{"notices":[{"id":"not_1","topic":"run_failed","severity":"warning",
"title":"A run failed","description":"Morning digest failed twice.","link":null,"routineId":"rout_1","createdAt":1893492000000,
"readAt":null,"savedAt":null}]}`)
	out, errs, err := routineArgs(t, p.env(t), "notices", "--bot", "scout", "--unread")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if !strings.Contains(out, "● A run failed") || !strings.Contains(out, "A run failed: Morning digest failed twice.\n") {
		t.Errorf("stdout %s", out)
	}
	noTrailingSpaces(t, out)
	wantReqs(t, p, "GET /bots/scout/notices?unread=1")
}

// A fake event stream's answer: the turn's final, then its end.
func routineStream(t *testing.T, p *chatAPI, thread, turn, state, final string) {
	t.Helper()
	p.onStream("/bots/scout/chat/threads/"+thread+"/events", func(w http.ResponseWriter, r *http.Request, conn int) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		for _, ev := range []struct{ name, data string }{
			{"start", `{"turnId":"` + turn + `"}`},
			{"final", `{"turnId":"` + turn + `","text":` + jsonQ(final) + `,"cut":false}`},
			{"turn_end", `{"turnId":"` + turn + `","state":"` + state + `"}`},
		} {
			_, _ = w.Write([]byte("event: " + ev.name + "\ndata: " + ev.data + "\n\n"))
			if fl != nil {
				fl.Flush()
			}
		}
	})
}

func jsonQ(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// routineRunJSON is one run as the hub sends it: the 202 answer's run is pending with no turn yet
// (turnId and turnState null).
func routineRunJSON(id, state, turnID, reason, waitGate string) string {
	field := func(s string) string {
		if s == "" {
			return "null"
		}
		return jsonQ(s)
	}
	turnState := "null"
	if turnID != "" {
		turnState = jsonQ("queued")
	}
	return `{"id":` + jsonQ(id) + `,"trigger":"manual","slotAt":null,"missedBefore":0,"attempt":1,"retryOf":null,
"retryRunId":null,"state":` + jsonQ(state) + `,"turnState":` + turnState + `,"reason":` + field(reason) + `,"class":null,
"partial":false,"error":null,"turnId":` + field(turnID) + `,"tokens":0,"calls":0,"createdAt":1,"dispatchedAt":null,
"settledAt":null,"durationMs":null,"requestedBy":null,"waitGate":` + field(waitGate) + `,"roles":[]}`
}

// routineRunsPage is one list answer with this run in it.
func routineRunsPage(run string) string { return `{"runs":[` + run + `],"next":null}` }

// fastRoutineStartPoll shortens run --wait's poll for a run that has no turn yet.
func fastRoutineStartPoll(t *testing.T) {
	t.Helper()
	old := routineStartPollInterval
	routineStartPollInterval = time.Millisecond
	t.Cleanup(func() { routineStartPollInterval = old })
}

// The hub only queues the run (pending, no turn); --wait polls until it gets its turn on the second
// poll, follows it, and exits 0.
func TestRoutineRunWaitSucceeded(t *testing.T) {
	noBotMode(t)
	setTTY(t, false, false)
	fastRoutineStartPoll(t)
	p := newChatAPI(t)
	p.on("POST", "/bots/scout/routines/fleet-digest/run", 202, `{"run":`+routineRunJSON("run_1", "pending", "", "", "")+`}`)
	p.onSeq("GET", "/bots/scout/routines/fleet-digest/runs",
		chatReply{200, routineRunsPage(routineRunJSON("run_1", "pending", "", "", ""))},
		chatReply{200, routineRunsPage(routineRunJSON("run_1", "dispatched", "trn_1", "", ""))},
		chatReply{200, routineRunsPage(routineRunJSON("run_1", "succeeded", "trn_1", "", ""))})
	p.on("GET", "/bots/scout/routines/fleet-digest", 200, routineDetailBody)
	routineStream(t, p, "thr_9", "trn_1", "done", "Three faults on line 2.")
	out, errs, err := routineArgs(t, p.env(t), "run", "fleet-digest", "--bot", "scout", "--wait")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if !strings.Contains(out, "run run_1 (turn -)\n") || !strings.Contains(out, "run run_1 (turn trn_1)\n") ||
		!strings.Contains(out, "Three faults on line 2.\n") {
		t.Errorf("stdout %q", out)
	}
}

func TestRoutineRunWaitFailed(t *testing.T) {
	noBotMode(t)
	setTTY(t, false, false)
	fastRoutineStartPoll(t)
	p := newChatAPI(t)
	p.on("POST", "/bots/scout/routines/fleet-digest/run", 202, `{"run":`+routineRunJSON("run_1", "pending", "", "", "")+`}`)
	p.onSeq("GET", "/bots/scout/routines/fleet-digest/runs",
		chatReply{200, routineRunsPage(routineRunJSON("run_1", "pending", "", "", ""))},
		chatReply{200, routineRunsPage(routineRunJSON("run_1", "dispatched", "trn_1", "", ""))},
		chatReply{200, routineRunsPage(routineRunJSON("run_1", "failed", "trn_1", "infra", ""))})
	p.on("GET", "/bots/scout/routines/fleet-digest", 200, routineDetailBody)
	routineStream(t, p, "thr_9", "trn_1", "failed", "")
	_, _, err := routineArgs(t, p.env(t), "run", "fleet-digest", "--bot", "scout", "--wait")
	if err == nil {
		t.Fatal("a failed run exited 0")
	}
	if code := exitCodeOf(err); code != codeError {
		t.Errorf("exit %d, want %d", code, codeError)
	}
	if !strings.Contains(err.Error(), "ended failed: infra") {
		t.Errorf("error %q", err)
	}
}

// A run skipped before it gets a turn exits 1 with its wait gate.
func TestRoutineRunWaitSkippedBeforeTurn(t *testing.T) {
	noBotMode(t)
	setTTY(t, false, false)
	fastRoutineStartPoll(t)
	p := newChatAPI(t)
	p.on("POST", "/bots/scout/routines/fleet-digest/run", 202, `{"run":`+routineRunJSON("run_1", "pending", "", "", "")+`}`)
	p.onSeq("GET", "/bots/scout/routines/fleet-digest/runs",
		chatReply{200, routineRunsPage(routineRunJSON("run_1", "pending", "", "", "bot offline"))},
		chatReply{200, routineRunsPage(routineRunJSON("run_1", "skipped", "", "", "bot offline"))})
	_, _, err := routineArgs(t, p.env(t), "run", "fleet-digest", "--bot", "scout", "--wait")
	if err == nil {
		t.Fatal("a skipped run exited 0")
	}
	if code := exitCodeOf(err); code != codeError {
		t.Errorf("exit %d, want %d", code, codeError)
	}
	if !strings.Contains(err.Error(), "ended skipped: bot offline") {
		t.Errorf("error %q", err)
	}
}

// --timeout bounds the wait for the run to start: exit 4, and the run goes on.
func TestRoutineRunWaitStartTimeout(t *testing.T) {
	noBotMode(t)
	setTTY(t, false, false)
	fastRoutineStartPoll(t)
	p := newChatAPI(t)
	p.on("POST", "/bots/scout/routines/fleet-digest/run", 202, `{"run":`+routineRunJSON("run_1", "pending", "", "", "")+`}`)
	p.on("GET", "/bots/scout/routines/fleet-digest/runs", 200, routineRunsPage(routineRunJSON("run_1", "pending", "", "", "")))
	_, _, err := routineArgs(t, p.env(t), "run", "fleet-digest", "--bot", "scout", "--wait", "--timeout", "5ms")
	if err == nil {
		t.Fatal("a run that never started exited 0")
	}
	if code := exitCodeOf(err); code != codeTimeout {
		t.Errorf("exit %d, want %d: %v", code, codeTimeout, err)
	}
	if !strings.Contains(err.Error(), "has not started") || !strings.Contains(err.Error(), "tnctl routine runs fleet-digest --bot scout") {
		t.Errorf("error %q", err)
	}
}

// Without --wait, the queued run is printed with no turn and nothing else is asked.
func TestRoutineRunWithoutWait(t *testing.T) {
	noBotMode(t)
	setTTY(t, false, false)
	p := newChatAPI(t)
	p.on("POST", "/bots/scout/routines/fleet-digest/run", 202, `{"run":`+routineRunJSON("run_1", "pending", "", "", "")+`}`)
	out, errs, err := routineArgs(t, p.env(t), "run", "fleet-digest", "--bot", "scout")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if out != "run run_1 (turn -)\n" {
		t.Errorf("stdout %q", out)
	}
	if len(p.reqs) != 1 {
		t.Errorf("requests sent: %+v", p.reqs)
	}
}
