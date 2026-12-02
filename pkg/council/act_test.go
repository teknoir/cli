package council

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/teknoir/cli/pkg/council/hub"
	"github.com/teknoir/cli/pkg/council/tools"
	"github.com/teknoir/cli/pkg/hostagent"
)

// actSnapshot is the creator snapshot with the lead given the act tools, and hostAccess as asked.
func actSnapshot(t *testing.T, hostAccess bool, names ...string) *hub.Snapshot {
	t.Helper()
	if len(names) == 0 {
		names = []string{toolRunTnctl}
	}
	return customSnapshot(t, func(s *hub.Snapshot) {
		s.HostAccess = hostAccess
		s.Lead.Tools = append(append([]string{}, s.Lead.Tools...), names...)
	})
}

// actCouncil is an ask council at the creator level running over s.
func actCouncil(t *testing.T, s *hub.Snapshot, botLevel string) *turnCouncil {
	t.Helper()
	return customCouncilWith(t, s, botLevel)
}

// actTurn is a turn of a daemon whose work root is a temp dir, ready to run an act tool.
func actTurn(t *testing.T, work *hub.WorkTurn, c *turnCouncil) *turn {
	t.Helper()
	cfg := Config{WorkRoot: t.TempDir(), Now: time.Now}
	cfg.defaults()
	d := &Daemon{cfg: cfg}
	now := time.Now()
	d.cfg.Now = func() time.Time { return now }
	tt := &turn{
		d: d, work: work, council: c, results: newResultStore(),
		start: now, poster: newFakePoster(work),
	}
	tt.D = now.Add(10 * time.Minute)
	tt.ctx, tt.cancel = context.WithCancelCause(context.Background())
	t.Cleanup(func() { tt.cancel(nil) })
	return tt
}

// fakeActExec replaces the daemon's own tnctl for a test, and puts it back afterwards.
func fakeActExec(t *testing.T, fn func(ctx context.Context, exe string, args, env []string, dir string, timeout time.Duration) (int, string, bool, error)) {
	t.Helper()
	old := actExec
	actExec = fn
	t.Cleanup(func() { actExec = old })
}

// envMap is an environment as a map, the last value winning.
func envMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	return out
}

// ---------- the snapshot fields ----------

// TestSnapshotActFields: an older hub sends neither field, and both decode when it does.
func TestSnapshotActFields(t *testing.T) {
	var w hub.WorkTurn
	old := `{"id":"trn_0123456789abcdefghijklmn","claimId":"clm_1","council":{"proto":2,"hash":"sha256:` +
		strings.Repeat("a", 64) + `","level":"read"}}`
	if err := json.Unmarshal([]byte(old), &w); err != nil {
		t.Fatal(err)
	}
	if w.Council.HostAccess || w.Council.MayChange {
		t.Errorf("an older snapshot gave hostAccess %v mayChange %v", w.Council.HostAccess, w.Council.MayChange)
	}
	raw := strings.Replace(old, `"level":"read"`, `"level":"read","hostAccess":true,"mayChange":true`, 1)
	if err := json.Unmarshal([]byte(raw), &w); err != nil {
		t.Fatal(err)
	}
	if !w.Council.HostAccess || !w.Council.MayChange {
		t.Errorf("hostAccess %v mayChange %v, want both true", w.Council.HostAccess, w.Council.MayChange)
	}
}

// ---------- intake ----------

// The act tools are accepted at creator only.
func TestValidateSnapshotActTools(t *testing.T) {
	names, skills := fakeCatalog()
	work := newWork(kindAsk, "", "why is r2 degraded?")
	for _, tc := range []struct {
		level string
		tools []string
		ok    bool
	}{
		{"creator", []string{toolRunTnctl}, true},
		{"creator", []string{toolRunHost}, true},
		{"read", []string{toolRunTnctl}, false},
		{"none", []string{toolRunHost}, false},
	} {
		t.Run(tc.level+"/"+strings.Join(tc.tools, ","), func(t *testing.T) {
			s := stdSnapshot(t, tc.level)
			s.Lead.Tools = append(append([]string{}, s.Lead.Tools...), tc.tools...)
			err := validateSnapshot(s, work, names, skills)
			if tc.ok && err != nil {
				t.Fatalf("a %s role with %v was refused: %v", tc.level, tc.tools, err)
			}
			if !tc.ok && (err == nil || !strings.Contains(err.Error(), tc.tools[0])) {
				t.Fatalf("a %s role with %v: %v, want a refusal naming it", tc.level, tc.tools, err)
			}
		})
	}
}

