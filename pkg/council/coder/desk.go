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

const (
	// DefaultDeskBinary is the pinned OpenCode executable inside the shared desktop container.
	// Using an absolute path ensures a user-installed binary in ~/.local/bin or Homebrew cannot
	// hijack a Coder turn via login PATH.
	DefaultDeskBinary = "/usr/local/bin/opencode"

	deskGitBinary = "/usr/bin/git"
	deskShBinary  = "/bin/sh"
	deskGitGrace  = 5 * time.Second
)

// deskExcludeScript ensures .git/info/exclude contains the daemon-managed workspace paths when
// executed as uid 1000 (the owner of .git in shared mode). Uses fixed literals only and refuses
// symlinks at .git, .git/info or .git/info/exclude.
const deskExcludeScript = `set -e
[ -d .git ] && [ ! -L .git ] || exit 0
mkdir -p .git/info
[ ! -L .git/info ] && [ ! -L .git/info/exclude ] || exit 0
if [ ! -e .git/info/exclude ]; then
  : > .git/info/exclude
fi
[ -f .git/info/exclude ] && [ ! -L .git/info/exclude ] || exit 0
if [ -s .git/info/exclude ] && [ "$(tail -c 1 .git/info/exclude | wc -l)" -eq 0 ]; then
  printf '\n' >> .git/info/exclude
fi
for p in '.thread' 'inbox/' 'outbox/'; do
  grep -qxF -- "$p" .git/info/exclude || printf '%s\n' "$p" >> .git/info/exclude
done`

// deskBinary returns the absolute executable path for OpenCode inside the desktop container.
func (r *Runner) deskBinary() (string, error) {
	if r.cfg.Binary == "" || r.cfg.Binary == DefaultBinary {
		return DefaultDeskBinary, nil
	}
	if filepath.IsAbs(r.cfg.Binary) {
		return r.cfg.Binary, nil
	}
	return "", fmt.Errorf("council coder: desk mode requires an absolute opencode binary path, got %q", r.cfg.Binary)
}

