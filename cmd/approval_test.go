package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/teknoir/cli/pkg/api"
	"github.com/teknoir/cli/pkg/hostagent"
)

// approvalArgs runs "tnctl approval ..." with the group under a test root.
func approvalArgs(t *testing.T, e *cliEnv, args ...string) (string, string, error) {
	t.Helper()
	fastApprovalPoll(t)
	return runCLIWith(t, e, []*cobra.Command{newApprovalCmd(e)}, append([]string{"approval"}, args...)...)
}

// hostArgs runs "tnctl host ..." with the group under a test root.
func hostArgs(t *testing.T, e *cliEnv, args ...string) (string, string, error) {
	t.Helper()
	return runCLIWith(t, e, []*cobra.Command{newHostCmd(e)}, append([]string{"host"}, args...)...)
}

// fastApprovalPoll makes the approval polls quick for one test.
func fastApprovalPoll(t *testing.T) {
	t.Helper()
	old := api.ApprovalPollInterval
	api.ApprovalPollInterval = time.Millisecond
	t.Cleanup(func() { api.ApprovalPollInterval = old })
}

func TestApprovalOutsideBotModeIsAUsageError(t *testing.T) {
	noBotMode(t)
	for _, args := range [][]string{
		{"get", "apr_1"},
		{"wait", "apr_1"},
	} {
		_, _, err := approvalArgs(t, &cliEnv{}, args...)
		if err == nil {
			t.Fatalf("%v ran outside bot mode", args)
		}
		if !strings.Contains(err.Error(), "only a TeknoirBot waits for approvals; people answer them in the bot's chat") {
			t.Errorf("%v: %v", args, err)
		}
		if c := exitCodeOf(err); c != codeUsage {
			t.Errorf("%v: exit %d, want %d", args, c, codeUsage)
		}
	}
}

func TestApprovalGetTable(t *testing.T) {
	p := newBotAPI(t)
	p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","kind":"platform","state":"pending","live":true,"summary":"Delete robot scout","reason":"a bot may not delete robots alone"}`)
	e := botEnv(t, p)
	out, _, err := approvalArgs(t, e, "get", "apr_1")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"apr_1", "pending", "Delete robot scout", "DECIDED BY", "RESULT"} {
		if !strings.Contains(out, want) {
			t.Errorf("table %q lacks %q", out, want)
		}
	}
}

func TestApprovalGetJSON(t *testing.T) {
	p := newBotAPI(t)
	p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","state":"denied","decidedBy":"a@b.c","result":{"status":200,"body":{"x":1}}}`)
	e := botEnv(t, p)
	out, _, err := approvalArgs(t, e, "get", "apr_1", "-o", "json")
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid([]byte(out)) || !strings.Contains(out, `"decidedBy": "a@b.c"`) {
		t.Errorf("json %q", out)
	}
}

// The bot's approval routes use the bot's key.
func TestApprovalGetUsesTheBotKey(t *testing.T) {
	p := newBotAPI(t)
	p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","state":"pending"}`)
	e := botEnv(t, p)
	if _, _, err := approvalArgs(t, e, "get", "apr_1"); err != nil {
		t.Fatal(err)
	}
	if n := len(p.seen("GET", "/council/approvals/apr_1")); n != 1 {
		t.Fatalf("%d reads", n)
	}
	p.mu.Lock()
	auth := p.auths[len(p.auths)-1]
	p.mu.Unlock()
	if auth != "Bearer "+botKey1 {
		t.Errorf("Authorization %q", auth)
	}
}

func TestApprovalWaitDone(t *testing.T) {
	p := newBotAPI(t)
	t.Setenv("TNCTL_APPROVAL_WAIT", "1s")
	p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","state":"done","decidedBy":"a@b.c","result":{"status":200,"body":{"deleted":true}}}`)
	e := botEnv(t, p)
	out, errs, err := approvalArgs(t, e, "wait", "apr_1")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if !strings.Contains(out, `"deleted": true`) {
		t.Errorf("stdout %q", out)
	}
	if !strings.Contains(errs, "Approved by a@b.c; done.") {
		t.Errorf("stderr %q", errs)
	}
	if c := exitCodeOf(err); c != codeOK {
		t.Errorf("exit %d", c)
	}
}