// An unattended council may run at creator with its Coder only when the routine may change.
func TestValidateUnattendedMayChange(t *testing.T) {
	names, skills := fakeCatalog()
	work := newWork(kindAsk, "", "summarize the fleet")
	work.Options.Mode = modeCouncil
	for _, may := range []bool{false, true} {
		t.Run(fmt.Sprintf("mayChange=%v", may), func(t *testing.T) {
			s := stdSnapshot(t, "creator")
			s.Thorough = true
			s.Unattended = true
			s.MayChange = may
			s.Lead.Tools = append(s.Lead.Tools, toolRunTnctl)
			err := validateSnapshot(s, work, names, skills)
			if may {
				if err != nil {
					t.Fatalf("a routine that may change was refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "unattended") {
				t.Fatalf("a routine that may not change was allowed at creator: %v", err)
			}
		})
	}
}

// ---------- offers ----------

// The act tools are offered at creator with the name in the role's own tools; run_host also needs
// the hub's host access; a call to one the role was not offered runs nothing.
func TestActOffers(t *testing.T) {
	work := newWork(kindAsk, "", "q")
	t.Run("both", func(t *testing.T) {
		c := actCouncil(t, actSnapshot(t, true, toolRunTnctl, toolRunHost), "creator")
		tt := actTurn(t, work, c)
		got := tt.actToolParams(c.lead)
		if len(got) != 2 || got[0].OfTool.Name != toolRunTnctl || got[1].OfTool.Name != toolRunHost {
			t.Fatalf("the offered act tools are %v", actNamesOf(got))
		}
	})
	t.Run("no host access", func(t *testing.T) {
		c := actCouncil(t, actSnapshot(t, false, toolRunTnctl, toolRunHost), "creator")
		tt := actTurn(t, work, c)
		if got := actNamesOf(tt.actToolParams(c.lead)); len(got) != 1 || got[0] != toolRunTnctl {
			t.Fatalf("the offered act tools are %v, want run_tnctl only", got)
		}
		if tt.offersAct(c.lead, toolRunHost) {
			t.Error("run_host is offered without host access")
		}
	})
	t.Run("read level", func(t *testing.T) {
		c := actCouncil(t, actSnapshot(t, true, toolRunTnctl, toolRunHost), "read")
		tt := actTurn(t, work, c)
		if got := tt.actToolParams(c.lead); len(got) != 0 {
			t.Fatalf("a read-level lead was offered %v", actNamesOf(got))
		}
	})
	t.Run("name not in the role's tools", func(t *testing.T) {
		s := actSnapshot(t, true, toolRunTnctl)
		s.Lead.Tools = []string{"whoami"}
		c := actCouncil(t, s, "creator")
		tt := actTurn(t, work, c)
		if got := tt.actToolParams(c.lead); len(got) != 0 {
			t.Fatalf("a lead without the name was offered %v", actNamesOf(got))
		}
	})
	t.Run("a call is refused", func(t *testing.T) {
		c := actCouncil(t, actSnapshot(t, false, toolRunHost), "creator")
		tt := actTurn(t, work, c)
		called := false
		fakeActExec(t, func(context.Context, string, []string, []string, string, time.Duration) (int, string, bool, error) {
			called = true
			return 0, "", false, nil
		})
		for _, b := range []toolUse{
			{ID: "tu_1", Name: toolRunHost, Input: json.RawMessage(`{"command":"uptime","why":"x"}`)},
			{ID: "tu_2", Name: toolRunTnctl, Input: json.RawMessage(`{"args":["robots"],"why":"x"}`)},
		} {
			res, err := tt.callTool(context.Background(), c.lead, b)
			if err != nil {
				t.Fatal(err)
			}
			if !res.IsError || !strings.Contains(res.Text, "not a tool this council member may call") {
				t.Errorf("%s gave %q, want the refusal", b.Name, res.Text)
			}
		}
		if called {
			t.Error("a refused act call ran tnctl")
		}
	})
}

// actNamesOf is the names of a tool list, for a readable failure.
func actNamesOf(list []anthropic.ToolUnionParam) []string {
	out := make([]string, 0, len(list))
	for _, t := range list {
		out = append(out, t.OfTool.Name)
	}
	return out
}

// ---------- run_tnctl ----------

// TestRunTnctl: the args run without a shell, in the thread's work dir, with the turn, claim, member
// and approval wait in the environment; exit 0 renders, and the result is stored for read_result.
func TestRunTnctl(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, false, toolRunTnctl), "creator")
	work := newWork(kindAsk, "", "list the robots")
	tt := actTurn(t, work, c)

	var gotArgs, gotEnv []string
	var gotDir string
	var gotTimeout time.Duration
	fakeActExec(t, func(_ context.Context, exe string, args, env []string, dir string, timeout time.Duration) (int, string, bool, error) {
		if exe == "" {
			t.Error("the daemon's own binary is empty")
		}
		gotArgs, gotEnv, gotDir, gotTimeout = args, env, dir, timeout
		return 0, strings.Repeat("r2 online\n", 3000), false, nil
	})

	input := json.RawMessage(`{"args":["robots","site=karlstad"],"why":"the person asked"}`)
	blocks := []toolUse{{ID: "tu_1", Name: toolRunTnctl, Input: input}}
	results, ev, ok := tt.runToolBlocks(context.Background(), c.lead, -1, blocks, nil)
	if !ok {
		t.Fatal("runToolBlocks stopped")
	}
	if strings.Join(gotArgs, " ") != "robots site=karlstad" {
		t.Errorf("args = %q, want the list as it was given", gotArgs)
	}
	if gotDir != filepath.Join(tt.d.cfg.WorkRoot, "chat-01234567") {
		t.Errorf("dir = %q", gotDir)
	}
	env := envMap(gotEnv)
	for k, want := range map[string]string{
		"TEKNOIRBOT_TURN":     work.ID,
		"TEKNOIRBOT_CLAIM":    work.ClaimID,
		"TEKNOIRBOT_MEMBER":   c.lead.wire,
		"TNCTL_APPROVAL_WAIT": "9m0s",
	} {
		if env[k] != want {
			t.Errorf("%s = %q, want %q", k, env[k], want)
		}
	}
	if gotTimeout != actRunTime+9*time.Minute {
		t.Errorf("timeout = %v, want %v", gotTimeout, actRunTime+9*time.Minute)
	}
	text := toolResultText(t, results[0])
	if !strings.HasPrefix(text, "exit 0\n") {
		t.Errorf("the result starts %q, want the exit line first", cutUTF8(text, 60, "…"))
	}
	if !strings.Contains(text, `<untrusted source="tnctl"`) {
		t.Errorf("the output is not in an untrusted tnctl block:\n%.200q", text)
	}
	if !strings.Contains(text, "shown") || !strings.Contains(text, "of 30000 bytes") {
		t.Errorf("a 30000-byte output is not cut with its counts:\n%.200q", text)
	}
	if len(ev) != 0 {
		t.Errorf("the lead's evidence got %d entries; it belongs to the turn", len(ev))
	}
	acts := tt.actEvidence()
	if len(acts) != 1 || !acts[0].Act || acts[0].Read || acts[0].Command != "robots site=karlstad" || acts[0].Exit == nil || *acts[0].Exit != 0 {
		t.Fatalf("the turn's evidence = %+v", acts)
	}
	// A read is marked as one in the turn's evidence: a plain "robots list" changes nothing.
	tt.d.cfg.ResolveCommand = func([]string) ([]string, error) { return []string{"robots", "list"}, nil }
	if _, _, ok := tt.runToolBlocks(context.Background(), c.lead, -1,
		[]toolUse{{ID: "tu_2", Name: toolRunTnctl, Input: json.RawMessage(`{"args":["robots","list"],"why":"x"}`)}}, nil); !ok {
		t.Fatal("runToolBlocks stopped")
	}
	acts = tt.actEvidence()
	if len(acts) != 2 || !acts[1].Read {
		t.Errorf("a read act call's evidence = %+v", acts)
	}
	// The cut result is in the turn's store, and read_result pages it.
	ref := ""
	for i := 1; i <= 4; i++ {
		if _, ok := tt.results.get(fmt.Sprintf("r%d", i)); ok {
			ref = fmt.Sprintf("r%d", i)
			break
		}
	}
	if ref == "" {
		t.Fatal("the cut result was not stored")
	}
	page := tt.readResult(json.RawMessage(`{"ref":"` + ref + `","offset":0}`))
	if page.IsError || !strings.Contains(page.Text, `<untrusted source="tnctl ref:`+ref) {
		t.Errorf("paging the result gave %q", page.Text)
	}
}

