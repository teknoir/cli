package cmd

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/teknoir/cli/pkg/api"
	"github.com/teknoir/wg-tunnel/pkg/wgclient"
)

// botTurnEnv puts a test inside a council turn and shortens the approval wait.
func botTurnEnv(t *testing.T) {
	t.Helper()
	t.Setenv(envBotTurn, "trn_AAAAAAAAAAAAAAAAAAAAAA")
	t.Setenv(envBotClaim, "clm_BBBBBBBBBBBBBBBBBBBBBB")
	t.Setenv("TNCTL_APPROVAL_WAIT", "1s")
	old := api.ApprovalPollInterval
	api.ApprovalPollInterval = time.Millisecond
	t.Cleanup(func() { api.ApprovalPollInterval = old })
}

// botFleetOf is the bot's fleet client of a fake bot API.
func botFleetOf(p *botAPI) *api.Fleet {
	return api.NewBotFleet(p.srv.URL+"/api/device/bot/v1", "teknoir-demo", p.keyFile)
}

func checkBody(t *testing.T, r rec) api.DeviceCheckRequest {
	t.Helper()
	var req api.DeviceCheckRequest
	if err := json.Unmarshal([]byte(r.Body), &req); err != nil {
		t.Fatalf("request body %q: %v", r.Body, err)
	}
	return req
}

// A device command outside a council turn is refused with exit 2, before any call.
func TestBotDeviceCommandsOutsideATurn(t *testing.T) {
	for _, args := range [][]string{
		{"exec", "scout", "--", "true"},
		{"logs", "scout", "HelmChart/default/notebook"},
		{"wg", "status", "scout"},
		{"config", "wait", "scout", "--for", "applied"},
		{"config", "set", "scout", "Deployment/default/x", "replicas=2", "--wait"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			p := newBotAPI(t)
			botEnv(t, p)
			useDefaultEnv(t, &cliEnv{fleet: defaultEnv.fleet, domainFleet: defaultEnv.domainFleet})
			_, _, err := runRealRoot(t, args...)
			if err == nil || exitCodeOf(err) != codeUsage || !strings.Contains(err.Error(), "device commands run only inside a council turn") {
				t.Errorf("exit %d: %v", exitCodeOf(err), err)
			}
			if n := p.count(); n != 0 {
				t.Errorf("%d requests were sent", n)
			}
		})
	}
}

// Each command: refused with its own text, or let through to the next step.
func TestBotDeviceRefusalMatrix(t *testing.T) {
	refused := map[string]string{
		"login":             `"tnctl login" is not available to a TeknoirBot: it cannot open tunnels or hold device logins.`,
		"ssh":               `"tnctl ssh" is not available to a TeknoirBot: a bot has no terminal: use tnctl exec <device> -- <command>.`,
		"port-forward":      `"tnctl port-forward" is not available to a TeknoirBot: it cannot open tunnels or hold device logins.`,
		"ansible":           `"tnctl ansible" is not available to a TeknoirBot: it cannot open tunnels or hold device logins.`,
		"ansible-playbook":  `"tnctl ansible-playbook" is not available to a TeknoirBot: it cannot open tunnels or hold device logins.`,
		"ansible-inventory": `"tnctl ansible-inventory" is not available to a TeknoirBot: it cannot open tunnels or hold device logins.`,
		"socks-proxy":       `"tnctl socks-proxy" is not available to a TeknoirBot: it cannot open tunnels or hold device logins.`,
		"wg init":           `"tnctl wg" is not available to a TeknoirBot: it cannot open tunnels or hold device logins.`,
		"wg":                `"tnctl wg" is not available to a TeknoirBot: it cannot open tunnels or hold device logins.`,
		"wg-proxy":          "tnctl wg-proxy needs a device grant in bot mode; tnctl starts it itself from a device command",
		"chat":              `"tnctl chat" is not available to a TeknoirBot: a bot does not use the person chat.`,
		"bootstrap":         `"tnctl bootstrap" is not available to a TeknoirBot: it cannot open tunnels or hold device logins.`,
		"add domain":        `"tnctl add domain" is not available to a TeknoirBot: it cannot open tunnels or hold device logins.`,
		"domain":            `"tnctl domain" is not available to a TeknoirBot: it cannot open tunnels or hold device logins.`,
	}
	for path, want := range refused {
		t.Run(path, func(t *testing.T) {
			p := newBotAPI(t)
			botEnv(t, p)
			args := strings.Split(path, " ")
			switch path {
			case "ssh":
				args = append(args, "scout")
			case "port-forward", "bootstrap":
				args = append(args, "scout")
			case "socks-proxy":
				args = append(args, "scout", "1080")
			case "ansible":
				args = append(args, "all", "-m", "ping")
			case "ansible-playbook":
				args = append(args, "site.yml")
			case "wg init":
				args = append(args, "scout")
			case "add domain":
				args = append(args, "x.example")
			case "chat":
				args = append(args, "scout", "hello")
			}
			useDefaultEnv(t, &cliEnv{
				fleet:       func() (*api.Fleet, string, string, error) { return nil, "", "", errors.New("the command ran") },
				domainFleet: func() (*api.Fleet, string, error) { return nil, "", errors.New("the command ran") },
			})
			_, _, err := runRealRoot(t, args...)
			if err == nil || exitCodeOf(err) != codeAuth || !strings.Contains(err.Error(), want) {
				t.Errorf("exit %d: %v", exitCodeOf(err), err)
			}
			if n := p.count(); n != 0 {
				t.Errorf("%d requests were sent", n)
			}
		})
	}
}

