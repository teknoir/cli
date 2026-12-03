package cmd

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/teknoir/cli/pkg/api"
	wgapi "github.com/teknoir/wg-tunnel/pkg/api"
	"github.com/teknoir/wg-tunnel/pkg/wgclient"
)

// The C3 review fixes (stage 3b): each test fails on the code before its fix.

// fakeSSHScript puts a shell script named ssh first on PATH.
func fakeSSHScript(t *testing.T, script string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// refuseSSH is a fake ssh whose wg-proxy child wrote {403, grant_invalid} to the run's status file
// and then gave up, as ssh does with a ProxyCommand that fails.
const refuseSSH = `for d in "${TMPDIR:-/tmp}"/tnctl-wg-*; do
  [ -d "$d" ] || continue
  printf '%s' '{"status":403,"code":"grant_invalid"}' > "$d/wg-status.json"
done
exit 255
`

// botDeviceEnv is a bot in a council turn whose device commands reach the real device shell driven
// by a fake ssh: the check allows, the robot resolves, and the login is handed out.
func botDeviceEnv(t *testing.T, p *botAPI, extra func(t *testing.T, e *cliEnv)) *cliEnv {
	t.Helper()
	key := newBotTestKey(t)
	p.on("POST", "/fleet/teknoir-demo/devices/login", 200,
		`{"devices":[{"name":"vision-station-01","namespace":"teknoir-demo","username":"tn","publicSshKey":"`+publicKeyLine(key)+`"}]}`)
	e := botEnv(t, p)
	botTurnEnv(t)
	e.newExec = newDeviceExec
	if extra != nil {
		extra(t, e)
	}
	return e
}

// allowCheck answers every device check with an allow and this grant.
func allowCheck(p *botAPI) {
	p.on("POST", "/council/device/check", 200,
		`{"decision":"allow","class":"read","grant":{"token":"tbg_a","expiresAt":1,"devices":["vision-station-01"],"root":true}}`)
}

// ---------- 1. exec's --timeout bounds the command only ----------

// A confirm that outlasts --timeout still gets its whole approval wait: a late approval is not
// consumed and killed by the command's own timeout.
func TestExecWaitTimeout(t *testing.T) {
	p := newBotAPI(t)
	allowCheck(p)
	p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, execPlatformView(t)))
	p.onFunc("POST", "/council/device/check", func(rec) (int, string) {
		return 200, `{"decision":"confirm","class":"change","approval":{"id":"apr_1","kind":"device","state":"pending","live":true,"summary":"Restart k3s"}}`
	})
	p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","kind":"device","state":"pending","live":true,"summary":"Restart k3s"}`)
	e := botDeviceEnv(t, p, nil)
	t.Setenv("TNCTL_APPROVAL_WAIT", "3s")
	fakeSSHScript(t, "exit 0\n")
	capturePterm(t)

	start := time.Now()
	_, _, err := runCLI(t, e, "exec", "--timeout", "1s", "vision-station-01", "--", "true")
	elapsed := time.Since(start)
	want := "Waiting for the person's OK (approval apr_1): Restart k3s. Run the same command again to keep waiting."
	if err == nil || exitCodeOf(err) != codeWaiting || err.Error() != want {
		t.Fatalf("exit %d: %v", exitCodeOf(err), err)
	}
	if elapsed < 2900*time.Millisecond {
		t.Errorf("the approval wait was cut short after %s", elapsed)
	}
}

