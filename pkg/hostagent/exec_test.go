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

func TestArgv(t *testing.T) {
	got := strings.Join(argv("ls -l", "/root"), " ")
	want := "nsenter -t 1 -m -u -i -n -p --wd=/root -- /bin/bash -lc ls -l"
	if got != want {
		t.Errorf("argv %q, want %q", got, want)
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
