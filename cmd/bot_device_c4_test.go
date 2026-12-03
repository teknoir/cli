package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teknoir/cli/pkg/api"
	wgapi "github.com/teknoir/wg-tunnel/pkg/api"
)

// The C4 tests (stage 3b): port-forward and ansible / ansible-playbook in bot mode. No test here
// touches the network beyond a loopback listener, and none reads ~/.tnctl.yaml.

// shortTmp points TMPDIR at a short directory: an ssh agent's unix socket path has a limit of about
// 100 bytes, and the test runner's own temporary directory can be deep enough to exceed it.
func shortTmp(t *testing.T) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "tnctl-c4-")
	if err != nil {
		t.Skipf("no short temporary directory: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("TMPDIR", dir)
}

// ---------- port-forward ----------

// fakeForwardSession is a forwardSession that dials through dial; nothing else is needed.
type fakeForwardSession struct {
	dial func(ctx context.Context) (net.Conn, error)
}

func (f *fakeForwardSession) DialService(ctx context.Context, _ string) (net.Conn, error) {
	return f.dial(ctx)
}
func (f *fakeForwardSession) Path() string          { return wgapi.PathHub }
func (f *fakeForwardSession) Done() <-chan struct{} { return nil }
func (f *fakeForwardSession) Err() error            { return nil }

// botForwardNoCheck is the refusal of a port-forward the platform denies.
func noopForwardSession() forwardSession {
	return &fakeForwardSession{dial: func(context.Context) (net.Conn, error) {
		return nil, errors.New("no tunnel in tests")
	}}
}

// Every form a bot does not have is refused with exit 2 before any call.
func TestBotPortForwardFlagRules(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"scout", "grafana"}, "a bot forwards with -- <command>, or for a while with --for 5m"},
		{[]string{"scout", "grafana", "--for", "11m"}, "--for must be 1s to 10m in bot mode"},
		{[]string{"scout", "ssh", "--", "true"}, "a bot reaches ssh through tnctl exec"},
		{[]string{"scout", "22", "--", "true"}, "a bot reaches ssh through tnctl exec"},
		{[]string{"scout", "8080:grafana", "--", "true"}, "a bot forwards over WireGuard only"},
		{[]string{"scout", "grafana", "--to", "127.0.0.1:80", "--for", "1m"}, "a bot forwards over WireGuard only"},
		{[]string{"scout", "grafana", "--port", "8080", "--for", "1m"}, "not --port"},
		{[]string{"scout", "Grafana!", "--for", "1m"}, "is not a service ID"},
	}
	for _, c := range cases {
		t.Run(strings.Join(c.args, " "), func(t *testing.T) {
			p := newBotAPI(t)
			botEnv(t, p)
			botTurnEnv(t)
			capturePterm(t)
			_, _, err := runRealRoot(t, append([]string{"port-forward"}, c.args...)...)
			if err == nil || exitCodeOf(err) != codeUsage || !strings.Contains(err.Error(), c.want) {
				t.Errorf("exit %d: %v, want exit 2 with %q", exitCodeOf(err), err, c.want)
			}
			if n := p.count(); n != 0 {
				t.Errorf("%d requests were sent", n)
			}
		})
	}
}

// Outside a council turn a bot forwards nothing.
func TestBotPortForwardOutsideATurn(t *testing.T) {
	p := newBotAPI(t)
	botEnv(t, p)
	capturePterm(t)
	_, _, err := runRealRoot(t, "port-forward", "scout", "grafana", "--", "true")
	if err == nil || exitCodeOf(err) != codeUsage || !strings.Contains(err.Error(), "device commands run only inside a council turn") {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
	if n := p.count(); n != 0 {
		t.Errorf("%d requests were sent", n)
	}
}

// The check one bot forward asks: the service, no command, no root, 2m for a run-through.
func TestBotPortForwardCheckRequest(t *testing.T) {
	req := botForwardRequest("scout", "grafana", []string{"curl", "-s", "http://x"}, 0)
	if req.Verb != "port-forward" || req.Root || req.Command != "" || req.Service != "grafana" ||
		len(req.Devices) != 1 || req.Devices[0] != "scout" || req.Seconds != 120 {
		t.Errorf("request %+v", req)
	}
	if req.LocalCommand != "curl -s http://x" {
		t.Errorf("localCommand %q", req.LocalCommand)
	}
	// --for: the duration's own seconds, and no local command.
	for _, c := range []struct {
		d    time.Duration
		want int
	}{{time.Second, 1}, {90 * time.Second, 90}, {5 * time.Minute, 300}, {10 * time.Minute, 600}} {
		req := botForwardRequest("scout", "grafana", nil, c.d)
		if req.Seconds != c.want || req.LocalCommand != "" || req.Command != "" {
			t.Errorf("--for %s: %+v", c.d, req)
		}
	}
}

// The run-through command sees the forward and nothing that could reach the device itself.
func TestBotForwardEnv(t *testing.T) {
	t.Setenv(envBotDeviceGrant, "tbg_inherited")
	t.Setenv(envActReport, "/tmp/report.json")
	env := botForwardEnv(43210)
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, envForwardPort+"=43210") || !strings.Contains(joined, envForwardURL+"=http://127.0.0.1:43210") {
		t.Errorf("the forward is not in the environment:\n%s", joined)
	}
	for _, bad := range []string{envBotDeviceGrant + "=", envActReport + "="} {
		if strings.Contains(joined, bad) {
			t.Errorf("the run-through command's environment carries %s", bad)
		}
	}
}