// wg-proxy with a grant is a bot's own child: botPreRun lets it through.
func TestBotWGProxyWithAGrantIsNotRefused(t *testing.T) {
	p := newBotAPI(t)
	botEnv(t, p)
	t.Setenv(envBotDeviceGrant, "tbg_x")
	useDefaultEnv(t, &cliEnv{fleet: defaultEnv.fleet, domainFleet: defaultEnv.domainFleet})
	_, _, err := runRealRoot(t, "wg-proxy")
	if err == nil {
		t.Fatal("wg-proxy without its flags ran")
	}
	if strings.Contains(err.Error(), "is not available to a TeknoirBot") || strings.Contains(err.Error(), "needs a device grant") {
		t.Errorf("wg-proxy with a grant was refused: %v", err)
	}
}

// The check's body per verb: exec's line, the logs descriptor and the config-wait descriptor.
func TestDeviceCheckBodyPerVerb(t *testing.T) {
	t.Run("exec", func(t *testing.T) {
		p := newBotAPI(t)
		p.on("POST", "/council/device/check", 200, `{"decision":"allow","grant":{"token":"tbg_a","expiresAt":1,"devices":["vision-station-01"],"root":true}}`)
		p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, execPlatformView(t)))
		e := botEnv(t, p)
		botTurnEnv(t)
		ex := &fakeExec{}
		e.newExec = func(ctx context.Context, _, _, _ string) (deviceExec, error) {
			if deviceGrantFromContext(ctx) != "tbg_a" {
				t.Errorf("the grant is not in the context")
			}
			return ex, nil
		}
		capturePterm(t)
		if _, _, err := runCLI(t, e, "exec", "--root", "vision-station-01", "--", "echo", "100%", "done"); err != nil {
			t.Fatal(err)
		}
		got := p.seen("POST", "/council/device/check")
		if len(got) != 1 {
			t.Fatalf("checks: %d", len(got))
		}
		req := checkBody(t, got[0])
		if req.Verb != "exec" || !req.Root || len(req.Devices) != 1 || req.Devices[0] != "vision-station-01" ||
			req.Command != `echo '100%' done` || req.Seconds != 120 {
			t.Errorf("request %+v", req)
		}
		if req.Turn == "" || req.Claim == "" || req.BotNamespace != "teknoir-demo" {
			t.Errorf("turn, claim or bot: %+v", req)
		}
		if ex.callList()[0] != `echo '100%' done` {
			t.Errorf("the command line %q is not the one the check carried", ex.callList()[0])
		}
	})

	t.Run("logs", func(t *testing.T) {
		p := newBotAPI(t)
		p.on("POST", "/council/device/check", 200, `{"decision":"allow","grant":{"token":"tbg_a","expiresAt":1,"devices":["vision-station-01"],"root":true}}`)
		p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, standardView()))
		e := botEnv(t, p)
		botTurnEnv(t)
		ex := logsExec("", "")
		e.newExec = func(context.Context, string, string, string) (deviceExec, error) { return ex, nil }
		capturePterm(t)
		if _, _, err := runCLI(t, e, "logs", "vision-station-01", "Deployment/default/whoami", "-c", "whoami", "--since", "10m"); err != nil {
			t.Fatal(err)
		}
		got := p.seen("POST", "/council/device/check")
		req := checkBody(t, got[0])
		want := "tnctl logs vision-station-01 Deployment/default/whoami -c whoami --since 10m"
		if req.Verb != "logs" || !req.Root || req.Command != want || req.Seconds != 120 {
			t.Errorf("request %+v, want command %q", req, want)
		}
	})

	t.Run("config-wait", func(t *testing.T) {
		p := newBotAPI(t)
		p.on("POST", "/council/device/check", 200, `{"decision":"allow","grant":{"token":"tbg_a","expiresAt":1,"devices":["scout"],"root":true}}`)
		fl := botFleetOf(p)
		e := botEnv(t, p)
		botTurnEnv(t)
		ex := &fakeExec{}
		e.newExec = func(ctx context.Context, _, _, _ string) (deviceExec, error) {
			if deviceGrantFromContext(ctx) != "tbg_a" {
				t.Error("the grant is not in the context")
			}
			return ex, nil
		}
		w := e.newWaiter(fl, "teknoir.cloud", "teknoir-demo", "scout", waitApplied, 2*time.Minute, io.Discard)
		w.device = "scout"
		if _, err := w.shell(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer w.close(nil)
		got := p.seen("POST", "/council/device/check")
		req := checkBody(t, got[0])
		if req.Verb != "config-wait" || !req.Root || req.Command != "tnctl config scout --wait=applied" || req.Seconds != 120 {
			t.Errorf("request %+v", req)
		}
	})
}

