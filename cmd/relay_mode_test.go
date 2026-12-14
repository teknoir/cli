package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/teknoir/cli/pkg/council/relay"
	"github.com/teknoir/cli/pkg/hostagent"
	"golang.org/x/oauth2"
)

// relayRig stands up a real loopback relay.Server backed by a fake bot API and fake host agent.
type relayRig struct {
	botAPI    *botAPI
	hostSrv   *httptest.Server
	hostReqs  []hostagent.RunRequest
	relay     *relay.Server
	relaySrv  *httptest.Server
	relayAddr string
}

func newRelayRig(t *testing.T) *relayRig {
	t.Helper()
	p := newBotAPI(t)
	rig := &relayRig{botAPI: p}
	rig.hostSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req hostagent.RunRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		rig.hostReqs = append(rig.hostReqs, req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hostagent.RunResult{
			State:  hostagent.StateDone,
			Exit:   0,
			Output: "host-ok\n",
		})
	}))
	t.Cleanup(rig.hostSrv.Close)

	srv, err := relay.New(relay.Config{
		APIBase:      p.srv.URL + "/api/device/bot/v1",
		KeyFile:      p.keyFile,
		HostAgentURL: rig.hostSrv.URL,
	})
	if err != nil {
		t.Fatalf("relay.New: %v", err)
	}
	rig.relay = srv
	rig.relaySrv = httptest.NewServer(srv)
	rig.relayAddr = rig.relaySrv.URL
	t.Cleanup(rig.relaySrv.Close)
	return rig
}

func setupRelayEnv(t *testing.T, rig *relayRig) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(envBotAPI, "")
	t.Setenv(envBotKeyFile, "")
	t.Setenv(envBotRelay, rig.relayAddr)
	t.Setenv(envBotNamespace, "teknoir-demo")
	t.Setenv(envBotName, "scout")
	t.Setenv(envBotDomain, "teknoir.cloud")
	t.Setenv(envBotTaskToken, "")
	t.Setenv(envBotTurn, "")
	t.Setenv(envBotClaim, "")
	t.Setenv(envProfile, "")
	asProfile = ""
	loginPersonal = false
	loginCheckOnly = false
	t.Cleanup(func() {
		asProfile = ""
		loginPersonal = false
		loginCheckOnly = false
	})
	return home
}

func runRealRootWithIn(t *testing.T, stdin string, args ...string) (string, string, error) {
	t.Helper()
	var out, errb bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&errb)
	rootCmd.SetIn(strings.NewReader(stdin))
	oldNS, oldOut, oldDomain, oldCfg, oldAs := namespace, outputFlag, domain, cfgFile, asProfile
	rootCmd.SetArgs(args)
	c, err := rootCmd.ExecuteContextC(context.Background())
	rootCmd.SetArgs(nil)
	rootCmd.SetOut(nil)
	rootCmd.SetErr(nil)
	rootCmd.SetIn(nil)
	if c == nil {
		c = rootCmd
	}
	resetFlagSet(t, c.Flags())
	resetFlagSet(t, rootCmd.PersistentFlags())
	namespace, outputFlag, domain, cfgFile, asProfile = oldNS, oldOut, oldDomain, oldCfg, oldAs
	return out.String(), errb.String(), err
}

func TestRelayModeWhoamiAndFleet(t *testing.T) {
	rig := newRelayRig(t)
	rig.botAPI.on("GET", "/whoami", 200, botWhoamiBody)
	rig.botAPI.on("GET", "/fleet/teknoir-demo/robots", 200, `[]`)
	home := setupRelayEnv(t, rig)

	out, _, err := runRealRoot(t, "whoami")
	if err != nil {
		t.Fatalf("whoami via relay: %v", err)
	}
	want := "TeknoirBot scout through the council relay, acting at read (teamspace teknoir-demo, for a@b.c, unit Karlstad (se-karlstad))\n"
	if out != want {
		t.Fatalf("whoami output:\n got: %q\nwant: %q", out, want)
	}

	// JSON output works and no ~/.tnctl.yaml is created.
	outJSON, _, err := runRealRoot(t, "whoami", "-o", "json")
	if err != nil {
		t.Fatalf("whoami -o json via relay: %v", err)
	}
	if !json.Valid([]byte(outJSON)) {
		t.Fatalf("whoami -o json invalid: %q", outJSON)
	}
	if _, err := os.Stat(filepath.Join(home, ".tnctl.yaml")); !os.IsNotExist(err) {
		t.Fatalf("relay mode created ~/.tnctl.yaml")
	}

	// Fleet read goes through relay without any bot key in env.
	capturePterm(t)
	_, _, err = runRealRoot(t, "robots", "-o", "json")
	if err != nil {
		t.Fatalf("robots via relay: %v", err)
	}
}