func TestApprovalWaitPendingIs10(t *testing.T) {
	p := newBotAPI(t)
	p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","state":"pending","live":true,"summary":"Delete robot scout"}`)
	e := botEnv(t, p)
	t.Setenv("TNCTL_APPROVAL_WAIT", "50ms")
	out, _, err := approvalArgs(t, e, "wait", "apr_1")
	if err == nil {
		t.Fatal("a pending approval exited 0")
	}
	if c := exitCodeOf(err); c != codeWaiting {
		t.Errorf("exit %d, want %d (%v)", c, codeWaiting, err)
	}
	if !strings.Contains(err.Error(), `Waiting for the person's OK on approval apr_1: Delete robot scout. Run "tnctl approval wait apr_1" to keep waiting; do not run the command again.`) {
		t.Errorf("message %q", err)
	}
	if out != "" {
		t.Errorf("stdout %q", out)
	}
}

func TestApprovalWaitDeniedIs11(t *testing.T) {
	p := newBotAPI(t)
	p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","state":"denied","summary":"Delete robot scout","decidedBy":"a@b.c"}`)
	e := botEnv(t, p)
	_, _, err := approvalArgs(t, e, "wait", "apr_1")
	if c := exitCodeOf(err); c != codeDeclined {
		t.Fatalf("exit %d (%v)", c, err)
	}
	if !strings.Contains(err.Error(), "The person said no to approval apr_1 (Delete robot scout).") {
		t.Errorf("message %q", err)
	}
}

func TestApprovalWaitExpiredIs11(t *testing.T) {
	p := newBotAPI(t)
	p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","state":"expired","summary":"Delete robot scout"}`)
	e := botEnv(t, p)
	_, _, err := approvalArgs(t, e, "wait", "apr_1")
	if c := exitCodeOf(err); c != codeDeclined || !strings.Contains(err.Error(), "expired before anyone answered") {
		t.Fatalf("exit %d (%v)", c, err)
	}
}

func TestApprovalWaitFailedIsTheStatus(t *testing.T) {
	p := newBotAPI(t)
	p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","state":"failed","result":{"status":422,"body":{"error":{"name":"Invalid","message":"no such robot in your unit"}}}}`)
	e := botEnv(t, p)
	_, _, err := approvalArgs(t, e, "wait", "apr_1")
	if c := exitCodeOf(err); c != codeRejected {
		t.Fatalf("exit %d (%v)", c, err)
	}
	if !strings.Contains(err.Error(), "no such robot in your unit") {
		t.Errorf("message %q", err)
	}
}

// --timeout overrides the environment's wait, and a bad one is a usage error.
func TestApprovalWaitTimeoutFlag(t *testing.T) {
	p := newBotAPI(t)
	p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","state":"pending"}`)
	e := botEnv(t, p)
	t.Setenv("TNCTL_APPROVAL_WAIT", "1h") // capped internally; the flag wins
	start := time.Now()
	_, _, err := approvalArgs(t, e, "wait", "apr_1", "--timeout", "100ms")
	if c := exitCodeOf(err); c != codeWaiting {
		t.Fatalf("exit %d (%v)", c, err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("the flag did not shorten the wait: %s", d)
	}
	if _, _, err := approvalArgs(t, e, "wait", "apr_1", "--timeout", "-1s"); exitCodeOf(err) != codeUsage {
		t.Errorf("a negative timeout: %v", err)
	}
}

// The exit codes and their JSON names: 10 approval_pending, 11 approval_declined.
func TestApprovalExitCodesAndJSON(t *testing.T) {
	pending := &api.ApprovalPending{ID: "apr_1", Live: true, Summary: "Delete robot scout"}
	if c := exitCodeOf(pending); c != codeWaiting {
		t.Errorf("pending exit %d", c)
	}
	declined := &api.ApprovalDeclined{ID: "apr_1", State: "denied", Summary: "x"}
	if c := exitCodeOf(declined); c != codeDeclined {
		t.Errorf("declined exit %d", c)
	}
	for _, c := range []struct {
		err  error
		code string
	}{{pending, "approval_pending"}, {declined, "approval_declined"}} {
		var buf strings.Builder
		writeError(&buf, c.err, "json")
		var v struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(buf.String()), &v); err != nil {
			t.Fatalf("%s: %v", buf.String(), err)
		}
		if v.Error.Code != c.code || v.Error.Message == "" {
			t.Errorf("json %s", buf.String())
		}
	}
}