// toolResultText is the text of one tool result block.
func toolResultText(t *testing.T, b anthropic.ContentBlockParamUnion) string {
	t.Helper()
	if b.OfToolResult == nil {
		t.Fatalf("the block is not a tool_result")
	}
	var s strings.Builder
	for _, inner := range b.OfToolResult.Content {
		if inner.OfText != nil {
			s.WriteString(inner.OfText.Text)
		}
	}
	return s.String()
}

// TestRunTnctlRefusals: a refused command never runs, and a bad input is answered with a sentence.
func TestRunTnctlRefusals(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, false, toolRunTnctl), "creator")
	tt := actTurn(t, newWork(kindAsk, "", "q"), c)
	called := false
	fakeActExec(t, func(context.Context, string, []string, []string, string, time.Duration) (int, string, bool, error) {
		called = true
		return 0, "", false, nil
	})
	for _, cmd := range []string{"council", "routine", "mcp", "agent", "login", "chat", "completion"} {
		res := tt.runTnctl(c.lead, json.RawMessage(`{"args":["`+cmd+`","x"],"why":"x"}`))
		if !res.IsError || !strings.Contains(res.Text, `"tnctl `+cmd+`"`) {
			t.Errorf("tnctl %s gave %q", cmd, res.Text)
		}
	}
	for _, in := range []string{
		`{}`,
		`{"args":[],"why":"x"}`,
		`{"args":[""],"why":"x"}`,
		`{"args":["a\u0000b"],"why":"x"}`,
		`{"args":["a"],"why":""}`,
		`{"args":["a"],"why":"` + strings.Repeat("w", 501) + `"}`,
		`{"args":["a"],"why":"x","extra":1}`,
	} {
		res := tt.runTnctl(c.lead, json.RawMessage(in))
		if !res.IsError {
			t.Errorf("%.60s was accepted: %q", in, res.Text)
		}
	}
	if called {
		t.Error("a refused input ran tnctl")
	}
}

