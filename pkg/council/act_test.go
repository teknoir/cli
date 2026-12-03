package council

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/teknoir/cli/pkg/council/coder"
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
	// deviceAccess is the same: absent is false, and it decodes when it is sent.
	if w.Council.DeviceAccess {
		t.Error("a snapshot without deviceAccess gave true")
	}
	raw = strings.Replace(old, `"level":"read"`, `"level":"read","deviceAccess":true`, 1)
	if err := json.Unmarshal([]byte(raw), &w); err != nil {
		t.Fatal(err)
	}
	if !w.Council.DeviceAccess {
		t.Error("deviceAccess did not decode")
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
		"TNCTL_APPROVAL_WAIT": "6m0s",
	} {
		if env[k] != want {
			t.Errorf("%s = %q, want %q", k, env[k], want)
		}
	}
	// Nine minutes are left before the turn's deadline less the margin; the command's own three
	// minutes come first, and the approval wait takes what is left, so a late OK can still run.
	if gotTimeout != 9*time.Minute {
		t.Errorf("timeout = %v, want the 9 minutes left before the turn's deadline less the margin", gotTimeout)
	}
	if w, err := time.ParseDuration(env["TNCTL_APPROVAL_WAIT"]); err != nil || w <= 0 || w >= gotTimeout {
		t.Errorf("the approval wait %q is not a positive wait under the timeout %v", env["TNCTL_APPROVAL_WAIT"], gotTimeout)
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

// TestActRunTimeFor: three minutes for a command, the long time for ansible, a port-forward with
// --for over two minutes, an exec with --timeout over two minutes and a config wait whose --timeout
// is over two minutes or missing (tnctl's own default is five).
func TestActRunTimeFor(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, false, toolRunTnctl), "creator")
	tt := actTurn(t, newWork(kindAsk, "", "q"), c)
	tt.d.cfg.ResolveCommand = func(args []string) ([]string, error) {
		if len(args) >= 2 && (args[0] == "config" || args[0] == "wg") {
			return args[:2], nil
		}
		return args[:1], nil
	}
	for _, tc := range []struct {
		args []string
		want time.Duration
	}{
		{[]string{"exec", "dev", "--", "df"}, actRunTime},
		{[]string{"exec", "--timeout", "5m", "dev", "--", "df"}, actRunTimeLong},
		{[]string{"exec", "--timeout", "2m", "dev", "--", "df"}, actRunTime},
		{[]string{"exec", "--timeout=9m", "dev", "--", "df"}, actRunTimeLong},
		{[]string{"exec", "dev", "--", "sh", "-c", "sleep 9m --timeout 9m"}, actRunTime},
		{[]string{"exec", "dev", "--timeout", "1m", "--timeout", "9m", "--", "x"}, actRunTimeLong},
		{[]string{"exec", "--timeout", "nope", "dev", "--", "df"}, actRunTime},
		{[]string{"logs", "dev", "-f", "--for", "2m"}, actRunTime},
		{[]string{"ansible", "-m", "ping", "all"}, actRunTimeLong},
		{[]string{"ansible-playbook", "site.yml"}, actRunTimeLong},
		{[]string{"port-forward", "x", "svc", "--for", "8m"}, actRunTimeLong},
		{[]string{"port-forward", "x", "svc", "--for=8m"}, actRunTimeLong},
		{[]string{"port-forward", "x", "svc", "--", "curl", "--for", "8m"}, actRunTime},
		{[]string{"port-forward", "x", "svc", "--for", "bad"}, actRunTime},
		// A config write waits for as long as its --wait may take: five minutes unless it says.
		{[]string{"config", "set", "robot-1", "k", "v", "--wait=applied"}, actRunTimeLong},
		{[]string{"config", "set", "robot-1", "k", "v", "--wait", "applied"}, actRunTimeLong},
		{[]string{"config", "set", "robot-1", "k", "v"}, actRunTime},
		{[]string{"config", "set", "robot-1", "k", "v", "--wait=applied", "--timeout", "1m"}, actRunTime},
		{[]string{"config", "wait", "robot-1", "--for", "applied"}, actRunTimeLong},
		{[]string{"config", "wait", "robot-1", "--for", "applied", "--timeout", "1m"}, actRunTime},
		{[]string{"config", "get", "robot-1"}, actRunTime},
		{[]string{"robots", "list"}, actRunTime},
	} {
		if got := tt.actRunTimeFor(tc.args); got != tc.want {
			t.Errorf("actRunTimeFor(%q) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

// TestActTimeoutCapped: the run time and the approval wait together never pass the turn's
// remaining time less the margin, and the wait never takes the whole timeout: a late OK still has
// the command's run time left.
func TestActTimeoutCapped(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, false, toolRunTnctl), "creator")
	tt := actTurn(t, newWork(kindAsk, "", "q"), c)
	now := tt.d.cfg.Now()
	for _, tc := range []struct {
		name                     string
		args                     []string
		left, run, wait, timeout time.Duration
		noTime                   bool
	}{
		{"an ansible playbook under an hour", []string{"ansible-playbook", "site.yml"}, time.Hour, 11 * time.Minute, 10 * time.Minute, 21 * time.Minute, false},
		{"an ansible playbook ten minutes out", []string{"ansible-playbook", "site.yml"}, 10 * time.Minute, 11 * time.Minute, 0, 10 * time.Minute, false},
		{"a three-minute command eight minutes out", []string{"logs", "dev"}, 8 * time.Minute, 3 * time.Minute, 5 * time.Minute, 8 * time.Minute, false},
		{"a three-minute command two minutes out", []string{"logs", "dev"}, 2 * time.Minute, 3 * time.Minute, 0, 2 * time.Minute, false},
		{"nothing left after the margin", []string{"logs", "dev"}, 0, 0, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// left is the time after the margin: the turn's deadline plus the margin.
			tt.D = now.Add(tc.left + actApprovalMargin)
			plan := tt.actTimePlanFor(tc.args)
			if plan.noTime != tc.noTime {
				t.Fatalf("noTime = %v, want %v", plan.noTime, tc.noTime)
			}
			if tc.noTime {
				return
			}
			if plan.run != tc.run || plan.wait != tc.wait || plan.timeout != tc.timeout {
				t.Errorf("plan = run %v, wait %v, timeout %v; want %v, %v, %v", plan.run, plan.wait, plan.timeout, tc.run, tc.wait, tc.timeout)
			}
			if plan.wait > 0 && plan.wait >= plan.timeout {
				t.Errorf("wait %v is not under the timeout %v", plan.wait, plan.timeout)
			}
		})
	}
}