// A held write (428) from any bot command exits 10; a declined approval 11.
func TestHeldWriteExitCodes(t *testing.T) {
	p := newBotAPI(t)
	p.on("DELETE", "/fleet/teknoir-demo/robots/scout", 428,
		`{"error":{"name":"ApprovalRequired","message":"a person's OK is needed"},"approval":{"id":"apr_9","kind":"platform","state":"pending","live":false,"summary":"Delete robot scout"}}`)
	e := botEnv(t, p)
	_, _, err := runCLI(t, e, "api", "DELETE", "teknoir-demo/robots/scout")
	if c := exitCodeOf(err); c != codeWaiting {
		t.Fatalf("exit %d (%v)", c, err)
	}
	if !strings.Contains(err.Error(), "Asked for the person's OK on approval apr_9: Delete robot scout.") {
		t.Errorf("message %q", err)
	}
	var buf strings.Builder
	writeError(&buf, err, "json")
	if !strings.Contains(buf.String(), `"code":"approval_pending"`) {
		t.Errorf("json %q", buf.String())
	}
}

// botPreRun lets approval and host through and still refuses ssh.
func TestBotPreRunApprovalAndHost(t *testing.T) {
	p := newBotAPI(t)
	botEnv(t, p)
	for _, args := range [][]string{{"approval"}, {"approval", "get"}, {"host"}, {"host", "run"}} {
		_, _, err := runRealRoot(t, args...)
		if err == nil {
			continue
		}
		var ce *cliError
		if errors.As(err, &ce) && ce.code == codeAuth {
			t.Errorf("%v was refused as a bot command: %v", args, err)
		}
	}
	_, _, err := runRealRoot(t, "ssh", "scout")
	if err == nil || exitCodeOf(err) != codeAuth {
		t.Errorf("ssh in bot mode: %v", err)
	}
}

// A stub host agent for "tnctl host run".
func hostEnv(t *testing.T, res hostagent.RunResult, err error) *cliEnv {
	t.Helper()
	p := newBotAPI(t)
	e := botEnv(t, p)
	t.Setenv("TEKNOIRBOT_TURN", "trn_abc")
	t.Setenv("TEKNOIRBOT_CLAIM", "clm_1")
	t.Setenv("TEKNOIRBOT_MEMBER", "coder")
	e.hostRun = func(_ context.Context, _ hostagent.RunRequest) (hostagent.RunResult, error) { return res, err }
	return e
}

// The request carries the turn, the claim, the member, the command, --cwd and --timeout. Several
// words are each shell-quoted and joined: a path with a space stays one word.
func TestHostRunRequest(t *testing.T) {
	p := newBotAPI(t)
	e := botEnv(t, p)
	t.Setenv("TEKNOIRBOT_TURN", "trn_abc")
	t.Setenv("TEKNOIRBOT_CLAIM", "clm_1")
	t.Setenv("TEKNOIRBOT_MEMBER", "coder")
	var got hostagent.RunRequest
	e.hostRun = func(_ context.Context, req hostagent.RunRequest) (hostagent.RunResult, error) {
		got = req
		return hostagent.RunResult{State: hostagent.StateDone}, nil
	}
	if _, _, err := hostArgs(t, e, "run", "--timeout", "30s", "--cwd", "/root", "--", "echo", "a b"); err != nil {
		t.Fatal(err)
	}
	if got.Turn != "trn_abc" || got.Claim != "clm_1" || got.Member != "coder" || got.Command != `echo 'a b'` || got.Cwd != "/root" || got.TimeoutSec != 30 {
		t.Errorf("request %+v", got)
	}
	// The default timeouts are the agent's own, so they are left out.
	if _, _, err := hostArgs(t, e, "run", "--", "uptime"); err != nil {
		t.Fatal(err)
	}
	if got.TimeoutSec != 0 || got.Cwd != "" || got.Command != "uptime" {
		t.Errorf("defaults sent: %+v", got)
	}
}

