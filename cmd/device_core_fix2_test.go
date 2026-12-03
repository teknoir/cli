package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/teknoir/cli/pkg/api"
	"github.com/teknoir/wg-tunnel/pkg/wgclient"
)

// The C3-fix2 tests (stage 3b): each one fails on the code before its fix.

// botCmdEnv is a bot in a council turn whose config commands reach a device shell the test owns.
// The shell is only opened once a check allows, so a refusing or pending check is the answer.
func botCmdEnv(t *testing.T, p *botAPI, ex deviceExec, extra func(t *testing.T, e *cliEnv)) *cliEnv {
	t.Helper()
	e := botEnv(t, p)
	botTurnEnv(t)
	e.newExec = func(context.Context, string, string, string) (deviceExec, error) { return ex, nil }
	if extra != nil {
		extra(t, e)
	}
	return e
}

// checkRefusal answers every device check with a refusal of code.
func checkRefusal(p *botAPI, code, message string) {
	p.on("POST", "/council/device/check", 200,
		`{"decision":"refuse","code":"`+code+`","message":"`+message+`"}`)
}

// checkPending answers every device check with a pending approval apr_1.
func pendingCheck(p *botAPI) {
	p.on("POST", "/council/device/check", 200,
		`{"decision":"confirm","class":"change","approval":{"id":"apr_1","kind":"device","state":"pending","live":true,"summary":"Restart k3s"}}`)
	p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","kind":"device","state":"pending","live":true,"summary":"Restart k3s"}`)
}

// ---------- 1. config off|on|add|remove --wait keeps the check's answer ----------

