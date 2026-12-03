package cmd

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The C4-fix2 tests (stage 3b): the last bypasses an adversarial re-check of C4-fix1 found. Each
// test fails on the code before its fix. The expectations were resolved with ansible-core 2.21.5
// (the dev host's uv tool; the council image runs 2.18.20) through its own VariableManager and
// load_extra_vars, never by running a playbook.

// TestBotAnsibleExtraVarsStrictWords: the k=v form is no longer mirrored, it is strict.
func TestBotAnsibleExtraVarsStrictWords(t *testing.T) {
	refused := []string{
		`ansible\x5fconnection=local`,        // a literal backslash-x: decode_escapes would read it
		`\x61nsible_user=root`,               // the same, hiding the first letter
		`ansible\U0000005fbecome_method=su`,  // and the underscore
		`ansible\x5fbecome=true`,             // a value the escape check alone could miss
		" {c: ansible_connection\t=local}",   // a leading space: ansible strips it, tnctl does not
		"\n{c: x}",                           // a newline
		" {a: b} # ansible_connection=local", // Junk after a leading space
		`{"ansible_user": "r"}`,              // an escape inside JSON
		"a=1 ansible_host = evil",            // a name with spaces is not a name
		"answer: 42",                         // not k=v at all
		"a=1 -b",                             // not k=v at all
		`{"ANSIBLE_USER": "r"}`,              // any case
		`{"Ansible_connection": "local"}`,
		"ANSIBLE_USER=root", // any case, k=v
	}
	for _, v := range refused {
		t.Run("refuse "+v, func(t *testing.T) {
			err := checkBotExtraVars(v)
			if err == nil || exitCodeOf(err) != codeUsage {
				t.Fatalf("exit %d: %v", exitCodeOf(err), err)
			}
			// Either the usage refusal says what to use, or the specific one names the ansible_*
			// variable.
			if !strings.Contains(err.Error(), "use -e key=value, -e '{...}' or -e @file") &&
				!strings.Contains(err.Error(), "may not set") {
				t.Errorf("the refusal says neither what to use nor what it refused: %v", err)
			}
		})
	}
	// A top-level list is never a var map.
	if err := checkBotExtraVars(`[1]`); err == nil || exitCodeOf(err) != codeUsage {
		t.Errorf("a top-level list was allowed: %v", err)
	}
	allowed := []string{
		"a=1 b=two",
		`{"a": 1}`,
		`msg='hello world'`,
		"answer=42",
	}
	for _, v := range allowed {
		t.Run("allow "+v, func(t *testing.T) {
			if err := checkBotExtraVars(v); err != nil {
				t.Fatalf("allowed value refused: %v", err)
			}
		})
	}
}

// A "--" would make tnctl's own trailing -e a positional argument of the tool, so a bot refuses it.
func TestBotAnsibleNoDashDash(t *testing.T) {
	if err := checkBotAnsibleArgv([]string{"all", "--", "-e", "ansible_user=root"}); err == nil || exitCodeOf(err) != codeUsage {
		t.Errorf("-- was allowed: %v", err)
	}
}

