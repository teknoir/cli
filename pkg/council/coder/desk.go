package coder

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/teknoir/cli/pkg/council/relay"
	"github.com/teknoir/cli/pkg/desktop"
	"github.com/teknoir/cli/pkg/redact"
)

// sharedConfigFile is the OpenCode config file for a shared-desktop Coder task:
// opencode-<variant>-shared.json beside Config.ConfigFile. Empty variant fails closed to "none".
func (r *Runner) sharedConfigFile(task Task) string {
	variant := task.ConfigVariant
	if variant == "" {
		variant = "none"
	}
	return filepath.Join(filepath.Dir(r.cfg.ConfigFile), "opencode-"+variant+"-shared.json")
}

// runViaDesk executes OpenCode inside the shared desktop container through the desk agent's
// POST /v1/exec endpoint. The bot key and claim ID never enter the desktop container: a
// short-lived relay task token scoped to this turn is minted before exec and revoked immediately
// on return, cancellation, timeout, budget exhaustion, or disk exhaustion.
func (r *Runner) runViaDesk(ctx context.Context, task Task) Report {
	rep := Report{State: StateFailed, Changed: []string{}}
	turn, thread := task.TurnID, task.ThreadID

	relayURL := strings.TrimRight(strings.TrimSpace(r.cfg.RelayURL), "/")
	if r.cfg.RelayTokens == nil || relayURL == "" {
		rep.Reason = ReasonStart
		rep.Error = "council coder: shared desktop mode requires a configured loopback relay"
		r.cfg.Logf("coder: turn %s: desk mode missing relay configuration", turn)
		return rep
	}

	dir, threadRoot, err := r.workDir(thread)
	if err != nil {
		if errors.Is(err, ErrWorkdirConflict) {
			rep.Reason = ReasonWorkdirConflict
		} else {
			rep.Reason = ReasonStart
		}
		rep.Error = cutTotal(sanitize(err.Error()), MaxErrorBytes)
		r.cfg.Logf("coder: turn %s: %v", turn, err)
		return rep
	}
	defer func() { _ = threadRoot.Close() }()

	// Initialize git via the desk agent so .git is owned by uid 1000 (matching the person's
	// terminals and OpenCode), then maintain daemon-managed excludes via os.Root.
	r.gitInitDesk(ctx, dir, threadRoot)

	sessions := loadSessions(r.cfg.Home)
	session, kept := sessions.get(thread)
	effort := effortOf(task.Effort)
	if session != "" && kept != "" {
		if kept != effort {
			r.cfg.Logf("coder: turn %s thread %s: keeps effort %s of its session (asked %s)", turn, thread, kept, effort)
		}
		effort = kept
	}
	args := r.argv(task, session, effort)
	configFile := r.sharedConfigFile(task)

	// Mint a short-lived task token bound to this turn and claim. Never logged.
	tok, revoke, err := r.cfg.RelayTokens.Issue(relay.TaskGrant{
		Turn:     turn,
		Claim:    task.Claim,
		Member:   "coder",
		Deadline: time.Now().Add(r.cfg.Timeout + time.Minute),
	})
	if err != nil {
		rep.Reason = ReasonStart
		rep.Error = cutTotal(sanitize("council coder: relay task token: "+err.Error()), MaxErrorBytes)
		r.cfg.Logf("coder: turn %s: failed to mint relay task token", turn)
		return rep
	}
	defer revoke()

	envMap := map[string]string{
		"OPENCODE_CONFIG":                 configFile,
		"XDG_CONFIG_HOME":                 r.cfg.ConfigHome,
		"XDG_DATA_HOME":                   filepath.Join(r.cfg.WorkRoot, ".coder", "opencode"),
		"OPENCODE_DISABLE_PROJECT_CONFIG": "1",
		"TEKNOIRBOT_RELAY":                relayURL,
		"TEKNOIRBOT_TASK_TOKEN":           tok,
		"TEKNOIRBOT_MEMBER":               "coder",
		"TEKNOIRBOT_TURN":                 turn,
	}
	if task.ApprovalWait != "" {
		envMap["TNCTL_APPROVAL_WAIT"] = task.ApprovalWait
	}

	timeoutSec := int(math.Ceil(r.cfg.Timeout.Seconds()))
	if timeoutSec < 1 {
		timeoutSec = 1
	}
	req := desktop.ExecRequest{
		Argv:              append([]string{r.cfg.Binary}, args...),
		Dir:               dir,
		Env:               envMap,
		TimeoutSec:        timeoutSec,
		LoginEnv:          true,
		CleanOpenCodeAuth: true,
		RespectPrivacy:    false,
	}

	outR, outW := io.Pipe()
	var tailMu sync.Mutex
	tail := &tailBuffer{max: MaxStderrTail}

	st := &state{}
	budget := make(chan struct{}, 1)
	readDone := make(chan struct{})
	go func() {
		defer func() { _ = outR.Close() }()
		r.consume(outR, task, st, budget)
		close(readDone)
	}()

	execCtx, cancelExec := context.WithCancel(ctx)
	defer cancelExec()

	started := time.Now()
	r.cfg.Logf("coder: turn %s thread %s: started via desk agent with effort %s", turn, thread, effort)

	var (
		execCode int
		execErr  error
	)
	procDone := make(chan struct{})
	go func() {
		defer close(procDone)
		defer func() { _ = outW.Close() }()
		execCode, execErr = r.cfg.Desk.Exec(execCtx, req, func(ch desktop.ExecChunk) {
			if ch.Out != "" {
				_, _ = io.WriteString(outW, ch.Out)
			}
			if ch.Err != "" {
				tailMu.Lock()
				_, _ = tail.Write([]byte(ch.Err))
				tailMu.Unlock()
			}
		})
	}()

	diskStop := make(chan struct{})
	diskFull := make(chan struct{}, 1)
	diskDone := make(chan struct{})
	go func() {
		defer close(diskDone)
		r.watchDisk(ctx, procDone, diskStop, diskFull)
	}()
	defer func() { <-diskDone }()
	defer close(diskStop)

	reason, exited := r.watch(ctx, procDone, budget, diskFull)
	if reason != "" {
		// Revoke the task token and cancel the HTTP exec stream immediately so the desk agent
		// kills the remote OpenCode process group and any in-flight relay request terminates.
		revoke()
		cancelExec()
		if r.waitGrace(procDone) {
			exited = true
		}
	}
	rep.Duration = time.Since(started)
	// Always close the pipe writer so the consumer exits even if the remote stream hung past KillGrace.
	_ = outW.Close()
	<-readDone

	rep.Steps, rep.Tools, rep.Usage, rep.SessionID, rep.Text = st.report()
	rep.Text = cutText(redact.Text(sanitize(rep.Text)), MaxReportText)

	if rep.SessionID != "" {
		if err := sessions.store(thread, rep.SessionID, effort); err != nil {
			r.cfg.Logf("coder: turn %s: store the session: %v", turn, err)
		}
		r.cfg.Logf("coder: turn %s: session %s", turn, rep.SessionID)
	}

	tailMu.Lock()
	stderrTail := redact.Text(tail.String())
	tailMu.Unlock()

	switch {
	case reason != "":
		rep.Reason = reason
		if reason == ReasonDisk {
			rep.Error = msgDiskStopped
		}
	case st.failed():
		rep.Reason = ReasonError
		rep.Error = cutTotal(redact.Text(sanitize(st.errorText())), MaxErrorBytes)
	case !exited:
		rep.Reason = ReasonCrash
		rep.Error = failureText("opencode did not exit", stderrTail)
	case execErr != nil && execCode == 1 && rep.Steps == 0 && stderrTail == "":
		rep.Reason = ReasonStart
		rep.Error = cutTotal(redact.Text(sanitize("council coder: desk exec: "+execErr.Error())), MaxErrorBytes)
	case execCode != 0:
		rep.Reason = ReasonExit
		rep.Error = failureText(fmt.Sprintf("opencode exited with code %d", execCode), stderrTail)
	case execErr != nil:
		rep.Reason = ReasonError
		rep.Error = cutTotal(redact.Text(sanitize(execErr.Error())), MaxErrorBytes)
	}
	if rep.Reason == "" {
		rep.State = StateDone
	}
	rep.Changed = r.changed(dir, r.cfg.Environ())

	r.cfg.Logf("coder: turn %s: %s in %s, steps %d tools %d, usage %d/%d",
		turn, outcome(rep), rep.Duration.Round(time.Millisecond), rep.Steps, rep.Tools,
		rep.Usage.Input, rep.Usage.Output)
	return rep
}

// gitInitDesk initializes a git repository in dir via the desk agent (so .git is owned by uid 1000)
// and appends daemon-managed paths to .git/info/exclude through threadRoot.
func (r *Runner) gitInitDesk(ctx context.Context, dir string, threadRoot *os.Root) {
	if _, err := threadRoot.Lstat(".git"); err != nil {
		gctx, cancel := context.WithTimeout(ctx, gitTimeout)
		defer cancel()
		_, err := r.cfg.Desk.Exec(gctx, desktop.ExecRequest{
			Argv:       []string{"git", "-c", "safe.directory=*", "init", "-q"},
			Dir:        dir,
			TimeoutSec: int(gitTimeout.Seconds()),
			LoginEnv:   true,
		}, nil)
		if err != nil {
			r.cfg.Logf("coder: desk git init in the work dir failed: %v", err)
			return
		}
	}
	ensureGitExcludes(threadRoot)
}