// A device check's refusal or pending approval during the wait is the command's own answer, with its
// exit code and its exact text, never "cannot check the robot" at exit 1. In bot mode the check runs
// after the write (contract 1.3), so each fixture lets the write and the published wait go through
// and answers the check the wait takes.
func TestConfigWaitKeepsTheCheckAnswer(t *testing.T) {
	manifest := filepath.Join(t.TempDir(), "cm.yaml")
	if err := os.WriteFile(manifest, []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const denied = "the bot's creator may not run commands on this device"
	const waiting = "Waiting for the person's OK (approval apr_1): Restart k3s. Run the same command again to keep waiting."
	cases := []struct {
		name string
		args []string
		// set serves the write and the views that reach the wait's device check.
		set func(t *testing.T, p *botAPI)
	}{
		{"off", []string{"config", "off", "vision-station-01", nbID, "--wait=applied"}, func(t *testing.T, p *botAPI) {
			p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, offView(api.StateOff, true)))
			p.onFunc("PATCH", "/fleet/teknoir-demo"+patchPath, func(r rec) (int, string) {
				return 200, offWrite(nbID, strings.Contains(r.Query, "dryRun=1"), false, offImpact(""))
			})
		}},
		{"on", []string{"config", "on", "vision-station-01", nbID, "--wait=applied"}, func(t *testing.T, p *botAPI) {
			p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, offView(api.StateActive, false)))
			p.onFunc("PATCH", "/fleet/teknoir-demo"+patchPath, func(r rec) (int, string) {
				return 200, offWrite(nbID, false, false, offImpact(""))
			})
			p.on("GET", "/fleet/teknoir-demo/config/vision-station-01/resource", 200, "{}")
		}},
		{"add", []string{"config", "add", "vision-station-01", "-f", manifest, "--wait=applied"}, func(t *testing.T, p *botAPI) {
			// The hash before the add, then the config with the ConfigMap in the local layer.
			gets := 0
			p.onFunc("GET", "/fleet/teknoir-demo/config/vision-station-01", func(rec) (int, string) {
				gets++
				v := addedView("h1", false)
				if gets > 1 {
					v = addedView("h2", false)
					cm := api.FleetConfigResource{Identity: "ConfigMap-settings-default", Kind: "ConfigMap", Name: "settings",
						Namespace: "default", Layer: api.LayerLocal, Source: "backstage", Status: "winner"}
					v.Configuration.Resources = append(v.Configuration.Resources, cm)
					v.Configuration.Effective = append(v.Configuration.Effective, cm)
				}
				return 200, jsonOf(t, v)
			})
			p.on("PUT", "/fleet/teknoir-demo"+addPath, 200, writeResult("ConfigMap/default/settings", "create", false,
				map[string]any{"kind": "ConfigMap", "metadata": map[string]any{"name": "settings", "namespace": "default"}}, nil))
			p.on("GET", "/fleet/teknoir-demo/config/vision-station-01/resource", 200, "{}")
		}},
		{"remove", []string{"config", "remove", "vision-station-01", llmID, "--wait=applied"}, func(t *testing.T, p *botAPI) {
			// The hash before the delete, then the config published without the item.
			gets := 0
			p.onFunc("GET", "/fleet/teknoir-demo/config/vision-station-01", func(rec) (int, string) {
				gets++
				v := localView(false)
				if gets > 1 {
					v = localView(true)
				}
				return 200, jsonOf(t, v)
			})
			p.onFunc("DELETE", "/fleet/teknoir-demo"+removePath, func(r rec) (int, string) {
				return 200, removedBody(llmID, strings.Contains(r.Query, "dryRun=1"), "")
			})
		}},
	}
	for _, c := range cases {
		for _, ans := range []struct {
			name string
			set  func(p *botAPI)
			exit int
			want string
		}{
			{"refuse", func(p *botAPI) { checkRefusal(p, "no_exec", denied) }, codeAuth, denied},
			{"pending", pendingCheck, codeWaiting, waiting},
		} {
			t.Run(c.name+"/"+ans.name, func(t *testing.T) {
				p := newBotAPI(t)
				c.set(t, p)
				ans.set(p)
				e := botCmdEnv(t, p, &fakeExec{}, nil)
				capturePterm(t)
				_, _, err := runCLI(t, e, c.args...)
				if err == nil || exitCodeOf(err) != ans.exit {
					t.Fatalf("exit %d: %v", exitCodeOf(err), err)
				}
				if ans.exit == codeWaiting {
					if err.Error() != ans.want {
						t.Errorf("the waiting text changed: %q", err.Error())
					}
				} else if !strings.Contains(err.Error(), ans.want) {
					t.Errorf("%v does not carry %q", err, ans.want)
				}
				if strings.Contains(err.Error(), "cannot check the robot") || strings.Contains(err.Error(), "WireGuard SSH") {
					t.Errorf("the check's answer was wrapped: %v", err)
				}
				if n := len(p.seen("POST", "/council/device/check")); n != 1 {
					t.Errorf("%d checks", n)
				}
				// The check came after the write it follows, never before it (contract 1.3).
				p.mu.Lock()
				firstWrite, firstCheck := -1, -1
				for i, r := range p.reqs {
					switch {
					case firstCheck < 0 && r.Method == "POST" && r.Path == "/council/device/check":
						firstCheck = i
					case firstWrite < 0 && r.Method != "GET" && !strings.Contains(r.Query, "dryRun=1") &&
						strings.HasPrefix(r.Path, "/fleet/teknoir-demo/config/"):
						firstWrite = i
					}
				}
				p.mu.Unlock()
				if firstWrite < 0 || firstCheck < firstWrite {
					t.Errorf("the device check (request %d) did not come after the write (%d)", firstCheck, firstWrite)
				}
			})
		}
	}
}

// ---------- 2. waitGoneDevice keeps the ssh side channel's refusal ----------

// A probe refused through the ssh side channel (403 grant_invalid, 429 rate_limited) ends a
// removal's robot check at that refusal's exit, not "cannot check the robot" at 1.
func TestRemoveGoneDeviceRefusal(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		code   string
		exit   int
		want   string
	}{
		{"grant", 403, "grant_invalid", codeAuth, "the device grant is no longer valid"},
		{"rate", 429, "rate_limited", codeRateLimit, "too many bot tunnels"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newBotAPI(t)
			e := botEnv(t, p)
			botTurnEnv(t)
			w := e.newWaiter(botFleetOf(p), "teknoir.cloud", "teknoir-demo", "vision-station-01", waitApplied, time.Minute, io.Discard)
			w.device = "vision-station-01"
			w.ex = &fakeExec{rootErr: deviceRefusal(c.status, c.code, "", "teknoir-demo", "vision-station-01")}
			g := &goneItem{id: llmID, kind: "HelmChart", ns: "default", name: "local-llm"}
			err := w.waitGoneDevice(context.Background(), g)
			if err == nil || exitCodeOf(err) != c.exit || !strings.Contains(err.Error(), c.want) {
				t.Errorf("exit %d: %v, want %d with %q", exitCodeOf(err), err, c.exit, c.want)
			}
			if strings.Contains(err.Error(), "cannot check the robot") {
				t.Errorf("the refusal was wrapped: %v", err)
			}
		})
	}
}

