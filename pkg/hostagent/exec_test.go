//go:build unix

package hostagent

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// shRunner stands in for nsenter: the command runs in a shell of the test's own, with the same
// process group and pipe handling the agent uses, so no test ever enters the host's namespaces.
func shRunner(command, _ string) *exec.Cmd {
	return exec.Command("/bin/sh", "-c", command)
}

func TestRunCollectsOutputAndExit(t *testing.T) {
	ex := NSEnter{Runner: shRunner}
	res, err := ex.Run(context.Background(), "echo out; echo err >&2; exit 3", "/tmp", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 3 {
		t.Errorf("exit %d, want 3", res.Exit)
	}
	if !strings.Contains(res.Output, "out") || !strings.Contains(res.Output, "err") {
		t.Errorf("output %q, want stdout and stderr combined", res.Output)
	}
	if res.Truncated {
		t.Error("truncated")
	}
}

func TestRunTimeoutStopsTheGroup(t *testing.T) {
	start := time.Now()
	res, err := (NSEnter{Runner: shRunner}).Run(context.Background(), "sleep 10", "/tmp", 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != TimeoutExit {
		t.Errorf("exit %d, want %d", res.Exit, TimeoutExit)
	}
	if !strings.Contains(res.Output, "the command was stopped after") {
		t.Errorf("output %q", res.Output)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Errorf("the stop took %s", d)
	}
}

// The environment is exactly the four variables the agent sets, never the agent's own.
func TestRunEnvironment(t *testing.T) {
	ex := NSEnter{Runner: func(command, _ string) *exec.Cmd {
		return exec.Command("/bin/sh", "-c", command)
	}}
	// The shell adds PWD of its own; the agent's own environment is what reaches it.
	res, err := ex.Run(context.Background(), "env | sort | grep -v '^PWD='", "/tmp", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(res.Output), "\n")
	want := []string{"HOME=/root", "LANG=C.UTF-8", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "TERM=dumb"}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Errorf("env %q, want %q", lines, want)
	}
}

// Output over MaxOutputBytes is cut to its tail and marked truncated.
func TestRunKeepsTheTail(t *testing.T) {
	// A shell printing more than MaxOutputBytes: 70 KiB of "a", then END.
	res, err := (NSEnter{Runner: shRunner}).Run(context.Background(),
		"head -c 71680 /dev/zero | tr '\\0' a; echo END", "/tmp", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated {
		t.Error("not truncated")
	}
	if len(res.Output) != MaxOutputBytes {
		t.Errorf("%d bytes, want %d", len(res.Output), MaxOutputBytes)
	}
	if !strings.HasSuffix(res.Output, "END\n") {
		t.Errorf("the tail is not the end: %q", res.Output[len(res.Output)-10:])
	}
}

// The exact argv: --wdns (a path of the host's mount namespace, not the pod's), the host shell, and
// the command as the shell's "$1".
func TestArgv(t *testing.T) {
	got := argv("ls -l", "/root")
	want := []string{"nsenter", "-t", "1", "-m", "-u", "-i", "-n", "-p", "--wdns=/root", "--",
		"/bin/sh", "-c", hostShell, "sh", "ls -l"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("argv %q, want %q", got, want)
	}
	if strings.Contains(strings.Join(got, " "), "--wd=") {
		t.Error("argv still passes --wd, which nsenter opens in the pod's own mount namespace")
	}
}

// A command leaves the agent pod's cgroup: it runs inside systemd-run when the host has it.
func TestArgvLeavesTheCgroup(t *testing.T) {
	if !strings.Contains(hostShell, "systemd-run --scope --quiet --collect -- /bin/bash -lc \"$1\"") {
		t.Errorf("the host shell does not use systemd-run: %q", hostShell)
	}
	if !strings.Contains(hostShell, "exec /bin/bash -lc \"$1\"") {
		t.Errorf("the host shell has no fallback: %q", hostShell)
	}
	// The host shell runs its "$1" as the command: it is one shell script, not an interpolated
	// line, so the command keeps its own quoting.
	if !strings.Contains(hostShell, `"$1"`) {
		t.Errorf("the host shell does not run its $1: %q", hostShell)
	}
}

// A caller that goes away stops the command, and the result says so: exit 124 and the caller line,
// not the timeout's.
func TestRunCallerGone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	res, err := (NSEnter{Runner: shRunner}).Run(ctx, "sleep 10", "/tmp", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != TimeoutExit {
		t.Errorf("exit %d, want %d", res.Exit, TimeoutExit)
	}
	if !strings.Contains(res.Output, "stopped: the caller went away") {
		t.Errorf("output %q, want the caller line", res.Output)
	}
	if strings.Contains(res.Output, "stopped after") {
		t.Errorf("a caller that went away is reported as a timeout: %q", res.Output)
	}
}

func TestTailTextRunes(t *testing.T) {
	if got, cut := tailText("abc", 5); cut || got != "abc" {
		t.Errorf("short: %q %v", got, cut)
	}
	// "xäö" is x(1) ä(2) ö(2) bytes: the last 3 bytes start inside ä, and the cut moves right.
	got, cut := tailText("xäö", 3)
	if !cut || got != "ö" {
		t.Errorf("cut %q %v, want the last whole runes", got, cut)
	}
	if !strings.HasPrefix("xäö", "x") || strings.ToValidUTF8(got, "?") != got {
		t.Errorf("the cut split a rune: %q", got)
	}
}