// An approval that arrives after --timeout has passed leaves the command its full --timeout.
func TestExecTimeoutAfterWait(t *testing.T) {
	p := newBotAPI(t)
	allowCheck(p)
	p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, execPlatformView(t)))
	calls := 0
	p.onFunc("POST", "/council/device/check", func(rec) (int, string) {
		calls++
		if calls == 1 {
			return 200, `{"decision":"confirm","class":"change","approval":{"id":"apr_1","kind":"device","state":"pending","live":true,"summary":"Restart k3s"}}`
		}
		return 200, `{"decision":"allow","class":"change","grant":{"token":"tbg_a","expiresAt":1,"devices":["vision-station-01"],"root":true},"approval":{"id":"apr_1","kind":"device","state":"executing"}}`
	})
	p.on("POST", "/council/approvals/apr_1/result", 204, "")
	p.onFunc("GET", "/council/approvals/apr_1", func(rec) (int, string) {
		// The person decides after 2 s, well past the 1 s --timeout.
		time.Sleep(2 * time.Second)
		return 200, `{"id":"apr_1","kind":"device","state":"approved","live":true,"summary":"Restart k3s"}`
	})
	e := botDeviceEnv(t, p, func(t *testing.T, e *cliEnv) {
		// The shell itself is the test's: the command must get its full --timeout, and 400 ms of it
		// would be killed by a timeout that had started with the wait.
		e.newExec = func(context.Context, string, string, string) (deviceExec, error) {
			return execFunc(func(ctx context.Context, _ string, _ io.Reader, _, _ io.Writer) (int, error) {
				select {
				case <-time.After(400 * time.Millisecond):
					return 0, nil
				case <-ctx.Done():
					return -1, ctx.Err()
				}
			}), nil
		}
	})
	t.Setenv("TNCTL_APPROVAL_WAIT", "5s")
	capturePterm(t)

	if _, _, err := runCLI(t, e, "exec", "--timeout", "1s", "vision-station-01", "--", "true"); err != nil {
		t.Fatalf("the approved command was killed by --timeout: %v", err)
	}
	results := p.seen("POST", "/council/approvals/apr_1/result")
	if len(results) != 1 || !strings.Contains(results[0].Body, `"exit":0`) {
		t.Errorf("results %+v", results)
	}
}

// ---------- 2. config --wait keeps the check's exit code ----------

// A device check's refusal, pending approval or decline is the config wait's own answer, with its
// exit code and its exact text, not "cannot check the robot" at exit 1.
func TestWaitCheckAnswer(t *testing.T) {
	cases := []struct {
		name string
		body string
		exit int
		want string
	}{
		{"deny", `{"decision":"refuse","code":"no_exec","message":"the bot's creator may not run commands on this device"}`, codeAuth,
			"the bot's creator may not run commands on this device"},
		{"pend", `{"decision":"confirm","class":"change","approval":{"id":"apr_1","kind":"device","state":"pending","live":true,"summary":"Restart k3s"}}`, codeWaiting,
			"Waiting for the person's OK (approval apr_1): Restart k3s. Run the same command again to keep waiting."},
		{"no", `{"decision":"confirm","class":"change","approval":{"id":"apr_2","kind":"device","state":"pending","live":true,"summary":"Restart k3s"}}`, codeDeclined,
			"said no"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newBotAPI(t)
			v := viewAt("r2", "active", "")
			p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, v))
			p.on("GET", "/fleet/teknoir-demo/config/vision-station-01/resource", 200, jsonOf(t, notebookDetail(nil)))
			p.on("POST", "/council/device/check", 200, c.body)
			p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","kind":"device","state":"pending","live":true,"summary":"Restart k3s"}`)
			p.on("GET", "/council/approvals/apr_2", 200, `{"id":"apr_2","kind":"device","state":"denied","live":true,"summary":"Restart k3s"}`)
			e := botDeviceEnv(t, p, nil)
			t.Setenv("TNCTL_APPROVAL_WAIT", "40ms")
			fakeSSHScript(t, "exit 0\n")
			capturePterm(t)

			_, _, err := runCLI(t, e, "config", "wait", "vision-station-01", "--for", "applied")
			if err == nil || exitCodeOf(err) != c.exit || !strings.Contains(err.Error(), c.want) {
				t.Errorf("exit %d: %v", exitCodeOf(err), err)
			}
			if strings.Contains(err.Error(), "cannot check the robot") {
				t.Errorf("the check's answer was wrapped: %v", err)
			}
		})
	}
}