// ---------- 3. exec forwards a signal instead of killing ssh ----------

// A person's exec that gets SIGTERM forwards it to ssh: a fake ssh that traps TERM and exits 0 is
// the answer, not a killed ssh and exit -1/130.
func TestExecForwardsTheSignal(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "ssh-mark")
	fakeSSHScript(t, `trap 'echo TERM >> "$FAKE_SSH_MARK"; exit 0' TERM
echo started >> "$FAKE_SSH_MARK"
while :; do sleep 0.02; done
`)
	t.Setenv("FAKE_SSH_MARK", mark)
	p := newFakePlatform(t)
	p.on("GET", "/config/vision-station-01", 200, jsonOf(t, standardView()))
	e, _ := testEnv(t, p, nil)
	e.newExec = func(context.Context, string, string, string) (deviceExec, error) {
		return &wgExec{sess: &wgSSHSession{device: "vision-station-01", baseArgs: []string{"-o", "BatchMode=yes", "tn@vision-station-01"}}}, nil
	}
	capturePterm(t)

	go func() {
		for i := 0; i < 400; i++ {
			if b, err := os.ReadFile(mark); err == nil && strings.Contains(string(b), "started") {
				_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	if _, _, err := runCLI(t, e, "exec", "vision-station-01", "--", "true"); err != nil {
		t.Fatalf("the fake ssh was killed instead of signalled: %v", err)
	}
	b, err := os.ReadFile(mark)
	if err != nil || !strings.Contains(string(b), "TERM") {
		t.Errorf("ssh never got the signal: %q %v", b, err)
	}
}

// ---------- 4. a person's config --wait keeps the WireGuard hint ----------

// A person's failed shell (a 403 on the credentials call) is still exit 1 with the --wait hint; only
// a bot's check answer passes through unchanged.
func TestPersonWaitKeepsTheHint(t *testing.T) {
	p := newFakePlatform(t)
	p.on("GET", "/config/vision-station-01", 200, jsonOf(t, offView("", false)))
	p.onFunc("PATCH", patchPath, func(r rec) (int, string) {
		return 200, offWrite(nbID, strings.Contains(r.Query, "dryRun=1"), false, "")
	})
	p.on("GET", "/devices/vision-station-01/credentials", 403, `{"error":{"name":"ForbiddenError","message":"you need edit/admin access"}}`)
	e, _ := testEnv(t, p, nil)
	e.newExec = func(context.Context, string, string, string) (deviceExec, error) {
		// What newWGExec answers for a refused credentials call.
		return nil, classify(&apiError403)
	}
	capturePterm(t)
	_, _, err := runCLI(t, e, "config", "off", "vision-station-01", nbID, "--wait=applied")
	if err == nil || exitCodeOf(err) != codeError {
		t.Fatalf("exit %d: %v", exitCodeOf(err), err)
	}
	for _, want := range []string{"cannot check the robot before the change", "--wait=applied needs WireGuard SSH to vision-station-01"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%v lacks %q", err, want)
		}
	}
}

// apiError403 is the refusal a person's credentials call answers.
var apiError403 = api.Error{Status: 403, Code: "ForbiddenError", Message: "you need edit/admin access"}

// ---------- 5. a killed ssh does not wait for its ProxyCommand ----------

// A --timeout that kills ssh returns at once: the ProxyCommand's child that holds ssh's stderr
// pipe must not keep Wait blocked past WaitDelay.
func TestExecTimeoutDoesNotWaitForTheProxy(t *testing.T) {
	p := newBotAPI(t)
	allowCheck(p)
	p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, execPlatformView(t)))
	e := botDeviceEnv(t, p, nil)
	shortTmp(t)
	fakeSSHScript(t, "( sleep 8 ) &\nsleep 8\n")
	capturePterm(t)
	start := time.Now()
	_, _, err := runCLI(t, e, "exec", "--timeout", "1s", "vision-station-01", "--", "sleep", "9")
	elapsed := time.Since(start)
	if err == nil || exitCodeOf(err) != codeTimeout {
		t.Fatalf("exit %d: %v", exitCodeOf(err), err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("the exec took %s: Wait held on the ProxyCommand's pipe", elapsed)
	}
}