// TestRunTnctlNoTime: a turn without time left runs nothing.
func TestRunTnctlNoTime(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, false, toolRunTnctl), "creator")
	tt := actTurn(t, newWork(kindAsk, "", "q"), c)
	tt.D = tt.d.cfg.Now().Add(actApprovalMargin / 2)
	called := false
	fakeActExec(t, func(context.Context, string, []string, []string, string, time.Duration) (int, string, bool, error) {
		called = true
		return 0, "", false, nil
	})
	res := tt.runTnctl(c.lead, json.RawMessage(`{"args":["robots"],"why":"x"}`))
	if !res.IsError || !strings.Contains(res.Text, "no time left") {
		t.Errorf("a turn without time gave %q", res.Text)
	}
	if called {
		t.Error("a turn without time ran tnctl")
	}
}

// actReportBody is a report body tnctl would write for a device exec.
func actReportBody(decision, class string) string {
	return actReportBodyVerb("exec", decision, class)
}

// actReportBodyVerb is a report body tnctl would write for a device check of verb.
func actReportBodyVerb(verb, decision, class string) string {
	return `{"v":1,"verb":"` + verb + `","decision":"` + decision + `","class":"` + class + `","approval":null}`
}

// TestRunTnctlActReport: a fresh report directory reaches tnctl, what it wrote decides the evidence,
// and the directory is gone afterwards.
func TestRunTnctlActReport(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, false, toolRunTnctl), "creator")
	tt := actTurn(t, newWork(kindAsk, "", "q"), c)
	for _, tc := range []struct {
		name string
		body string
		read bool
	}{
		{"allow read", actReportBody("allow", "read"), true},
		{"allow change", actReportBody("allow", "change"), false},
		{"confirm read", actReportBody("confirm", "read"), false},
		{"refuse", actReportBody("refuse", ""), false},
		{"no report", "", false},
		{"bad version", `{"v":2,"decision":"allow","class":"read"}`, false},
		{"bad JSON", `{not json`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reportDir string
			fakeActExec(t, func(_ context.Context, _ string, _, env []string, _ string, _ time.Duration) (int, string, bool, error) {
				path := envMap(env)["TNCTL_ACT_REPORT"]
				if path == "" {
					t.Error("the tnctl environment has no TNCTL_ACT_REPORT")
					return 0, "", false, nil
				}
				if !filepath.IsAbs(path) || filepath.Base(path) != "report.json" {
					t.Errorf("TNCTL_ACT_REPORT = %q, want an absolute path to report.json", path)
				}
				reportDir = filepath.Dir(path)
				if info, err := os.Stat(reportDir); err != nil || info.Mode().Perm() != 0o700 {
					t.Errorf("the report dir: %v, mode %v", err, info.Mode().Perm())
				}
				if tc.body != "" {
					if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
						t.Errorf("write the report: %v", err)
					}
				}
				return 0, "", false, nil
			})
			// exec is no read verb: only the report can make the call a read, and only when its
			// verb is the one of the command the daemon ran.
			res := tt.runTnctl(c.lead, json.RawMessage(`{"args":["exec","dev","--","df"],"why":"x"}`))
			if res.IsError {
				t.Fatalf("run_tnctl: %s", res.Text)
			}
			if res.ActRead != tc.read {
				t.Errorf("ActRead = %v, want %v", res.ActRead, tc.read)
			}
			if _, err := os.Stat(reportDir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the report dir %s is still there: %v", reportDir, err)
			}
		})
	}
}