// The words after -- keep their meaning: a path with a space stays one word, and one word with a
// pipe or a redirect is the whole shell command.
func TestHostRunQuoting(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"rm", "-rf", "/tmp/my dir"}, `rm -rf '/tmp/my dir'`},
		{[]string{"echo", "it's", "here"}, `echo 'it'\''s' here`},
		{[]string{"ps aux | grep k3s"}, "ps aux | grep k3s"},
		{[]string{"apt-get", "update", "&&", "apt-get", "install", "-y", "jq"}, "apt-get update '&&' apt-get install -y jq"},
		{[]string{"systemctl", "status", "k3s"}, "systemctl status k3s"},
		{[]string{"echo", ""}, "echo ''"},
	} {
		if got := shellCommand(tc.args); got != tc.want {
			t.Errorf("shellCommand(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestHostRunDonePassesTheExitCode(t *testing.T) {
	e := hostEnv(t, hostagent.RunResult{State: hostagent.StateDone, Exit: 0, Output: "up 5 days\n"}, nil)
	out, _, err := hostArgs(t, e, "run", "--", "uptime")
	if err != nil {
		t.Fatal(err)
	}
	if out != "up 5 days\n" {
		t.Errorf("stdout %q", out)
	}

	e = hostEnv(t, hostagent.RunResult{State: hostagent.StateDone, Exit: 3, Output: "boom\n"}, nil)
	_, _, err = hostArgs(t, e, "run", "--", "false")
	if c := exitCodeOf(err); c != 3 {
		t.Errorf("exit %d, want the command's 3 (%v)", c, err)
	}
}

func TestHostRunOwn10Becomes1(t *testing.T) {
	for _, code := range []int{10, 11} {
		e := hostEnv(t, hostagent.RunResult{State: hostagent.StateDone, Exit: code, Output: ""}, nil)
		_, _, err := hostArgs(t, e, "run", "--", "exit", "10")
		if c := exitCodeOf(err); c != codeError {
			t.Errorf("exit %d became %d, want 1", code, c)
		}
		if !strings.Contains(err.Error(), "the command itself exited "+itoa(code)) {
			t.Errorf("error %q", err)
		}
	}
}

func TestHostRunWaitingIs10(t *testing.T) {
	e := hostEnv(t, hostagent.RunResult{State: hostagent.StateWaiting, Approval: &hostagent.ApprovalRef{ID: "apr_7", Live: true, Summary: "reboot"}}, nil)
	_, _, err := hostArgs(t, e, "run", "--", "reboot")
	if c := exitCodeOf(err); c != codeWaiting {
		t.Fatalf("exit %d (%v)", c, err)
	}
	if !strings.Contains(err.Error(), `Waiting for the person's OK (approval apr_7): reboot. Run the same "tnctl host run" again to keep waiting.`) {
		t.Errorf("message %q", err)
	}
}

func TestHostRunRefusedIs6(t *testing.T) {
	e := hostEnv(t, hostagent.RunResult{State: hostagent.StateRefused, Code: "not_admin", Message: "your creator is not a teamspace admin"}, nil)
	_, _, err := hostArgs(t, e, "run", "--", "reboot")
	if c := exitCodeOf(err); c != codeAuth {
		t.Fatalf("exit %d (%v)", c, err)
	}
	if !strings.Contains(err.Error(), "your creator is not a teamspace admin") {
		t.Errorf("message %q", err)
	}
}

func TestHostRunDeclinedIs11(t *testing.T) {
	e := hostEnv(t, hostagent.RunResult{State: hostagent.StateRefused, Code: hostagent.CodeDeclined, Message: "the person said no"}, nil)
	_, _, err := hostArgs(t, e, "run", "--", "reboot")
	if c := exitCodeOf(err); c != codeDeclined {
		t.Fatalf("exit %d (%v)", c, err)
	}
}

// Every refusal the agent answers has its exit code.
func TestHostRunRefusalCodes(t *testing.T) {
	for _, tc := range []struct {
		code string
		want int
	}{
		{"declined", codeDeclined},
		{"forbidden_path", codeAuth},
		{"no_host_access", codeAuth},
		{"not_admin", codeAuth},
		{"unattended", codeAuth},
		{"turn_closed", codeAuth},
		{"declined_recently", codeAuth},
		{"unauthorized", codeAuth},
		{"busy", codeConflict},
		{"already_running", codeConflict},
		{"too_many_approvals", codeRateLimit},
		{"bad_request", codeUsage},
		{"hub_unreachable", codeError},
		{"hub_error", codeError},
		{"exec_failed", codeError},
	} {
		e := hostEnv(t, hostagent.RunResult{State: hostagent.StateRefused, Code: tc.code, Message: "why"}, nil)
		_, _, err := hostArgs(t, e, "run", "--", "uptime")
		if c := exitCodeOf(err); c != tc.want {
			t.Errorf("%s: exit %d, want %d (%v)", tc.code, c, tc.want, err)
		}
	}
}

func TestHostRunOutsideTurnIsAUsageError(t *testing.T) {
	p := newBotAPI(t)
	e := botEnv(t, p)
	t.Setenv("TEKNOIRBOT_TURN", "")
	t.Setenv("TEKNOIRBOT_CLAIM", "")
	_, _, err := hostArgs(t, e, "run", "--", "uptime")
	if err == nil || exitCodeOf(err) != codeUsage || !strings.Contains(err.Error(), "tnctl host run works only inside a council turn") {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
	t.Setenv("TEKNOIRBOT_TURN", "trn_abc")
	_, _, err = hostArgs(t, e, "run", "--", "uptime")
	if err == nil || exitCodeOf(err) != codeUsage {
		t.Errorf("no claim: exit %d: %v", exitCodeOf(err), err)
	}
}

func TestHostRunOutsideBotMode(t *testing.T) {
	noBotMode(t)
	_, _, err := hostArgs(t, &cliEnv{}, "run", "--", "uptime")
	if err == nil || exitCodeOf(err) != codeUsage || !strings.Contains(err.Error(), "only a TeknoirBot runs commands on its own computer") {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
}

// An unreachable agent is exit 1 with the "no host agent yet" line.
func TestHostRunUnreachable(t *testing.T) {
	p := newBotAPI(t)
	e := botEnv(t, p)
	t.Setenv("TEKNOIRBOT_TURN", "trn_abc")
	t.Setenv("TEKNOIRBOT_CLAIM", "clm_1")
	e.hostRun = func(_ context.Context, _ hostagent.RunRequest) (hostagent.RunResult, error) {
		return hostagent.RunResult{}, newErr(codeError, "this bot's computer has no host agent yet")
	}
	_, _, err := hostArgs(t, e, "run", "--", "uptime")
	if c := exitCodeOf(err); c != codeError || !strings.Contains(err.Error(), "no host agent yet") {
		t.Errorf("exit %d: %v", c, err)
	}
}

func itoa(n int) string { return fmt.Sprint(n) }

// The root has exactly one approval command: it was registered twice, once in root.go's init and
// once in approval.go's.
func TestRootHasOneApprovalCommand(t *testing.T) {
	n := 0
	for _, c := range rootCmd.Commands() {
		if c.Name() == "approval" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d approval commands under the root, want 1", n)
	}
	// And no init in approval.go registers another later.
}

// A failed replay is the platform's answer, not a login problem: the stored status picks the code,
// and the message never says to re-create the bot.
func TestApprovalFailedReplay(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   int
		name   string
		msg    string
	}{
		{401, codeAuth, "unauthorized", "the key was refused"},
		{409, codeConflict, "conflict", "the robot changed meanwhile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newBotAPI(t)
			body := fmt.Sprintf(`{"id":"apr_1","state":"failed","result":{"status":%d,"body":{"error":{"name":"%s","message":"%s"}}}}`,
				tc.status, tc.name, tc.msg)
			p.on("GET", "/council/approvals/apr_1", 200, body)
			e := botEnv(t, p)
			_, _, err := approvalArgs(t, e, "wait", "apr_1")
			if c := exitCodeOf(err); c != tc.code {
				t.Fatalf("exit %d, want %d (%v)", c, tc.code, err)
			}
			if want := "The approved change failed: " + tc.msg + "."; err.Error() != want {
				t.Errorf("message %q, want %q", err.Error(), want)
			}
			for _, bad := range []string{"re-create", "tnctl login", "not logged in"} {
				if strings.Contains(err.Error(), bad) {
					t.Errorf("%q carries the login advice %q", err.Error(), bad)
				}
			}
		})
	}
}

// "approval wait" on a host approval prints the command's output and exits with its exit code.
func TestApprovalWaitHostResult(t *testing.T) {
	p := newBotAPI(t)
	p.on("GET", "/council/approvals/apr_h", 200, `{"id":"apr_h","kind":"host","state":"done","decidedBy":"a@b.c","result":{"exit":3,"output":"boom\n"}}`)
	e := botEnv(t, p)
	out, errs, err := approvalArgs(t, e, "wait", "apr_h")
	if out != "boom\n" {
		t.Errorf("stdout %q", out)
	}
	if c := exitCodeOf(err); c != 3 {
		t.Fatalf("exit %d, want the command's 3 (%v)", c, err)
	}
	if !strings.Contains(errs, "Approved by a@b.c; done.") {
		t.Errorf("stderr %q", errs)
	}

	p2 := newBotAPI(t)
	p2.on("GET", "/council/approvals/apr_h", 200, `{"id":"apr_h","kind":"host","state":"done","result":{"exit":0,"output":"up\n"}}`)
	e2 := botEnv(t, p2)
	out, _, err = approvalArgs(t, e2, "wait", "apr_h")
	if err != nil || out != "up\n" {
		t.Errorf("exit 0: out %q err %v", out, err)
	}

	// A host command's own 10 becomes 1 with the note, as "tnctl host run" does.
	p3 := newBotAPI(t)
	p3.on("GET", "/council/approvals/apr_h", 200, `{"id":"apr_h","kind":"host","state":"done","result":{"exit":10,"output":""}}`)
	e3 := botEnv(t, p3)
	_, _, err = approvalArgs(t, e3, "wait", "apr_h")
	if c := exitCodeOf(err); c != codeError || !strings.Contains(err.Error(), "the command itself exited 10") {
		t.Errorf("exit 10: %d %v", c, err)
	}
}

// resolveTnctlCommand is cobra's own lookup: a leading flag, with its value, does not hide the
// command below it.
func TestResolveTnctlCommand(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"-o", "json", "council", "serve"}, []string{"council", "serve"}},
		{[]string{"--debug", "council", "serve"}, []string{"council", "serve"}},
		{[]string{"-n", "x", "mcp"}, []string{"mcp"}},
		{[]string{"config", "get", "scout"}, []string{"config", "get"}},
		{[]string{"approval", "wait", "apr_1"}, []string{"approval", "wait"}},
		{[]string{"config", "set", "k=v"}, []string{"config", "set"}},
		{[]string{"whoami"}, []string{"whoami"}},
	} {
		got, err := resolveTnctlCommand(tc.args)
		if err != nil {
			t.Errorf("%v: %v", tc.args, err)
			continue
		}
		if strings.Join(got, " ") != strings.Join(tc.want, " ") {
			t.Errorf("%v resolved to %v, want %v", tc.args, got, tc.want)
		}
	}
	// A command cobra cannot find is an error: run_tnctl refuses it.
	if _, err := resolveTnctlCommand([]string{"-o", "json", "bogus"}); err == nil {
		t.Error("an unknown command resolved")
	}
}