// ---------- 3. the ssh side channel is read on the root paths ----------

// exec --root, logs (its resolve probe) and a config wait get the refusal behind ssh's 255 from
// the status file, at the code's exit, not "cannot reach" at exit 1.
func TestSSHRefusal(t *testing.T) {
	t.Run("root", func(t *testing.T) {
		p := newBotAPI(t)
		allowCheck(p)
		p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, execPlatformView(t)))
		e := botDeviceEnv(t, p, nil)
		fakeSSHScript(t, refuseSSH)
		capturePterm(t)
		_, _, err := runCLI(t, e, "exec", "--root", "--timeout", "2m", "vision-station-01", "--", "true")
		if err == nil || exitCodeOf(err) != codeAuth || !strings.Contains(err.Error(), "the device grant is no longer valid") {
			t.Errorf("exit %d: %v", exitCodeOf(err), err)
		}
	})
	t.Run("logs", func(t *testing.T) {
		p := newBotAPI(t)
		allowCheck(p)
		p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, standardView()))
		e := botDeviceEnv(t, p, nil)
		fakeSSHScript(t, refuseSSH)
		capturePterm(t)
		_, _, err := runCLI(t, e, "logs", "vision-station-01", "Deployment/default/whoami")
		if err == nil || exitCodeOf(err) != codeAuth || !strings.Contains(err.Error(), "the device grant is no longer valid") {
			t.Errorf("exit %d: %v", exitCodeOf(err), err)
		}
	})
	t.Run("wait", func(t *testing.T) {
		p := newBotAPI(t)
		allowCheck(p)
		p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, viewAt("r2", "active", "")))
		p.on("GET", "/fleet/teknoir-demo/config/vision-station-01/resource", 200, jsonOf(t, notebookDetail(nil)))
		e := botDeviceEnv(t, p, nil)
		fakeSSHScript(t, refuseSSH)
		capturePterm(t)
		_, _, err := runCLI(t, e, "config", "wait", "vision-station-01", "--for", "applied", "--timeout", "5s")
		if err == nil || exitCodeOf(err) != codeAuth || !strings.Contains(err.Error(), "the device grant is no longer valid") {
			t.Errorf("exit %d: %v", exitCodeOf(err), err)
		}
	})
}

// A refusal that arrives as a 429 from the ticket route maps to exit 9 on the ssh path too.
func TestSSHRefusal429(t *testing.T) {
	p := newBotAPI(t)
	allowCheck(p)
	p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, execPlatformView(t)))
	p.on("POST", "/fleet/teknoir-demo/devices/login", 200, `{"devices":[]}`)
	e := botDeviceEnv(t, p, nil)
	fakeSSHScript(t, `for d in "${TMPDIR:-/tmp}"/tnctl-wg-*; do
  [ -d "$d" ] || continue
  printf '%s' '{"status":429,"code":"rate_limited"}' > "$d/wg-status.json"
done
exit 255
`)
	capturePterm(t)
	_, _, err := runCLI(t, e, "exec", "--timeout", "1m", "vision-station-01", "--", "true")
	if err == nil || exitCodeOf(err) != codeRateLimit {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
}

// Neither a status file nor the agent's last refusal from an earlier run answers for the next one.
func TestSSHForgets(t *testing.T) {
	dir := t.TempDir()
	statusPath := filepath.Join(dir, "wg-status.json")
	writeStatusFile(statusPath, 403, "grant_invalid")
	w := &wgExec{sess: &wgSSHSession{device: "vision-station-01", baseArgs: []string{"-o", "BatchMode=yes", "tn@vision-station-01"}},
		bot: &botSSH{statusPath: statusPath, status: 403, code: "grant_invalid", hadRefusal: true}}
	fakeSSHScript(t, "exit 0\n")

	if _, err := w.capture(context.Background(), w.command(context.Background(), "true", false)); err != nil {
		t.Fatalf("a successful ssh run failed on an old refusal: %v", err)
	}
	if _, err := os.Stat(statusPath); !os.IsNotExist(err) {
		t.Error("the earlier run's status file is still there")
	}
	if _, _, _, ok := w.bot.refusal(); ok {
		t.Error("the agent's earlier refusal is still remembered")
	}
}

