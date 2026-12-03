package cmd

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/teknoir/cli/pkg/api"
)

// The C4-fix1 tests (stage 3b): each fails on the code before its fix. The option tables they check
// were built from ansible-core 2.18.20 (the council image) and 2.21.5 (the dev host), by reading
// each CLI's own argparse parser.

// ---------- 1. long options: an exact allowlist ----------

func TestBotAnsibleLongOptions(t *testing.T) {
	refused := [][]string{
		{"--inventory-file", "/x"},
		{"--inventory-f=/x"},
		{"--priv=/k"},
		{"--ssh-c", "-oProxyCommand=x"},
		{"--extra=ansible_user=root"},
		{"--e", "x"},
		{"--become-u=root"},
		{"--us=root"},
		{"--key=/k"},
		{"--conn-pass-f=/p"},
		{"--playbook-dir", "/pb"},
		{"--playbook-dir=/pb"},
		{"--foo"},
		{"--ask-p"},
		{"-k"},
	}
	for _, args := range refused {
		t.Run("refuse "+strings.Join(args, " "), func(t *testing.T) {
			if err := checkBotAnsibleArgv(args); err == nil || exitCodeOf(err) != codeUsage {
				t.Fatalf("exit %d: %v", exitCodeOf(err), err)
			}
		})
	}
	// Two spellings share a letter: -t is --tree for ansible and --tags for ansible-playbook, so
	// neither may be refused, and both take a value.
	for _, args := range [][]string{{"-t", "x"}, {"-tx"}} {
		if err := checkBotAnsibleArgv(args); err != nil {
			t.Errorf("%v was refused: %v", args, err)
		}
	}
}

// An unknown long option's refusal says what to do, and names the option as it was written.
func TestBotAnsibleUnknownOptionText(t *testing.T) {
	err := checkBotAnsibleArgv([]string{"--foo"})
	want := "use the full option name: --foo is not one tnctl knows"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%v, want %q", err, want)
	}
	err = checkBotAnsibleArgv([]string{"--priv=/k"})
	if err == nil || !strings.Contains(err.Error(), "--priv is not one tnctl knows") {
		t.Errorf("a prefix: %v", err)
	}
}

// The full names a bot may use pass, and each takes exactly its own value.
func TestBotAnsibleFullOptionsAllowed(t *testing.T) {
	cases := []struct {
		args []string
		pos  []string
	}{
		{[]string{"all", "--check", "-m", "ping"}, []string{"all"}},
		{[]string{"all", "--diff", "-m", "ping"}, []string{"all"}},
		{[]string{"all", "--limit", "x", "-m", "ping"}, []string{"all"}},
		{[]string{"all", "--tags", "x", "-m", "ping"}, []string{"all"}},
		{[]string{"all", "--forks", "5", "-m", "ping"}, []string{"all"}},
		{[]string{"all", "--extra-vars", "a=1", "-m", "ping"}, []string{"all"}},
		{[]string{"all", "--skip-tags", "slow", "--task-timeout", "30", "site.yml"}, []string{"all", "site.yml"}},
		{[]string{"--become-password-file", "/p", "all"}, []string{"all"}},
	}
	for _, c := range cases {
		t.Run(strings.Join(c.args, " "), func(t *testing.T) {
			if err := checkBotAnsibleArgv(c.args); err != nil {
				t.Fatalf("allowed argv refused: %v", err)
			}
			pos, err := walkAnsibleArgs(c.args, func(string, string, bool) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(pos, ",") != strings.Join(c.pos, ",") {
				t.Errorf("positional %v, want %v", pos, c.pos)
			}
		})
	}
}

// The root flags are root, not refused: -b, --become, --become-user, -K/--ask-become-pass and
// --become-password-file. Each is answered through the canonical name, so -K and --ask-become-pass
// are the same.
func TestBotAnsibleRootFlagsCanonical(t *testing.T) {
	for _, args := range [][]string{
		{"all", "-b", "-m", "ping"},
		{"all", "--become", "-m", "ping"},
		{"all", "--become-user=root", "-m", "ping"},
		{"all", "-K", "-m", "ping"},
		{"all", "--ask-become-pass", "-m", "ping"},
		{"all", "--become-password-file", "/p", "-m", "ping"},
	} {
		if err := checkBotAnsibleArgv(args); err != nil {
			t.Errorf("%v was refused: %v", args, err)
		}
		if !botAnsibleRoot(args, nil) {
			t.Errorf("%v is not root", args)
		}
	}
	for _, args := range [][]string{
		{"all", "-m", "ping"},
		{"all", "-C", "-m", "ping"},
	} {
		if botAnsibleRoot(args, nil) {
			t.Errorf("%v is root", args)
		}
	}
}

// The refused list is the contract's: every alias of every refused option is canonicalised before
// the check, so the refusal text names one spelling.
func TestBotAnsibleRefusedCanonicalNames(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"--inventory-file", "/x"}, "--inventory"},
		{[]string{"-i/x"}, "--inventory"},
		{[]string{"--key-file=/k"}, "--private-key"},
		{[]string{"--conn-pass-file=/p"}, "--connection-password-file"},
		{[]string{"-k"}, "--ask-pass"},
		{[]string{"--playbook-dir", "/pb"}, "--playbook-dir"},
	}
	for _, c := range cases {
		t.Run(strings.Join(c.args, " "), func(t *testing.T) {
			err := checkBotAnsibleArgv(c.args)
			if err == nil || !strings.Contains(err.Error(), c.want+" is not allowed") {
				t.Errorf("%v, want a refusal of %s", err, c.want)
			}
		})
	}
}

