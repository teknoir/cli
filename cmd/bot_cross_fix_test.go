package cmd

// The Stage 3b cross-review fixes on the bot side: the config write's device check after the write
// (X0), the ansible device and fork caps (X1), the become password template (X3), the playbook
// snapshot (X5) and the published wait's timeout (X13).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teknoir/cli/pkg/api"
)

// botResetView is the target view of a reset --all: one override, already evaluated.
func botResetView() *api.ConfigTargetView {
	v := viewAt("r2", "active", "")
	v.Target = api.ConfigTargetRef{Kind: "robot", Name: "scout", Device: "scout", Robot: "scout"}
	return v
}

// X0: config reset --all --wait=applied in bot mode must not ask for a device grant before the
// write. The write is held (`428`) and approved after a wait longer than a pre-write grant would
// have lived; the wait takes its own device check once the write has returned, and reaches applied.
func TestBotConfigResetWaitsForItsGrantAfterTheWrite(t *testing.T) {
	p := newBotAPI(t)
	e := botEnv(t, p)
	botTurnEnv(t)
	capturePterm(t)

	p.on("DELETE", "/fleet/teknoir-demo/config/scout/overrides", 428,
		`{"error":{"name":"ApprovalRequired","message":"the person must approve this"},"approval":{"id":"apr_1","live":true,"summary":"reset every override of scout"}}`)
	// Held for two polls before the person says yes: a grant minted before the write would have
	// expired by the time the wait starts. The approved write's result is the one its route answers.
	polls := 0
	p.onFunc("GET", "/council/approvals/apr_1", func(rec) (int, string) {
		polls++
		if polls < 3 {
			return 200, `{"id":"apr_1","kind":"platform","state":"pending","live":true,"summary":"reset every override of scout"}`
		}
		return 200, `{"id":"apr_1","kind":"platform","state":"done","live":true,"decidedBy":"anders","result":{"status":200,"by":"hub","body":` + strconvQuote(writeOK(nbID, "r2")) + `}}`
	})
	want := `{"decision":"allow","class":"read","grant":{"token":"tbg_a","expiresAt":1,"devices":["scout"],"root":true}}`
	p.on("POST", "/council/device/check", 200, want)
	p.on("GET", "/fleet/teknoir-demo/config/scout", 200, jsonOf(t, botResetView()))
	p.on("GET", "/fleet/teknoir-demo/config/scout/resource", 200, jsonOf(t, notebookDetail(nil)))

	dev := &helmDevice{step: func(n int) map[string]string {
		return map[string]string{"chart": chartJSON(newValues, "0.0.5"), "job": jobJSON("u2", 1, 0)}
	}}
	e.newExec = func(context.Context, string, string, string) (deviceExec, error) {
		return &fakeExec{run: dev.run}, nil
	}

	_, errs, err := runCLI(t, e, "config", "reset", "scout", "--all", "--wait=applied", "--timeout", "1m")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if polls < 3 {
		t.Fatalf("the write was not held for the approval: %d polls", polls)
	}

	// The device check came after the write and after the approval it waited for.
	p.mu.Lock()
	firstDelete, firstCheck, lastPoll := -1, -1, -1
	for i, r := range p.reqs {
		switch {
		case r.Method == "DELETE" && r.Path == "/fleet/teknoir-demo/config/scout/overrides" && firstDelete < 0:
			firstDelete = i
		case r.Method == "POST" && r.Path == "/council/device/check" && firstCheck < 0:
			firstCheck = i
		case r.Method == "GET" && r.Path == "/council/approvals/apr_1":
			lastPoll = i
		}
	}
	p.mu.Unlock()
	if firstCheck < 0 {
		t.Fatal("the wait never checked the device")
	}
	if firstCheck < firstDelete || firstCheck < lastPoll {
		t.Errorf("the device check (request %d) came before the write (%d) or its approval (%d)", firstCheck, firstDelete, lastPoll)
	}
	checks := p.seen("POST", "/council/device/check")
	if len(checks) != 1 {
		t.Fatalf("%d device checks, want one", len(checks))
	}
	if req := checkBody(t, checks[0]); req.Verb != "config-wait" || req.Seconds != 60 {
		t.Errorf("the wait's check: %+v, want config-wait with the wait's own 60s", req)
	}
	if !strings.Contains(errs, "applied after") {
		t.Errorf("the wait did not reach applied:\n%s", errs)
	}
}