// ---------- 6. an interrupted command is exit 130, not -1 ----------

// A daemon that cancels a turn's context (run_tnctl's time is up) mid-run ends exec at exit 130
// "interrupted", and the approval's result says 130 too.
func TestExecInterrupted(t *testing.T) {
	p := newBotAPI(t)
	calls := 0
	p.onFunc("POST", "/council/device/check", func(rec) (int, string) {
		calls++
		if calls == 1 {
			return 200, `{"decision":"confirm","class":"change","approval":{"id":"apr_1","kind":"device","state":"pending","live":true,"summary":"Restart k3s"}}`
		}
		return 200, `{"decision":"allow","class":"change","grant":{"token":"tbg_a","expiresAt":1,"devices":["vision-station-01"]},"approval":{"id":"apr_1","kind":"device","state":"executing"}}`
	})
	p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","kind":"device","state":"approved","live":true,"summary":"Restart k3s"}`)
	p.on("POST", "/council/approvals/apr_1/result", 204, "")
	p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, execPlatformView(t)))
	e := botDeviceEnv(t, p, func(t *testing.T, e *cliEnv) {
		e.newExec = func(context.Context, string, string, string) (deviceExec, error) {
			return execFunc(func(ctx context.Context, _ string, _ io.Reader, _, _ io.Writer) (int, error) {
				<-ctx.Done()
				return -1, ctx.Err()
			}), nil
		}
	})
	capturePterm(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	_, _, err := runCLICtx(t, e, ctx, "exec", "--timeout", "1m", "vision-station-01", "--", "true")
	if err == nil || exitCodeOf(err) != codeInterrupted || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("exit %d: %v", exitCodeOf(err), err)
	}
	results := p.seen("POST", "/council/approvals/apr_1/result")
	if len(results) != 1 || !strings.Contains(results[0].Body, `"exit":130`) {
		t.Errorf("the approval's result is not exit 130: %+v", results)
	}
}