// ---------- 2. -e=VALUE and clustered short flags ----------

func TestBotAnsibleShortClusterEquals(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.yml")
	if err := os.WriteFile(good, []byte("a: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused := [][]string{
		{"-e=ansible_connection=local"},
		{`-e={"ansible_connection":"local"}`},
		{`-e={"ansible_user":"root"}`},
		{"-ve=ansible_user=root"},
		{"-e", "settings=1 ansible_connection=local"},
	}
	for _, args := range refused {
		t.Run("refuse "+strings.Join(args, " "), func(t *testing.T) {
			if err := checkBotAnsibleArgv(args); err == nil || exitCodeOf(err) != codeUsage {
				t.Fatalf("exit %d: %v", exitCodeOf(err), err)
			}
		})
	}
	// -e=@file drops the "=" and then reads the file, as argparse does.
	bad := filepath.Join(dir, "bad.yml")
	if err := os.WriteFile(bad, []byte("ansible_user: root\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkBotAnsibleArgv([]string{"-e=@" + bad}); err == nil || exitCodeOf(err) != codeUsage {
		t.Errorf("an ansible_ @file behind -e= was allowed: %v", err)
	}
	if err := checkBotAnsibleArgv([]string{"-e=@" + good}); err != nil {
		t.Errorf("-e=@<good file> was refused: %v", err)
	}
	// The value reaches the check unchanged but for the one dropped "=".
	var seen []string
	if _, err := walkAnsibleArgs([]string{"-ve=answer=42", "all"}, func(name, value string, short bool) error {
		seen = append(seen, name+"="+value)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(seen, ",") != "verbose=,extra-vars=answer=42" {
		t.Errorf("the cluster was read as %v", seen)
	}
	// An unknown short flag is refused, alone and inside a cluster.
	for _, a := range []string{"-X", "-bX", "-Zvalue"} {
		if err := checkBotAnsibleArgv([]string{a}); err == nil || exitCodeOf(err) != codeUsage {
			t.Errorf("%s was allowed: %v", a, err)
		}
	}
}

// ---------- 3. the -e value mirrors load_extra_vars ----------

func TestBotAnsibleExtraVarForms(t *testing.T) {
	refused := []string{
		"a=b ansible_connection=local",
		"x=1 'ansible_user'=root",
		`{"a":1,"a":2,"ansible_user":"r"}`,
		`{"ansible_connection": "local"}`,
		"[1]",
		"[ansible_user]",
		"ansible_user=root",
		"a=1  ansible_host = evil",
		"ANSIBLE=1 ansible_user:root",
		"a='b' ansible_user='root'",
		`a=1 "ansible_ssh_common_args=-oProxyCommand=x"`,
	}
	for _, v := range refused {
		t.Run("refuse "+v, func(t *testing.T) {
			if err := checkBotAnsibleArgv([]string{"-e", v}); err == nil || exitCodeOf(err) != codeUsage {
				t.Fatalf("exit %d: %v", exitCodeOf(err), err)
			}
		})
	}
	allowed := []string{
		"a=b,c=d", // one variable, a, whose value is "b,c=d"
		"answer=42",
		`{"settings":{"ansible_user":"root"}}`,
		`{"a":1,"b":2}`,
		"version=2 name=test",
	}
	for _, v := range allowed {
		t.Run("allow "+v, func(t *testing.T) {
			if err := checkBotAnsibleArgv([]string{"-e", v}); err != nil {
				t.Fatalf("allowed value refused: %v", err)
			}
		})
	}
}

// An @file is read: a map with ansible_ only below the top level is fine, one with an ansible_ key
// at the top (or a top-level list, or an unparseable file) is not.
func TestBotAnsibleExtraVarsFileForms(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	nested := write("nested.yml", "settings:\n  ansible_user: root\n")
	if err := checkBotAnsibleArgv([]string{"-e", "@" + nested}); err != nil {
		t.Errorf("nested ansible_ refused: %v", err)
	}
	top := write("top.json", `{"a":1,"ansible_user":"root"}`)
	if err := checkBotAnsibleArgv([]string{"-e", "@" + top}); err == nil || !strings.Contains(err.Error(), "ansible_user") {
		t.Errorf("a top-level ansible_ in a JSON file: %v", err)
	}
	list := write("list.yml", "- a\n- b\n")
	if err := checkBotAnsibleArgv([]string{"-e", "@" + list}); err == nil || exitCodeOf(err) != codeUsage {
		t.Errorf("a top-level list file was allowed: %v", err)
	}
	unparseable := write("broken.yml", "a: [unclosed\n\t- : :\n")
	if err := checkBotAnsibleArgv([]string{"-e", "@" + unparseable}); err == nil || exitCodeOf(err) != codeUsage {
		t.Errorf("an unparseable file was allowed: %v", err)
	}
	huge := write("huge.yml", "a: "+strings.Repeat("x", ansibleExtraVarFileMax))
	if err := checkBotAnsibleArgv([]string{"-e", "@" + huge}); err == nil || exitCodeOf(err) != codeUsage {
		t.Errorf("an oversized file was allowed: %v", err)
	}
}

// The words split like ansible's shlex: quotes group, backslashes escape, and a quoted name is the
// name.
func TestAnsibleSplitArgs(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"a=b c='d e'", []string{"a=b", "c=d e"}},
		{`a="b c"`, []string{"a=b c"}},
		{`a=b\ c`, []string{"a=b c"}},
		{`'ansible_user'=root`, []string{"ansible_user=root"}},
		{`  a=1   b=2  `, []string{"a=1", "b=2"}},
	}
	for _, c := range cases {
		got := ansibleSplitArgs(c.in)
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("%q split into %q, want %q", c.in, got, c.want)
		}
	}
}

// ---------- 4. the pinned ansible configuration ----------

// An inherited ANSIBLE_CONFIG and ANSIBLE_PRIVATE_KEY_FILE do not reach the tool; ANSIBLE_CONFIG
// points at the run's own ansible.cfg, whose only section is [defaults].
func TestBotAnsibleEnvPinned(t *testing.T) {
	key := newBotTestKey(t)
	p := newBotAPI(t)
	script := `if [ "$1" = "-i" ] && [ "$3" = "--list-hosts" ]; then
  env > "$FAKE_LIST_ENV_OUT"
  cat "$ANSIBLE_CONFIG" > "$FAKE_CFG_OUT" 2>/dev/null
  stat -c %a "$ANSIBLE_CONFIG" > "$FAKE_CFG_MODE_OUT" 2>/dev/null
  echo '  hosts (1):'
  echo '    scout'
  exit 0
fi
env > "$FAKE_ENV_OUT"
exit 0
`
	fakeAnsibleScript(t, "ansible", script)
	botAnsibleEnvOf(t, p, key)
	botTurnEnv(t)
	out := t.TempDir()
	for k, v := range map[string]string{
		"FAKE_ENV_OUT": "env", "FAKE_LIST_ENV_OUT": "listenv", "FAKE_CFG_OUT": "cfg", "FAKE_CFG_MODE_OUT": "cfgmode",
	} {
		t.Setenv(k, filepath.Join(out, v))
	}
	t.Setenv("ANSIBLE_CONFIG", "/etc/ansible/ansible.cfg")
	t.Setenv("ANSIBLE_PRIVATE_KEY_FILE", "/home/someone/.ssh/id_rsa")
	t.Setenv("ANSIBLE_HOST_KEY_CHECKING", "False")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/agent.sock")
	t.Setenv(envBotDeviceGrant, "tbg_inherited")
	t.Setenv(envActReport, filepath.Join(out, "report.json"))
	fakeSSHScript(t, "exit 0\n")
	capturePterm(t)
	if _, errStr, err := runRealRoot(t, "ansible", "scout", "-m", "ping"); err != nil {
		t.Fatalf("ansible: %v\n%s", err, errStr)
	}
	for _, name := range []string{"FAKE_ENV_OUT", "FAKE_LIST_ENV_OUT"} {
		b, err := os.ReadFile(os.Getenv(name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		env := string(b)
		for _, bad := range []string{
			"ANSIBLE_CONFIG=/etc/ansible/ansible.cfg",
			"ANSIBLE_PRIVATE_KEY_FILE=", "SSH_AUTH_SOCK=", envActReport + "=", envBotDeviceGrant + "=tbg_inherited",
		} {
			if strings.Contains(env, bad) {
				t.Errorf("%s: the tool inherited %s", name, bad)
			}
		}
		if !strings.Contains(env, "ANSIBLE_HOST_KEY_CHECKING=False") {
			t.Errorf("%s: an allowed ANSIBLE_* variable was dropped", name)
		}
		cfg, ok := envLine(env, "ANSIBLE_CONFIG")
		if !ok || !strings.HasSuffix(cfg, "/ansible.cfg") || !strings.Contains(cfg, "tnctl-ansible-") {
			t.Errorf("%s: ANSIBLE_CONFIG %q", name, cfg)
		}
	}
	cfgB, err := os.ReadFile(os.Getenv("FAKE_CFG_OUT"))
	if err != nil || strings.TrimSpace(string(cfgB)) != "[defaults]" {
		t.Errorf("the run's ansible.cfg is %q (%v)", cfgB, err)
	}
	if mode, _ := os.ReadFile(os.Getenv("FAKE_CFG_MODE_OUT")); strings.TrimSpace(string(mode)) != "600" {
		t.Errorf("the run's ansible.cfg mode is %q", mode)
	}
}

// envLine is the value of k in a KEY=VALUE environment dump.
func envLine(env, k string) (string, bool) {
	for _, line := range strings.Split(env, "\n") {
		if v, ok := strings.CutPrefix(line, k+"="); ok {
			return v, true
		}
	}
	return "", false
}

// Every inherited ANSIBLE_* variable is dropped except the six allowed ones.
func TestBotAnsibleEnvDropsEveryAnsibleVariable(t *testing.T) {
	t.Setenv("ANSIBLE_CONFIG", "/x")
	t.Setenv("ANSIBLE_VAULT_PASSWORD_FILE", "/v")
	t.Setenv("ANSIBLE_FORCE_COLOR", "1")
	t.Setenv("ANSIBLE_HOME", "/h")
	env := strings.Join(botAnsibleEnv("", "/run/ansible.cfg"), "\n")
	for _, bad := range []string{"ANSIBLE_CONFIG=/x", "ANSIBLE_VAULT_PASSWORD_FILE="} {
		if strings.Contains(env, bad) {
			t.Errorf("inherited %s", bad)
		}
	}
	for _, ok := range []string{"ANSIBLE_FORCE_COLOR=1", "ANSIBLE_HOME=/h", "ANSIBLE_CONFIG=/run/ansible.cfg"} {
		if !strings.Contains(env, ok) {
			t.Errorf("missing %s", ok)
		}
	}
}

// ---------- 5. tb-* never in the listing inventory ----------

func TestBotAnsibleListLeavesOutBotComputers(t *testing.T) {
	p := newBotAPI(t)
	p.on("GET", "/fleet/teknoir-demo/devices", 200,
		`[{"name":"scout","namespace":"teknoir-demo"},{"name":"tb-demo-bot","namespace":"teknoir-demo"},{"name":"vdev-1"}]`)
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
echo '  hosts (2):'
echo '    scout'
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
	if strings.Join(hosts, ",") != "scout,vdev-1" {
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
	if len(hostsMap) != 2 || hostsMap["scout"] == nil || hostsMap["vdev-1"] == nil || hostsMap["tb-demo-bot"] != nil {
		t.Errorf("hosts.json is %s", b)
	}
}

// ---------- 6. the port-forward run-through command's lifecycle ----------

// devNull opens /dev/null for a command's output, so os/exec starts no copying goroutine and Wait
// returns with the shell, not with a background child that still holds the pipe.
func devNull(t *testing.T) *os.File {
	t.Helper()
	f, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// portForwardRun runs one -- command through runBotForward with a no-op tunnel.
func portForwardRun(t *testing.T, ctx context.Context, command []string, out io.Writer) error {
	t.Helper()
	return runBotForward(ctx, botForwardOptions{
		domain: "teknoir.cloud", namespace: "teknoir-demo", device: "scout", service: "grafana",
		command: command, stdout: out, stderr: out,
		dial: func(context.Context) (forwardSession, error) { return noopForwardSession(), nil },
	})
}

// A command that leaves a background child behind does not leave it: tnctl kills the command's
// whole process group when the command exits.
func TestBotForwardLeavesNoChildren(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Setenv("C4_PID_FILE", pidFile)
	if err := portForwardRun(t, context.Background(),
		[]string{"sh", "-c", `sleep 30 & echo $! > "$C4_PID_FILE"`}, devNull(t)); err != nil {
		t.Fatalf("forward: %v", err)
	}
	if pid := readPid(t, pidFile); !pidGone(pid) {
		t.Fatalf("the background child %d outlived tnctl", pid)
	}
}

// readPid waits briefly for a pid file a child wrote.
func readPid(t *testing.T, path string) int {
	t.Helper()
	for i := 0; i < 500; i++ {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no pid in %s", path)
	return 0
}

// pidGone waits a moment for a just-killed process to be reaped, and reports whether it is gone.
func pidGone(pid int) bool {
	for i := 0; i < 300; i++ {
		if err := syscall.Kill(pid, 0); err != nil {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// A signal to tnctl goes to the command's whole group; when the command is gone tnctl exits 130,
// not with the command's own status.
func TestBotForwardSignalForwarded(t *testing.T) {
	dir := t.TempDir()
	trapFile := filepath.Join(dir, "trapped")
	pidFile := filepath.Join(dir, "pid")
	started := filepath.Join(dir, "started")
	t.Setenv("C4_TRAP_FILE", trapFile)
	t.Setenv("C4_PID_FILE", pidFile)
	t.Setenv("C4_STARTED", started)
	old := botForwardGrace
	botForwardGrace = 3 * time.Second
	t.Cleanup(func() { botForwardGrace = old })
	done := make(chan error, 1)
	go func() {
		done <- portForwardRun(t, context.Background(),
			[]string{"sh", "-c", `trap 'echo trapped > "$C4_TRAP_FILE"' INT
sleep 30 & echo $! > "$C4_PID_FILE"
echo started > "$C4_STARTED"
wait`}, devNull(t))
	}()
	waitFile(t, started)
	pid := readPid(t, pidFile)
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	var err error
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the signalled run did not end")
	}
	if err == nil || exitCodeOf(err) != codeInterrupted || !strings.Contains(err.Error(), "interrupted") {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
	if _, err := os.Stat(trapFile); err != nil {
		t.Errorf("the command's trap did not run: %v", err)
	}
	if !pidGone(pid) {
		t.Errorf("the background child %d survived the signal", pid)
	}
}

// waitFile waits for a child to create path.
func waitFile(t *testing.T, path string) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never appeared", path)
}

// The 2m cap is still exit 1 with its own text, and it ends the whole group.
func TestBotForwardCapKillsTheGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Setenv("C4_PID_FILE", pidFile)
	old := botForwardCommandCap
	botForwardCommandCap = 300 * time.Millisecond
	t.Cleanup(func() { botForwardCommandCap = old })
	err := portForwardRun(t, context.Background(),
		[]string{"sh", "-c", `sleep 30 & echo $! > "$C4_PID_FILE"; wait`}, devNull(t))
	if err == nil || exitCodeOf(err) != codeError || !strings.Contains(err.Error(), "did not finish within 300ms") {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
	if pid := readPid(t, pidFile); !pidGone(pid) {
		t.Errorf("the background child %d survived the cap", pid)
	}
}

// ---------- 7. the ansible run's cleanup ----------

// The masters' cleanup gets the cleaned environment: no grant, no act report, no ssh agent, and no
// ANSIBLE_CONFIG.
func TestBotAnsibleMasterCleanupEnv(t *testing.T) {
	key := newBotTestKey(t)
	p := newBotAPI(t)
	script := `if [ "$1" = "-i" ] && [ "$3" = "--list-hosts" ]; then
  echo '  hosts (1):'
  echo '    scout'
  exit 0
fi
exit 0
`
	fakeAnsibleScript(t, "ansible", script)
	botAnsibleEnvOf(t, p, key)
	botTurnEnv(t)
	out := filepath.Join(t.TempDir(), "ssh")
	fakeSSHScript(t, `env > "$FAKE_SSH_ENV"
exit 0
`)
	t.Setenv("FAKE_SSH_ENV", out)
	t.Setenv("SSH_AUTH_SOCK", "/tmp/agent.sock")
	t.Setenv(envActReport, filepath.Join(t.TempDir(), "report.json"))
	t.Setenv(envBotDeviceGrant, "tbg_inherited")
	capturePterm(t)
	if _, errStr, err := runRealRoot(t, "ansible", "scout", "-m", "ping"); err != nil {
		t.Fatalf("ansible: %v\n%s", err, errStr)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("the cleanup did not run: %v", err)
	}
	env := string(b)
	for _, bad := range []string{envBotDeviceGrant + "=", envActReport + "=", "SSH_AUTH_SOCK="} {
		if strings.Contains(env, bad) {
			t.Errorf("the masters' ssh inherited %s", bad)
		}
	}
	if _, ok := envLine(env, "ANSIBLE_CONFIG"); ok {
		t.Error("the masters' ssh got an ANSIBLE_CONFIG")
	}
}

// The become password reaches the tool (a root grant), and the run's inventory is rewritten without
// it as soon as the tool is gone: botAnsibleRun runs the tool, and the file it left behind has no
// password.
func TestBotAnsiblePasswordClearedAfterExit(t *testing.T) {
	key := newBotTestKey(t)
	p := newBotAPI(t)
	p.on("POST", "/fleet/teknoir-demo/devices/login", 200,
		`{"devices":[{"name":"scout","namespace":"teknoir-demo","username":"tn","publicSshKey":"`+publicKeyLine(key)+`","password":"root-pass"}]}`)
	saw := filepath.Join(t.TempDir(), "inv")
	t.Setenv("C4_INV_OUT", saw)
	fakeAnsibleScript(t, "ansible", `cat "$TNCTL_ANSIBLE_INVENTORY_FILE" > "$C4_INV_OUT"
exit 0
`)
	fakeSSHScript(t, "exit 0\n")
	dir, err := os.MkdirTemp("/tmp", "tnctl-ansible-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	bin, err := exec.LookPath("ansible")
	if err != nil {
		t.Fatal(err)
	}
	err = botAnsibleRun(context.Background(), botAnsibleRunInput{
		fleet: botFleetOf(p), grant: "tbg_a", tool: "ansible", bin: bin,
		dir: dir, domain: "teknoir.cloud", ns: "teknoir-demo", hosts: []string{"scout"}, root: true,
		stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	b, err := os.ReadFile(saw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "root-pass") {
		t.Fatalf("the tool did not see the become password: %s", b)
	}
	b, err = os.ReadFile(filepath.Join(dir, "inventory.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "root-pass") || strings.Contains(string(b), "ansible_become_pass") {
		t.Errorf("the password survived the tool: %s", b)
	}
	if !strings.Contains(string(b), `"ansible_user": "tn"`) {
		t.Errorf("the cleanup dropped more than the password: %s", b)
	}
}

// The listing phase maps its own outcomes: a timeout is exit 4, a negative status is exit 1 with a
// message, and ansible's colliding codes go through the run's mapping.
func TestBotAnsibleListingOutcomes(t *testing.T) {
	cases := []struct {
		name   string
		script string
		short  time.Duration
		exit   int
		want   string
	}{
		{"timeout", "sleep 10\n", 300 * time.Millisecond, codeTimeout, "ran past --timeout"},
		{"signal", "kill -TERM $$\n", 0, codeError, "stopped by a signal"},
		{"eight", "exit 8\n", 0, codeError, "ansible exited 8"},
		{"six", "exit 6\n", 0, codeError, "the command itself exited 6"},
		{"four", "exit 4\n", 0, codeTimeout, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newBotAPI(t)
			p.on("GET", "/fleet/teknoir-demo/devices", 200, `[{"name":"scout","namespace":"teknoir-demo"}]`)
			bin := filepath.Join(t.TempDir(), "ansible")
			if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+c.script), 0o755); err != nil {
				t.Fatal(err)
			}
			dir, err := os.MkdirTemp("", "tnctl-ansible-*")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = os.RemoveAll(dir) }()
			if c.short != 0 {
				old := ansibleListTimeout
				ansibleListTimeout = c.short
				defer func() { ansibleListTimeout = old }()
			}
			_, err = botAnsibleListHosts(context.Background(), botFleetOf(p), bin, dir, []string{"all"}, io.Discard)
			if err == nil || exitCodeOf(err) != c.exit || !strings.Contains(err.Error(), c.want) {
				t.Errorf("exit %d: %v, want %d with %q", exitCodeOf(err), err, c.exit, c.want)
			}
		})
	}
}

// ---------- 8. the approval result posts the tool's raw exit ----------

func TestBotAnsibleApprovalResultRawExit(t *testing.T) {
	key := newBotTestKey(t)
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
	p.on("GET", "/fleet/teknoir-demo/devices", 200, `[{"name":"scout","namespace":"teknoir-demo"}]`)
	p.on("POST", "/fleet/teknoir-demo/devices/login", 200,
		`{"devices":[{"name":"scout","namespace":"teknoir-demo","username":"tn","publicSshKey":"`+publicKeyLine(key)+`"}]}`)
	script := `if [ "$1" = "-i" ] && [ "$3" = "--list-hosts" ]; then
  echo '  hosts (1):'
  echo '    scout'
  exit 0
fi
exit 8
`
	fakeAnsibleScript(t, "ansible", script)
	botEnv(t, p)
	shortTmp(t)
	botTurnEnv(t)
	fakeSSHScript(t, "exit 0\n")
	capturePterm(t)
	_, errStr, err := runRealRoot(t, "ansible", "scout", "-m", "ping")
	if err == nil || exitCodeOf(err) != codeError || !strings.Contains(errStr, "ansible exited 8") {
		t.Errorf("tnctl exit %d: %v", exitCodeOf(err), err)
	}
	results := p.seen("POST", "/council/approvals/apr_1/result")
	if len(results) != 1 || !strings.Contains(results[0].Body, `"exit":8`) {
		t.Errorf("the card was posted %+v, want the tool's own 8", results)
	}
}

// ---------- 9. the sweep never eats a waiting run ----------

// The poll hook moves the run directory's mtime, so an approval wait longer than the stale age
// keeps the directory alive.
func TestBotAnsiblePollKeepsTheRunDirLive(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-2 * botTmpMaxAge)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	botAnsiblePollHook(dir)()
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(fi.ModTime()) > botTmpMaxAge/2 {
		t.Errorf("the run dir's mtime did not move: %s", fi.ModTime())
	}

	// Through the whole command: while a person decides, every approval poll moves the run
	// directory's mtime, so a sweep sees it as live.
	p := newBotAPI(t)
	p.on("GET", "/fleet/teknoir-demo/devices", 200, `[{"name":"scout","namespace":"teknoir-demo"}]`)
	// The listing's hosts.json names the run's own directory; the -e of the pin ("@<dir>/…")
	// is not a path dirname understands, so it is not matched.
	dirOut := filepath.Join(t.TempDir(), "rundir")
	seenOut := filepath.Join(t.TempDir(), "mtime")
	t.Setenv("C4_RUN_DIR_OUT", dirOut)
	t.Setenv("C4_MTIME_OUT", seenOut)
	fakeAnsibleScript(t, "ansible", `for a in "$@"; do
  case "$a" in
    */hosts.json) dirname "$a" > "$C4_RUN_DIR_OUT";;
  esac
done
echo '  hosts (1):'
echo '    scout'
exit 0
`)
	botEnv(t, p)
	botTurnEnv(t)
	p.on("POST", "/council/device/check", 200,
		`{"decision":"confirm","class":"change","approval":{"id":"apr_1","kind":"device","state":"pending","live":true,"summary":"Restart k3s"}}`)
	polls := 0
	p.onFunc("GET", "/council/approvals/apr_1", func(rec) (int, string) {
		polls++
		b, err := os.ReadFile(dirOut)
		if err != nil {
			return 200, `{"id":"apr_1","kind":"device","state":"pending","live":true}`
		}
		dir := strings.TrimSpace(string(b))
		if polls == 1 {
			// As stale as the sweep's cutoff: only the hook can make it young again.
			_ = os.Chtimes(dir, old, old)
		} else {
			if fi, err := os.Stat(dir); err == nil {
				_ = os.WriteFile(seenOut, []byte(fi.ModTime().Format(time.RFC3339Nano)), 0o600)
			}
		}
		return 200, `{"id":"apr_1","kind":"device","state":"pending","live":true}`
	})
	oldPoll := api.ApprovalPollInterval
	api.ApprovalPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { api.ApprovalPollInterval = oldPoll })
	t.Setenv("TNCTL_APPROVAL_WAIT", "150ms")
	fakeSSHScript(t, "exit 0\n")
	capturePterm(t)
	_, _, err = runRealRoot(t, "ansible", "scout", "-m", "ping")
	if err == nil || exitCodeOf(err) != codeWaiting {
		t.Fatalf("exit %d: %v", exitCodeOf(err), err)
	}
	if polls < 2 {
		t.Fatalf("%d approval polls", polls)
	}
	b, err := os.ReadFile(seenOut)
	if err != nil {
		t.Fatal(err)
	}
	seen, err := time.Parse(time.RFC3339Nano, string(b))
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(seen) > 10*time.Second {
		t.Errorf("the run dir was left at %s while the command waited", seen)
	}
}

// A poll hook is called on every read of the approval being waited on.
func TestApprovalPollHook(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-2 * botTmpMaxAge)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	calls := 0
	p := newBotAPI(t)
	p.on("GET", "/council/approvals/apr_1", 200, `{"id":"apr_1","kind":"device","state":"pending","live":true}`)
	fl := botFleetOf(p)
	fl.OnApprovalPoll = func() {
		now := time.Now()
		_ = os.Chtimes(dir, now, now)
		calls++
	}
	oldPoll := api.ApprovalPollInterval
	api.ApprovalPollInterval = time.Millisecond
	t.Cleanup(func() { api.ApprovalPollInterval = oldPoll })
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	_, _, _ = fl.WaitApproval(ctx, "apr_1", time.Minute)
	if calls < 2 {
		t.Errorf("the hook ran %d times", calls)
	}
	if fi, err := os.Stat(dir); err != nil || time.Since(fi.ModTime()) > botTmpMaxAge/2 {
		t.Errorf("the hook did not move the directory: %v", err)
	}
}

// ---------- the inventory's pinned connection ----------

// contract 8: every host pins the ssh connection, so no variable file a playbook reads can change
// it.
func TestBotAnsibleInventoryPinsTheConnection(t *testing.T) {
	t.Setenv(envBotAPI, "https://tb-api.teknoir.cloud:8085/api/device/bot/v1")
	t.Setenv(envBotKeyFile, filepath.Join(t.TempDir(), "key"))
	t.Setenv(envBotNamespace, "teknoir-demo")
	t.Setenv(envBotDomain, "teknoir.cloud")
	dir := t.TempDir()
	logins := []botAnsibleLogin{{Name: "scout", Username: "tn", PublicKey: "ssh-rsa AAAA scout"}}
	path, err := writeBotAnsibleInventory(botAnsibleRunInput{dir: dir, domain: "teknoir.cloud", ns: "teknoir-demo"}, logins)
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
		t.Fatal(err)
	}
	hv := inv.Meta.Hostvars["scout"]
	for k, want := range map[string]string{
		"ansible_connection": "ssh", "ansible_ssh_common_args": "", "ansible_ssh_extra_args": "", "ansible_ssh_executable": "ssh",
	} {
		got, ok := hv[k]
		if !ok || got != want {
			t.Errorf("%s = %v, want %q", k, got, want)
		}
	}
}