// ---------- 4. a context kill is not an exit status ----------

// logs -f --for that ends at --for after a line came is a successful follow, not exit -1. (A
// follow that ends at --for with nothing printed is exit 1: see TestBotLogsForNoOutput.)
func TestLogsForEnds(t *testing.T) {
	p := newBotAPI(t)
	allowCheck(p)
	p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, standardView()))
	e := botDeviceEnv(t, p, nil)
	fakeSSHScript(t, "echo 'a line from the pod'\nsleep 5\n")
	capturePterm(t)
	out, _, err := runCLI(t, e, "logs", "vision-station-01", "Deployment/default/whoami", "-f", "--for", "100ms")
	if err != nil {
		t.Errorf("a follow stopped by --for failed: %v", err)
	}
	if !strings.Contains(out, "a line from the pod") {
		t.Errorf("stdout %q", out)
	}
}

// exec whose command runs past --timeout is exit 4 with its own text, never -1.
func TestExecTimeout4(t *testing.T) {
	p := newBotAPI(t)
	allowCheck(p)
	p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, execPlatformView(t)))
	e := botDeviceEnv(t, p, nil)
	fakeSSHScript(t, "sleep 5\n")
	capturePterm(t)
	_, _, err := runCLI(t, e, "exec", "--timeout", "1s", "vision-station-01", "--", "sleep", "9")
	if err == nil || exitCodeOf(err) != codeTimeout || !strings.Contains(err.Error(), "the command ran past --timeout 1s") {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
}

// An approved command killed by --timeout posts 124, never -1.
func TestApprovalResultPosts124OnTimeout(t *testing.T) {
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
	err := runDeviceChecked(context.Background(), botFleetOf(p), api.DeviceCheckRequest{Verb: "exec"}, func(string) error {
		return timedOut(time.Minute)
	}, nil)
	if err == nil || exitCodeOf(err) != codeTimeout {
		t.Fatalf("exit %d: %v", exitCodeOf(err), err)
	}
	results := p.seen("POST", "/council/approvals/apr_1/result")
	if len(results) != 1 || !strings.Contains(results[0].Body, `"exit":124`) {
		t.Errorf("results %+v", results)
	}
}

// ---------- 5. deviceRefusal: known codes before the status ----------

