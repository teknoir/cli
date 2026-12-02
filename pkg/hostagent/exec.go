package hostagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

// NSEnter runs one command as root on the bot's VM: the pod has hostPID and is privileged, so
// nsenter reaches the host's namespaces from pid 1.
type NSEnter struct {
	// Runner builds the process to start; nil starts nsenter. Tests replace it with a shell, so they
	// never enter the host's namespaces.
	Runner func(command, cwd string) *exec.Cmd
}

// process is the command's process: the runner's, or nsenter's.
func (n NSEnter) process(command, cwd string) *exec.Cmd {
	if n.Runner != nil {
		return n.Runner(command, cwd)
	}
	return exec.Command("nsenter", argv(command, cwd)[1:]...)
}

// hostEnv is the whole environment of the command: nothing from the pod's own.
var hostEnv = []string{
	"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	"HOME=/root",
	"LANG=C.UTF-8",
	"TERM=dumb",
}

// TimeoutExit is the exit code of a command the agent stopped: 124, the code timeout(1) uses. The
// output says so.
const TimeoutExit = 124

// drainWait is how long the output is still read after the command ended, for what a child it left
// behind still writes.
const drainWait = 500 * time.Millisecond

// hostShell is the shell that runs inside the host's namespaces. It leaves the agent pod's cgroup
// when the host has systemd-run (a build or apt-get would otherwise be killed by the pod's memory
// limit), and falls back to a plain bash -lc; "$1" is the command.
const hostShell = `if command -v systemd-run >/dev/null 2>&1; then exec systemd-run --scope --quiet --collect -- /bin/bash -lc "$1"; else exec /bin/bash -lc "$1"; fi`

// argv is the command's whole argv: nsenter into the host's namespaces, running hostShell with the
// command as its "$1". --wdns (not --wd) sets the working directory in the host's mount namespace:
// --wd would open a path of the agent pod's own.
func argv(command, cwd string) []string {
	return []string{"nsenter", "-t", "1", "-m", "-u", "-i", "-n", "-p", "--wdns=" + cwd, "--",
		"/bin/sh", "-c", hostShell, "sh", command}
}

// Run runs command with cwd as its working directory, in its own process group. On timeout the group
// gets SIGTERM, then SIGKILL after Grace, and the exit code is TimeoutExit. stdout and stderr are
// combined and the last MaxOutputBytes are kept.
func (n NSEnter) Run(ctx context.Context, command, cwd string, timeout time.Duration) (ExecResult, error) {
	cmd := n.process(command, cwd)
	cmd.Env = hostEnv
	setProcessGroup(cmd)
	// The pipe is the agent's own, so Wait returns when the command exits, whatever a child it left
	// behind still holds open.
	r, w, err := os.Pipe()
	if err != nil {
		return ExecResult{}, err
	}
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		_ = w.Close()
		_ = r.Close()
		return ExecResult{}, err
	}
	_ = w.Close() // the children hold their own copies of it

	var tail tailBuffer
	tail.max = MaxOutputBytes
	copied := make(chan struct{})
	go func() {
		_, _ = io.Copy(&sink{tail: &tail}, r)
		close(copied)
	}()

	pgid := cmd.Process.Pid
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var waitErr error
	stopped := false
	// stoppedCtx says the caller went away, not the timeout: the output line says which.
	stoppedCtx := false
	select {
	case waitErr = <-waited:
	case <-timer.C:
		stopped = true
		_ = signalGroup(pgid, graceSignal)
		select {
		case waitErr = <-waited:
		case <-time.After(Grace):
			_ = signalGroup(pgid, killSignal)
			waitErr = <-waited
		}
	case <-ctx.Done():
		stopped = true
		stoppedCtx = true
		_ = signalGroup(pgid, graceSignal)
		select {
		case waitErr = <-waited:
		case <-time.After(Grace):
			_ = signalGroup(pgid, killSignal)
			waitErr = <-waited
		}
	}

	select {
	case <-copied:
	case <-time.After(drainWait):
	}
	_ = r.Close()
	<-copied

	out, cut := tailText(tail.String(), MaxOutputBytes)
	res := ExecResult{Output: out, Truncated: tail.truncated || cut}
	switch {
	case stopped && stoppedCtx:
		res.Exit = TimeoutExit
		res.Output += "\nhost-agent: stopped: the caller went away\n"
	case stopped:
		res.Exit = TimeoutExit
		res.Output += fmt.Sprintf("\nhost-agent: the command was stopped after %s\n", timeout)
	case waitErr == nil:
		res.Exit = 0
	default:
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			res.Exit = ee.ExitCode()
			if res.Exit < 0 {
				res.Exit = 128 // killed by a signal the shell did not report as a code
			}
		} else {
			return res, waitErr
		}
	}
	return res, nil
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	buf       []byte
	max       int
	truncated bool
}

// sink feeds the tail; it never fails the copy.
type sink struct{ tail *tailBuffer }

func (s *sink) Write(p []byte) (int, error) {
	s.tail.buf = append(s.tail.buf, p...)
	if len(s.tail.buf) > s.tail.max {
		s.tail.truncated = true
		drop := len(s.tail.buf) - s.tail.max
		s.tail.buf = append([]byte(nil), s.tail.buf[drop:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.buf) }