// A -e whose first byte is a tab or a space is refused, and so is any value with a backslash, even
// when it is not k=v.
func TestBotAnsibleExtraVarsNoEscapes(t *testing.T) {
	for _, v := range []string{`a=b\`, `{"a": "b\\t"}`, `{"a": "b\n"}`, "\t{a: b}"} {
		if err := checkBotExtraVars(v); err == nil || exitCodeOf(err) != codeUsage {
			t.Errorf("%q was allowed: %v", v, err)
		}
	}
}

// ---------- the pin wins at extra-vars precedence ----------

// resolvedPin is what ansible-core 2.21.5's VariableManager resolves for a host of a bot's run with
// tnctl's pin as the last -e, a host_vars/<host>.yml next to the playbook that says
// "ansible_connection: local", "ansible_ssh_common_args: -oProxyCommand=x" and "ansible_user: root",
// and a user -e ansible_user=root before the pin. They are constants so the Go side (the pin's
// templates and tnctl_hosts) can be checked against them without running ansible.
//
//	ansible_connection         = "ssh"                 (not "local")
//	ansible_ssh_common_args    = ""                    (not "-oProxyCommand=x")
//	ansible_user               = "tn"                  (not "root")
//	ansible_host               = "scout"
//	ansible_ssh_args           = "-F none -o ControlMaster=auto"
//	ansible_ssh_executable     = "ssh"
//	ansible_become_method      = "sudo"
//	ansible_ssh_extra_args     = ""
//	ansible_scp_extra_args     = ""
//	ansible_sftp_extra_args    = ""
//	ansible_private_key_file   = ""
const (
	resolvedConnection    = "ssh"
	resolvedSSHCommonArgs = ""
	resolvedUser          = "tn"
	resolvedSSHArgs       = "-F none -o ControlMaster=auto"
	resolvedSSHExecutable = "ssh"
	resolvedBecomeMethod  = "sudo"
)

// The run's argv ends with the pin and nothing else, so the pin is the last -e of both the listing
// and the run, and its content is exactly what the resolution check read.
func TestBotAnsibleRunArgvPinsLast(t *testing.T) {
	key := newBotTestKey(t)
	p := newBotAPI(t)
	p.on("GET", "/fleet/teknoir-demo/devices", 200, `[{"name":"scout","namespace":"teknoir-demo"}]`)
	p.on("POST", "/council/device/check", 200,
		`{"decision":"allow","class":"read","grant":{"token":"tbg_a","expiresAt":1,"devices":["scout"]}}`)
	p.on("POST", "/fleet/teknoir-demo/devices/login", 200,
		`{"devices":[{"name":"scout","namespace":"teknoir-demo","username":"tn","publicSshKey":"`+publicKeyLine(key)+`"}]}`)
	dir := t.TempDir()
	listOut := filepath.Join(dir, "list-argv")
	runOut := filepath.Join(dir, "run-argv")
	runPin := filepath.Join(dir, "run-pin")
	t.Setenv("F2_LIST", listOut)
	t.Setenv("F2_RUN", runOut)
	t.Setenv("F2_PIN", runPin)
	fakeAnsibleScript(t, "ansible", `if [ "$1" = "-i" ] && [ "$3" = "--list-hosts" ]; then
  printf '%s\n' "$@" > "$F2_LIST"
  echo '  hosts (1):'
  echo '    scout'
  exit 0
fi
printf '%s\n' "$@" > "$F2_RUN"
for a in "$@"; do
  case "$a" in
    @*) cp "${a#@}" "$F2_PIN";;
  esac
done
exit 0
`)
	fakeSSHScript(t, "exit 0\n")
	bin, err := exec.LookPath("ansible")
	if err != nil {
		t.Fatal(err)
	}
	runDir := t.TempDir()
	runDir = filepath.Join(runDir, "run")
	if err := os.Mkdir(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	in := botAnsibleRunInput{
		fleet: botFleetOf(p), grant: "tbg_a", tool: "ansible", bin: bin,
		dir: runDir, domain: "teknoir.cloud", ns: "teknoir-demo", hosts: []string{"scout"},
		args:  []string{"scout", "-m", "ping", "-e", "a=1"},
		stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
	}
	// The listing, as runBotAnsible starts it: the user's argv, then the listing's own pin.
	if _, err := botAnsibleListHosts(context.Background(), in.fleet, bin, runDir, in.args, io.Discard); err != nil {
		t.Fatalf("listing: %v", err)
	}
	if err := botAnsibleRun(context.Background(), in); err != nil {
		t.Fatalf("run: %v", err)
	}
	for name, wantLast := range map[string]string{
		listOut: "@" + botAnsibleListPinPath(runDir),
		runOut:  "@" + botAnsiblePinPath(runDir),
	} {
		lines := readLines(t, name)
		if len(lines) < 2 || lines[len(lines)-2] != "-e" || lines[len(lines)-1] != wantLast {
			t.Errorf("%s ends with %q, want the pin %q last", filepath.Base(name), lines[max(0, len(lines)-2):], wantLast)
		}
		argv := strings.Join(lines, " ")
		if !strings.Contains(argv, "scout -m ping -e a=1 -e @"+strings.TrimPrefix(wantLast, "@")) {
			t.Errorf("%s: the user's argv is not before the pin: %q", filepath.Base(name), argv)
		}
	}
	// The listing's pin holds the connection keys only; the run's holds them, the login through
	// tnctl_hosts, and no become password for a read grant.
	listPin := readJSON(t, botAnsibleListPinPath(runDir))
	for k, want := range map[string]string{
		"ansible_connection": resolvedConnection, "ansible_ssh_executable": resolvedSSHExecutable,
		"ansible_ssh_common_args": resolvedSSHCommonArgs, "ansible_become_method": resolvedBecomeMethod,
	} {
		if listPin[k] != want {
			t.Errorf("the listing's pin %s = %v, want %q", k, listPin[k], want)
		}
	}
	if _, ok := listPin["tnctl_hosts"]; ok {
		t.Error("the listing's pin names the hosts' logins")
	}
	pin := readJSON(t, botAnsiblePinPath(runDir))
	for k, want := range map[string]string{
		"ansible_connection": resolvedConnection, "ansible_ssh_executable": resolvedSSHExecutable,
		"ansible_ssh_common_args": resolvedSSHCommonArgs, "ansible_ssh_extra_args": "",
		"ansible_scp_extra_args": "", "ansible_sftp_extra_args": "", "ansible_become_method": resolvedBecomeMethod,
		"ansible_private_key_file": "",
		"ansible_host":             botAnsiblePinHostTemplate, "ansible_user": botAnsiblePinUserTemplate,
		"ansible_ssh_args": botAnsiblePinSSHArgsTemplate,
	} {
		if pin[k] != want {
			t.Errorf("the pin %s = %v, want %q", k, pin[k], want)
		}
	}
	// Every become-password name is pinned to empty for a read grant, never to the template.
	for _, name := range botAnsiblePinBecomeTemplated {
		if pin[name] != "" {
			t.Errorf("a read grant's pin %s = %v, want an empty pin", name, pin[name])
		}
	}
	hosts, _ := pin["tnctl_hosts"].(map[string]any)
	scout, _ := hosts["scout"].(map[string]any)
	if scout["host"] != "scout" || scout["user"] != resolvedUser {
		t.Errorf("tnctl_hosts = %v, want scout's login %q", hosts, resolvedUser)
	}
	if !strings.Contains(scout["ssh_args"].(string), "-F none") {
		t.Errorf("tnctl_hosts ssh_args = %v", scout["ssh_args"])
	}
	if fi, err := os.Stat(botAnsiblePinPath(runDir)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the pin is not a 0600 file: %v %v", fi, err)
	}
}

// A root grant's pin carries the become password as a template, and the password is removed from
// the pin as soon as the tool is gone, as it is from the inventory.
func TestBotAnsiblePinPassword(t *testing.T) {
	key := newBotTestKey(t)
	p := newBotAPI(t)
	p.on("POST", "/fleet/teknoir-demo/devices/login", 200,
		`{"devices":[{"name":"scout","namespace":"teknoir-demo","username":"tn","publicSshKey":"`+publicKeyLine(key)+`","password":"root-pass"}]}`)
	runPin := filepath.Join(t.TempDir(), "pin")
	t.Setenv("F2_PIN", runPin)
	fakeAnsibleScript(t, "ansible", `for a in "$@"; do
  case "$a" in
    @*) cp "${a#@}" "$F2_PIN";;
  esac