func TestDeviceRefusalCodesWinOverTheStatus(t *testing.T) {
	cases := []struct {
		name   string
		status int
		code   string
		exit   int
		want   string
	}{
		{"bot_clients_off", 404, "bot_clients_off", codeAuth, "device tunnels for TeknoirBots are off on this platform"},
		{"device_tunnels_off", 403, "device_tunnels_off", codeAuth, "device tunnels for TeknoirBots are off on this platform"},
		{"device_tunnels_unavailable", 503, "device_tunnels_unavailable", codeError, "device tunnels are not available right now"},
		{"ticket_invalid", 401, "ticket_invalid", codeAuth, "ticket was not accepted"},
		{"bot_access", 403, "bot_access", codeAuth, "this bot is not at Act as me"},
		{"forbidden", 403, wgapi.ReasonForbidden, codeAuth, "you need edit/admin access to teamspace teknoir-demo"},
		{"posture", 403, wgapi.ReasonPosture, codeAuth, "this tnctl version is not accepted by the hub"},
		{"session_limit", 429, wgapi.ReasonSessionLimit, codeRateLimit, "too many bot tunnels"},
		{"rate_limited", 429, wgapi.ReasonRateLimited, codeRateLimit, "too many bot tunnels"},
		{"grant_invalid", 403, "grant_invalid", codeAuth, "the device grant is no longer valid"},
		{"grant_required", 403, "grant_required", codeAuth, "the device grant is no longer valid"},
		{"grant_mismatch", 403, "grant_mismatch", codeAuth, "the device grant is no longer valid"},
		{"no_write", 403, "no_write", codeAuth, "the bot's creator may not change this device"},
		{"no_exec", 403, "no_exec", codeAuth, "the bot's creator may not run commands on this device"},
		{"no_device_access", 403, "no_device_access", codeAuth, "Act as me is off for this bot"},
		{"device_tunnel_refused", 403, "device_tunnel_refused", codeAuth, "the bot may not open a tunnel to this device"},
		{"device_offline", 409, wgapi.ReasonDeviceOffline, codeError, "the device agent is not connected"},
		{"device_offline 403", 403, wgapi.ReasonDeviceOffline, codeAuth, "the device agent is not connected"},
		{"device_revoked", 403, wgapi.ReasonDeviceRevoked, codeAuth, "flagged compromised"},
		{"device_unknown", 404, wgapi.ReasonDeviceUnknown, codeError, "is not known to the WireGuard gateway"},
		{"service_unknown", 404, wgapi.ReasonServiceUnknown, codeError, "the device has no such service"},
		{"service_denied", 409, wgapi.ReasonServiceDenied, codeError, "the device refused the service target"},
		{"session_unknown", 409, wgapi.ReasonSessionUnknown, codeError, "the session is no longer valid"},
		{"rate_limited code", 429, wgapi.ReasonRateLimited, codeRateLimit, "too many bot tunnels"},
		{"unknown 503", 503, "something_new", codeError, "device tunnels are not available right now"},
		{"unknown 403", 403, "something_new", codeAuth, "device tunnels are not available right now"},
		{"unknown 429", 429, "something_new", codeRateLimit, "device tunnels are not available right now"},
		{"unknown 404", 404, "something_new", codeNotFound, "device tunnels are not available right now"},
		{"unknown 409", 409, "something_new", codeConflict, "device tunnels are not available right now"},
		{"unknown 400", 400, "something_new", codeUsage, "device tunnels are not available right now"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := deviceRefusal(c.status, c.code, "", "teknoir-demo", "vision-station-01")
			if err == nil || exitCodeOf(err) != c.exit || !strings.Contains(err.Error(), c.want) {
				t.Errorf("exit %d: %v, want %d with %q", exitCodeOf(err), err, c.exit, c.want)
			}
			if strings.Contains(err.Error(), "try again") && c.exit != codeRateLimit &&
				c.code != "device_tunnels_unavailable" && !strings.HasPrefix(c.name, "unknown") {
				t.Errorf("a definitive refusal says try again: %v", err)
			}
		})
	}
}