// A council turn may not manage the bot, whatever flags come first: cobra has found the command,
// and the refusal is on its path.
func TestCouncilTurnRefusals(t *testing.T) {
	p := newBotAPI(t)
	botEnv(t, p)
	t.Setenv("TEKNOIRBOT_TURN", "trn_abc")
	t.Setenv("TEKNOIRBOT_CLAIM", "clm_1")
	for _, args := range [][]string{
		{"-o", "json", "council", "serve"},
		{"--debug", "council", "serve"},
		{"-n", "x", "mcp"},
		{"council", "role", "list"},
		{"routine", "list"},
		{"agent", "list"},
		{"login"},
		{"chat", "scout"},
		{"completion", "bash"},
	} {
		_, _, err := runRealRoot(t, args...)
		if err == nil {
			t.Errorf("%v ran inside a council turn", args)
			continue
		}
		if c := exitCodeOf(err); c != codeUsage {
			t.Errorf("%v: exit %d (%v), want a usage error", args, c, err)
		}
		if !strings.Contains(err.Error(), "not from inside a council turn") {
			t.Errorf("%v: %v", args, err)
		}
	}
	// Outside a turn, and for commands that only read, bot mode is unchanged.
	t.Setenv("TEKNOIRBOT_TURN", "")
	t.Setenv("TEKNOIRBOT_CLAIM", "")
	p.on("GET", "/fleet/teknoir-demo/robots", 200, `[]`)
	if _, _, err := runCLI(t, botEnv(t, p), "robots"); err != nil {
		t.Errorf("robots outside a turn: %v", err)
	}
}

// The host agent needs its bot: the API base, the teamspace and the name, each required.
func TestCouncilHostAgentNeedsItsBot(t *testing.T) {
	noBotMode(t)
	for _, tc := range []struct {
		api, ns, name, want string
	}{
		{"", "teknoir-demo", "scout", "TEKNOIRBOT_API"},
		{"http://x", "", "scout", "TEKNOIRBOT_NAMESPACE"},
		{"http://x", "teknoir-demo", "", "TEKNOIRBOT_NAME"},
	} {
		t.Setenv(envBotAPI, tc.api)
		t.Setenv(envBotNamespace, tc.ns)
		t.Setenv(envBotName, tc.name)
		e := &cliEnv{}
		_, _, err := runCLIWith(t, e, []*cobra.Command{newCouncilCmd(e)}, "council", "host-agent", "--listen", "127.0.0.1:0")
		if err == nil || !strings.Contains(err.Error(), tc.want) || exitCodeOf(err) != codeUsage {
			t.Errorf("missing %s: %v", tc.want, err)
		}
	}
}