// The forward relays bytes between the local client and the device-side service. The helper is
// this test binary (its TestMain clears TNCTL_*, so the listening port reaches it through a file).
func TestBotForwardRelays(t *testing.T) {
	dir := t.TempDir()
	portFile := filepath.Join(dir, "port")
	out := filepath.Join(dir, "relay.out")
	t.Setenv("C4_FORWARD_CLIENT", "1")
	t.Setenv("C4_FORWARD_PORT_FILE", portFile)
	t.Setenv("C4_FORWARD_OUT", out)
	dial := func(context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer func() { _ = server.Close() }()
			buf := make([]byte, 64)
			n, _ := server.Read(buf)
			_, _ = server.Write(append([]byte("echo:"), buf[:n]...))
		}()
		return client, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := runBotForward(ctx, botForwardOptions{
		domain: "teknoir.cloud", namespace: "teknoir-demo", device: "scout", service: "grafana",
		command: []string{os.Args[0], "-test.run=^TestBotForwardRelayHelper$", "-test.v"},
		stdout:  os.Stderr, stderr: os.Stderr,
		dial: func(context.Context) (forwardSession, error) { return &fakeForwardSession{dial: dial}, nil },
		listening: func(port int) {
			_ = os.WriteFile(portFile, []byte(strconv.Itoa(port)), 0o600)
		},
	})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "echo:ping\n" {
		t.Errorf("the relay delivered %q", b)
	}
}