// TestRunTnctlReportEvidence: the report's read reaches the turn's evidence; a change still needs
// the Critic.
func TestRunTnctlReportEvidence(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, false, toolRunTnctl), "creator")
	tt := actTurn(t, newWork(kindAsk, "", "q"), c)
	class := "read"
	fakeActExec(t, func(_ context.Context, _ string, _, env []string, _ string, _ time.Duration) (int, string, bool, error) {
		path := envMap(env)["TNCTL_ACT_REPORT"]
		_ = os.WriteFile(path, []byte(actReportBody("allow", class)), 0o600)
		return 0, "", false, nil
	})
	blocks := []toolUse{{ID: "tu_1", Name: toolRunTnctl, Input: json.RawMessage(`{"args":["exec","dev","--","df"],"why":"x"}`)}}
	if _, _, ok := tt.runToolBlocks(context.Background(), c.lead, -1, blocks, nil); !ok {
		t.Fatal("runToolBlocks stopped")
	}
	acts := tt.actEvidence()
	if len(acts) != 1 || !acts[0].Read || changedByAct(acts[0]) {
		t.Errorf("an allow-read device call's evidence = %+v, want a read", acts)
	}
	class = "change"
	if _, _, ok := tt.runToolBlocks(context.Background(), c.lead, -1,
		[]toolUse{{ID: "tu_2", Name: toolRunTnctl, Input: json.RawMessage(`{"args":["exec","dev","--","df"],"why":"x"}`)}}, nil); !ok {
		t.Fatal("runToolBlocks stopped")
	}
	acts = tt.actEvidence()
	if len(acts) != 2 || acts[1].Read || !changedByAct(acts[1]) {
		t.Errorf("an allow-change device call's evidence = %+v, want a change", acts)
	}
}