// TestRunTnctlExits: exit 10 and 11 explain themselves, a timeout says so, and the unattended
// approval wait is zero.
func TestRunTnctlExits(t *testing.T) {
	work := newWork(kindAsk, "", "q")
	c := actCouncil(t, actSnapshot(t, false, toolRunTnctl), "creator")
	tt := actTurn(t, work, c)
	for _, tc := range []struct {
		exit    int
		timed   bool
		want    []string
		notWant string
	}{
		{0, false, []string{"exit 0\n"}, "Waiting for the person's OK"},
		{10, false, []string{"exit 10\n", "Waiting for the person's OK"}, ""},
		{11, false, []string{"exit 11\n", "The person said no, or the approval expired"}, ""},
		{124, true, []string{"exit 124 (timed out)"}, ""},
	} {
		fakeActExec(t, func(context.Context, string, []string, []string, string, time.Duration) (int, string, bool, error) {
			return tc.exit, "", tc.timed, nil
		})
		res := tt.runTnctl(c.lead, json.RawMessage(`{"args":["robots"],"why":"x"}`))
		text, _ := tools.Render(toolRunTnctl, res, "")
		for _, want := range tc.want {
			if !strings.Contains(text, want) {
				t.Errorf("exit %d: %q lacks %q", tc.exit, cutUTF8(text, 60, "…"), want)
			}
		}
		if tc.notWant != "" && strings.Contains(text, tc.notWant) {
			t.Errorf("exit %d carries %q", tc.exit, tc.notWant)
		}
		if res.Exit == nil || *res.Exit != tc.exit {
			t.Errorf("exit %d: evidence exit %v", tc.exit, res.Exit)
		}
	}

	// An unattended turn's tnctl does not wait at all, however long the turn has.
	s := actSnapshot(t, false, toolRunTnctl)
	s.Unattended, s.Thorough = true, true
	u := actCouncil(t, s, "creator")
	ut := actTurn(t, work, u)
	var env []string
	fakeActExec(t, func(_ context.Context, _ string, _, e []string, _ string, _ time.Duration) (int, string, bool, error) {
		env = e
		return 0, "", false, nil
	})
	ut.runTnctl(u.lead, json.RawMessage(`{"args":["robots"],"why":"x"}`))
	if got := envMap(env)["TNCTL_APPROVAL_WAIT"]; got != "0s" {
		t.Errorf("an unattended approval wait = %q, want 0s", got)
	}
	// Nobody is in the chat: exit 10 says the owner decides in Notices.
	fakeActExec(t, func(context.Context, string, []string, []string, string, time.Duration) (int, string, bool, error) {
		return 10, "", false, nil
	})
	res := ut.runTnctl(u.lead, json.RawMessage(`{"args":["robots"],"why":"x"}`))
	text, _ := tools.Render(toolRunTnctl, res, "")
	if !strings.Contains(text, "Waiting for the owner's OK: the owner decides in Notices, not in the chat.") {
		t.Errorf("an unattended exit 10 says %q", cutUTF8(text, 160, "…"))
	}
	if strings.Contains(text, "the person decides") {
		t.Errorf("an unattended exit 10 says the person decides: %q", cutUTF8(text, 160, "…"))
	}
}