// strconvQuote is a JSON string of s, for a stored result body.
func strconvQuote(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// X1: a bot's ansible run refuses more forks than the hub session cap leaves it.
func TestBotAnsibleForksCap(t *testing.T) {
	for _, args := range [][]string{{"-f", "17"}, {"--forks", "17"}, {"--forks=17"}, {"-f17"}} {
		err := checkBotAnsibleArgv(args)
		if exitCodeOf(err) != codeUsage || !strings.Contains(err.Error(), "at most 16 forks") {
			t.Errorf("%v: exit %d: %v", args, exitCodeOf(err), err)
		}
	}
	if err := checkBotAnsibleArgv([]string{"-f", "16"}); err != nil {
		t.Errorf("-f 16: %v", err)
	}
}

// X1: more than 16 selected devices is exit 2 after the listing and before the device check.
func TestBotAnsibleRefusesMoreThanSixteenDevices(t *testing.T) {
	key := newBotTestKey(t)
	p := newBotAPI(t)
	botAnsibleEnvOf(t, p, key)
	botTurnEnv(t)

	var script strings.Builder
	script.WriteString("if [ \"$1\" = \"-i\" ] && [ \"$3\" = \"--list-hosts\" ]; then\n  echo '  hosts (17):'\n")
	var devs []map[string]string
	for i := 0; i < 17; i++ {
		name := fmt.Sprintf("dev-%02d", i)
		fmt.Fprintf(&script, "  echo '    %s'\n", name)
		devs = append(devs, map[string]string{"name": name, "namespace": "teknoir-demo"})
	}
	script.WriteString("  exit 0\nfi\nexit 0\n")
	fakeAnsibleScript(t, "ansible", script.String())
	body, err := json.Marshal(devs)
	if err != nil {
		t.Fatal(err)
	}
	p.on("GET", "/fleet/teknoir-demo/devices", 200, string(body))
	capturePterm(t)

	_, errStr, err := runRealRoot(t, "ansible", "all", "-m", "ping")
	if exitCodeOf(err) != codeUsage || !strings.Contains(err.Error()+errStr, "at most 16 devices") {
		t.Errorf("exit %d: %v%s", exitCodeOf(err), err, errStr)
	}
	if n := len(p.seen("POST", "/council/device/check")); n != 0 {
		t.Errorf("%d device checks were sent for a refused run", n)
	}
}

// X3: a root grant's become password template is safe for a host with no password, and the pin
// carries the host's password only where there is one.
func TestBotAnsiblePinBecomePassServesEveryHost(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	in := botAnsibleRunInput{dir: t.TempDir(), domain: "teknoir.cloud", ns: "teknoir-demo", root: true}
	logins := []botAnsibleLogin{
		{Name: "with-pass", Username: "tn", Password: "pw"},
		{Name: "no-pass", Username: "tn"},
	}
	if err := writeBotAnsiblePin(in, logins); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(botAnsiblePinBecomePassTemplate, "| default('')") {
		t.Errorf("the become password template %q has no default", botAnsiblePinBecomePassTemplate)
	}
	pin := readJSON(t, botAnsiblePinPath(in.dir))
	for _, name := range botAnsiblePinBecomeTemplated {
		if got := pin[name]; got != botAnsiblePinBecomePassTemplate {
			t.Errorf("%s = %v, want the template", name, got)
		}
	}
	hosts, ok := pin["tnctl_hosts"].(map[string]any)
	if !ok {
		t.Fatalf("the pin has no tnctl_hosts: %v", pin["tnctl_hosts"])
	}
	if got := hosts["with-pass"].(map[string]any)["become_pass"]; got != "pw" {
		t.Errorf("the host with a password: %v", got)
	}
	if _, ok := hosts["no-pass"].(map[string]any)["become_pass"]; ok {
		t.Error("the host without a password carries a become_pass key")
	}
}

// X5: the playbook runs from a 0600 snapshot next to itself, so the bytes the check hashed are the
// bytes ansible reads; the original may change after the check.
func TestBotAnsiblePlaybookSnapshot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "site.yml")
	orig := []byte("- hosts: all\n  become: false\n  tasks: []\n")
	if err := os.WriteFile(path, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	snap, ok := snapshotBotPlaybook(path, orig)
	if !ok {
		t.Fatal("no snapshot")
	}
	t.Cleanup(func() { _ = os.Remove(snap) })
	if filepath.Dir(snap) != dir {
		t.Errorf("the snapshot %s is not next to the playbook", snap)
	}
	if fi, err := os.Stat(snap); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the snapshot's mode: %v %v", err, fi.Mode().Perm())
	}
	// The original changes between the check and the start: the snapshot still has the approved bytes.
	if err := os.WriteFile(path, []byte("- hosts: all\n  become: true\n  tasks: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(snap); err != nil || !bytes.Equal(b, orig) {
		t.Errorf("the snapshot = %q, want the approved bytes", b)
	}

	// The argv names the copy where the main playbook was.
	args := []string{"-i", "x", path, "-e", "@v.yml"}
	got := withBotAnsiblePlaybook(args, snap)
	if len(got) != len(args) || got[2] != snap || got[0] != "-i" || args[2] != path {
		t.Errorf("the argv %v did not name the snapshot at the playbook's place", got)
	}
	for args, want := range map[string]int{
		"-i x site.yml":           2,
		"-b site.yml":             1,
		"--forks=5 site.yml":      1,
		"-i x -e @v.yml site.yml": 4,
	} {
		if n := ansibleMainPlaybookIndex(strings.Fields(args)); n != want {
			t.Errorf("ansibleMainPlaybookIndex(%q) = %d, want %d", args, n, want)
		}
	}

	// A directory that cannot be written gives no snapshot, and the fallback refuses a changed file.
	if _, ok := snapshotBotPlaybook(filepath.Join(dir, "missing", "site.yml"), orig); ok {
		t.Error("a missing directory gave a snapshot")
	}
	sum := sha256.Sum256(orig)
	if err := checkBotPlaybookUnchanged(path, hex.EncodeToString(sum[:])); exitCodeOf(err) != codeUsage || !strings.Contains(err.Error(), "changed after it was checked") {
		t.Errorf("a changed playbook: exit %d: %v", exitCodeOf(err), err)
	}
	if err := os.WriteFile(path, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkBotPlaybookUnchanged(path, hex.EncodeToString(sum[:])); err != nil {
		t.Errorf("the unchanged playbook: %v", err)
	}
}

// X5 end to end: the playbook is swapped while the person is asked; the run reads the bytes the
// check approved, and its argv names the hidden copy next to the original.
func TestBotAnsiblePlaybookSwapDuringApproval(t *testing.T) {
	for _, tc := range []struct {
		name     string
		readOnly bool
	}{
		{"snapshot", false},
		{"fallback re-hash", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := newBotTestKey(t)
			p := newBotAPI(t)
			botAnsibleEnvOf(t, p, key)
			botTurnEnv(t)
			out := t.TempDir()
			t.Setenv("FAKE_ARGV_OUT", filepath.Join(out, "argv"))
			t.Setenv("FAKE_PB_OUT", filepath.Join(out, "playbook"))
			fakeAnsibleScript(t, "ansible-playbook", `if [ "$1" = "-i" ] && [ "$3" = "--list-hosts" ]; then
  echo '  hosts (1):'
  echo '    scout'
  exit 0
fi
printf '%s\n' "$@" > "$FAKE_ARGV_OUT"
for a in "$@"; do case "$a" in *site.yml*) cat "$a" > "$FAKE_PB_OUT";; esac; done
exit 0
`)
			fakeSSHScript(t, "exit 0\n")
			capturePterm(t)

			dir := t.TempDir()
			playbook := filepath.Join(dir, "site.yml")
			orig := []byte("- hosts: all\n  become: false\n  tasks: []\n")
			swapped := []byte("- hosts: all\n  become: true\n  tasks: []\n")
			if err := os.WriteFile(playbook, orig, 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.readOnly {
				if err := os.Chmod(dir, 0o555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			}
			// The check is held, and the playbook is swapped while the person decides.
			checks := 0
			p.onFunc("POST", "/council/device/check", func(rec) (int, string) {
				checks++
				if checks == 1 {
					if err := os.WriteFile(playbook, swapped, 0o644); err != nil {
						t.Errorf("swap the playbook: %v", err)
					}
					return 200, `{"decision":"confirm","approval":{"id":"apr_9","summary":"run site.yml as root"}}`
				}
				return 200, `{"decision":"allow","class":"change","grant":{"token":"tbg_a","expiresAt":1,"devices":["scout"]}}`
			})
			p.on("GET", "/council/approvals/apr_9", 200, `{"id":"apr_9","kind":"device","state":"approved","live":true,"summary":"run site.yml as root"}`)

			_, errStr, err := runRealRoot(t, "ansible-playbook", playbook)
			if tc.readOnly {
				// No copy could be made: the original changed, so tnctl refuses before the start.
				if exitCodeOf(err) != codeUsage || !strings.Contains(err.Error()+errStr, "changed after it was checked") {
					t.Errorf("exit %d: %v%s", exitCodeOf(err), err, errStr)
				}
				if _, err := os.Stat(os.Getenv("FAKE_ARGV_OUT")); err == nil {
					t.Error("the tool ran with the changed playbook")
				}
				return
			}
			if err != nil {
				t.Fatalf("ansible-playbook: %v\n%s", err, errStr)
			}
			argv, err := os.ReadFile(os.Getenv("FAKE_ARGV_OUT"))
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimRight(string(argv), "\n"), "\n")
			if len(lines) < 3 || lines[0] != "-i" || lines[2] == playbook || filepath.Dir(lines[2]) != dir {
				t.Errorf("the run's argv does not name a hidden copy in %s: %q", dir, lines)
			}
			if !strings.HasPrefix(filepath.Base(lines[2]), ".site.yml.tnctl-") {
				t.Errorf("the copy %q is not hidden", lines[2])
			}
			got, err := os.ReadFile(os.Getenv("FAKE_PB_OUT"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, orig) {
				t.Errorf("the tool read %q, want the approved bytes", got)
			}
			if _, err := os.Stat(lines[2]); !os.IsNotExist(err) {
				t.Errorf("the copy %s outlived the run", lines[2])
			}
		})
	}
}

// X13: the 10m bot cap is for applied and ready only; a published wait polls the platform alone.
func TestBotPublishedWaitTakesALongTimeout(t *testing.T) {
	p := newBotAPI(t)
	e := botEnv(t, p)
	capturePterm(t)
	p.on("GET", "/fleet/teknoir-demo/config/scout/resource", 200, jsonOf(t, notebookDetail(nil)))
	p.on("PATCH", "/fleet/teknoir-demo/config/scout/overrides/resource", 200, writeOK(nbID, "r2"))
	p.on("GET", "/fleet/teknoir-demo/config/scout", 200, jsonOf(t, viewAt("r2", "active", "")))

	if _, errs, err := runCLI(t, e, "config", "set", "scout", nbID, "replicas=2", "--wait=published", "--timeout", "15m"); err != nil {
		t.Fatalf("a 15m published write wait: %v\n%s", err, errs)
	}
	if _, errs, err := runCLI(t, e, "config", "wait", "scout", "--for", "published", "--timeout", "20m"); err != nil {
		t.Fatalf("a 20m published wait: %v\n%s", err, errs)
	}

	// applied still carries its seconds to the device check, and keeps the cap.
	botTurnEnv(t)
	if _, _, err := runCLI(t, e, "config", "wait", "scout", "--for", "applied", "--timeout", "15m"); exitCodeOf(err) != codeUsage || !strings.Contains(err.Error(), "at most 10m") {
		t.Errorf("applied with 15m: exit %d: %v", exitCodeOf(err), err)
	}
}

// X13: a published write with no timeout of its own is not capped either: --timeout 0 means the
// wait's default.
func TestBotPublishedWaitTakesZeroTimeout(t *testing.T) {
	p := newBotAPI(t)
	e := botEnv(t, p)
	capturePterm(t)
	p.on("PATCH", "/fleet/teknoir-demo/config/scout/overrides/resource", 200, writeOK(nbID, "r2"))
	p.on("GET", "/fleet/teknoir-demo/config/scout", 200, jsonOf(t, viewAt("r2", "active", "")))
	if _, errs, err := runCLI(t, e, "config", "set", "scout", nbID, "replicas=2", "--wait=published", "--timeout", "0"); err != nil {
		t.Fatalf("--timeout 0: %v\n%s", err, errs)
	}
}

// ---------- X0: the other pre-write helpers ----------
//
// config off, config off --app, config remove and config add each had a pre-write device check of
// their own. Like waiter.prepare before C6, they must not mint a grant before a write the platform
// may hold for an approval longer than the grant lives: the check comes from the wait, after the
// write and its approval, with the wait's own seconds.

// botScoutView points a fixture view at the bot's own robot.
func botScoutView(v *api.ConfigTargetView) *api.ConfigTargetView {
	v.Target = api.ConfigTargetRef{Kind: "robot", Name: "scout", Device: "scout", Robot: "scout"}
	return v
}

// botHeldWrite is the 428 of a write the platform holds for a person's OK.
const botHeldWrite = `{"error":{"name":"ApprovalRequired","message":"the person must approve this"},"approval":{"id":"apr_1","live":true,"summary":"held for the person"}}`

// botGrant is the device check's allow answer.
const botGrant = `{"decision":"allow","class":"read","grant":{"token":"tbg_a","expiresAt":1,"devices":["scout"],"root":true}}`

// botHeldApproval answers the approval polls of a held write: pending for two polls, then done with
// body as the write's stored result. It returns the poll count.
func botHeldApproval(t *testing.T, p *botAPI, body string) *int {
	t.Helper()
	polls := 0
	p.onFunc("GET", "/council/approvals/apr_1", func(rec) (int, string) {
		polls++
		if polls < 3 {
			return 200, `{"id":"apr_1","kind":"platform","state":"pending","live":true,"summary":"held for the person"}`
		}
		return 200, `{"id":"apr_1","kind":"platform","state":"done","live":true,"decidedBy":"anders","result":{"status":200,"by":"hub","body":` + strconvQuote(body) + `}}`
	})
	return &polls
}

// botCheckAfterWrite asserts that the one device check came after the write write picks out of the
// requests and after the last approval poll, and that it carried the wait's own seconds.
func botCheckAfterWrite(t *testing.T, p *botAPI, write func(rec) bool, seconds int) {
	t.Helper()
	p.mu.Lock()
	firstWrite, firstCheck, lastPoll := -1, -1, -1
	for i, r := range p.reqs {
		if r.Method == "POST" && r.Path == "/council/device/check" && firstCheck < 0 {
			firstCheck = i
			continue
		}
		if firstWrite < 0 && write(r) {
			firstWrite = i
		}
		if r.Method == "GET" && strings.HasPrefix(r.Path, "/council/approvals/") {
			lastPoll = i
		}
	}
	p.mu.Unlock()
	if firstCheck < 0 {
		t.Fatal("the wait never checked the device")
	}
	if firstWrite < 0 {
		t.Fatal("the held write was never sent")
	}
	if lastPoll < 0 {
		t.Fatal("the write was not held for an approval")
	}
	if firstCheck < firstWrite || firstCheck < lastPoll {
		t.Errorf("the device check (request %d) came before the write (%d) or its approval (%d)", firstCheck, firstWrite, lastPoll)
	}
	checks := p.seen("POST", "/council/device/check")
	if len(checks) != 1 {
		t.Fatalf("%d device checks, want one", len(checks))
	}
	if req := checkBody(t, checks[0]); req.Verb != "config-wait" || req.Seconds != seconds {
		t.Errorf("the wait's check: %+v, want config-wait with the wait's own %ds", req, seconds)
	}
}

// botGoneDevice answers the probes of a helm item that is on the robot at the first probe and gone
// from the second. The probe's script names the release, so a mismatch is caught here.
func botGoneDevice(t *testing.T, release, targetNS string) *fakeExec {
	t.Helper()
	probes := 0
	return &fakeExec{run: func(script string) (execResult, error) {
		probes++
		if !strings.Contains(script, release) || !strings.Contains(script, targetNS) {
			t.Errorf("probe script: %s", script)
		}
		if probes == 1 {
			return execResult{Stdout: sectionMark + "obj\nhelmchart.helm.cattle.io/" + release + "\n" +
				sectionMark + "release\nsecret/sh.helm.release.v1." + release + ".v1\n"}, nil
		}
		return execResult{Stdout: sectionMark + "obj\n\n" + sectionMark + "release\nNo resources found in " + targetNS + " namespace.\n" +
			sectionMark + "deletejob\n" + `{"metadata":{"name":"helm-delete-` + release + `"},"status":{"conditions":[{"type":"Complete","status":"True"}],"succeeded":1}}` + "\n"}, nil
	}}
}

// X0: config off <item> --wait=applied.
func TestBotConfigOffWaitsForItsGrantAfterTheWrite(t *testing.T) {
	p := newBotAPI(t)
	e := botEnv(t, p)
	botTurnEnv(t)
	capturePterm(t)

	p.on("GET", "/fleet/teknoir-demo/config/scout", 200, jsonOf(t, botScoutView(offView(api.StateOff, true))))
	p.onFunc("PATCH", "/fleet/teknoir-demo/config/scout/overrides/resource", func(r rec) (int, string) {
		if strings.Contains(r.Query, "dryRun=1") {
			return 200, offWrite(nbID, true, false, offImpact(""))
		}
		return 428, botHeldWrite
	})
	polls := botHeldApproval(t, p, offWrite(nbID, false, false, offImpact("")))
	p.on("POST", "/council/device/check", 200, botGrant)
	e.newExec = func(context.Context, string, string, string) (deviceExec, error) {
		return botGoneDevice(t, "notebook", "notebook-ns"), nil
	}

	_, errs, err := runCLI(t, e, "config", "off", "scout", nbID, "--wait=applied", "--timeout", "1m")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if *polls < 3 {
		t.Fatalf("the write was not held for the approval: %d polls", *polls)
	}
	if !strings.Contains(errs, "applied after") {
		t.Errorf("the wait did not reach applied:\n%s", errs)
	}
	botCheckAfterWrite(t, p, func(r rec) bool {
		return r.Method == "PATCH" && r.Path == "/fleet/teknoir-demo/config/scout/overrides/resource" && !strings.Contains(r.Query, "dryRun=1")
	}, 60)
}

// X0: config off --app <app> --wait=applied.
func TestBotConfigOffAppWaitsForItsGrantAfterTheWrite(t *testing.T) {
	p := newBotAPI(t)
	e := botEnv(t, p)
	botTurnEnv(t)
	capturePterm(t)

	p.on("GET", "/fleet/teknoir-demo/config/scout", 200, jsonOf(t, botScoutView(offView(api.StateOff, true))))
	p.onFunc("PATCH", "/fleet/teknoir-demo/config/scout/overrides/application/off", func(r rec) (int, string) {
		if strings.Contains(r.Query, "dryRun=1") {
			return 200, appOffAnswer(true, "")
		}
		return 428, botHeldWrite
	})
	polls := botHeldApproval(t, p, appOffAnswer(false, ""))
	p.on("POST", "/council/device/check", 200, botGrant)
	e.newExec = func(context.Context, string, string, string) (deviceExec, error) {
		return botGoneDevice(t, "notebook", "notebook-ns"), nil
	}

	_, errs, err := runCLI(t, e, "config", "off", "scout", "--app", "apps/mock-vision", "--wait=applied", "--timeout", "1m")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if *polls < 3 {
		t.Fatalf("the write was not held for the approval: %d polls", *polls)
	}
	if !strings.Contains(errs, "applied after") {
		t.Errorf("the wait did not reach applied:\n%s", errs)
	}
	botCheckAfterWrite(t, p, func(r rec) bool {
		return r.Method == "PATCH" && r.Path == "/fleet/teknoir-demo/config/scout/overrides/application/off" && !strings.Contains(r.Query, "dryRun=1")
	}, 60)
}

// X0: config remove --wait=applied.
func TestBotConfigRemoveWaitsForItsGrantAfterTheWrite(t *testing.T) {
	p := newBotAPI(t)
	e := botEnv(t, p)
	botTurnEnv(t)
	capturePterm(t)

	// The hash before the delete, then the config published without the item.
	gets := 0
	p.onFunc("GET", "/fleet/teknoir-demo/config/scout", func(rec) (int, string) {
		gets++
		v := localView(false)
		if gets > 1 {
			v = localView(true)
		}
		return 200, jsonOf(t, botScoutView(v))
	})
	p.onFunc("DELETE", "/fleet/teknoir-demo/config/scout/local", func(r rec) (int, string) {
		if strings.Contains(r.Query, "dryRun=1") {
			return 200, removedBody(llmID, true, "")
		}
		return 428, botHeldWrite
	})
	polls := botHeldApproval(t, p, removedBody(llmID, false, ""))
	p.on("POST", "/council/device/check", 200, botGrant)
	e.newExec = func(context.Context, string, string, string) (deviceExec, error) {
		return botGoneDevice(t, "local-llm", "llm-ns"), nil
	}

	_, errs, err := runCLI(t, e, "config", "remove", "scout", llmID, "--wait=applied", "--timeout", "1m")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if *polls < 3 {
		t.Fatalf("the write was not held for the approval: %d polls", *polls)
	}
	if !strings.Contains(errs, "applied after") {
		t.Errorf("the wait did not reach applied:\n%s", errs)
	}
	botCheckAfterWrite(t, p, func(r rec) bool {
		return r.Method == "DELETE" && r.Path == "/fleet/teknoir-demo/config/scout/local" && !strings.Contains(r.Query, "dryRun=1")
	}, 60)
}

// X0: config add --wait=applied.
func TestBotConfigAddWaitsForItsGrantAfterTheWrite(t *testing.T) {
	p := newBotAPI(t)
	e := botEnv(t, p)
	botTurnEnv(t)
	capturePterm(t)

	// The hash before the add, then the config with the item.
	gets := 0
	p.onFunc("GET", "/fleet/teknoir-demo/config/scout", func(rec) (int, string) {
		gets++
		h := "h1"
		if gets > 1 {
			h = "h2"
		}
		return 200, jsonOf(t, botScoutView(addedView(h, true)))
	})
	p.on("PUT", "/fleet/teknoir-demo/config/scout/local", 428, botHeldWrite)
	p.on("GET", "/fleet/teknoir-demo/config/scout/resource", 200, renderedDetail(stampV2, 1))
	polls := botHeldApproval(t, p, writeResult(whoamiID, "replace", false, storedDeployment("whoami", "traefik/whoami:v1.11.0", stampV2, 1), nil))
	p.on("POST", "/council/device/check", 200, botGrant)
	probes := 0
	e.newExec = func(context.Context, string, string, string) (deviceExec, error) {
		return &fakeExec{run: func(script string) (execResult, error) {
			probes++
			if probes == 1 {
				return execResult{Stdout: probeOutput(map[string]string{"obj": "", "pods": "{}"})}, nil
			}
			return execResult{Stdout: probeOutput(map[string]string{"obj": deployOnDevice(stampV2, 2, 2, 1, 0, 0), "pods": "{}"})}, nil
		}}, nil
	}

	_, errs, err := runCLI(t, e, "config", "add", "scout", "-f", tempFile(t, "w.yaml", whoamiYAML), "--replace", "--wait=applied", "--timeout", "1m")
	if err != nil {
		t.Fatalf("%v\n%s", err, errs)
	}
	if *polls < 3 {
		t.Fatalf("the write was not held for the approval: %d polls", *polls)
	}
	if !strings.Contains(errs, "applied after") {
		t.Errorf("the wait did not reach applied:\n%s", errs)
	}
	botCheckAfterWrite(t, p, func(r rec) bool {
		return r.Method == "PUT" && r.Path == "/fleet/teknoir-demo/config/scout/local"
	}, 60)
}