// The hub's bot_access prefers what the Backstage ticket route answered.
func TestBotWGStatusErrorPrefersTheBackstageCode(t *testing.T) {
	cred := newBotWGCredential(nil, "tbg_a", "vision-station-01", "ssh")
	cred.remember(403, "device_tunnels_off", "off")
	err := botWGStatusError(&wgclient.Error{Status: 403, Reason: reasonBotAccess}, cred)
	if err == nil || exitCodeOf(err) != codeAuth || !strings.Contains(err.Error(), "device tunnels for TeknoirBots are off") {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
	// Without a remembered answer the hub's own bot_access text stands.
	if got := botWGStatusError(&wgclient.Error{Status: 403, Reason: reasonBotAccess}, newBotWGCredential(nil, "tbg_a", "d", "ssh")); got == nil || !strings.Contains(got.Error(), "not at Act as me") {
		t.Errorf("plain bot_access: %v", got)
	}
	// A hub answer outranks the ticket route's memory; only a failure the hub never saw (no
	// wgclient error) takes the remembered 429, at exit 9.
	wg := newBotWGCredential(nil, "tbg_a", "vision-station-01", "ssh")
	wg.remember(429, "rate_limited", "too many")
	if got := botWGStatusError(&wgclient.Error{Status: 401, Reason: reasonTicketInvalid}, wg); exitCodeOf(got) != codeAuth {
		t.Errorf("ticket_invalid: exit %d: %v", exitCodeOf(got), got)
	}
	if got := botWGStatusError(errors.New("dial tcp: i/o timeout"), wg); exitCodeOf(got) != codeRateLimit {
		t.Errorf("ticket route 429: exit %d: %v", exitCodeOf(got), got)
	}
}

// ---------- 6. wg-proxy's onFail keeps the ticket route's answer ----------

// A transient ticket failure is written with its own status and code, not as 503 unavailable,
// so exec ends at that code (a 429 is exit 9).
func TestBotProxyOnFailWritesTheTicketRefusal(t *testing.T) {
	p := newBotAPI(t)
	p.on("POST", "/fleet/teknoir-demo/devices/scout/tunnel-ticket", 429, `{"code":"rate_limited","message":"too many"}`)
	cred := newBotWGCredential(botFleetOf(p), "tbg_a", "scout", "ssh")
	statusPath := filepath.Join(t.TempDir(), "wg-status.json")
	onFail := botProxyOnFail(cred, statusPath)

	_, err := cred.credential(context.Background(), "m3Ul=")
	if err == nil {
		t.Fatal("a 429 ticket minted one")
	}
	onFail(wgclientCreateErr(err))
	status, code, ok := readStatusFile(statusPath)
	if !ok || status != 429 || code != "rate_limited" {
		t.Fatalf("status file %d %q %v", status, code, ok)
	}
	if got := deviceRefusal(status, code, "", "teknoir-demo", "scout"); exitCodeOf(got) != codeRateLimit {
		t.Errorf("exec would exit %d, want 9", exitCodeOf(got))
	}
}

// wgclientCreateErr wraps a credential error the way wgclient.Create does.
func wgclientCreateErr(err error) error {
	return fmt.Errorf("wgclient: obtaining credential: %w", err)
}

// ---------- 7. a 401 ticket_invalid at create is retried once ----------

func TestWGClientCreateRetriesTicketInvalid(t *testing.T) {
	var mu sync.Mutex
	var sees []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			WGPublicKey string `json:"wgPublicKey"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		sees = append(sees, req.WGPublicKey)
		n := len(sees)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"reason":"ticket_invalid","message":"not valid"}`)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"kind":"client"}`) // enough to leave ticket_invalid behind
	}))
	defer srv.Close()

	var tickets atomic.Int32
	cred := func(context.Context, string) (string, error) {
		tickets.Add(1)
		return "tbh_x", nil
	}
	opts := wgclient.Options{
		HubURL: srv.URL, Kind: wgapi.KindClient,
		Credential:    cred,
		ClientRequest: &wgapi.ClientSessionRequest{Namespace: "teknoir-demo", Device: "scout", Service: wgapi.ServiceSSHID},
	}
	_, err := createWGClient(context.Background(), opts, true)
	if err == nil || isTicketInvalid(err) {
		t.Fatalf("err %v", err)
	}
	if _, _, _, refused := refusalOf(err); refused {
		t.Errorf("the second create was still refused: %v", err)
	}
	if tickets.Load() != 2 {
		t.Errorf("%d tickets, want 2", tickets.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sees) != 2 || sees[0] == sees[1] {
		t.Errorf("two creates with different keys: %v", sees)
	}
	// A person's session is not retried.
	always401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"reason":"ticket_invalid"}`)
	}))
	defer always401.Close()
	tickets.Store(0)
	popts := opts
	popts.HubURL = always401.URL
	if _, err := createWGClient(context.Background(), popts, false); err == nil || !isTicketInvalid(err) || tickets.Load() != 1 {
		t.Errorf("person: %v, %d tickets", err, tickets.Load())
	}
}