// TestActApprovalWait: the turn's time less a minute, at most ten minutes, never below zero.
func TestActApprovalWait(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, false, toolRunTnctl), "creator")
	tt := actTurn(t, newWork(kindAsk, "", "q"), c)
	now := tt.d.cfg.Now()
	for _, tc := range []struct {
		left time.Duration
		want time.Duration
	}{{30 * time.Second, 0}, {3 * time.Minute, 2 * time.Minute}, {time.Hour, 10 * time.Minute}} {
		tt.D = now.Add(tc.left)
		if got := tt.actApprovalWait(); got != tc.want {
			t.Errorf("with %v left the wait is %v, want %v", tc.left, got, tc.want)
		}
	}
}

// ---------- run_host ----------

// hostServer answers every request with body, and records the last request.
func hostServer(t *testing.T, body string, status int) (*httptest.Server, *hostagent.RunRequest, *string) {
	t.Helper()
	var req hostagent.RunRequest
	auth := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &req, &auth
}

// hostTurn is a turn whose host agent is at url.
func hostTurn(t *testing.T, c *turnCouncil, url string) *turn {
	t.Helper()
	tt := actTurn(t, newWork(kindAsk, "", "restart k3s"), c)
	tt.d.cfg.Host = hostagent.Client{BaseURL: url, Key: func() (string, error) { return "tbk_test", nil }}
	return tt
}

// TestRunHostStates: done, waiting, refused and unreachable, each with the text the prompt expects.
func TestRunHostStates(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, true, toolRunTnctl, toolRunHost), "creator")
	in := json.RawMessage(`{"command":"uptime","cwd":"/root","timeoutSec":30,"why":"the person asked"}`)

	t.Run("done", func(t *testing.T) {
		srv, req, auth := hostServer(t, `{"state":"done","exit":0,"output":" 12:00 up 3 days"}`, 200)
		tt := hostTurn(t, c, srv.URL)
		res := tt.runHost(c.lead, in)
		if res.IsError {
			t.Fatalf("done gave the error %q", res.Text)
		}
		text, _ := tools.Render(toolRunHost, res, "")
		if !strings.HasPrefix(text, "exit 0\n") || !strings.Contains(text, `<untrusted source="host"`) {
			t.Errorf("the result is %q", cutUTF8(text, 120, "…"))
		}
		if req.Turn != tt.work.ID || req.Claim != tt.work.ClaimID || req.Member != c.lead.wire ||
			req.Command != "uptime" || req.Cwd != "/root" || req.TimeoutSec != 30 {
			t.Errorf("the request = %+v", req)
		}
		if *auth != "Bearer tbk_test" {
			t.Errorf("authorization = %q, want the bot key as a bearer", *auth)
		}
		if res.Exit == nil || *res.Exit != 0 {
			t.Errorf("exit = %v", res.Exit)
		}
	})
	t.Run("waiting", func(t *testing.T) {
		srv, _, _ := hostServer(t, `{"state":"waiting","approval":{"id":"apr_1","summary":"restart k3s"}}`, 200)
		tt := hostTurn(t, c, srv.URL)
		tt.D = tt.d.cfg.Now() // no approval budget: one ask
		res := tt.runHost(c.lead, in)
		if res.IsError {
			t.Fatalf("waiting was an error: %q", res.Text)
		}
		want := "Waiting for the person's OK (approval apr_1): restart k3s. Call run_host again with the same command to keep waiting."
		if res.Text != want {
			t.Errorf("waiting = %q, want %q", res.Text, want)
		}
		if res.Exit != nil {
			t.Errorf("waiting has an exit code: %v", res.Exit)
		}
	})
	t.Run("refused", func(t *testing.T) {
		srv, _, _ := hostServer(t, `{"state":"refused","code":"not_admin","message":"the creator is not a teamspace admin"}`, 200)
		tt := hostTurn(t, c, srv.URL)
		res := tt.runHost(c.lead, in)
		if !res.IsError || res.Text != "the creator is not a teamspace admin" {
			t.Errorf("refused = %q, error %v", res.Text, res.IsError)
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		srv, _, _ := hostServer(t, `{}`, 200)
		url := srv.URL
		srv.Close()
		tt := hostTurn(t, c, url)
		res := tt.runHost(c.lead, in)
		if !res.IsError || res.Text != hostagent.MsgNotReady {
			t.Errorf("unreachable = %q, error %v", res.Text, res.IsError)
		}
	})
}