// TestActReportVerb: the report is trusted only when its verb is the device verb of the command the
// daemon ran. A platform write that follows its device check with --wait keeps its own write for the
// Critic, even when the check's report says read.
func TestActReportVerb(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, false, toolRunTnctl), "creator")
	tt := actTurn(t, newWork(kindAsk, "", "q"), c)
	tt.d.cfg.ResolveCommand = func(args []string) ([]string, error) {
		switch {
		case len(args) >= 2 && args[0] == "config":
			return args[:2], nil
		case len(args) >= 2 && args[0] == "wg":
			return args[:2], nil
		case len(args) > 0:
			return args[:1], nil
		}
		return nil, errors.New("no command")
	}
	for _, tc := range []struct {
		name string
		args string
		verb string
		read bool
		why  string
	}{
		{"a config write keeps its write", `["config","set","robot-1","k","v","--wait=applied"]`, "config-wait", false, "a config-wait report never stands in for the write"},
		{"exec trusts its own verb", `["exec","dev","--","df","-h"]`, "exec", true, "the device check ran exec"},
		{"exec refuses another verb", `["exec","dev","--","df","-h"]`, "logs", false, "the report is of a different command"},
		{"logs trusts its own verb", `["logs","dev"]`, "logs", true, "the device check ran logs"},
		{"wg status trusts wg-status", `["wg","status","dev"]`, "wg-status", true, "the device check ran wg status"},
		{"a pure config wait trusts config-wait", `["config","wait","robot-1","--for","applied"]`, "config-wait", true, "the device check ran config wait"},
		// ansible, ansible-playbook and a port-forward run-through command run arbitrary local code
		// as the same uid: a child that outlives tnctl can rewrite the report, so it is never trusted.
		{"ansible never trusts a report", `["ansible","dev","-m","ping"]`, "ansible", false, "ansible runs local code a report may not vouch for"},
		{"ansible-playbook never trusts a report", `["ansible-playbook","site.yml"]`, "ansible-playbook", false, "ansible-playbook runs local code a report may not vouch for"},
		{"a port-forward run-through command never trusts a report", `["port-forward","dev","grafana","--","curl","-s","http://x"]`, "port-forward", false, "the command runs local code a report may not vouch for"},
		{"a port-forward never trusts a report", `["port-forward","dev","grafana","--for","5m"]`, "port-forward", false, "port-forward is not one of the verbs the report may cover"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeActExec(t, func(_ context.Context, _ string, _, env []string, _ string, _ time.Duration) (int, string, bool, error) {
				path := envMap(env)["TNCTL_ACT_REPORT"]
				if err := os.WriteFile(path, []byte(actReportBodyVerb(tc.verb, "allow", "read")), 0o600); err != nil {
					t.Errorf("write the report: %v", err)
				}
				return 0, "", false, nil
			})
			before := len(tt.actEvidence())
			if _, _, ok := tt.runToolBlocks(context.Background(), c.lead, -1,
				[]toolUse{{ID: "tu_" + tc.name, Name: toolRunTnctl, Input: json.RawMessage(`{"args":` + tc.args + `,"why":"x"}`)}}, nil); !ok {
				t.Fatal("runToolBlocks stopped")
			}
			acts := tt.actEvidence()
			if len(acts) != before+1 {
				t.Fatalf("the call's evidence did not reach the turn: %d entries", len(acts)-before)
			}
			e := acts[len(acts)-1]
			if e.Read != tc.read {
				t.Errorf("Read = %v, want %v (%s)", e.Read, tc.read, tc.why)
			}
			if tc.read {
				if changedByAct(e) {
					t.Errorf("a read asked for the Critic (%s)", tc.why)
				}
			} else if !changedByAct(e) {
				t.Errorf("changedByAct = false, want the write to reach the Critic (%s); evidence %+v", tc.why, e)
			}
		})
	}
}