func TestRelayModeHostRunRequiresTaskTokenAndBindsTurn(t *testing.T) {
	rig := newRelayRig(t)
	setupRelayEnv(t, rig)

	// Without task token: refused outside a council turn.
	_, _, err := runRealRoot(t, "host", "run", "--", "uptime")
	if err == nil || exitCodeOf(err) != codeUsage {
		t.Fatalf("host run without task token: got %v (code %d), want usage error", err, exitCodeOf(err))
	}

	// With a valid task token: routes through /v1/host/run and relay binds turn/claim/member.
	tok, revoke, err := rig.relay.Tokens().Issue(relay.TaskGrant{
		Turn:     "trn_real",
		Claim:    "clm_real",
		Member:   "coder",
		Deadline: time.Now().Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()
	t.Setenv(envBotTaskToken, tok)
	t.Setenv(envBotTurn, "trn_forged")
	t.Setenv(envBotClaim, "clm_forged")

	out, _, err := runRealRoot(t, "host", "run", "--", "uptime")
	if err != nil {
		t.Fatalf("host run via relay: %v", err)
	}
	if out != "host-ok\n" {
		t.Fatalf("host run output = %q, want host-ok\\n", out)
	}
	if len(rig.hostReqs) != 1 {
		t.Fatalf("expected 1 host request, got %d", len(rig.hostReqs))
	}
	req := rig.hostReqs[0]
	if req.Turn != "trn_real" || req.Claim != "clm_real" || req.Member != "coder" {
		t.Fatalf("relay did not overwrite host run turn/claim/member: %+v", req)
	}

	// Non-loopback TEKNOIRBOT_RELAY is refused by host run before sending task token.
	t.Setenv(envBotRelay, "http://10.0.0.5:8091")
	_, _, err = runRealRoot(t, "host", "run", "--", "uptime")
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("host run with non-loopback relay: got %v, want loopback refusal", err)
	}
}

func TestRelayModeRefusesCouncilServeAndBadRelayAddr(t *testing.T) {
	rig := newRelayRig(t)
	setupRelayEnv(t, rig)

	// council serve is refused in relay mode.
	_, _, err := runRealRoot(t, "council", "serve")
	if err == nil || exitCodeOf(err) != codeAuth {
		t.Fatalf("council serve in relay mode: got %v (code %d), want codeAuth", err, exitCodeOf(err))
	}

	// Direct bot mode refuses non-loopback --relay before starting turns.
	t.Setenv(envBotRelay, "")
	t.Setenv(envBotAPI, rig.botAPI.srv.URL+"/api/device/bot/v1")
	t.Setenv(envBotKeyFile, rig.botAPI.keyFile)
	_, _, err = runRealRoot(t, "council", "serve", "--relay", "0.0.0.0:8091")
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("council serve --relay 0.0.0.0: got %v, want loopback error", err)
	}
}