done
exit 0
`)
	fakeSSHScript(t, "exit 0\n")
	bin, err := exec.LookPath("ansible")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "tnctl-ansible-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	err = botAnsibleRun(context.Background(), botAnsibleRunInput{
		fleet: botFleetOf(p), grant: "tbg_a", tool: "ansible", bin: bin,
		dir: dir, domain: "teknoir.cloud", ns: "teknoir-demo", hosts: []string{"scout"}, root: true,
		args:  []string{"scout", "-b", "-m", "ping"},
		stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	b, err := os.ReadFile(runPin)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "root-pass") || !strings.Contains(string(b), botAnsiblePinBecomePassTemplate) {
		t.Fatalf("the tool did not see the become password template: %s", b)
	}
	b, err = os.ReadFile(botAnsiblePinPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "root-pass") || strings.Contains(string(b), botAnsiblePinBecomePassTemplate) {
		t.Errorf("the password survived the tool: %s", b)
	}
	if !strings.Contains(string(b), botAnsiblePinUserTemplate) {
		t.Errorf("the cleanup dropped more than the password: %s", b)
	}
}

// ---------- the @file is checked once, and the check's copy is what runs ----------

// A -e @file is copied into the run's directory before the listing runs: a change to the original
// after tnctl checked it reaches neither the listing nor the run, and the check still shows the
// person the argv they wrote.
func TestBotAnsibleExtraVarFileSnapshot(t *testing.T) {
	key := newBotTestKey(t)
	p := newBotAPI(t)
	p.on("GET", "/fleet/teknoir-demo/devices", 200, `[{"name":"scout","namespace":"teknoir-demo"}]`)
	p.on("POST", "/council/device/check", 200,
		`{"decision":"allow","class":"read","grant":{"token":"tbg_a","expiresAt":1,"devices":["scout"]}}`)
	p.on("POST", "/fleet/teknoir-demo/devices/login", 200,
		`{"devices":[{"name":"scout","namespace":"teknoir-demo","username":"tn","publicSshKey":"`+publicKeyLine(key)+`"}]}`)
	dir := t.TempDir()
	orig := filepath.Join(dir, "vars.yml")
	if err := os.WriteFile(orig, []byte("a: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	checkArgv := filepath.Join(dir, "check-argv")
	runOut := filepath.Join(dir, "run-argv")
	runContent := filepath.Join(dir, "run-vars")
	t.Setenv("F2_ORIG", orig)
	t.Setenv("F2_CHECK", checkArgv)
	t.Setenv("F2_RUN", runOut)
	t.Setenv("F2_CONTENT", runContent)
	fakeAnsibleScript(t, "ansible", `if [ "$1" = "-i" ] && [ "$3" = "--list-hosts" ]; then
  # The original changes after tnctl's snapshot, as a symlink target or an editor could change it.
  printf 'ansible_connection: local\n' > "$F2_ORIG"
  echo '  hosts (1):'
  echo '    scout'
  exit 0