// A run_host that waits keeps asking the same request until the person decides: the turn's approval
// budget is spent asking, not answering "waiting" at once and ending the turn.
func TestRunHostKeepsWaiting(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, true, toolRunHost), "creator")
	in := json.RawMessage(`{"command":"reboot","why":"the person asked"}`)
	bodies := []string{
		`{"state":"waiting","approval":{"id":"apr_1","summary":"reboot"}}`,
		`{"state":"waiting","approval":{"id":"apr_1","summary":"reboot"}}`,
		`{"state":"done","exit":0,"output":"rebooting"}`,
	}
	var asks []hostagent.RunRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req hostagent.RunRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		asks = append(asks, req)
		i := len(asks) - 1
		if i >= len(bodies) {
			i = len(bodies) - 1
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(bodies[i]))
	}))
	t.Cleanup(srv.Close)
	tt := hostTurn(t, c, srv.URL)
	res := tt.runHost(c.lead, in)
	if res.IsError || res.Exit == nil || *res.Exit != 0 {
		t.Fatalf("the command's result is %q (exit %v, error %v)", res.Text, res.Exit, res.IsError)
	}
	if len(asks) != 3 {
		t.Fatalf("%d asks, want 3", len(asks))
	}
	for _, a := range asks {
		if a != asks[0] {
			t.Errorf("an ask changed the request: %+v then %+v", asks[0], a)
		}
	}
}

// The budget is the turn's approval wait: once it is over, the waiting answer stands and the turn
// is not held longer.
func TestRunHostWaitingWhenTheBudgetIsOver(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, true, toolRunHost), "creator")
	in := json.RawMessage(`{"command":"reboot","why":"the person asked"}`)
	tt := hostTurn(t, c, "http://127.0.0.1:1")
	now := tt.d.cfg.Now()
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		// The first ask takes the rest of the budget: the loop sees it after the answer.
		now = now.Add(10 * time.Minute)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":"waiting","approval":{"id":"apr_1","summary":"reboot"}}`))
	}))
	t.Cleanup(srv.Close)
	tt.d.cfg.Host = hostagent.Client{BaseURL: srv.URL, Key: func() (string, error) { return "tbk_test", nil }}
	tt.d.cfg.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	tt.D = now.Add(11 * time.Minute) // actApprovalWait: the turn's ten minutes
	res := tt.runHost(c.lead, in)
	if res.IsError || !strings.Contains(res.Text, "Waiting for the person's OK (approval apr_1)") {
		t.Errorf("waiting = %q (error %v)", res.Text, res.IsError)
	}
	if calls != 1 {
		t.Errorf("%d asks, want 1", calls)
	}
}

// In an unattended turn nobody answers: one ask, and the explanation names Notices.
func TestRunHostUnattendedWaitsNot(t *testing.T) {
	s := actSnapshot(t, true, toolRunHost)
	s.Unattended, s.Thorough = true, true
	c := actCouncil(t, s, "creator")
	tt := hostTurn(t, c, "http://127.0.0.1:1")
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":"waiting","approval":{"id":"apr_1","summary":"reboot"}}`))
	}))
	t.Cleanup(srv.Close)
	tt.d.cfg.Host = hostagent.Client{BaseURL: srv.URL, Key: func() (string, error) { return "tbk_test", nil }}
	res := tt.runHost(c.lead, json.RawMessage(`{"command":"reboot","why":"x"}`))
	if !strings.Contains(res.Text, "The owner decides in Notices, not in the chat") {
		t.Errorf("unattended waiting = %q", res.Text)
	}
	if calls != 1 {
		t.Errorf("%d asks, want 1", calls)
	}
}