// TestBotForwardRelayHelper is the local client of TestBotForwardRelays, run as a child process.
func TestBotForwardRelayHelper(t *testing.T) {
	if os.Getenv("C4_FORWARD_CLIENT") != "1" {
		return
	}
	b, err := os.ReadFile(os.Getenv("C4_FORWARD_PORT_FILE"))
	if err != nil {
		t.Fatalf("the forward's port: %v", err)
	}
	port := strings.TrimSpace(string(b))
	conn, err := net.Dial("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatalf("the forward is not reachable at %s: %v", port, err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte("ping\n")); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("C4_FORWARD_OUT"), got, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A run-through command's own exit code is tnctl's, and a timeout is exit 1 with its text.
func TestBotForwardCommandExit(t *testing.T) {
	newOpts := func(cmd []string) botForwardOptions {
		return botForwardOptions{
			domain: "teknoir.cloud", namespace: "teknoir-demo", device: "scout", service: "grafana",
			command: cmd, stdout: io.Discard, stderr: io.Discard,
			dial: func(context.Context) (forwardSession, error) { return noopForwardSession(), nil },
		}
	}
	err := runBotForward(context.Background(), newOpts([]string{"sh", "-c", "exit 7"}))
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != 7 {
		t.Errorf("a command's exit 7: %v", err)
	}

	old := botForwardCommandCap
	botForwardCommandCap = 200 * time.Millisecond
	t.Cleanup(func() { botForwardCommandCap = old })
	start := time.Now()
	err = runBotForward(context.Background(), newOpts([]string{"sh", "-c", "sleep 5"}))
	if err == nil || exitCodeOf(err) != codeError || !strings.Contains(err.Error(), "the command did not finish within 200ms") {
		t.Errorf("timeout: exit %d: %v", exitCodeOf(err), err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("the timeout took %s", elapsed)
	}
}

// --for prints the URL and serves until the duration ends.
func TestBotForwardFor(t *testing.T) {
	var out, errOut bytes.Buffer
	var port int
	start := time.Now()
	err := runBotForward(context.Background(), botForwardOptions{
		domain: "teknoir.cloud", namespace: "teknoir-demo", device: "scout", service: "grafana",
		duration: 150 * time.Millisecond,
		stdout:   &out, stderr: &errOut,
		dial: func(context.Context) (forwardSession, error) {
			return &fakeForwardSession{dial: func(context.Context) (net.Conn, error) {
				return nil, errors.New("no device in this test")
			}}, nil
		},
		listening: func(p int) { port = p },
	})
	if err != nil {
		t.Fatalf("--for: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("--for 150ms took %s", elapsed)
	}
	if port == 0 || out.String() != "http://127.0.0.1:"+strconv.Itoa(port)+"\n" {
		t.Errorf("stdout %q, port %d", out.String(), port)
	}
}

// The command form through the CLI: the check first, then the forward for the command, which gets
// the forward's URL and exit code.
func TestBotPortForwardCommand(t *testing.T) {
	p := newBotAPI(t)
	p.on("POST", "/council/device/check", 200,
		`{"decision":"allow","class":"read","grant":{"token":"tbg_a","expiresAt":1,"devices":["scout"]}}`)
	botEnv(t, p)
	botTurnEnv(t)
	capturePterm(t)
	var dialled wgForwardOptions
	old := botForwardTunnel
	botForwardTunnel = func(_ context.Context, _ *api.Fleet, _ string, o wgForwardOptions) (forwardSession, error) {
		dialled = o
		return noopForwardSession(), nil
	}
	t.Cleanup(func() { botForwardTunnel = old })
	outFile := filepath.Join(t.TempDir(), "out")
	t.Setenv("C4_COMMAND_OUT", outFile)
	if _, _, err := runRealRoot(t, "port-forward", "scout", "grafana", "--",
		"sh", "-c", "printf '%s %s' \"$TNCTL_FORWARD_PORT\" \"$TNCTL_FORWARD_URL\" > \"$C4_COMMAND_OUT\""); err != nil {
		t.Fatalf("port-forward: %v", err)
	}
	got := p.seen("POST", "/council/device/check")
	if len(got) != 1 {
		t.Fatalf("%d checks", len(got))
	}
	req := checkBody(t, got[0])
	if req.Verb != "port-forward" || req.Root || req.Command != "" || req.Service != "grafana" ||
		req.Seconds != 120 || len(req.Devices) != 1 || req.Devices[0] != "scout" {
		t.Errorf("request %+v", req)
	}
	if req.LocalCommand == "" {
		t.Error("the local command is not in the check")
	}
	if dialled.device != "scout" || dialled.service != "grafana" || dialled.hubURL == "" {
		t.Errorf("the tunnel was opened as %+v", dialled)
	}
	b, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(b))
	if len(fields) != 2 || fields[0] == "" || fields[1] != "http://127.0.0.1:"+fields[0] {
		t.Errorf("the command saw %q", b)
	}
}

// A refusal of the check means no tunnel and no command.
func TestBotPortForwardRefused(t *testing.T) {
	p := newBotAPI(t)
	p.on("POST", "/council/device/check", 200, `{"decision":"refuse","code":"forbidden_path","message":"not this service"}`)
	botEnv(t, p)
	botTurnEnv(t)
	capturePterm(t)
	dialled := false
	old := botForwardTunnel
	botForwardTunnel = func(context.Context, *api.Fleet, string, wgForwardOptions) (forwardSession, error) {
		dialled = true
		return noopForwardSession(), nil
	}
	t.Cleanup(func() { botForwardTunnel = old })
	_, _, err := runRealRoot(t, "port-forward", "scout", "grafana", "--", "true")
	if err == nil || exitCodeOf(err) != codeAuth || !strings.Contains(err.Error(), "not this service") {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
	if dialled {
		t.Error("the tunnel was opened after a refusal")
	}
}

// ---------- ansible argv rules ----------

func TestBotAnsibleArgvRules(t *testing.T) {
	refused := [][]string{
		{"-i", "hosts"},
		{"-ihosts"},
		{"--inventory", "hosts"},
		{"--inventory=hosts"},
		{"-c", "paramiko"},
		{"-cparamiko"},
		{"--connection=paramiko"},
		{"-u", "root"},
		{"-uroot"},
		{"--user", "root"},
		{"--user=root"},
		{"--private-key", "id_rsa"},
		{"--private-key=id_rsa"},
		{"--key-file=id_rsa"},
		{"--ssh-common-args=-oProxyCommand=x"},
		{"--ssh-extra-args", "-oFoo=bar"},
		{"--scp-extra-args=-O"},
		{"--sftp-extra-args", "-o1"},
		{"--become-method=sudo"},
		{"-M", "/tmp/mods"},
		{"-M/tmp/mods"},
		{"--module-path", "/tmp/mods"},
		{"all", "-m", "ping", "-i", "hosts"},
		// the -e forms
		{"-e", "ansible_user=root"},
		{"-eansible_connection=local"},
		{"--extra-vars={\"ansible_user\":\"root\"}"},
		{"-e", "ansible_user: root"},
	}
	for _, args := range refused {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			err := checkBotAnsibleArgv(args)
			if err == nil || exitCodeOf(err) != codeUsage {
				t.Fatalf("exit %d: %v", exitCodeOf(err), err)
			}
		})
	}

	allowed := [][]string{
		{"all", "-m", "ping"},
		{"all", "-m", "command", "-a", "echo -i /etc/hosts"},
		{"-l", "web", "--limit=db", "-b"},
		{"-a", "printf '--inventory x'"},
		{"-e", "answer=42"},
		// One k=v word: the var a's value is "1,ansible_host=evil", as parse_kv reads it (C4-fix2).
		{"--extra-vars", "a=1,ansible_host=evil"},
		{"-e", `{"answer":42}`},
		{"-m", "debug", "-a", "msg=answer: 42"},
		{"-e", `{"settings":{"ansible_user":"root"}}`}, // only a top-level key counts
		{"-a", "settings@/dev/null"},
		{"-t", "-i"},       // the value of -t is "-i", not the flag
		{"--tags=-c,dash"}, // a value starting with a dash
	}
	for _, args := range allowed {
		t.Run("ok "+strings.Join(args, " "), func(t *testing.T) {
			if err := checkBotAnsibleArgv(args); err != nil {
				t.Fatalf("allowed argv refused: %v", err)
			}
		})
	}
}

func TestBotAnsibleExtraVarsFile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.yml")
	if err := os.WriteFile(good, []byte("answer: 42\nnested:\n  ansible_user: root\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "bad.yml")
	if err := os.WriteFile(bad, []byte("ansible_user: root\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unparseable := filepath.Join(dir, "broken.yml")
	if err := os.WriteFile(unparseable, []byte("a: [unclosed\n\t- : :\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkBotAnsibleArgv([]string{"-e", "@" + good}); err != nil {
		t.Errorf("a good @file was refused: %v", err)
	}
	if err := checkBotAnsibleArgv([]string{"-e", "@" + bad}); err == nil || exitCodeOf(err) != codeUsage {
		t.Errorf("an ansible_ @file was allowed: %v", err)
	}
	if err := checkBotAnsibleArgv([]string{"-e", "@" + unparseable}); err == nil || exitCodeOf(err) != codeUsage {
		t.Errorf("an unparseable @file was allowed: %v", err)
	}
	if err := checkBotAnsibleArgv([]string{"-e", "@" + filepath.Join(dir, "missing.yml")}); err == nil || exitCodeOf(err) != codeUsage {
		t.Errorf("a missing @file was allowed: %v", err)
	}
}

// ---------- the listing phase ----------

func TestParseListHosts(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"one play", "play #1 (all): all\tTAGS: []\n  hosts (2):\n    scout\n    vdev-1\n",
			[]string{"scout", "vdev-1"}},
		{"two plays", "play #1 (all): all\tTAGS: []\n  hosts (2):\n    scout\n    vdev-1\nplay #2 (all): all\tTAGS: []\n  hosts (3):\n    vdev-1\n    scout\n    rtx\n",
			[]string{"scout", "vdev-1", "rtx"}},
		{"warning line", "[WARNING]: provided hosts list is empty\nplay #1 (all): all\tTAGS: []\n  hosts (1):\n    scout\n",
			[]string{"scout"}},
		{"zero hosts", "play #1 (all): all\tTAGS: []\n  hosts (0):\n", nil},
		{"nothing", "", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := parseListHosts(c.in)
			if strings.Join(got, ",") != strings.Join(c.want, ",") {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestBotAnsibleRootDetection(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		playbook string
		want     bool
	}{
		{"plain", []string{"all", "-m", "ping"}, "", false},
		{"-b", []string{"all", "-m", "ping", "-b"}, "", true},
		{"--become", []string{"--become", "all"}, "", true},
		{"--become-user", []string{"--become-user=root", "all"}, "", true},
		{"-K", []string{"-K", "all"}, "", true},
		{"playbook become yes", []string{"site.yml"}, "---\n- hosts: all\n  become: yes\n  tasks: []\n", true},
		{"playbook - become true", []string{"site.yml"}, "---\n- hosts: all\n  - become: true\n", true},
		{"playbook become false", []string{"site.yml"}, "---\n- hosts: all\n  become: false\n  become_user: root\n", false},
		{"playbook comment", []string{"site.yml"}, "---\n- hosts: all\n  # become: yes\n  tasks: []\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var pb []byte
			if c.playbook != "" {
				pb = []byte(c.playbook)
			}
			if got := botAnsibleRoot(c.args, pb); got != c.want {
				t.Errorf("root = %v, want %v", got, c.want)
			}
		})
	}
}

// ---------- the check and the login ----------

// fakeAnsibleScript puts a shell script named tool first on PATH; it dumps its environment and
// arguments next to itself and exits with $FAKE_EXIT.
func fakeAnsibleScript(t *testing.T, tool, script string) string {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return bin
}

// botAnsibleEnvOf is the test environment of an ansible run: the check allows, the device list
// answers, and the login is handed out for the listed host.
func botAnsibleEnvOf(t *testing.T, p *botAPI, key *botTestKey) *cliEnv {
	t.Helper()
	p.on("POST", "/council/device/check", 200,
		`{"decision":"allow","class":"read","grant":{"token":"tbg_a","expiresAt":1,"devices":["scout"]}}`)
	p.on("GET", "/fleet/teknoir-demo/devices", 200, `[{"name":"scout","namespace":"teknoir-demo"}]`)
	p.on("POST", "/fleet/teknoir-demo/devices/login", 200,
		`{"devices":[{"name":"scout","namespace":"teknoir-demo","username":"tn","publicSshKey":"`+publicKeyLine(key)+`","password":"root-pass"}],"missing":[],"notReady":[]}`)
	e := botEnv(t, p)
	shortTmp(t)
	return e
}

// An ansible run: the listing, the check's body, the tool's environment, and the inventory file.
func TestBotAnsibleRun(t *testing.T) {
	key := newBotTestKey(t)
	p := newBotAPI(t)
	var listed bool
	script := `if [ "$1" = "-i" ] && [ "$3" = "--list-hosts" ]; then
  echo 'play #1 (all): all	TAGS: []'
  echo '  hosts (1):'
  echo '    scout'
  exit 0
fi
env > "$FAKE_ENV_OUT"
printf '%s\n' "$@" > "$FAKE_ARGV_OUT"
exit "${FAKE_EXIT:-0}"
`
	binDir := fakeAnsibleScript(t, "ansible", script)
	_ = binDir
	listed = false
	p.onFunc("POST", "/council/device/check", func(rec) (int, string) {
		listed = true
		return 200, `{"decision":"allow","class":"read","grant":{"token":"tbg_a","expiresAt":1,"devices":["scout"]}}`
	})
	p.on("GET", "/fleet/teknoir-demo/devices", 200, `[{"name":"scout","namespace":"teknoir-demo"}]`)
	p.on("POST", "/fleet/teknoir-demo/devices/login", 200,
		`{"devices":[{"name":"scout","namespace":"teknoir-demo","username":"tn","publicSshKey":"`+publicKeyLine(key)+`","password":"root-pass"}]}`)
	botEnv(t, p)
	shortTmp(t)
	botTurnEnv(t)
	t.Setenv(envActReport, filepath.Join(t.TempDir(), "report.json"))
	t.Setenv(envBotDeviceGrant, "tbg_inherited")
	out := t.TempDir()
	t.Setenv("FAKE_ENV_OUT", filepath.Join(out, "env"))
	t.Setenv("FAKE_ARGV_OUT", filepath.Join(out, "argv"))
	// A fake ssh records the cleanup's -O exit calls.
	fakeSSHScript(t, `printf '%s\n' "$@" >> "$FAKE_SSH_OUT"
exit 0
`)
	t.Setenv("FAKE_SSH_OUT", filepath.Join(out, "ssh"))
	capturePterm(t)

	outStr, errStr, err := runRealRoot(t, "ansible", "scout", "-m", "ping")
	if err != nil {
		t.Fatalf("ansible: %v\n%s", err, errStr)
	}
	_ = outStr
	if !listed {
		t.Fatal("the check never ran")
	}
	checks := p.seen("POST", "/council/device/check")
	if len(checks) != 1 {
		t.Fatalf("%d checks", len(checks))
	}
	req := checkBody(t, checks[0])
	if req.Verb != "ansible" || req.Root || req.Command != "scout -m ping" || req.Seconds != 600 ||
		len(req.Devices) != 1 || req.Devices[0] != "scout" {
		t.Errorf("request %+v", req)
	}
	if req.PlaybookPath != "" || req.PlaybookSha256 != "" {
		t.Errorf("a plain ansible run carries a playbook: %+v", req)
	}

	// The tool's environment: the grant, the inventory file's path, no act report.
	envB, err := os.ReadFile(os.Getenv("FAKE_ENV_OUT"))
	if err != nil {
		t.Fatal(err)
	}
	env := string(envB)
	if !strings.Contains(env, envBotDeviceGrant+"=tbg_a") {
		t.Error("the grant is not in the tool's environment")
	}
	if strings.Contains(env, envActReport+"=") {
		t.Error("the act report is in the tool's environment")
	}
	if !strings.Contains(env, envAnsibleInventoryFile+"=") {
		t.Error("the inventory file variable is not set")
	}
	argv, err := os.ReadFile(os.Getenv("FAKE_ARGV_OUT"))
	if err != nil {
		t.Fatal(err)
	}
	argvLines := strings.Split(strings.TrimRight(string(argv), "\n"), "\n")
	if len(argvLines) < 2 || argvLines[0] != "-i" || !strings.HasSuffix(argvLines[1], "/inventory") {
		t.Errorf("the tool's argv %q", argvLines)
	}
	// The run's own directory (the inventory's home) is gone afterwards.
	for _, line := range strings.Split(env, "\n") {
		if v, ok := strings.CutPrefix(line, envAnsibleInventoryFile+"="); ok && !strings.HasSuffix(v, "/inventory.json") {
			t.Errorf("inventory file %q", v)
		} else if ok {
			if _, err := os.Stat(filepath.Dir(v)); !os.IsNotExist(err) {
				t.Errorf("the run's directory was not removed: %v", err)
			}
		}
	}
	// The cleanup ran ssh -O exit for the host.
	sshB, err := os.ReadFile(os.Getenv("FAKE_SSH_OUT"))
	if err != nil {
		t.Errorf("the cleanup did not run ssh: %v", err)
	} else if !strings.Contains(string(sshB), "-O") || !strings.Contains(string(sshB), "tn@scout") {
		t.Errorf("the cleanup's ssh args %q", sshB)
	} else if !strings.HasPrefix(strings.TrimSpace(string(sshB)), "-F\nnone") {
		t.Errorf("the cleanup reads the user's ssh config: %q", sshB)
	}
}

// The act report is rewritten after the children exited, with the check's answer.
func TestBotAnsibleActReport(t *testing.T) {
	key := newBotTestKey(t)
	p := newBotAPI(t)
	script := `if [ "$1" = "-i" ] && [ "$3" = "--list-hosts" ]; then
  echo '  hosts (1):'
  echo '    scout'
  exit 0
fi
# A child that tries to write the report fails: it has no path.
printf '{"v":1,"verb":"ansible","decision":"refuse"}' > "$TNCTL_ACT_REPORT" 2>/dev/null
exit 0
`
	fakeAnsibleScript(t, "ansible", script)
	botAnsibleEnvOf(t, p, key)
	botTurnEnv(t)
	report := filepath.Join(t.TempDir(), "report.json")
	t.Setenv(envActReport, report)
	fakeSSHScript(t, "exit 0\n")
	capturePterm(t)
	if _, _, err := runRealRoot(t, "ansible", "scout", "-m", "ping"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	var rep actReport
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Verb != "ansible" || rep.Decision != "allow" || rep.Class == nil || *rep.Class != "read" {
		t.Errorf("the report was not rewritten: %s", b)
	}
}

func TestBotAnsibleExitMapping(t *testing.T) {
	for _, c := range []struct {
		fake int
		exit int
		want string
	}{
		{0, codeOK, ""},
		{2, codeUsage, ""},
		{4, codeTimeout, ""},
		{8, 1, "ansible exited 8 (a host was unreachable or failed)"},
		{6, 1, "the command itself exited 6"},
		{10, 1, "the command itself exited 10"},
	} {
		t.Run(itoa(c.fake), func(t *testing.T) {
			key := newBotTestKey(t)
			p := newBotAPI(t)
			script := `if [ "$1" = "-i" ] && [ "$3" = "--list-hosts" ]; then
  echo '  hosts (1):'
  echo '    scout'
  exit 0
fi
exit "${FAKE_EXIT:-0}"
`
			fakeAnsibleScript(t, "ansible", script)
			botAnsibleEnvOf(t, p, key)
			botTurnEnv(t)
			t.Setenv("FAKE_EXIT", itoa(c.fake))
			fakeSSHScript(t, "exit 0\n")
			capturePterm(t)
			_, errStr, err := runRealRoot(t, "ansible", "scout", "-m", "ping")
			var ee *exitError
			switch {
			case c.exit == codeOK:
				if err != nil {
					t.Fatalf("%d: %v", c.fake, err)
				}
			case errors.As(err, &ee):
				if ee.code != c.exit {
					t.Errorf("%d: exit %d, want %d (%v)", c.fake, ee.code, c.exit, err)
				}
			default:
				if exitCodeOf(err) != c.exit {
					t.Errorf("%d: exit %d, want %d (%v)", c.fake, exitCodeOf(err), c.exit, err)
				}
			}
			if c.want != "" && !strings.Contains(errStr, c.want) {
				t.Errorf("%d: %v, want %q", c.fake, err, c.want)
			}
		})
	}
}

// A timeout of the run is exit 4 with the cap's text, and the cleanup still runs.
func TestBotAnsibleTimeout(t *testing.T) {
	key := newBotTestKey(t)
	p := newBotAPI(t)
	script := `if [ "$1" = "-i" ] && [ "$3" = "--list-hosts" ]; then
  echo '  hosts (1):'
  echo '    scout'
  exit 0
fi
sleep 10
`
	fakeAnsibleScript(t, "ansible", script)
	botAnsibleEnvOf(t, p, key)
	botTurnEnv(t)
	old := ansibleRunCap
	ansibleRunCap = 300 * time.Millisecond
	t.Cleanup(func() { ansibleRunCap = old })
	out := filepath.Join(t.TempDir(), "ssh")
	fakeSSHScript(t, `printf '%s\n' "$@" >> "$FAKE_SSH_OUT"
exit 0
`)
	t.Setenv("FAKE_SSH_OUT", out)
	capturePterm(t)
	_, errStr, err := runRealRoot(t, "ansible", "scout", "-m", "ping")
	if err == nil || exitCodeOf(err) != codeTimeout || !strings.Contains(errStr, "ran past --timeout") {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("the cleanup did not run ssh after a timeout: %v", err)
	}
	if !strings.Contains(string(b), "tn@scout") {
		t.Errorf("the cleanup's ssh args %q", b)
	}
}

// A missing or not-ready login ends the run at exit 3 before the tool starts.
func TestBotAnsibleLoginMissing(t *testing.T) {
	for _, c := range []struct {
		name string
		body string
		want string
	}{
		{"missing", `{"devices":[],"missing":["scout"],"notReady":[]}`, "scout"},
		{"notReady", `{"devices":[],"missing":[],"notReady":["scout"]}`, "scout"},
	} {
		t.Run(c.name, func(t *testing.T) {
			key := newBotTestKey(t)
			p := newBotAPI(t)
			_ = key
			script := `if [ "$1" = "-i" ] && [ "$3" = "--list-hosts" ]; then
  echo '  hosts (1):'
  echo '    scout'
  exit 0
fi
echo ran > "$FAKE_RAN"
`
			fakeAnsibleScript(t, "ansible", script)
			p.on("POST", "/council/device/check", 200,
				`{"decision":"allow","class":"read","grant":{"token":"tbg_a","expiresAt":1,"devices":["scout"]}}`)
			p.on("GET", "/fleet/teknoir-demo/devices", 200, `[{"name":"scout","namespace":"teknoir-demo"}]`)
			p.on("POST", "/fleet/teknoir-demo/devices/login", 200, c.body)
			botEnv(t, p)
			shortTmp(t)
			botTurnEnv(t)
			ran := filepath.Join(t.TempDir(), "ran")
			t.Setenv("FAKE_RAN", ran)
			capturePterm(t)
			_, errStr, err := runRealRoot(t, "ansible", "scout", "-m", "ping")
			if err == nil || exitCodeOf(err) != codeNotFound || !strings.Contains(errStr, c.want) {
				t.Errorf("exit %d: %v", exitCodeOf(err), err)
			}
			if _, err := os.Stat(ran); !os.IsNotExist(err) {
				t.Error("the tool ran without a usable login")
			}
		})
	}
}

// Zero listed hosts: exit 3 "no device matches".
func TestBotAnsibleNoHosts(t *testing.T) {
	p := newBotAPI(t)
	script := `if [ "$1" = "-i" ] && [ "$3" = "--list-hosts" ]; then
  echo '  hosts (0):'
  exit 0
fi
`
	fakeAnsibleScript(t, "ansible", script)
	p.on("GET", "/fleet/teknoir-demo/devices", 200, `[{"name":"scout","namespace":"teknoir-demo"}]`)
	botEnv(t, p)
	shortTmp(t)
	botTurnEnv(t)
	capturePterm(t)
	_, errStr, err := runRealRoot(t, "ansible", "nobody", "-m", "ping")
	if err == nil || exitCodeOf(err) != codeNotFound || !strings.Contains(errStr, "no device matches") {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
	if n := len(p.seen("POST", "/council/device/check")); n != 0 {
		t.Errorf("%d checks ran for zero hosts", n)
	}
}

// The playbook's path and sha are in the check, and becoming root comes from the playbook itself.
func TestBotAnsiblePlaybookRequest(t *testing.T) {
	key := newBotTestKey(t)
	p := newBotAPI(t)
	dir := t.TempDir()
	playbook := filepath.Join(dir, "site.yml")
	body := "---\n- hosts: all\n  become: yes\n  tasks: []\n"
	if err := os.WriteFile(playbook, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `if [ "$1" = "-i" ] && [ "$3" = "--list-hosts" ]; then
  echo '  hosts (1):'
  echo '    scout'
  exit 0
fi
exit 0
`
	fakeAnsibleScript(t, "ansible-playbook", script)
	botAnsibleEnvOf(t, p, key)
	botTurnEnv(t)
	fakeSSHScript(t, "exit 0\n")
	capturePterm(t)
	if _, _, err := runRealRoot(t, "ansible-playbook", playbook); err != nil {
		t.Fatal(err)
	}
	checks := p.seen("POST", "/council/device/check")
	if len(checks) != 1 {
		t.Fatalf("%d checks", len(checks))
	}
	req := checkBody(t, checks[0])
	sum := sha256.Sum256([]byte(body))
	if req.Verb != "ansible-playbook" || !req.Root || req.PlaybookPath != playbook || req.PlaybookSha256 != hex.EncodeToString(sum[:]) {
		t.Errorf("request %+v", req)
	}
	if req.Command != shJoin([]string{playbook}) {
		t.Errorf("command %q", req.Command)
	}
}

// ansible-playbook with no playbook is a usage error before anything runs.
func TestBotAnsiblePlaybookNeedsAPlaybook(t *testing.T) {
	p := newBotAPI(t)
	fakeAnsibleScript(t, "ansible-playbook", "exit 0\n")
	botEnv(t, p)
	botTurnEnv(t)
	capturePterm(t)
	_, errStr, err := runRealRoot(t, "ansible-playbook", "-b")
	if err == nil || exitCodeOf(err) != codeUsage || !strings.Contains(errStr, "needs a playbook") {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
	if n := p.count(); n != 0 {
		t.Errorf("%d requests were sent", n)
	}
}

// ---------- the shim ----------

// The shim's inventory path must be the run's own 0700 file.
func TestBotInventoryPath(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	runDir, err := os.MkdirTemp("", "tnctl-ansible-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	inv := filepath.Join(runDir, "inventory.json")
	if err := os.WriteFile(inv, []byte(`{"all":{"hosts":["scout"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkBotInventoryPath(inv); err != nil {
		t.Errorf("a good path was refused: %v", err)
	}

	refused := []string{
		"inventory.json",                               // relative
		filepath.Join(runDir, "other.json"),            // wrong name
		filepath.Join(tmp, "inventory.json"),           // outside the pattern
		filepath.Join(runDir, "sub", "inventory.json"), // not directly inside
	}
	for _, p := range refused {
		t.Run(p, func(t *testing.T) {
			if err := checkBotInventoryPath(p); err == nil {
				t.Errorf("path %q was accepted", p)
			}
		})
	}

	// The file must be a 0600 regular file.
	_ = os.Chmod(inv, 0o644)
	if err := checkBotInventoryPath(inv); err == nil {
		t.Error("a 0644 inventory was accepted")
	}
	_ = os.Chmod(inv, 0o600)

	// A symlink at the path is refused.
	link := filepath.Join(runDir, "link.json")
	if err := os.Symlink(inv, link); err == nil {
		// Same name requirement: a symlink literally named inventory.json.
		_ = os.Remove(inv)
		if err := os.Symlink(link, inv); err != nil {
			t.Fatal(err)
		}
		if err := checkBotInventoryPath(inv); err == nil {
			t.Error("a symlinked inventory was accepted")
		}
	}

	// A directory that is not 0700 is refused.
	_ = os.Remove(inv)
	sub := filepath.Join(runDir, "loose")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
}

// The shim needs the grant; with it, --list prints the file verbatim and --host prints {}.
func TestBotAnsibleInventoryShim(t *testing.T) {
	p := newBotAPI(t)
	botEnv(t, p)
	capturePterm(t)
	// No grant: exit 6.
	_, _, err := runRealRoot(t, "ansible-inventory", "--list")
	if err == nil || exitCodeOf(err) != codeAuth || !strings.Contains(err.Error(), "needs a device grant") {
		t.Errorf("no grant: exit %d: %v", exitCodeOf(err), err)
	}

	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	runDir, err := os.MkdirTemp("", "tnctl-ansible-*")
	if err != nil {
		t.Fatal(err)
	}
	inv := filepath.Join(runDir, "inventory.json")
	const content = `{"all":{"hosts":["scout"]},"_meta":{"hostvars":{"scout":{"ansible_user":"tn"}}}}`
	if err := os.WriteFile(inv, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envBotDeviceGrant, "tbg_a")
	t.Setenv(envAnsibleInventoryFile, inv)

	out, _, err := runRealRoot(t, "ansible-inventory", "--list")
	if err != nil {
		t.Fatalf("--list: %v", err)
	}
	if out != content {
		t.Errorf("--list printed %q", out)
	}
	out, _, err = runRealRoot(t, "ansible-inventory", "--host", "scout")
	if err != nil || strings.TrimSpace(out) != "{}" {
		t.Errorf("--host: %q %v", out, err)
	}
	// A path outside the run directory is refused.
	t.Setenv(envAnsibleInventoryFile, filepath.Join(tmp, "inventory.json"))
	if _, _, err := runRealRoot(t, "ansible-inventory", "--list"); err == nil || exitCodeOf(err) != codeAuth {
		t.Errorf("a bad path: exit %d: %v", exitCodeOf(err), err)
	}
	if n := p.count(); n != 0 {
		t.Errorf("the shim reached the fleet: %d requests", n)
	}
}

// The listing phase: hosts.json holds every device name and nothing else, 0600 in the 0700 run
// directory, and the tool's own --list-hosts answer is parsed.
func TestBotAnsibleListHosts(t *testing.T) {
	p := newBotAPI(t)
	p.on("GET", "/fleet/teknoir-demo/devices", 200,
		`[{"name":"scout","namespace":"teknoir-demo"},{"name":"vdev-1","namespace":"teknoir-demo","labels":{"a":"b"}}]`)
	dir, err := os.MkdirTemp("/tmp", "tnctl-ansible-")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dump := filepath.Join(dir, "listing")
	script := `for a in "$@"; do
  case "$a" in
    *.json) cp "$a" "` + dump + `"; chmod 600 "` + dump + `";;
  esac
done
echo 'play #1 (all): all	TAGS: []'
echo '  hosts (1):'
echo '    vdev-1'
exit 0
`
	bin := filepath.Join(t.TempDir(), "ansible")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	hosts, err := botAnsibleListHosts(context.Background(), botFleetOf(p), bin, dir, []string{"all"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 || hosts[0] != "vdev-1" {
		t.Errorf("hosts %v", hosts)
	}
	b, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	var inv map[string]any
	if err := json.Unmarshal(b, &inv); err != nil {
		t.Fatal(err)
	}
	hostsMap, _ := inv["all"].(map[string]any)["hosts"].(map[string]any)
	if len(hostsMap) != 2 || hostsMap["scout"] == nil || hostsMap["vdev-1"] == nil {
		t.Errorf("hosts.json is %s", b)
	}
	for _, name := range []string{"scout", "vdev-1"} {
		if v, ok := hostsMap[name].(map[string]any); !ok || len(v) != 0 {
			t.Errorf("host %s carries vars: %v", name, hostsMap[name])
		}
	}
	fi, err := os.Stat(filepath.Join(dir, "hosts.json"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("hosts.json mode %v", fi.Mode())
	}
}

// The run's inventory per contract 8: the device's host and user, the run's ssh args, and the
// become password only for a root grant.
func TestBotAnsibleInventoryFile(t *testing.T) {
	t.Setenv(envBotAPI, "https://tb-api.teknoir.cloud:8085/api/device/bot/v1")
	t.Setenv(envBotKeyFile, filepath.Join(t.TempDir(), "key"))
	t.Setenv(envBotNamespace, "teknoir-demo")
	t.Setenv(envBotDomain, "teknoir.cloud")
	dir := t.TempDir()
	logins := []botAnsibleLogin{{Name: "scout", Username: "tn", Password: "root-pass", PublicKey: "ssh-rsa AAAA scout"}}
	for _, root := range []bool{false, true} {
		in := botAnsibleRunInput{dir: dir, domain: "teknoir.cloud", ns: "teknoir-demo", root: root}
		path, err := writeBotAnsibleInventory(in, logins)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var inv struct {
			Meta struct {
				Hostvars map[string]map[string]any `json:"hostvars"`
			} `json:"_meta"`
		}
		if err := json.Unmarshal(b, &inv); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		hv := inv.Meta.Hostvars["scout"]
		if hv["ansible_host"] != "scout" || hv["ansible_user"] != "tn" {
			t.Errorf("root=%v: %v", root, hv)
		}
		if _, ok := hv["ansible_become_pass"]; ok != root {
			t.Errorf("root=%v: become pass present=%v", root, ok)
		}
		args, _ := hv["ansible_ssh_args"].(string)
		words, ok := shlexSplit(args)
		if !ok {
			t.Fatalf("unbalanced quotes in ansible_ssh_args: %s", args)
		}
		joined := " " + strings.Join(words, " ") + " "
		// No ssh configuration file is read at all, before every other option.
		if len(words) < 2 || words[0] != "-F" || words[1] != "none" {
			t.Errorf("ansible_ssh_args do not start with -F none: %s", args)
		}
		for _, want := range []string{
			" IdentityAgent=" + filepath.Join(dir, "agent.sock") + " ",
			" IdentitiesOnly=yes ",
			" IdentityFile=" + filepath.Join(dir, "scout.pub") + " ",
			" ControlMaster=auto ",
			" ControlPersist=30 ",
			" ControlPath=" + filepath.Join(dir, "cm-%C") + " ",
			" ClearAllForwardings=yes ",
			" PermitLocalCommand=no ",
			" ForwardAgent=no ",
			" --hub-url https://wg-device.teknoir.cloud:8084 ",
			" --status-file " + filepath.Join(dir, "wg-status-scout.json") + " ",
			" wg-proxy ",
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("ansible_ssh_args lacks %q: %s", want, args)
			}
		}
		found := false
		for _, w := range words {
			if strings.HasPrefix(w, "ProxyCommand=") {
				found = true
			}
		}
		if !found {
			t.Errorf("ansible_ssh_args has no ProxyCommand: %s", args)
		}
		fi, _ := os.Stat(path)
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("inventory mode %v", fi.Mode())
		}
		pub, err := os.ReadFile(filepath.Join(dir, "scout.pub"))
		if err != nil || string(pub) != "ssh-rsa AAAA scout\n" {
			t.Errorf("public key %q %v", pub, err)
		}
	}
}

// The sweep also removes stale ansible run directories, and only stale ones.
func TestSweepBotTmpDirsAnsible(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	old := filepath.Join(dir, "tnctl-ansible-old")
	young := filepath.Join(dir, "tnctl-ansible-young")
	for _, d := range []string{old, young} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-30 * time.Minute)
	_ = os.Chtimes(old, past, past)
	sweepBotTmpDirs()
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("the old ansible directory was not removed")
	}
	if _, err := os.Stat(young); err != nil {
		t.Errorf("the young ansible directory was removed")
	}
}

// The shim's other argument forms: a flag it does not know and a missing --list/--host are usage
// errors (exit 2), not refusals.
func TestBotAnsibleInventoryShimUsage(t *testing.T) {
	p := newBotAPI(t)
	botEnv(t, p)
	shortTmp(t)
	capturePterm(t)
	dir, err := os.MkdirTemp("", "tnctl-ansible-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	inv := filepath.Join(dir, "inventory.json")
	if err := os.WriteFile(inv, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envBotDeviceGrant, "tbg_a")
	t.Setenv(envAnsibleInventoryFile, inv)
	for _, args := range [][]string{
		{"ansible-inventory"},
		{"ansible-inventory", "--list", "--host", "scout"},
		{"ansible-inventory", "--bogus"},
	} {
		_, _, err := runRealRoot(t, args...)
		if err == nil || exitCodeOf(err) != codeUsage {
			t.Errorf("%v: exit %d: %v", args, exitCodeOf(err), err)
		}
	}
}

// A bot's ansible does not take -d/--config either, whichever side of the program word they sit on.
func TestBotAnsibleRefusesDomainFlags(t *testing.T) {
	p := newBotAPI(t)
	fakeAnsibleScript(t, "ansible", "exit 0\n")
	botEnv(t, p)
	botTurnEnv(t)
	capturePterm(t)
	_, errStr, err := runRealRoot(t, "ansible", "-d", "teknoir.cloud", "all", "-m", "ping")
	if err == nil || exitCodeOf(err) != codeUsage || !strings.Contains(errStr, "--domain and --config are not used") {
		t.Errorf("exit %d: %v %q", exitCodeOf(err), err, errStr)
	}
	if n := p.count(); n != 0 {
		t.Errorf("%d requests were sent", n)
	}
}