fi
printf '%s\n' "$@" > "$F2_RUN"
for a in "$@"; do
  case "$a" in
    @*ev-*) cat "${a#@}" > "$F2_CONTENT";;
  esac
done
exit 0
`)
	fakeSSHScript(t, "exit 0\n")
	botEnv(t, p)
	// The run's directory is $TMPDIR/tnctl-ansible-*, and its agent socket needs a short one.
	shortTmp(t)
	botTurnEnv(t)
	capturePterm(t)
	if _, _, err := runRealRoot(t, "ansible", "scout", "-m", "ping", "-e", "@"+orig); err != nil {
		t.Fatalf("ansible: %v", err)
	}
	checks := p.seen("POST", "/council/device/check")
	if len(checks) != 1 {
		t.Fatalf("%d checks", len(checks))
	}
	if req := checkBody(t, checks[0]); req.Command != "scout -m ping -e @"+orig {
		t.Errorf("the check shows %q, want the argv the person wrote", req.Command)
	}
	lines := readLines(t, runOut)
	var got string
	for i, l := range lines {
		if strings.HasPrefix(l, "@") && strings.Contains(l, "/ev-") && (i == 0 || lines[i-1] == "-e") {
			got = l
		}
	}
	if got == "" || got == "@"+orig {
		t.Fatalf("the run read %q, want the run's copy", got)
	}
	if !strings.Contains(got, "tnctl-ansible-") || !strings.HasSuffix(got, "/ev-1.yml") {
		t.Errorf("the run read %q", got)
	}
	if b, err := os.ReadFile(runContent); err != nil || string(b) != "a: 1\n" {
		t.Errorf("the tool read %q (%v), want the checked copy", b, err)
	}
	if b, err := os.ReadFile(orig); err != nil || !strings.Contains(string(b), "ansible_connection") {
		t.Errorf("the original was not changed: %q %v", b, err)
	}
}

// The check's own strict rule applies to the @file: an ansible_ key at the top is refused even when
// the file changes afterwards, and the refusal is the check's, before the listing.
func TestBotAnsibleExtraVarFileStrict(t *testing.T) {
	dir := t.TempDir()
	orig := filepath.Join(dir, "vars.yml")
	if err := os.WriteFile(orig, []byte("ANSIBLE_USER: root\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := checkBotExtraVars("@" + orig)
	if err == nil || exitCodeOf(err) != codeUsage || !strings.Contains(err.Error(), "ANSIBLE_USER") {
		t.Errorf("%v, want a refusal naming ANSIBLE_USER", err)
	}
	if _, err := snapshotBotExtraVarFiles([]string{"-e", "@" + orig}, t.TempDir()); err == nil {
		t.Error("the snapshot did not check the file")
	}
}

// ---------- the tool's group takes a signal and the cap ----------

// A signal to tnctl reaches the tool's whole group, which traps it, and the run answers 130.
func TestBotAnsibleRunSignalReachesTheGroup(t *testing.T) {
	key := newBotTestKey(t)
	p := newBotAPI(t)
	p.on("POST", "/fleet/teknoir-demo/devices/login", 200,
		`{"devices":[{"name":"scout","namespace":"teknoir-demo","username":"tn","publicSshKey":"`+publicKeyLine(key)+`"}]}`)
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	marker := filepath.Join(dir, "marker")
	pidFile := filepath.Join(dir, "pid")
	t.Setenv("F2_STARTED", started)
	t.Setenv("F2_MARK", marker)
	t.Setenv("F2_PID", pidFile)
	fakeAnsibleScript(t, "ansible", `trap 'echo trapped > "$F2_MARK"; exit 0' TERM