// TestRunHostInput: a relative cwd and an empty command are refused before a request.
func TestRunHostInput(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, true, toolRunHost), "creator")
	tt := hostTurn(t, c, "http://127.0.0.1:1")
	for _, in := range []string{
		`{"command":"","why":"x"}`,
		`{"command":"uptime","cwd":"relative","why":"x"}`,
		`{"command":"uptime","timeoutSec":601,"why":"x"}`,
		`{"command":"uptime","why":""}`,
	} {
		if res := tt.runHost(c.lead, json.RawMessage(in)); !res.IsError {
			t.Errorf("%.60s was accepted: %q", in, res.Text)
		}
	}
}

// ---------- the Coder's environment ----------

// TestCoderTaskClaimAndApprovalWait: the Coder's task carries the turn's claim, and an unattended
// turn gives it no approval wait.
func TestCoderTaskClaimAndApprovalWait(t *testing.T) {
	work := newWork(kindAsk, "", "write a script")
	c := actCouncil(t, actSnapshot(t, false), "creator")
	tt := actTurn(t, work, c)
	fc := newFakeCoder()
	tt.d.cfg.Coder = fc
	if _, cut := tt.coderTask(context.Background(), c.coderRole(), 0, conveneTask{Member: "coder", Task: "t", Why: "w"}, false); cut {
		t.Fatal("the Coder's task was cut")
	}
	tasks := fc.started()
	if len(tasks) != 1 || tasks[0].Claim != work.ClaimID || tasks[0].ApprovalWait != "" {
		t.Fatalf("the Coder's task = %+v", tasks)
	}

	s := actSnapshot(t, false)
	s.Unattended, s.Thorough, s.MayChange = true, true, true
	uc := actCouncil(t, s, "creator")
	ut := actTurn(t, work, uc)
	ufc := newFakeCoder()
	ut.d.cfg.Coder = ufc
	if _, cut := ut.coderTask(context.Background(), uc.coderRole(), 0, conveneTask{Member: "coder", Task: "t", Why: "w"}, false); cut {
		t.Fatal("the unattended Coder's task was cut")
	}
	if got := ufc.started()[0].ApprovalWait; got != "0s" {
		t.Errorf("the unattended Coder's approval wait = %q, want 0s", got)
	}
}

// ---------- the resolved command ----------

// run_tnctl resolves the command path the way cobra does: a leading flag does not hide the command
// the turn may not run, and the refusal names it.
func TestRunTnctlResolvesTheCommand(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, false, toolRunTnctl), "creator")
	tt := actTurn(t, newWork(kindAsk, "", "q"), c)
	// The resolver answers the command path, as cobra finds it past the flags (cmd wires the real
	// one; pkg/council may not import cmd).
	tt.d.cfg.ResolveCommand = func(args []string) ([]string, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "council serve"):
			return []string{"council", "serve"}, nil
		case strings.Contains(joined, " mcp"):
			return []string{"mcp"}, nil
		}
		return nil, io.EOF
	}
	called := false
	fakeActExec(t, func(context.Context, string, []string, []string, string, time.Duration) (int, string, bool, error) {
		called = true
		return 0, "", false, nil
	})
	for _, args := range []string{`["-o","json","council","serve"]`, `["--debug","council","serve"]`, `["-n","x","mcp"]`} {
		res := tt.runTnctl(c.lead, json.RawMessage(`{"args":`+args+`,"why":"x"}`))
		if !res.IsError || !strings.Contains(res.Text, "does not run") {
			t.Errorf("%s gave %q, want the refusal", args, res.Text)
		}
	}
	if called {
		t.Error("a refused command ran tnctl")
	}
	// A resolver that fails is an unknown command.
	tt.d.cfg.ResolveCommand = func([]string) ([]string, error) { return nil, io.EOF }
	if res := tt.runTnctl(c.lead, json.RawMessage(`{"args":["bogus"],"why":"x"}`)); !res.IsError || !strings.Contains(res.Text, "unknown tnctl command") {
		t.Errorf("a resolution error gave %q", res.Text)
	}
	// Without a hook, the first argument is the fallback.
	tt.d.cfg.ResolveCommand = nil
	if res := tt.runTnctl(c.lead, json.RawMessage(`{"args":["council","serve"],"why":"x"}`)); !res.IsError || !strings.Contains(res.Text, "does not run") {
		t.Errorf("the fallback gave %q", res.Text)
	}
}