// execPlatformView is the view that resolves vision-station-01.
func execPlatformView(t *testing.T) *api.ConfigTargetView {
	t.Helper()
	v := standardView()
	v.Target.Device = "vision-station-01"
	return v
}

// Every refusal code answers with its exit code and the server's message, word for word.
func TestDeviceRefusalCodes(t *testing.T) {
	cases := []struct {
		code string
		exit int
	}{
		{"turn_closed", codeAuth},
		{"device_access_off", codeAuth},
		{"no_device_access", codeAuth},
		{"bot_computer", codeAuth},
		{"no_exec", codeAuth},
		{"forbidden_path", codeAuth},
		{"unattended", codeAuth},
		{"device_unknown", codeNotFound},
		{"already_running", codeConflict},
		{"too_many_approvals", codeRateLimit},
		{"too_many_grants", codeRateLimit},
		{"declined_recently", codeDeclined},
		{"something_new", codeError},
	}
	for _, c := range cases {
		t.Run(c.code, func(t *testing.T) {
			p := newBotAPI(t)
			p.on("POST", "/council/device/check", 200, `{"decision":"refuse","code":"`+c.code+`","message":"the platform says no"}`)
			ran := false
			err := runDeviceChecked(context.Background(), botFleetOf(p), api.DeviceCheckRequest{Verb: "exec"}, func(string) error {
				ran = true
				return nil
			}, nil)
			if ran {
				t.Error("the command ran after a refusal")
			}
			if err == nil || exitCodeOf(err) != c.exit || !strings.Contains(err.Error(), "the platform says no") {
				t.Errorf("exit %d: %v", exitCodeOf(err), err)
			}
		})
	}
}

func TestDeviceCheckHTTPMapping(t *testing.T) {
	cases := []struct {
		status int
		body   string
		exit   int
		want   string
	}{
		{400, `{"code":"bad_request"}`, codeUsage, "bad_request"},
		{413, `{"code":"too_large"}`, codeUsage, "too_large"},
		{401, `{"code":"unauthorized","message":"key refused"}`, codeAuth, ""},
		{429, `{"code":"too_many_requests"}`, codeRateLimit, ""},
		{503, `{"code":"unavailable"}`, codeError, "not available right now"},
		{404, `{"code":"not_found"}`, codeAuth, "does not give TeknoirBots device access yet"},
	}
	for _, c := range cases {
		t.Run(string(rune('0'+c.status/100))+c.body[:6], func(t *testing.T) {
			p := newBotAPI(t)
			p.on("POST", "/council/device/check", c.status, c.body)
			err := runDeviceChecked(context.Background(), botFleetOf(p), api.DeviceCheckRequest{Verb: "exec"}, func(string) error { return nil }, nil)
			if err == nil || exitCodeOf(err) != c.exit || (c.want != "" && !strings.Contains(err.Error(), c.want)) {
				t.Errorf("exit %d: %v", exitCodeOf(err), err)
			}
		})
	}
}

// The confirm loop: confirm, approved, the identical check again, allow, run, one result.
func TestDeviceConfirmLoopApproved(t *testing.T) {
	p := newBotAPI(t)
	i := 0
	p.onFunc("POST", "/council/device/check", func(rec) (int, string) {
		i++
		if i == 1 {
			return 200, `{"decision":"confirm","class":"change","approval":{"id":"apr_1","kind":"device","state":"pending","live":true,"summary":"Restart k3s"}}`
		}
		return 200, `{"decision":"allow","class":"change","grant":{"token":"tbg_a","expiresAt":1,"devices":["scout"]},"approval":{"id":"apr_1","kind":"device","state":"executing"}}`
	})
	p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","kind":"device","state":"approved","live":true,"summary":"Restart k3s"}`)
	p.on("POST", "/council/approvals/apr_1/result", 204, "")

	botTurnEnv(t)
	tail := &tailWriter{}
	_, _ = tail.Write([]byte("restarted\n"))
	ran := 0
	err := runDeviceChecked(context.Background(), botFleetOf(p), api.DeviceCheckRequest{Verb: "exec", Command: "systemctl restart k3s"}, func(grant string) error {
		ran++
		if grant != "tbg_a" {
			t.Errorf("grant %q", grant)
		}
		return nil
	}, tail)
	if err != nil {
		t.Fatal(err)
	}
	if ran != 1 {
		t.Errorf("ran %d times", ran)
	}
	checks := p.seen("POST", "/council/device/check")
	if len(checks) != 2 {
		t.Fatalf("%d checks", len(checks))
	}
	if checks[0].Body != checks[1].Body {
		t.Errorf("the second check is not identical:\n%s\n%s", checks[0].Body, checks[1].Body)
	}
	results := p.seen("POST", "/council/approvals/apr_1/result")
	if len(results) != 1 {
		t.Fatalf("%d results posted", len(results))
	}
	var res struct {
		Exit   int    `json:"exit"`
		Output string `json:"output"`
	}
	if err := json.Unmarshal([]byte(results[0].Body), &res); err != nil {
		t.Fatal(err)
	}
	if res.Exit != 0 || res.Output != "restarted\n" {
		t.Errorf("result %+v", res)
	}
}