func TestRelayModePersonalLoginOptInAndProfiles(t *testing.T) {
	rig := newRelayRig(t)
	rig.botAPI.on("GET", "/whoami", 200, botWhoamiBody)
	home := setupRelayEnv(t, rig)

	// 1. Plain `tnctl login` explains --personal and exits codeAuth.
	_, _, err := runRealRoot(t, "login")
	if err == nil || exitCodeOf(err) != codeAuth || !strings.Contains(err.Error(), "tnctl login --personal") {
		t.Fatalf("plain login in relay mode: got %v (code %d)", err, exitCodeOf(err))
	}

	// 2. `tnctl login --personal --check` is rejected cleanly.
	_, _, err = runRealRoot(t, "login", "--personal", "--check")
	if err == nil || exitCodeOf(err) != codeUsage {
		t.Fatalf("login --personal --check: got %v (code %d)", err, exitCodeOf(err))
	}

	// 3. `tnctl login --personal` cancels unless user types "yes".
	origFlow := loginDeviceFlow
	t.Cleanup(func() { loginDeviceFlow = origFlow })
	flowCalled := false
	seenNoBrowser := false
	loginDeviceFlow = func(_ context.Context, _ *oauth2.Config, _, _, _ string) (*oauth2.Token, error) {
		flowCalled = true
		seenNoBrowser = noBrowser
		return &oauth2.Token{
			AccessToken:  "personal-access-token",
			RefreshToken: "personal-refresh-token",
			Expiry:       time.Now().Add(time.Hour),
		}, nil
	}

	_, stderr, err := runRealRootWithIn(t, "no\n", "login", "--personal")
	if err == nil || exitCodeOf(err) != codeUsage || !strings.Contains(stderr, personalLoginWarning) {
		t.Fatalf("cancelled personal login: err=%v stderr=%q", err, stderr)
	}
	if flowCalled {
		t.Fatalf("device flow ran even though confirmation was 'no'")
	}

	// 4. `tnctl --as me` fails cleanly before personal.yaml exists.
	_, _, err = runRealRoot(t, "--as", "me", "whoami")
	if err == nil || exitCodeOf(err) != codeAuth || !strings.Contains(err.Error(), "tnctl login --personal") {
		t.Fatalf("--as me without personal.yaml: got %v (code %d)", err, exitCodeOf(err))
	}

	// 5. Confirming "yes" writes ~/.config/tnctl/personal.yaml (0600) with noBrowser=true.
	// Pollute global viper first to verify personal.yaml does not inherit stale entries.
	viper.Reset()
	viper.Set("domain", "stale.example.com")
	stdout, stderr, err := runRealRootWithIn(t, "yes\n", "login", "--personal")
	if err != nil {
		t.Fatalf("login --personal yes: %v (stderr=%q)", err, stderr)
	}
	if !flowCalled || !seenNoBrowser {
		t.Fatalf("flowCalled=%v seenNoBrowser=%v, want both true", flowCalled, seenNoBrowser)
	}
	personalPath := filepath.Join(home, ".config", "tnctl", "personal.yaml")
	if !strings.Contains(stdout, personalPath) {
		t.Fatalf("stdout missing personal path: %q", stdout)
	}
	info, err := os.Stat(personalPath)
	if err != nil {
		t.Fatalf("stat personal.yaml: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("personal.yaml mode = %o, want 0600", mode)
	}
	data, err := os.ReadFile(personalPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "personal-access-token") || strings.Contains(string(data), "stale.example.com") {
		t.Fatalf("unexpected personal.yaml contents: %s", string(data))
	}

	// 6. `tnctl --as me login` in relay mode routes through the personal login flow (warning +
	//    confirmation + forced noBrowser), never opening the shared browser.
	flowCalled = false
	seenNoBrowser = false
	_, stderrAsLogin, err := runRealRootWithIn(t, "no\n", "--as", "me", "login")
	if err == nil || exitCodeOf(err) != codeUsage || !strings.Contains(stderrAsLogin, personalLoginWarning) || flowCalled {
		t.Fatalf("--as me login cancel: err=%v flowCalled=%v stderr=%q", err, flowCalled, stderrAsLogin)
	}
	_, _, err = runRealRootWithIn(t, "yes\n", "--as", "me", "login")
	if err != nil || !flowCalled || !seenNoBrowser {
		t.Fatalf("--as me login yes: err=%v flowCalled=%v seenNoBrowser=%v", err, flowCalled, seenNoBrowser)
	}

	// 7. Normal command still uses relay mode; --as me and TNCTL_PROFILE=me turn off relay mode.
	if on, _, _, _ := relayEnabled(); !on {
		t.Fatalf("expected relayEnabled() true by default")
	}
	t.Setenv(envProfile, "me")
	if on, _, _, _ := relayEnabled(); on {
		t.Fatalf("expected relayEnabled() false with TNCTL_PROFILE=me")
	}
	// Invalid TNCTL_PROFILE does not break `tnctl version`.
	t.Setenv(envProfile, "bogus")
	if _, _, err := runRealRoot(t, "version"); err != nil {
		t.Fatalf("version with invalid TNCTL_PROFILE failed: %v", err)
	}

	// 7. Invalid --as value and --as me + --config are refused.
	t.Setenv(envProfile, "")
	_, _, err = runRealRoot(t, "--as", "other", "whoami")
	if err == nil || exitCodeOf(err) != codeUsage {
		t.Fatalf("--as other: got %v (code %d)", err, exitCodeOf(err))
	}
	_, _, err = runRealRoot(t, "--as", "me", "--config", "/tmp/x.yaml", "whoami")
	if err == nil || exitCodeOf(err) != codeUsage {
		t.Fatalf("--as me --config: got %v (code %d)", err, exitCodeOf(err))
	}

	// 8. Inside a council turn (TEKNOIRBOT_TASK_TOKEN set):
	//    - inherited TNCTL_PROFILE=me is ignored (bot stays on relay)
	//    - explicit --as me is refused
	//    - login --personal is refused by botTurnRefused
	t.Setenv(envBotTaskToken, "tbt_turn_token")
	t.Setenv(envProfile, "me")
	if on, _, _, _ := relayEnabled(); !on {
		t.Fatalf("inherited TNCTL_PROFILE=me bypassed relay inside a council turn")
	}
	_, _, err = runRealRoot(t, "--as", "me", "whoami")
	if err == nil || exitCodeOf(err) != codeUsage {
		t.Fatalf("explicit --as me inside council turn: got %v (code %d)", err, exitCodeOf(err))
	}
	_, _, err = runRealRoot(t, "login", "--personal")
	if err == nil || exitCodeOf(err) != codeUsage {
		t.Fatalf("login --personal inside council turn: got %v (code %d)", err, exitCodeOf(err))
	}
}