// needCritique counts a change, not a read: a run_tnctl of a read verb does not ask for the Critic,
// and a run_host always does.
func TestNeedCritiqueReadsDoNotCount(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, true, toolRunTnctl, toolRunHost), "creator")
	tt := actTurn(t, newWork(kindAsk, "", "q"), c)
	paths := map[string][]string{
		"robots":                {"robots"},
		"robots list":           {"robots", "list"},
		"-o json robots get r1": {"robots", "get"},
		"approval get apr_1":    {"approval", "get"},
		"approval wait apr_1":   {"approval", "wait"},
		"config set k=v":        {"config", "set"},
	}
	tt.d.cfg.ResolveCommand = func(args []string) ([]string, error) {
		if p, ok := paths[strings.Join(args, " ")]; ok {
			return p, nil
		}
		return nil, io.EOF
	}
	for _, tc := range []struct {
		name  string
		input string
		read  bool
	}{
		{"tnctl robots", `{"args":["robots"],"why":"x"}`, false},
		{"tnctl robots list", `{"args":["robots","list"],"why":"x"}`, true},
		{"tnctl -o json robots get r1", `{"args":["-o","json","robots","get","r1"],"why":"x"}`, true},
		{"tnctl approval get", `{"args":["approval","get","apr_1"],"why":"x"}`, true},
		{"tnctl approval wait", `{"args":["approval","wait","apr_1"],"why":"x"}`, true},
		{"tnctl config set", `{"args":["config","set","k=v"],"why":"x"}`, false},
		{"unknown command", `{"args":["bogus"],"why":"x"}`, false},
	} {
		if got := tt.actReads(toolRunTnctl, json.RawMessage(tc.input)); got != tc.read {
			t.Errorf("%s: actReads = %v, want %v", tc.name, got, tc.read)
		}
	}
	if tt.actReads(toolRunHost, json.RawMessage(`{"command":"ls","why":"x"}`)) {
		t.Error("run_host is counted as a read")
	}

	// The evidence path marks a successful read, and the Critic is not needed for it.
	exit := 0
	reads := []evidence{{Member: memberCaptain, Tool: toolRunTnctl, Act: true, Read: true, Exit: &exit}}
	if need, why := needCritique(false, false, false, nil, reads); need || why != "not needed" {
		t.Errorf("a read act call: %v, %q", need, why)
	}
	changes := []evidence{{Member: memberCaptain, Tool: toolRunTnctl, Act: true, Exit: &exit}}
	if need, why := needCritique(false, false, false, nil, changes); !need || why != "changes" {
		t.Errorf("a change act call: %v, %q", need, why)
	}
	host := []evidence{{Member: memberCaptain, Tool: toolRunHost, Act: true, Exit: &exit}}
	if need, why := needCritique(false, false, false, nil, host); !need || why != "changes" {
		t.Errorf("a run_host call: %v, %q", need, why)
	}
}

// ---------- needCritique ----------

// A successful act call makes the turn need the Critic, before any proposal does.
func TestNeedCritiqueChanges(t *testing.T) {
	exit := 0
	acts := []evidence{{Member: memberCaptain, Tool: toolRunTnctl, Act: true, Exit: &exit}}
	if need, why := needCritique(false, false, false, nil, acts); !need || why != "changes" {
		t.Errorf("a successful act call: %v, %q", need, why)
	}
	failed := 1
	acts = []evidence{{Member: memberCaptain, Tool: toolRunTnctl, Act: true, Exit: &failed}}
	if need, why := needCritique(false, false, false, nil, acts); need || why != "not needed" {
		t.Errorf("a failed act call: %v, %q", need, why)
	}
	// A member's act call rides in its report's evidence.
	reports := []memberResult{{report: cleanReport(), evidence: []evidence{{Member: "fleet", Act: true, Exit: &exit}}}}
	if need, why := needCritique(false, false, false, reports, nil); !need || why != "changes" {
		t.Errorf("a member's successful act call: %v, %q", need, why)
	}
}