// A still pending approval at the end of the wait: exit 10, the exact text.
func TestDeviceConfirmLoopStillPending(t *testing.T) {
	p := newBotAPI(t)
	p.on("POST", "/council/device/check", 200, `{"decision":"confirm","class":"change","approval":{"id":"apr_1","kind":"device","state":"pending","live":true,"summary":"Restart k3s"}}`)
	p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","kind":"device","state":"pending","live":true,"summary":"Restart k3s"}`)
	botTurnEnv(t)
	t.Setenv("TNCTL_APPROVAL_WAIT", "40ms")
	err := runDeviceChecked(context.Background(), botFleetOf(p), api.DeviceCheckRequest{Verb: "exec"}, func(string) error {
		t.Error("the command ran")
		return nil
	}, nil)
	want := "Waiting for the person's OK (approval apr_1): Restart k3s. Run the same command again to keep waiting."
	if err == nil || exitCodeOf(err) != codeWaiting || err.Error() != want {
		t.Errorf("exit %d: %q", exitCodeOf(err), err)
	}
	if n := len(p.seen("POST", "/council/approvals/apr_1/result")); n != 0 {
		t.Errorf("%d results posted", n)
	}
}

func TestDeviceConfirmLoopFinalStates(t *testing.T) {
	cases := []struct {
		name  string
		state string
		exit  int
		want  string
	}{
		{"denied", "denied", codeDeclined, "said no"},
		{"expired", "expired", codeDeclined, "expired"},
		{"executing", "executing", codeConflict, "already running"},
		{"done", "done", codeDeclined, "already ran"},
		{"failed", "failed", codeDeclined, "already ran"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newBotAPI(t)
			p.on("POST", "/council/device/check", 200, `{"decision":"confirm","class":"change","approval":{"id":"apr_1","kind":"device","state":"pending","live":true,"summary":"Restart k3s"}}`)
			p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","kind":"device","state":"`+c.state+`","live":true,"summary":"Restart k3s"}`)
			botTurnEnv(t)
			err := runDeviceChecked(context.Background(), botFleetOf(p), api.DeviceCheckRequest{Verb: "exec"}, func(string) error {
				t.Error("the command ran")
				return nil
			}, nil)
			if err == nil || exitCodeOf(err) != c.exit || !strings.Contains(err.Error(), c.want) {
				t.Errorf("exit %d: %v", exitCodeOf(err), err)
			}
		})
	}
}

// A command's own 6, 8, 9, 10 or 11 becomes exit 1, with the note.
func TestDeviceRunReservedExit(t *testing.T) {
	for _, code := range []int{6, 8, 9, 10, 11} {
		p := newBotAPI(t)
		p.on("POST", "/council/device/check", 200, `{"decision":"allow","grant":{"token":"tbg_a","expiresAt":1,"devices":["scout"]}}`)
		err := runDeviceChecked(context.Background(), botFleetOf(p), api.DeviceCheckRequest{Verb: "exec"}, func(string) error {
			return &exitError{code: code}
		}, nil)
		if err == nil || exitCodeOf(err) != codeError || !strings.Contains(err.Error(), "the command itself exited "+numStr(code)) {
			t.Errorf("remote %d: exit %d: %v", code, exitCodeOf(err), err)
		}
	}
	// Any other exit stays the command's.
	p := newBotAPI(t)
	p.on("POST", "/council/device/check", 200, `{"decision":"allow","grant":{"token":"tbg_a","expiresAt":1,"devices":["scout"]}}`)
	err := runDeviceChecked(context.Background(), botFleetOf(p), api.DeviceCheckRequest{Verb: "exec"}, func(string) error {
		return &exitError{code: 3}
	}, nil)
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != 3 {
		t.Errorf("remote 3: %v", err)
	}
}

func numStr(n int) string { b, _ := json.Marshal(n); return string(b) }