// An ansible run whose context is cancelled (tnctl stopped by the daemon) is exit 130 too, never 0.
func TestBotAnsibleInterrupted(t *testing.T) {
	key := newBotTestKey(t)
	p := newBotAPI(t)
	p.on("POST", "/fleet/teknoir-demo/devices/login", 200,
		`{"devices":[{"name":"scout","namespace":"teknoir-demo","username":"tn","publicSshKey":"`+publicKeyLine(key)+`"}]}`)
	dir, err := os.MkdirTemp("/tmp", "tnctl-ansible-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	started := filepath.Join(dir, "started")
	fakeAnsibleScript(t, "ansible", `echo started > "$FAKE_RAN"
sleep 8
`)
	t.Setenv("FAKE_RAN", started)
	fakeSSHScript(t, "exit 0\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for i := 0; i < 400; i++ {
			if _, err := os.Stat(started); err == nil {
				cancel()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	bin, err := exec.LookPath("ansible")
	if err != nil {
		t.Fatal(err)
	}
	err = botAnsibleRun(ctx, botAnsibleRunInput{
		fleet: botFleetOf(p), grant: "tbg_a", tool: "ansible", bin: bin,
		dir: dir, domain: "teknoir.cloud", ns: "teknoir-demo", hosts: []string{"scout"},
		stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
	})
	if err == nil || exitCodeOf(err) != codeInterrupted || !strings.Contains(err.Error(), "interrupted") {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
}

// ---------- 7. a later ticket clears an earlier refusal ----------

// A ticket that succeeds after a 429 leaves no stale rate_limited, so a tunnel that dies later is
// not reported as that old refusal.
func TestBotWGCredentialForgetsAfterATicket(t *testing.T) {
	p := newBotAPI(t)
	n := 0
	p.onFunc("POST", "/fleet/teknoir-demo/devices/scout/tunnel-ticket", func(rec) (int, string) {
		n++
		if n == 1 {
			return 429, `{"code":"rate_limited","message":"too many"}`
		}
		return 200, `{"ticket":"tbh_x"}`
	})
	cred := newBotWGCredential(botFleetOf(p), "tbg_a", "scout", "ssh")
	if _, err := cred.credential(context.Background(), "m3Ul="); err == nil {
		t.Fatal("the 429 minted a ticket")
	}
	if _, err := cred.credential(context.Background(), "m3Ul="); err != nil {
		t.Fatalf("the second ticket failed: %v", err)
	}
	statusPath := filepath.Join(t.TempDir(), "wg-status.json")
	botProxyOnFail(cred, statusPath)(wgclient.ErrTunnelDead)
	status, code, ok := readStatusFile(statusPath)
	if !ok {
		t.Fatal("no status file")
	}
	if code == "rate_limited" {
		t.Errorf("the stale 429 was written: %d %q", status, code)
	}
	got := deviceRefusal(status, code, "", "teknoir-demo", "scout")
	if exitCodeOf(got) != codeError || strings.Contains(got.Error(), "too many bot tunnels") {
		t.Errorf("exit %d: %v", exitCodeOf(got), got)
	}
}

// ---------- 8. logs -f --for with nothing streamed is not exit 0 ----------

// A --for that runs out before a log line arrived says so at exit 1; a follow that printed a line
// still ends at 0.
func TestBotLogsForNoOutput(t *testing.T) {
	cases := []struct {
		name   string
		stream func(ctx context.Context, stdout io.Writer) (int, error)
		exit   int
	}{
		{"nothing", func(ctx context.Context, _ io.Writer) (int, error) {
			<-ctx.Done()
			return -1, ctx.Err()
		}, codeError},
		{"a line", func(ctx context.Context, stdout io.Writer) (int, error) {
			_, _ = io.WriteString(stdout, "a line\n")
			<-ctx.Done()
			return -1, ctx.Err()
		}, codeOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newBotAPI(t)
			allowCheck(p)
			p.on("GET", "/fleet/teknoir-demo/config/vision-station-01", 200, jsonOf(t, standardView()))
			e := botDeviceEnv(t, p, func(t *testing.T, e *cliEnv) {
				e.newExec = func(context.Context, string, string, string) (deviceExec, error) {
					return execFunc(func(ctx context.Context, _ string, _ io.Reader, stdout, _ io.Writer) (int, error) {
						return c.stream(ctx, stdout)
					}), nil
				}
			})
			capturePterm(t)
			out, _, err := runCLI(t, e, "logs", "vision-station-01", "Deployment/default/whoami", "-f", "--for", "100ms")
			if c.exit == codeOK {
				if err != nil {
					t.Fatalf("a follow that printed a line failed: %v", err)
				}
				if !strings.Contains(out, "a line") {
					t.Errorf("stdout %q", out)
				}
				return
			}
			if err == nil || exitCodeOf(err) != c.exit {
				t.Fatalf("exit %d: %v", exitCodeOf(err), err)
			}
			if !strings.Contains(err.Error(), "no log line arrived within --for 100ms") || !strings.Contains(err.Error(), "tnctl wg status vision-station-01") {
				t.Errorf("%v", err)
			}
		})
	}
}

// ---------- helpers ----------

// runCLICtx is runCLI executed with a context the test can cancel (it carries only the commands
// these tests run).
func runCLICtx(t *testing.T, e *cliEnv, ctx context.Context, args ...string) (string, string, error) {
	t.Helper()
	oldNS, oldOut, oldDomain := namespace, outputFlag, domain
	root := &cobra.Command{Use: "tnctl", SilenceErrors: true}
	root.PersistentFlags().StringVarP(&outputFlag, "output", "o", "", "")
	root.PersistentFlags().StringVarP(&namespace, "namespace", "n", "", "")
	root.PersistentFlags().StringVar(&device, "device", "", "")
	root.PersistentFlags().StringVarP(&domain, "domain", "d", "", "")
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageErr("%v", err) })
	root.PersistentPreRunE = botPreRun
	root.AddCommand(newConfigCmd(e), newExecCmd(e), newLogsCmd(e))
	var out, errb bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errb)
	root.SetArgs(args)
	t.Cleanup(func() { namespace, outputFlag, domain = oldNS, oldOut, oldDomain })
	err := root.ExecuteContext(ctx)
	return out.String(), errb.String(), err
}