// deskGitEnv returns a clean environment override for git/sh helpers run via the desk agent:
// disables user/system git config and strips bot/personal auth variables.
func deskGitEnv() map[string]string {
	return map[string]string{
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_OPTIONAL_LOCKS":  "0",
		"TNCTL_BOT_KEY_FILE":  "",
		"TEKNOIRBOT_API":      "",
		"TEKNOIRBOT_CLAIM":    "",
		"TNCTL_PROFILE":       "",
	}
}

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
	bin, err := r.deskBinary()
	if err != nil {
		rep.Reason = ReasonStart
		rep.Error = cutTotal(sanitize(err.Error()), MaxErrorBytes)
		r.cfg.Logf("coder: turn %s: %v", turn, err)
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

	// Initialize git and excludes via the desk agent as uid 1000; the uid-1001 daemon never runs
	// git against a uid-1000-controlled repository.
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
	runModel := r.sessionModel(turn, thread, task, session, sessions)
	args := r.argv(task, session, runModel, effort)
	configFile := r.sharedConfigFile(task)

	// Give the desk agent Timeout + 2*KillGrace so the daemon's own watch timer always fires first
	// and reports ReasonTimeout instead of racing the agent into ReasonExit.
	agentTimeout := r.cfg.Timeout + 2*r.cfg.KillGrace
	timeoutSec := int(math.Ceil(agentTimeout.Seconds()))
	if timeoutSec < 1 {
		timeoutSec = 1
	}

	// Mint a short-lived task token bound to this turn and claim. Never logged.
	tok, revoke, err := r.cfg.RelayTokens.Issue(relay.TaskGrant{
		Turn:     turn,
		Claim:    task.Claim,
		Member:   "coder",
		Deadline: time.Now().Add(agentTimeout + time.Minute),
	})
	if err != nil {
		rep.Reason = ReasonStart
		rep.Error = cutTotal(sanitize("council coder: relay task token: "+err.Error()), MaxErrorBytes)
		r.cfg.Logf("coder: turn %s: failed to mint relay task token", turn)
		return rep
	}
	defer revoke()

	// Explicitly blank sensitive/override env vars so a person's login profile cannot redirect
	// tnctl into direct or personal mode during a Coder turn.
	envMap := map[string]string{
		"OPENCODE_CONFIG":                 configFile,
		"XDG_CONFIG_HOME":                 r.cfg.ConfigHome,
		"XDG_DATA_HOME":                   filepath.Join(r.cfg.WorkRoot, ".coder", "opencode"),
		"OPENCODE_DISABLE_PROJECT_CONFIG": "1",
		"TEKNOIRBOT_RELAY":                relayURL,
		"TEKNOIRBOT_TASK_TOKEN":           tok,
		"TEKNOIRBOT_MEMBER":               "coder",
		"TEKNOIRBOT_TURN":                 turn,
		"TNCTL_BOT_KEY_FILE":              "",
		"TEKNOIRBOT_API":                  "",
		"TEKNOIRBOT_CLAIM":                "",
		"TNCTL_PROFILE":                   "",
	}
	if task.ApprovalWait != "" {
		envMap["TNCTL_APPROVAL_WAIT"] = task.ApprovalWait
	}

	req := desktop.ExecRequest{
		Argv:              append([]string{bin}, args...),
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
		if err := sessions.store(thread, rep.SessionID, effort, runModel); err != nil {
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
	// Run git status inside the desktop container as uid 1000 so the uid-1001 keyholder daemon
	// never invokes git on a uid-1000-controlled repository.
	rep.Changed = r.changedDesk(dir)

	r.cfg.Logf("coder: turn %s: %s in %s, steps %d tools %d, usage %d/%d",
		turn, outcome(rep), rep.Duration.Round(time.Millisecond), rep.Steps, rep.Tools,
		rep.Usage.Input, rep.Usage.Output)
	return rep
}

// gitInitDesk initializes a git repository and daemon-managed excludes in dir via the desk agent
// (as uid 1000). Never executes git locally as the uid-1001 council daemon.
func (r *Runner) gitInitDesk(ctx context.Context, dir string, threadRoot *os.Root) {
	if _, err := threadRoot.Lstat(".git"); err != nil {
		gctx, cancel := context.WithTimeout(ctx, gitTimeout+deskGitGrace)
		defer cancel()
		_, err := r.cfg.Desk.Exec(gctx, desktop.ExecRequest{
			Argv:       []string{deskGitBinary, "-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false", "init", "-q"},
			Dir:        dir,
			Env:        deskGitEnv(),
			TimeoutSec: int(gitTimeout.Seconds()),
			LoginEnv:   false,
		}, nil)
		if err != nil {
			r.cfg.Logf("coder: desk git init in the work dir failed: %v", err)
			return
		}
	}
	r.ensureGitExcludesDesk(ctx, dir)
}

// ensureGitExcludesDesk adds daemon-managed workspace paths (.thread, inbox/, outbox/) to
// .git/info/exclude via the desk agent as uid 1000 (which owns .git/info).
func (r *Runner) ensureGitExcludesDesk(ctx context.Context, dir string) {
	ectx, cancel := context.WithTimeout(ctx, gitTimeout+deskGitGrace)
	defer cancel()
	_, err := r.cfg.Desk.Exec(ectx, desktop.ExecRequest{
		Argv:       []string{deskShBinary, "-c", deskExcludeScript},
		Dir:        dir,
		Env:        deskGitEnv(),
		TimeoutSec: int(gitTimeout.Seconds()),
		LoginEnv:   false,
	}, nil)
	if err != nil {
		r.cfg.Logf("coder: desk git exclude update failed: %v", err)
	}
}

// changedDesk collects `git status --porcelain` inside the desktop container as uid 1000 and
// parses the output in the daemon. Never runs git as uid 1001 against uid-1000 repositories.
func (r *Runner) changedDesk(dir string) []string {
	gctx, cancel := context.WithTimeout(context.Background(), gitTimeout+deskGitGrace)
	defer cancel()
	const maxGitStatusBytes = (MaxChangedLines + 16) * (MaxChangedLine + 16)
	var out strings.Builder
	code, err := r.cfg.Desk.Exec(gctx, desktop.ExecRequest{
		Argv:       []string{deskGitBinary, "-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false", "status", "--porcelain"},
		Dir:        dir,
		Env:        deskGitEnv(),
		TimeoutSec: int(gitTimeout.Seconds()),
		LoginEnv:   false,
	}, func(ch desktop.ExecChunk) {
		if ch.Out == "" || out.Len() >= maxGitStatusBytes {
			return
		}
		rem := maxGitStatusBytes - out.Len()
		if len(ch.Out) > rem {
			out.WriteString(ch.Out[:rem])
			return
		}
		out.WriteString(ch.Out)
	})
	if err != nil || code != 0 {
		return []string{}
	}
	return parsePorcelain(out.String())
}