// exec in bot mode: the timeout limits, and the check before the command.
func TestBotExecTimeoutLimits(t *testing.T) {
	p := newBotAPI(t)
	e := botEnv(t, p)
	botTurnEnv(t)
	capturePterm(t)
	if _, _, err := runCLI(t, e, "exec", "scout", "--timeout", "11m", "--", "true"); err == nil || exitCodeOf(err) != codeUsage {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
	if n := p.count(); n != 0 {
		t.Errorf("%d requests were sent", n)
	}
}

// logs -f needs --for in bot mode; --for is at most 2m.
func TestBotLogsFollowNeedsFor(t *testing.T) {
	p := newBotAPI(t)
	e := botEnv(t, p)
	botTurnEnv(t)
	capturePterm(t)
	_, _, err := runCLI(t, e, "logs", "scout", "Deployment/default/x", "-f")
	if err == nil || exitCodeOf(err) != codeUsage || !strings.Contains(err.Error(), "follow with --for 1m, or read --tail N") {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
	if _, _, err := runCLI(t, e, "logs", "scout", "Deployment/default/x", "-f", "--for", "5m"); err == nil || exitCodeOf(err) != codeUsage {
		t.Errorf("--for 5m: exit %d: %v", exitCodeOf(err), err)
	}
	if n := p.count(); n != 0 {
		t.Errorf("%d requests were sent", n)
	}
}

// The bot's ssh session: only the public key and the agent go in the temporary directory, and the
// ssh argument list has IdentityAgent, IdentitiesOnly and the public key, and no ControlMaster.
func TestOpenBotWGSSH(t *testing.T) {
	key := newBotTestKey(t)
	p := newBotAPI(t)
	p.on("POST", "/fleet/teknoir-demo/devices/scout/ssh-sign", 200, `{"signature":"`+base64.StdEncoding.EncodeToString(signBlob(t, key, []byte("x"), "rsa-sha2-256"))+`"}`)
	login := &api.BotDeviceLogin{Name: "scout", Namespace: "teknoir-demo", Username: "tn", PublicSSHKey: publicKeyLine(key), Password: "root-pass"}
	sess, bot, err := openBotWGSSH("teknoir.cloud", "teknoir-demo", "scout", login, botFleetOf(p), "tbg_a")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	defer bot.Close()

	entries, err := os.ReadDir(sess.tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	want := []string{"agent", "scout.pub"}
	if strings.Join(sortStrings(names), ",") != strings.Join(want, ",") {
		t.Errorf("temporary directory holds %v, want %v", names, want)
	}
	pub, err := os.ReadFile(filepath.Join(sess.tmpDir, "scout.pub"))
	if err != nil {
		t.Fatal(err)
	}
	if string(pub) != publicKeyLine(key)+"\n" {
		t.Errorf("public key file %q", pub)
	}

	args := sess.baseArgs
	joined := strings.Join(args, " ")
	for _, frag := range []string{"-o IdentityAgent=" + bot.socket, "-o IdentitiesOnly=yes", "-i " + filepath.Join(sess.tmpDir, "scout.pub")} {
		if !strings.Contains(joined, frag) {
			t.Errorf("ssh args do not carry %q: %v", frag, args)
		}
	}
	for _, bad := range []string{"ControlMaster=auto", "ControlPersist", ".pub.tmp", "id "} {
		if strings.Contains(joined, bad) {
			t.Errorf("ssh args carry %q: %v", bad, args)
		}
	}
	// The user's own ssh config must not reach the device: no master or socket, no forwards, no
	// local command, and never the user's agent (contract 5.4's isolation).
	for _, want := range []string{"-o ControlMaster=no", "-o ControlPath=none", "-o ClearAllForwardings=yes", "-o PermitLocalCommand=no", "-o ForwardAgent=no"} {
		if !strings.Contains(joined, want) {
			t.Errorf("ssh args lack %q: %v", want, args)
		}
	}
	if sess.password != "root-pass" {
		t.Errorf("password %q", sess.password)
	}

	// The grant is in ssh's environment only, and SSH_AUTH_SOCK and the act report are not.
	cmd := botSSHCommand(context.Background(), args, "tbg_a")
	env := strings.Join(cmd.Env, "\n")
	if !strings.Contains(env, envBotDeviceGrant+"=tbg_a") {
		t.Error("the grant is not in ssh's environment")
	}
	for _, none := range []string{"SSH_AUTH_SOCK=", envActReport + "="} {
		if strings.Contains(env, none) {
			t.Errorf("ssh's environment carries %s", none)
		}
	}
}

// The agent signs through the platform: a real user auth payload comes back signed, and a refusal
// from the platform is remembered for the parent.
func TestBotAgentSignsThroughThePlatform(t *testing.T) {
	key := newBotTestKey(t)
	p := newBotAPI(t)
	var gotBody map[string]string
	p.onFunc("POST", "/fleet/teknoir-demo/devices/scout/ssh-sign", func(r rec) (int, string) {
		_ = json.Unmarshal([]byte(r.Body), &gotBody)
		data, _ := base64.StdEncoding.DecodeString(gotBody["data"])
		return 200, `{"signature":"` + base64.StdEncoding.EncodeToString(signBlob(t, key, data, gotBody["alg"])) + `"}`
	})
	login := &api.BotDeviceLogin{Name: "scout", Namespace: "teknoir-demo", Username: "tn", PublicSSHKey: publicKeyLine(key)}
	sess, bot, err := openBotWGSSH("teknoir.cloud", "teknoir-demo", "scout", login, botFleetOf(p), "tbg_a")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	defer bot.Close()

	conn, err := net.Dial("unix", bot.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	client := agent.NewClient(conn)
	payload := userauthPayload("tn", key.PublicKey().Marshal(), "rsa-sha2-256")
	sig, err := client.SignWithFlags(key.PublicKey(), payload, agent.SignatureFlagRsaSha256)
	if err != nil {
		t.Fatal(err)
	}
	if sig.Format != "rsa-sha2-256" || len(sig.Blob) == 0 {
		t.Errorf("signature %+v", sig)
	}
	if gotBody["alg"] != "rsa-sha2-256" || gotBody["data"] != base64.StdEncoding.EncodeToString(payload) {
		t.Errorf("the platform got %+v", gotBody)
	}

	// The platform refuses: the agent records it for the parent.
	p.on("POST", "/fleet/teknoir-demo/devices/scout/ssh-sign", 403, `{"code":"grant_invalid","message":"the grant is gone"}`)
	if _, err := client.SignWithFlags(key.PublicKey(), payload, agent.SignatureFlagRsaSha256); err == nil {
		t.Fatal("the agent signed after a refusal")
	}
	status, code, _, ok := bot.refusal()
	if !ok || status != 403 || code != "grant_invalid" {
		t.Errorf("recorded %d %q %v", status, code, ok)
	}
}

// A failed ssh (255) is mapped from the wg-proxy status file first, then the agent's refusal.
func TestBotSSHFailureMapping(t *testing.T) {
	dir := t.TempDir()
	statusPath := filepath.Join(dir, "wg-status.json")
	ex := &wgExec{sess: &wgSSHSession{device: "scout"}, bot: &botSSH{statusPath: statusPath}}
	if got := sshFailedBot(ex); got != nil {
		t.Errorf("no side channel, but %v", got)
	}

	writeStatusFile(statusPath, 403, "device_tunnels_off")
	err := sshFailedBot(ex)
	if err == nil || exitCodeOf(err) != codeAuth || !strings.Contains(err.Error(), "device tunnels for TeknoirBots are off") {
		t.Errorf("status file: exit %d: %v", exitCodeOf(err), err)
	}
	writeStatusFile(statusPath, 429, "rate_limited")
	if err := sshFailedBot(ex); err == nil || exitCodeOf(err) != codeRateLimit {
		t.Errorf("status file 429: exit %d: %v", exitCodeOf(err), err)
	}

	// Without a status file the agent's last refusal is used.
	_ = os.Remove(statusPath)
	ex.bot.status, ex.bot.code, ex.bot.hadRefusal = 403, "bot_access", true
	if err := sshFailedBot(ex); err == nil || exitCodeOf(err) != codeAuth || !strings.Contains(err.Error(), "not at Act as me") {
		t.Errorf("agent refusal: exit %d: %v", exitCodeOf(err), err)
	}
}

// The status file is written with O_NOFOLLOW: a planted symlink is neither followed nor replaced.
func TestStatusFileDoesNotFollowASymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "wg-status.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	writeStatusFile(link, 403, "bot_access")
	b, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "untouched" {
		t.Errorf("the symlink was followed: %q", b)
	}
	fi, err := os.Lstat(link)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the symlink was replaced: %v %v", fi, err)
	}
}

// A fresh status file is mode 0600.
func TestStatusFileMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wg-status.json")
	writeStatusFile(path, 503, "unavailable")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	status, code, ok := readStatusFile(path)
	if !ok || status != 503 || code != "unavailable" {
		t.Errorf("read %d %q %v", status, code, ok)
	}
}

// The bot credential asks for a ticket on every create and renew, with the same device, service
// and key; a definitive refusal is a hub denial, everything else a plain error.
func TestBotCredential(t *testing.T) {
	p := newBotAPI(t)
	p.on("POST", "/fleet/teknoir-demo/devices/scout/tunnel-ticket", 200, `{"ticket":"tbh_1","expiresAt":"2026-12-03T10:01:00Z"}`)
	fl := botFleetOf(p)
	c := newBotWGCredential(fl, "tbg_a", "scout", "ssh")
	for i := 0; i < 2; i++ {
		tok, err := c.credential(context.Background(), "m3Ul=")
		if err != nil || tok != "tbh_1" {
			t.Fatalf("call %d: %q %v", i, tok, err)
		}
	}
	tickets := p.seen("POST", "/fleet/teknoir-demo/devices/scout/tunnel-ticket")
	if len(tickets) != 2 {
		t.Fatalf("%d ticket calls", len(tickets))
	}
	for _, tk := range tickets {
		if !strings.Contains(tk.Body, `"service":"ssh"`) || !strings.Contains(tk.Body, `"wgPublicKey":"m3Ul="`) {
			t.Errorf("ticket body %s", tk.Body)
		}
	}

	// A definitive refusal: a wgclient denial, with the Backstage code remembered.
	p.on("POST", "/fleet/teknoir-demo/devices/scout/tunnel-ticket", 403, `{"code":"device_tunnels_off","message":"off"}`)
	_, err := c.credential(context.Background(), "m3Ul=")
	var he *wgclient.Error
	if !errors.As(err, &he) || !he.Denial() || he.Status != 403 || he.Reason != "bot_access" {
		t.Fatalf("definitive refusal: %v", err)
	}
	if st, code, _ := c.last(); st != 403 || code != "device_tunnels_off" {
		t.Errorf("remembered %d %q", st, code)
	}
	if !strings.Contains(err.Error(), "device tunnels for TeknoirBots are off") {
		t.Errorf("text %q", err)
	}

	// A transient answer: a plain error, which renewal retries.
	p.on("POST", "/fleet/teknoir-demo/devices/scout/tunnel-ticket", 503, `{"code":"device_tunnels_unavailable"}`)
	_, err = c.credential(context.Background(), "m3Ul=")
	if errors.As(err, &he) {
		t.Errorf("a 503 became a hub denial: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "not available right now") {
		t.Errorf("transient error %v", err)
	}
}

// The hub's choices map to tnctl's exits (contract 5.3).
func TestBotHubRefusalMapping(t *testing.T) {
	cases := []struct {
		status int
		code   string
		exit   int
		want   string
	}{
		{404, "bot_clients_off", codeAuth, "device tunnels for TeknoirBots are off"},
		{401, "ticket_invalid", codeAuth, "ticket was not accepted"},
		{403, "bot_access", codeAuth, "not at Act as me"},
		{429, "rate_limited", codeRateLimit, "too many bot tunnels"},
	}
	for _, c := range cases {
		err := deviceRefusal(c.status, c.code, "", "teknoir-demo", "scout")
		if err == nil || exitCodeOf(err) != c.exit || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%d %s: exit %d: %v", c.status, c.code, exitCodeOf(err), err)
		}
	}
}

// A bot's config wait asks for a grant through the check and fails with the check's message at a
// refusal.
func TestBotConfigWaitCheckRefusal(t *testing.T) {
	p := newBotAPI(t)
	p.on("POST", "/council/device/check", 200, `{"decision":"refuse","code":"no_device_access","message":"Act as me is off for this bot: give the person the exact command to run."}`)
	e := botEnv(t, p)
	botTurnEnv(t)
	w := e.newWaiter(botFleetOf(p), "teknoir.cloud", "teknoir-demo", "scout", waitApplied, 2*time.Minute, io.Discard)
	w.device = "scout"
	e.newExec = func(context.Context, string, string, string) (deviceExec, error) { return &fakeExec{}, nil }
	_, err := w.shell(context.Background())
	if err == nil || exitCodeOf(err) != codeAuth || !strings.Contains(err.Error(), "Act as me is off for this bot") {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
}

// A command's output is kept for an approved run's result, at most the last 16 KiB.
func TestTailWriter(t *testing.T) {
	tw := &tailWriter{}
	big := strings.Repeat("a", 20<<10)
	_, _ = tw.Write([]byte(big))
	if len(tw.String()) != 16<<10 {
		t.Errorf("kept %d bytes", len(tw.String()))
	}
	_, _ = tw.Write([]byte("tail"))
	if !strings.HasSuffix(tw.String(), "tail") {
		t.Error("the last write did not survive")
	}
}

// The act report is written after each check answer, and is not a child's business.
func TestActReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report.json")
	t.Setenv(envActReport, path)
	p := newBotAPI(t)
	p.on("POST", "/council/device/check", 200, `{"decision":"allow","class":"read","grant":{"token":"tbg_a","expiresAt":1,"devices":["scout"]}}`)
	if err := runDeviceChecked(context.Background(), botFleetOf(p), api.DeviceCheckRequest{Verb: "exec"}, func(string) error { return nil }, nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rep map[string]any
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	if rep["v"] != float64(1) || rep["verb"] != "exec" || rep["decision"] != "allow" || rep["class"] != "read" || rep["approval"] != nil {
		t.Errorf("report %s", b)
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
}

// sweep removes old device temporary directories of this user, and nothing else.
func TestSweepBotTmpDirs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	old := filepath.Join(dir, "tnctl-wg-old")
	young := filepath.Join(dir, "tnctl-wg-young")
	other := filepath.Join(dir, "other")
	for _, d := range []string{old, young, other} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-30 * time.Minute)
	_ = os.Chtimes(old, past, past)
	_ = os.Chtimes(other, past, past)
	sweepBotTmpDirs()
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("the old directory was not removed")
	}
	for _, d := range []string{young, other} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s was removed", d)
		}
	}
}