// TestReadActReport: the file's rules; each failure is no report.
func TestReadActReport(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.json")
	if err := os.WriteFile(good, []byte(actReportBody("allow", "read")), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, ok := readActReport(good); !ok || !actReportRead(r) {
		t.Errorf("a good report = %+v, %v", r, ok)
	}
	if _, ok := readActReport(filepath.Join(dir, "missing.json")); ok {
		t.Error("a missing file gave a report")
	}
	// A file of another mode is no report.
	open := filepath.Join(dir, "open.json")
	if err := os.WriteFile(open, []byte(actReportBody("allow", "read")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := readActReport(open); ok {
		t.Error("a 0644 file gave a report")
	}
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := readActReport(bad); ok {
		t.Error("bad JSON gave a report")
	}
	big := filepath.Join(dir, "big.json")
	if err := os.WriteFile(big, []byte(strings.Repeat(" ", maxActReport)+`{"v":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := readActReport(big); ok {
		t.Error("an oversized file gave a report")
	}
	// A link planted where the report should be is neither followed nor read.
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if _, ok := readActReport(link); ok {
		t.Error("a link gave a report")
	}
	// A directory is not a regular file.
	if _, ok := readActReport(dir); ok {
		t.Error("a directory gave a report")
	}
}

// TestPassthroughEnvDropsActReport: a value the daemon inherited never reaches another child.
func TestPassthroughEnvDropsActReport(t *testing.T) {
	env := coder.PassthroughEnv([]string{"PATH=/bin", "TNCTL_ACT_REPORT=/tmp/x/report.json"})
	for _, kv := range env {
		if strings.HasPrefix(kv, "TNCTL_ACT_REPORT=") {
			t.Errorf("PassthroughEnv kept %q", kv)
		}
	}
}

// TestRunTnctlActReportScript runs a fake tnctl executable that writes the report itself, through
// the daemon's real exec path: the file's rules and the directory's removal hold end to end.
func TestRunTnctlActReportScript(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, false, toolRunTnctl), "creator")
	tt := actTurn(t, newWork(kindAsk, "", "q"), c)
	dir := t.TempDir()
	script := filepath.Join(dir, "tnctl")
	// tnctl writes the report 0600, as the daemon requires.
	body := "#!/bin/sh\n(umask 077; printf '%s' '" + actReportBody("allow", "read") + "' > \"$TNCTL_ACT_REPORT\")\necho device output\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	oldExe := actExe
	actExe = func() (string, error) { return script, nil }
	t.Cleanup(func() { actExe = oldExe })

	var reportPath string
	realExec := actExec
	fakeActExec(t, func(ctx context.Context, exe string, args, env []string, dir string, timeout time.Duration) (int, string, bool, error) {
		reportPath = envMap(env)["TNCTL_ACT_REPORT"]
		return realExec(ctx, exe, args, env, dir, timeout)
	})
	res := tt.runTnctl(c.lead, json.RawMessage(`{"args":["exec","dev","--","df"],"why":"x"}`))
	if res.IsError || !res.ActRead {
		t.Fatalf("the script's report was not read: error %v, ActRead %v, %s", res.IsError, res.ActRead, res.Text)
	}
	if !strings.Contains(res.Text, "device output") {
		t.Errorf("the script's output = %q", res.Text)
	}
	if reportPath == "" {
		t.Fatal("the tnctl environment had no TNCTL_ACT_REPORT")
	}
	if _, err := os.Stat(filepath.Dir(reportPath)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the report dir %s is still there: %v", filepath.Dir(reportPath), err)
	}
}

// TestRunTnctlReportLinkAndOversized: a link planted at the report's path is not followed, an
// oversized file is no report and a file of another mode is no report: each leaves the daemon's own
// rule in charge.
func TestRunTnctlReportLinkAndOversized(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, false, toolRunTnctl), "creator")
	tt := actTurn(t, newWork(kindAsk, "", "q"), c)
	target := filepath.Join(t.TempDir(), "target.json")
	if err := os.WriteFile(target, []byte(actReportBody("allow", "read")), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		plant func(path string)
	}{
		{"symlink", func(path string) {
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		}},
		{"oversized", func(path string) {
			if err := os.WriteFile(path, []byte(strings.Repeat("x", maxActReport)+actReportBody("allow", "read")), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"mode 0644", func(path string) {
			if err := os.WriteFile(path, []byte(actReportBody("allow", "read")), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeActExec(t, func(_ context.Context, _ string, _, env []string, _ string, _ time.Duration) (int, string, bool, error) {
				tc.plant(envMap(env)["TNCTL_ACT_REPORT"])
				return 0, "", false, nil
			})
			res := tt.runTnctl(c.lead, json.RawMessage(`{"args":["exec","dev","--","df"],"why":"x"}`))
			if res.IsError {
				t.Fatalf("run_tnctl: %s", res.Text)
			}
			if res.ActRead {
				t.Errorf("a %s report made the call a read", tc.name)
			}
		})
	}
}