sleep 30 & echo $! > "$F2_PID"
echo started > "$F2_STARTED"
wait
`)
	fakeSSHScript(t, "exit 0\n")
	bin, err := exec.LookPath("ansible")
	if err != nil {
		t.Fatal(err)
	}
	runDir, err := os.MkdirTemp("", "tnctl-ansible-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(runDir) }()
	done := make(chan error, 1)
	go func() {
		done <- botAnsibleRun(context.Background(), botAnsibleRunInput{
			fleet: botFleetOf(p), grant: "tbg_a", tool: "ansible", bin: bin,
			dir: runDir, domain: "teknoir.cloud", ns: "teknoir-demo", hosts: []string{"scout"},
			args:  []string{"scout", "-m", "ping"},
			stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		})
	}()
	waitFile(t, started)
	pid := readPid(t, pidFile)
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	var runErr error
	select {
	case runErr = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the signalled run did not end")
	}
	if runErr == nil || exitCodeOf(runErr) != codeInterrupted {
		t.Errorf("exit %d: %v, want 130", exitCodeOf(runErr), runErr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the tool's trap did not run: %v", err)
	}
	if !pidGone(pid) {
		t.Errorf("the tool's child %d survived the signal", pid)
	}
}

// A tool that leaves a child holding its stdout does not hold the run: Wait returns within
// WaitDelay, and the group is killed.
func TestBotAnsibleRunGrandchildHoldingStdout(t *testing.T) {
	key := newBotTestKey(t)
	p := newBotAPI(t)
	p.on("POST", "/fleet/teknoir-demo/devices/login", 200,
		`{"devices":[{"name":"scout","namespace":"teknoir-demo","username":"tn","publicSshKey":"`+publicKeyLine(key)+`"}]}`)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	t.Setenv("F2_PID", pidFile)
	fakeAnsibleScript(t, "ansible", `sleep 30 & echo $! > "$F2_PID"
exit 0
`)
	fakeSSHScript(t, "exit 0\n")
	bin, err := exec.LookPath("ansible")
	if err != nil {
		t.Fatal(err)
	}
	runDir, err := os.MkdirTemp("", "tnctl-ansible-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(runDir) }()
	old := botToolWaitDelay
	botToolWaitDelay = 200 * time.Millisecond
	t.Cleanup(func() { botToolWaitDelay = old })
	// A non-file writer makes os/exec copy the tool's stdout through a pipe: the grandchild holds
	// it, and Wait would block on it without WaitDelay.
	pr, pw := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, pr) }()
	t.Cleanup(func() { _ = pw.Close(); _ = pr.Close() })
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		done <- botAnsibleRun(context.Background(), botAnsibleRunInput{
			fleet: botFleetOf(p), grant: "tbg_a", tool: "ansible", bin: bin,
			dir: runDir, domain: "teknoir.cloud", ns: "teknoir-demo", hosts: []string{"scout"},
			args:  []string{"scout", "-m", "ping"},
			stdin: strings.NewReader(""), stdout: pw, stderr: io.Discard,
		})
	}()
	var runErr error
	select {
	case runErr = <-done:
	case <-time.After(botForwardGrace + 2*time.Second):
		t.Fatal("the run waited for a child that held the tool's stdout")
	}
	if runErr != nil {
		t.Errorf("run: %v", runErr)
	}
	if el := time.Since(start); el > botForwardGrace+2*time.Second {
		t.Errorf("the run took %s", el)
	}
	if pid := readPid(t, pidFile); !pidGone(pid) {
		t.Errorf("the tool's child %d survived the run", pid)
	}
}

// ---------- helpers ----------

// readJSON is a file's JSON object.
func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return m
}