// --- helpers ---

// newBotTestKey is an RSA key a device would have.
func newBotTestKey(t *testing.T) *botTestKey {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ssh.NewPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return &botTestKey{priv: priv, pub: pub}
}

type botTestKey struct {
	priv *rsa.PrivateKey
	pub  ssh.PublicKey
}

func (k *botTestKey) PublicKey() ssh.PublicKey { return k.pub }

// publicKeyLine is the authorized_keys line of the key, without a comment.
func publicKeyLine(k *botTestKey) string {
	return strings.TrimSuffix(string(ssh.MarshalAuthorizedKey(k.pub)), "\n")
}

// sshString is an SSH string: a uint32 length and the bytes.
func sshString(s []byte) []byte {
	out := make([]byte, 4, 4+len(s))
	binary.BigEndian.PutUint32(out, uint32(len(s)))
	return append(out, s...)
}

// userauthPayload is the OpenSSH payload the agent must sign: the same bytes sign_and_send_pubkey
// builds (contract 3.2).
func userauthPayload(user string, keyBlob []byte, alg string) []byte {
	var b []byte
	b = append(b, sshString(make([]byte, 32))...) // session id
	b = append(b, 50)                             // SSH_MSG_USERAUTH_REQUEST
	b = append(b, sshString([]byte(user))...)
	b = append(b, sshString([]byte("ssh-connection"))...)
	b = append(b, sshString([]byte("publickey"))...)
	b = append(b, 1) // TRUE
	b = append(b, sshString([]byte(alg))...)
	b = append(b, sshString(keyBlob)...)
	return b
}