// ---------- 8. a bot's timeouts are 1s to 10m ----------

func TestBotTimeoutLimits(t *testing.T) {
	p := newBotAPI(t)
	e := botEnv(t, p)
	botTurnEnv(t)
	capturePterm(t)
	for _, args := range [][]string{
		{"exec", "--timeout", "11m", "scout", "--", "true"},
		{"exec", "--timeout", "0s", "scout", "--", "true"},
		{"config", "wait", "scout", "--for", "applied", "--timeout", "11m"},
		{"config", "wait", "scout", "--for", "applied", "--timeout", "500ms"},
		{"config", "set", "scout", "Deployment/default/x", "replicas=2", "--wait=applied", "--timeout", "11m"},
	} {
		_, _, err := runCLI(t, e, args...)
		want := "--timeout is at most 10m in bot mode"
		if args[0] == "exec" {
			want = "--timeout must be 1s to 10m"
		}
		if err == nil || exitCodeOf(err) != codeUsage || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: exit %d: %v", args, exitCodeOf(err), err)
		}
	}
	if n := p.count(); n != 0 {
		t.Errorf("%d requests were sent", n)
	}
}

// ---------- 9. the grant routes' errors ----------

func TestDeviceGrantErrorMapping(t *testing.T) {
	cases := []struct {
		status int
		code   string
		body   string
		exit   int
		want   string
	}{
		{400, "bad_request", `{"code":"bad_request","message":"bad body"}`, codeUsage, "bad body"},
		{413, "too_large", `{"code":"too_large","message":"request too big"}`, codeUsage, "request too big"},
		{401, "unauthorized", `{"code":"unauthorized","message":"key refused"}`, codeAuth, "ask a person to re-create the bot"},
		{403, "grant_invalid", `{"code":"grant_invalid"}`, codeAuth, "the device grant is no longer valid"},
		{403, "no_write", `{"code":"no_write"}`, codeAuth, "may not change this device"},
		{403, "device_tunnels_off", `{"code":"device_tunnels_off"}`, codeAuth, "device tunnels for TeknoirBots are off"},
		{403, "ForbiddenError", `{"code":"ForbiddenError"}`, codeAuth, "not allowed for this account or teamspace"},
		{429, "rate_limited", `{"code":"rate_limited"}`, codeRateLimit, "rate_limited"},
		{503, "unavailable", `{"code":"unavailable"}`, codeError, "device tunnels are not available right now"},
		{500, "", `{}`, codeError, "device tunnels are not available right now"},
	}
	for _, c := range cases {
		t.Run(fmt.Sprint(c.status, c.code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.body)
			}))
			defer srv.Close()
			keyFile := filepath.Join(t.TempDir(), "bot-key")
			if err := os.WriteFile(keyFile, []byte("bot-key"), 0o600); err != nil {
				t.Fatal(err)
			}
			fl := api.NewBotFleet(srv.URL, "teknoir-demo", keyFile)
			_, _, err := fl.BotLogin(context.Background(), "tbg_a", []string{"scout"})
			if err == nil {
				t.Fatal("the route answered")
			}
			mapped := deviceGrantError(err, "teknoir-demo", "scout")
			if exitCodeOf(mapped) != c.exit || !strings.Contains(mapped.Error(), c.want) {
				t.Errorf("exit %d: %v, want %d with %q", exitCodeOf(mapped), mapped, c.exit, c.want)
			}
		})
	}
}

// ---------- 10. an approved wait that fails before wait() posts the failure ----------