// signBlob is the platform's answer: string alg || string sig, base64 encoded by the caller.
func signBlob(t *testing.T, k *botTestKey, data []byte, alg string) []byte {
	t.Helper()
	var digest []byte
	var hash crypto.Hash
	switch alg {
	case "rsa-sha2-256":
		h := sha256.Sum256(data)
		digest, hash = h[:], crypto.SHA256
	case "rsa-sha2-512":
		h := sha512.Sum512(data)
		digest, hash = h[:], crypto.SHA512
	default:
		t.Fatalf("unsupported alg %q", alg)
	}
	sig, err := rsa.SignPKCS1v15(rand.Reader, k.priv, hash, digest)
	if err != nil {
		t.Fatal(err)
	}
	out := sshString([]byte(alg))
	return append(out, sshString(sig)...)
}

func sortStrings(in []string) []string {
	out := append([]string{}, in...)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// The wg-proxy child of a bot's ssh: the ticket is minted for the grant, the session asks for the
// ssh service with port 0 and no direct path, and a refusal is written for the parent.
func TestBotWGProxy(t *testing.T) {
	p := newBotAPI(t)
	p.on("POST", "/fleet/teknoir-demo/devices/scout/tunnel-ticket", 403, `{"code":"device_tunnels_off","message":"off"}`)
	t.Setenv(envBotAPI, p.srv.URL+"/api/device/bot/v1")
	t.Setenv(envBotKeyFile, p.keyFile)
	t.Setenv(envBotNamespace, "teknoir-demo")
	t.Setenv(envBotDomain, "teknoir.cloud")
	t.Setenv(envBotDeviceGrant, "tbg_a")
	t.Setenv(envWGHub, p.srv.URL)
	dir := t.TempDir()
	statusPath := filepath.Join(dir, "wg-status.json")
	o := wgProxyOptions{
		domain: "teknoir.cloud", namespace: "teknoir-demo", device: "scout", port: 22,
		knownHostsFile: filepath.Join(dir, "known_hosts"), hubURL: p.srv.URL,
		bot: true, service: "ssh", statusFile: statusPath,
		onFail: func(err error) {
			if st, code, _, ok := refusalOf(err); ok {
				writeStatusFile(statusPath, st, code)
			}
		},
	}
	var stdout, stderr bytes.Buffer
	code := runWGProxy(context.Background(), o, newBotWGCredential(botFleetOf(p), "tbg_a", "scout", "ssh").credential, nil, strings.NewReader(""), &stdout, &stderr)
	if code != 1 {
		t.Errorf("exit code %d", code)
	}
	if !strings.Contains(stderr.String(), "device tunnels for TeknoirBots are off") {
		t.Errorf("stderr %q", stderr.String())
	}
	status, codeStr, ok := readStatusFile(statusPath)
	if !ok || status != 403 || codeStr != "device_tunnels_off" {
		t.Errorf("status file %d %q %v", status, codeStr, ok)
	}
	tickets := p.seen("POST", "/fleet/teknoir-demo/devices/scout/tunnel-ticket")
	if len(tickets) != 1 || !strings.Contains(tickets[0].Body, `"service":"ssh"`) {
		t.Errorf("tickets %+v", tickets)
	}
}