func TestBotWaiterClosePostsAFailedApproval(t *testing.T) {
	p := newBotAPI(t)
	p.on("POST", "/council/approvals/apr_1/result", 204, "")
	e := botEnv(t, p)
	w := e.newWaiter(botFleetOf(p), "teknoir.cloud", "teknoir-demo", "scout", waitApplied, time.Minute, io.Discard)
	w.botApproval = "apr_1"
	w.close(newErr(codeError, "cannot open the device shell"))
	// The same without anyone handing close an error: an approval used, the wait never run.
	w = e.newWaiter(botFleetOf(p), "teknoir.cloud", "teknoir-demo", "scout", waitApplied, time.Minute, io.Discard)
	w.botApproval = "apr_1"
	w.close(nil)
	if n := len(p.seen("POST", "/council/approvals/apr_1/result")); n != 2 {
		t.Fatalf("%d results", n)
	}
	results := p.seen("POST", "/council/approvals/apr_1/result")
	if len(results) == 0 {
		t.Fatal("no result")
	}
	var res struct {
		Exit  int    `json:"exit"`
		Error string `json:"error"`
	}
	for _, r := range results {
		_ = json.Unmarshal([]byte(r.Body), &res)
		if res.Exit != codeError {
			t.Errorf("posted exit %d: %s", res.Exit, r.Body)
		}
	}
}

// ---------- 11. config wait rewrites the act report after its children ----------

func TestBotConfigWaitRewritesTheActReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report.json")
	t.Setenv(envActReport, path)
	p := newBotAPI(t)
	allowCheck(p)
	e := botEnv(t, p)
	botTurnEnv(t)
	e.newExec = func(context.Context, string, string, string) (deviceExec, error) { return &fakeExec{}, nil }
	w := e.newWaiter(botFleetOf(p), "teknoir.cloud", "teknoir-demo", "scout", waitApplied, time.Minute, io.Discard)
	w.device = "scout"
	if _, err := w.shell(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A child's write (or anything else) replaces the report while the wait runs.
	if err := os.WriteFile(path, []byte(`{"v":1,"verb":"exec","decision":"refuse"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	w.close(nil)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rep actReport
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Verb != "config-wait" || rep.Decision != "allow" || rep.Class == nil || *rep.Class != "read" {
		t.Errorf("the report was not written again: %s", b)
	}
}

// ---------- 12. the sweep only ever sees the test's own TMPDIR ----------

// A bot device command sweeps $TMPDIR, and that is the test's own directory: the developer's
// temporary directory keeps its tnctl-wg-* directories.
func TestSweepTMP(t *testing.T) {
	realTmp := os.TempDir()
	victim := filepath.Join(realTmp, fmt.Sprintf("tnctl-wg-victim-%d-%d", os.Getpid(), time.Now().UnixNano()))
	if err := os.Mkdir(victim, 0o700); err != nil {
		t.Skipf("cannot make a directory in %s: %v", realTmp, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(victim) })
	past := time.Now().Add(-time.Hour)
	_ = os.Chtimes(victim, past, past)

	p := newBotAPI(t)
	allowCheck(p)
	p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, execPlatformView(t)))
	e := botDeviceEnv(t, p, nil)
	fakeSSHScript(t, "exit 0\n")
	capturePterm(t)
	if _, _, err := runCLI(t, e, "exec", "--timeout", "1m", "vision-station-01", "--", "true"); err != nil {
		t.Fatal(err)
	}
	if tmp := os.TempDir(); tmp == realTmp {
		t.Fatalf("the sweep ran in the developer's temp dir")
	}
	if _, err := os.Stat(victim); err != nil {
		t.Errorf("the sweep reached the developer's temp dir: %v", err)
	}
}

// execFunc is a device shell of one stream function, for the tests that need no probe.
type execFunc func(ctx context.Context, cmdline string, stdin io.Reader, stdout, stderr io.Writer) (int, error)

func (f execFunc) Run(context.Context, string) (execResult, error) { return execResult{}, nil }
func (f execFunc) Stream(ctx context.Context, cmdline string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return f(ctx, cmdline, stdin, stdout, stderr)
}
func (f execFunc) RunRoot(context.Context, string) (execResult, error) { return execResult{}, nil }
func (f execFunc) StreamRoot(ctx context.Context, script string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return f(ctx, script, stdin, stdout, stderr)
}
func (f execFunc) Close() {}
