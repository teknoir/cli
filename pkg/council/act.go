package council

// The act tools: the council's own hands at level creator. No MCP server provides them — run_tnctl
// runs the daemon's own binary, and run_host asks this bot's computer's host agent for one command
// as root — and the hub gates both (the risky ones wait for the person's OK there).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/teknoir/cli/pkg/council/coder"
	"github.com/teknoir/cli/pkg/council/relay"
	"github.com/teknoir/cli/pkg/council/tools"
	"github.com/teknoir/cli/pkg/desktop"
	"github.com/teknoir/cli/pkg/hostagent"
	"github.com/teknoir/cli/pkg/redact"
)

// The act tools, by name.
const (
	toolRunTnctl = "run_tnctl"
	toolRunHost  = "run_host"
)

// ActToolNames are the daemon-local act tools the computer advertises beside its MCP tools: the
// platform checks a council's roles against this list before it queues a turn.
func ActToolNames() []string { return []string{toolRunTnctl, toolRunHost} }

// isActTool reports whether name is one of the act tools.
func isActTool(name string) bool {
	return name == toolRunTnctl || name == toolRunHost || name == toolRunDesktop
}

// The limits of an act call.
const (
	maxActArgs     = 64
	maxActArgBytes = 4096
	maxActWhy      = 500
	// maxActCommand and maxActCwd are the host agent's own limits.
	maxActCommand = hostagent.MaxCommandBytes
	maxActCwd     = hostagent.MaxCwdBytes
	minActTimeout = hostagent.MinTimeoutSec
	maxActTimeout = hostagent.MaxTimeoutSec

	// actRunTime is the most a run_tnctl command may run beyond its approval wait, and
	// actRunTimeLong the longer time a device command that may take minutes gets: a minute over
	// tnctl's own 10m --timeout, so tnctl reaches its own deadline first.
	actRunTime     = 3 * time.Minute
	actRunTimeLong = 11 * time.Minute
	// actRunTimeSlow is the --timeout or --for above which an exec, a port-forward or a config
	// wait gets actRunTimeLong.
	actRunTimeSlow = 2 * time.Minute
	// actConfigWaitTimeout is a config wait's --timeout when the command does not name one: the
	// default tnctl's own wait flag has.
	actConfigWaitTimeout = 5 * time.Minute
	// actApprovalCap is the longest approval wait run_tnctl passes to tnctl, and actApprovalMargin
	// the time it leaves before the turn's deadline for the answer.
	actApprovalCap    = 10 * time.Minute
	actApprovalMargin = 60 * time.Second
	// actOutputLimit bounds what the daemon keeps of one command's combined output.
	actOutputLimit = 1 << 20

	// actEvidenceHead is how many bytes of what an act call ran its evidence records.
	actEvidenceHead = 200
)

// refusedActCommands are the tnctl commands a council never runs through run_tnctl: they manage the
// bot itself — its council, routines, MCP server, agents, login, chat or desktop agent — which is
// either the person's step or served by the dedicated desktop tools.
var refusedActCommands = []string{"council", "routine", "mcp", "agent", "login", "chat", "completion", "desktop"}

// readVerbs are the leaf verbs of a tnctl command that only reads: a run_tnctl of one changes
// nothing, so it asks for no Critic. approval get and approval wait are get and wait.
var readVerbs = map[string]bool{
	"get": true, "list": true, "ls": true, "describe": true, "show": true, "status": true,
	"logs": true, "whoami": true, "version": true, "search": true, "top": true, "history": true,
	"diff": true, "explain": true, "wait": true,
}

// resolveTnctl is the command path below tnctl's root for args, flags included: the configured
// resolver (cobra's own) when there is one, else the first argument.
func (t *turn) resolveTnctl(args []string) ([]string, error) {
	if t.d != nil && t.d.cfg.ResolveCommand != nil {
		return t.d.cfg.ResolveCommand(args)
	}
	if len(args) == 0 {
		return nil, errors.New("no command")
	}
	return args[:1], nil
}

// actReads reports whether an act call only read: run_host never does, and run_tnctl does when its
// resolved command's leaf verb is one of readVerbs.
func (t *turn) actReads(name string, input json.RawMessage) bool {
	if name != toolRunTnctl {
		return false
	}
	var in actInput
	if json.Unmarshal(input, &in) != nil || len(in.Args) == 0 {
		return false
	}
	path, err := t.resolveTnctl(in.Args)
	if err != nil || len(path) == 0 {
		return false
	}
	return readVerbs[path[len(path)-1]]
}

// actRunTimeFor is how long the tnctl command of an act call may run beyond its approval wait: the
// long time for ansible and ansible-playbook, for a port-forward with --for over two minutes, for an
// exec with --timeout over two minutes and for a config wait with --wait or a timeout over two
// minutes; three minutes for everything else. A config wait without a --timeout gets tnctl's own
// five minutes. A command the resolver cannot name, and a duration it cannot read, get the plain
// three minutes.
func (t *turn) actRunTimeFor(args []string) time.Duration {
	path, err := t.resolveTnctl(args)
	if err != nil || len(path) == 0 {
		return actRunTime
	}
	switch path[0] {
	case "ansible", "ansible-playbook":
		return actRunTimeLong
	case "exec":
		if d, ok := actFlagDuration(args, "--timeout"); ok && d > actRunTimeSlow {
			return actRunTimeLong
		}
	case "port-forward":
		if d, ok := actFlagDuration(args, "--for"); ok && d > actRunTimeSlow {
			return actRunTimeLong
		}
	case "config":
		if !actConfigWaits(args, path) {
			return actRunTime
		}
		d, ok := actFlagDuration(args, "--timeout")
		if !ok {
			d = actConfigWaitTimeout
		}
		if d > actRunTimeSlow {
			return actRunTimeLong
		}
	}
	return actRunTime
}

// actConfigWaits reports whether a resolved config command follows a wait: the config wait command
// itself, or a write with --wait, its own wait being the one that takes the minutes.
func actConfigWaits(args, path []string) bool {
	if len(path) == 2 && path[1] == "wait" {
		return true
	}
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--wait" || strings.HasPrefix(a, "--wait=") {
			return true
		}
	}
	return false
}

// actFlagDuration is the duration of flag in args, in its "--flag <d>" or "--flag=<d>" form, read
// only up to a "--" separator: what a run-through command after it carries is not the command's own.
// The last occurrence wins, as a repeated pflag does; one that does not parse leaves no answer.
func actFlagDuration(args []string, flag string) (time.Duration, bool) {
	var d time.Duration
	var found bool
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		var v string
		switch {
		case a == flag:
			if i+1 >= len(args) {
				return 0, false
			}
			v = args[i+1]
			i++
		case strings.HasPrefix(a, flag+"="):
			v = a[len(flag)+1:]
		default:
			continue
		}
		parsed, err := time.ParseDuration(v)
		d, found = parsed, err == nil
		if err != nil {
			d = 0
		}
	}
	return d, found
}

// actTimePlan is how long an act call's tnctl gets: run for the command itself, wait for a person's
// OK and timeout for the whole call. What is left after the command's own run time caps the wait,
// so the kill timer never sits at the wait itself: a late OK still gets time to run. noTime says the
// turn has no time left even for that.
type actTimePlan struct {
	run, wait, timeout time.Duration
	noTime             bool
}

// actTimePlanFor is the time plan of the command args: its run time, its approval wait and the
// call's timeout, all inside the turn's remaining time less actApprovalMargin.
func (t *turn) actTimePlanFor(args []string) actTimePlan {
	left := t.D.Sub(t.d.cfg.Now()) - actApprovalMargin
	if left <= 0 {
		return actTimePlan{noTime: true}
	}
	run := t.actRunTimeFor(args)
	wait := min(t.actApprovalWait(), max(0, left-run))
	return actTimePlan{run: run, wait: wait, timeout: min(run+wait, left)}
}

// actReport is what tnctl writes about the device check of one run_tnctl command (contract 8). Its
// last write wins, and only the three fields the daemon reads are kept.
type actReport struct {
	V        int    `json:"v"`
	Verb     string `json:"verb"`
	Decision string `json:"decision"`
	Class    string `json:"class"`
	Approval string `json:"approval"`
}

// maxActReport bounds an act report: tnctl writes at most 4 KiB.
const maxActReport = 4 << 10

// readActReport reads the act report tnctl wrote at path. It looks at the path before it opens it —
// a link, a FIFO or anything but a regular file of mode 0600 is no report, and an open of one could
// block the turn — and then reads the open file with the same regular-file and size checks. A file
// over maxActReport and text that is not an object are no report either.
func readActReport(path string) (actReport, bool) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Mode().Perm() != 0o600 || before.Size() > maxActReport {
		return actReport{}, false
	}
	f, err := os.OpenFile(path, os.O_RDONLY|actNoFollow|actNonBlock, 0)
	if err != nil {
		return actReport{}, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxActReport {
		return actReport{}, false
	}
	b, err := io.ReadAll(io.LimitReader(f, maxActReport+1))
	if err != nil || len(b) > maxActReport {
		return actReport{}, false
	}
	var r actReport
	if json.Unmarshal(b, &r) != nil {
		return actReport{}, false
	}
	return r, true
}

// actReportRead reports whether a report says its command only read: a version 1 report, allowed, of
// class read. Anything else is no answer, and the daemon's own rule stands.
func actReportRead(r actReport) bool {
	return r.V == 1 && r.Decision == "allow" && r.Class == "read"
}

// actReportVerb is the verb of the report an act call can trust: the device verb of its resolved
// command — exec, logs, wg status as wg-status and a pure config wait as config-wait — and false for
// every other command.
//
// ansible, ansible-playbook and port-forward are deliberately absent: a report may not turn a call
// that runs arbitrary local code on the bot's computer into a read, and such a child can outlive
// tnctl and rewrite the report file (contract 8). A command whose resolved leaf is a platform write
// (config set … --wait=applied and the like: any verb outside readVerbs) is false too: a report of
// the device check that follows its write may never stand in for that write, which must still reach
// the Critic.
func actReportVerb(path []string) (string, bool) {
	if len(path) == 0 {
		return "", false
	}
	leaf := path[len(path)-1]
	switch path[0] {
	case "exec", "logs":
		return path[0], leaf == path[0]
	case "wg":
		if len(path) == 2 && leaf == "status" {
			return "wg-status", true
		}
	case "config":
		if len(path) == 2 && leaf == "wait" && readVerbs[leaf] {
			return "config-wait", true
		}
	}
	return "", false
}

// runTnctlTool is the run_tnctl tool, whose input is the tnctl arguments after "tnctl". Strict tool
// schemas take no length, count or range keywords (the API refuses the request), so the limits are in
// the descriptions and parseRunTnctl/parseRunHost enforce them.
func runTnctlTool() anthropic.ToolUnionParam {
	return anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
		Name:        toolRunTnctl,
		Description: anthropic.String("Run a tnctl command as this bot, for a change the person asked for. Risky commands wait for the person's OK and say so."),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties: map[string]any{
				"args": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": fmt.Sprintf("The tnctl arguments after \"tnctl\": 1 to %d, each 1 to %d bytes.", maxActArgs, maxActArgBytes),
				},
				"why": map[string]any{"type": "string", "description": fmt.Sprintf("Why, in one sentence for the person (at most %d bytes).", maxActWhy)},
			},
			Required: []string{"args", "why"},
			ExtraFields: map[string]any{
				"additionalProperties": false,
			},
		},
		Strict: anthropic.Bool(true),
	}}
}

// runHostTool is the run_host tool: one shell command as root on this bot's own computer.
func runHostTool() anthropic.ToolUnionParam {
	return anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
		Name:        toolRunHost,
		Description: anthropic.String("Run one shell command as root on this bot's own computer, through its host agent. Risky commands wait for the person's OK and say so."),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties: map[string]any{
				"command":    map[string]any{"type": "string", "description": fmt.Sprintf("The shell command (at most %d bytes).", maxActCommand)},
				"cwd":        map[string]any{"type": "string", "description": fmt.Sprintf("Working directory (optional, at most %d bytes).", maxActCwd)},
				"timeoutSec": map[string]any{"type": "integer", "description": fmt.Sprintf("Timeout in seconds (optional, %d to %d).", minActTimeout, maxActTimeout)},
				"why":        map[string]any{"type": "string", "description": fmt.Sprintf("Why, in one sentence for the person (at most %d bytes).", maxActWhy)},
			},
			Required: []string{"command", "why"},
			ExtraFields: map[string]any{
				"additionalProperties": false,
			},
		},
		Strict: anthropic.Bool(true),
	}}
}

// offersAct reports whether a role may call one of the act tools this turn: it runs at creator, its
// own tools name the tool, run_host also needs the hub's host access, and run_desktop needs a
// shared desktop.
func (t *turn) offersAct(r *runRole, name string) bool {
	if r == nil || !isActTool(name) || r.runLevel != tools.LevelCreator || !slices.Contains(r.Tools, name) {
		return false
	}
	switch name {
	case toolRunHost:
		return t != nil && t.council != nil && t.council.snap != nil && t.council.snap.HostAccess
	case toolRunDesktop:
		return t != nil && t.desktopEnabled()
	}
	return true
}

// allActToolNames is every act tool in request order (ActToolNames plus shared-desktop run_desktop).
var allActToolNames = []string{toolRunTnctl, toolRunHost, toolRunDesktop}

// memberActs reports whether this turn offers a member at least one act tool: only then does its
// prompt say it may make the changes its task asks for.
func (t *turn) memberActs(r *runRole) bool {
	for _, name := range allActToolNames {
		if t.offersAct(r, name) {
			return true
		}
	}
	return false
}

// actToolParams are the act tools a role was offered, in allActToolNames' order.
func (t *turn) actToolParams(r *runRole) []anthropic.ToolUnionParam {
	var out []anthropic.ToolUnionParam
	for _, name := range allActToolNames {
		if !t.offersAct(r, name) {
			continue
		}
		switch name {
		case toolRunTnctl:
			out = append(out, runTnctlTool())
		case toolRunHost:
			out = append(out, runHostTool())
		case toolRunDesktop:
			out = append(out, runDesktopTool())
		}
	}
	return out
}

// localToolsFor is a role's own tools in the request order: desktop tools first (with the
// computer_toolset_20260801 entry before custom tools so the last tool carries the cache
// breakpoint), then act tools, then read_skill and read_result.
func (t *turn) localToolsFor(r *runRole) []anthropic.ToolUnionParam {
	ctx := context.Background()
	if t != nil && t.ctx != nil {
		ctx = t.ctx
	}
	out := t.desktopToolsFor(ctx, r)
	out = append(out, t.actToolParams(r)...)
	return append(out, localReadTools(r)...)
}

// actInput is one run_tnctl input.
type actInput struct {
	Args []string `json:"args"`
	Why  string   `json:"why"`
}

// parseRunTnctl validates a run_tnctl input: 1 to 64 arguments of 1 to 4096 bytes without a NUL, and
// a why of 1 to 500 bytes. The error is a short sentence for the model.
func parseRunTnctl(input json.RawMessage) (actInput, error) {
	var in actInput
	d := json.NewDecoder(bytes.NewReader(input))
	d.DisallowUnknownFields()
	if err := d.Decode(&in); err != nil {
		return in, errors.New(`give {"args": ["robot", "r1"], "why": "why the person asked"}`)
	}
	switch {
	case len(in.Args) < 1 || len(in.Args) > maxActArgs:
		return in, fmt.Errorf("args has %d items, and it takes 1 to %d", len(in.Args), maxActArgs)
	}
	for _, a := range in.Args {
		switch {
		case a == "":
			return in, errors.New("an arg is empty")
		case len(a) > maxActArgBytes:
			return in, fmt.Errorf("an arg is %d bytes, and one may be %d", len(a), maxActArgBytes)
		case strings.IndexByte(a, 0) >= 0:
			return in, errors.New("an arg has a NUL byte")
		}
	}
	if err := checkWhy(in.Why); err != nil {
		return in, err
	}
	return in, nil
}

// hostInput is one run_host input.
type hostInput struct {
	Command    string `json:"command"`
	Cwd        string `json:"cwd"`
	TimeoutSec int    `json:"timeoutSec"`
	Why        string `json:"why"`
}

// parseRunHost validates a run_host input: a command of 1 to 16384 bytes, an absolute cwd of at most
// 4096 bytes, a timeout of 1 to 600 s, and a why of 1 to 500 bytes.
func parseRunHost(input json.RawMessage) (hostInput, error) {
	var in hostInput
	d := json.NewDecoder(bytes.NewReader(input))
	d.DisallowUnknownFields()
	if err := d.Decode(&in); err != nil {
		return in, errors.New(`give {"command": "uptime", "why": "why the person asked"}`)
	}
	switch {
	case in.Command == "":
		return in, errors.New("command is empty")
	case len(in.Command) > maxActCommand:
		return in, fmt.Errorf("command is %d bytes, and it may be %d", len(in.Command), maxActCommand)
	case strings.IndexByte(in.Command, 0) >= 0:
		return in, errors.New("command has a NUL byte")
	case len(in.Cwd) > maxActCwd:
		return in, fmt.Errorf("cwd is %d bytes, and it may be %d", len(in.Cwd), maxActCwd)
	case in.Cwd != "" && !filepath.IsAbs(in.Cwd):
		return in, errors.New("cwd must be an absolute path")
	case in.Cwd != "" && strings.IndexByte(in.Cwd, 0) >= 0:
		return in, errors.New("cwd has a NUL byte")
	case in.TimeoutSec != 0 && (in.TimeoutSec < minActTimeout || in.TimeoutSec > maxActTimeout):
		return in, fmt.Errorf("timeoutSec is %d, and it is %d to %d", in.TimeoutSec, minActTimeout, maxActTimeout)
	}
	if err := checkWhy(in.Why); err != nil {
		return in, err
	}
	return in, nil
}

// checkWhy is the rule of an act call's why.
func checkWhy(why string) error {
	switch {
	case strings.TrimSpace(why) == "":
		return errors.New("why is empty: say why the person asked for this")
	case len(why) > maxActWhy:
		return fmt.Errorf("why is %d bytes, and it may be %d", len(why), maxActWhy)
	}
	return nil
}

// actError is an act call that did not run, as the model sees it.
func actError(msg string) tools.Result {
	return tools.Result{Text: msg, Digest: msg, IsError: true}
}

// unattendedTurn reports whether this turn is a routine's: nobody is in the chat to answer.
func (t *turn) unattendedTurn() bool { return t.council != nil && t.council.unattended() }

// actApprovalWait is how long a tnctl inside an act call may wait for a person's OK: the turn's
// remaining time less a minute, at most ten minutes, and nothing in an unattended turn, where
// nobody can answer.
func (t *turn) actApprovalWait() time.Duration {
	if t.unattendedTurn() {
		return 0
	}
	left := t.D.Sub(t.d.cfg.Now()) - actApprovalMargin
	if left > actApprovalCap {
		left = actApprovalCap
	}
	if left < 0 {
		left = 0
	}
	return left
}

// actWorkDir is the turn's work directory: the thread's verified directory under the Coder's work
// root via the shared coder.ThreadDir helper.
func (t *turn) actWorkDir() (string, error) {
	return coder.ThreadDir(t.d.cfg.WorkRoot, t.work.ThreadID)
}

// timeoutExit is the exit code of an act command the daemon stopped: 124, the code timeout(1) uses.
const timeoutExit = 124

// actExec runs the daemon's own binary for run_tnctl. A test replaces it: no test may run a real
// tnctl, which would talk to a real platform.
var actExec = execSelf

// actExe is the binary run_tnctl runs: the daemon's own. A test replaces it.
var actExe = os.Executable

// execSelf runs exe with args — no shell — in dir, with env, in its own process group. A timeout or
// the end of ctx stops the whole group: SIGTERM, then SIGKILL after grace. The combined output
// keeps its first actOutputLimit bytes; a longer one says so at its end.
func execSelf(ctx context.Context, exe string, args, env []string, dir string, timeout time.Duration) (exit int, output string, timedOut bool, err error) {
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	cmd.Env = env
	// A grandchild that holds the pipes past the exit must not hold Wait.
	cmd.WaitDelay = 2 * time.Second
	setActProcessGroup(cmd)
	buf := &headBuffer{max: actOutputLimit}
	cmd.Stdout, cmd.Stderr = buf, buf
	if err := cmd.Start(); err != nil {
		return 0, "", false, err
	}
	pgid := cmd.Process.Pid
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var waitErr error
	select {
	case waitErr = <-waited:
		// tnctl is gone, but a child it left behind could still hold the pipes, and rewrite its
		// report after the daemon read it: the group goes with it.
		_ = signalActGroup(pgid, actKillSignal)
	case <-timer.C:
		timedOut = true
		stopActGroup(pgid, waited)
		// tnctl may have gone on SIGTERM while a child that ignores it lives on: the whole group goes.
		_ = signalActGroup(pgid, actKillSignal)
	case <-ctx.Done():
		stopActGroup(pgid, waited)
		_ = signalActGroup(pgid, actKillSignal)
		return 0, "", false, ctx.Err()
	}
	out, dropped := buf.String(), buf.dropped
	if dropped > 0 {
		out += fmt.Sprintf("\n(the output was cut: %d more bytes)", dropped)
	}
	if timedOut {
		return timeoutExit, out, true, nil
	}
	if waitErr == nil {
		return 0, out, false, nil
	}
	var ee *exec.ExitError
	if errors.As(waitErr, &ee) {
		code := ee.ExitCode()
		if code < 0 {
			code = 128 // killed by a signal the shell did not report as a code
		}
		return code, out, false, nil
	}
	return 0, out, false, waitErr
}

// stopActGroup stops a command's process group: SIGTERM, then SIGKILL after the grace, and waits
// for the command to be reaped.
func stopActGroup(pgid int, waited <-chan error) {
	_ = signalActGroup(pgid, actGraceSignal)
	select {
	case <-waited:
	case <-time.After(actGrace):
		_ = signalActGroup(pgid, actKillSignal)
		<-waited
	}
}

// headBuffer keeps the first max bytes written to it, and counts the rest.
type headBuffer struct {
	buf     []byte
	max     int
	dropped int
}

func (b *headBuffer) Write(p []byte) (int, error) {
	if room := b.max - len(b.buf); room > 0 {
		if len(p) <= room {
			b.buf = append(b.buf, p...)
		} else {
			b.buf = append(b.buf, p[:room]...)
			b.dropped += len(p) - room
		}
	} else {
		b.dropped += len(p)
	}
	return len(p), nil
}

func (b *headBuffer) String() string { return string(b.buf) }

// runTnctl is the run_tnctl tool: one tnctl command as this bot, in the turn's work directory.
func (t *turn) runTnctl(r *runRole, input json.RawMessage) tools.Result {
	in, err := parseRunTnctl(input)
	if err != nil {
		return actError(err.Error())
	}
	path, err := t.resolveTnctl(in.Args)
	if err != nil {
		return actError("unknown tnctl command: " + err.Error())
	}
	if slices.Contains(refusedActCommands, path[0]) {
		return actError(`run_tnctl does not run "tnctl ` + path[0] + `": that manages this bot, and it is the person's step`)
	}
	plan := t.actTimePlanFor(in.Args)
	if plan.noTime {
		return actError("the turn has no time left for a command")
	}
	// In shared-desktop mode, /work is writable by uid 1000 (the desktop container) while council
	// runs as uid 1001 holding /run/teknoirbot/key. Commands that execute local code/plugins
	// (ansible, ansible-playbook, port-forward) MUST run inside the desktop container via the desk
	// agent with a short-lived relay task token (zero bot key), and all other run_tnctl commands
	// run with cwd in a council-private 0700 temp dir rather than /work.
	if t.d != nil && t.d.cfg.Desk != nil && isLocalCodeTnctlCommand(path) {
		return t.runTnctlViaDesk(r, in.Args, plan)
	}
	// The act report is tnctl's own: a fresh 0700 directory the daemon owns, gone again with this
	// call. PassthroughEnv drops a value the daemon inherited, so the one below is the only one.
	reportDir, err := os.MkdirTemp("", "tnctl-act-report-")
	if err != nil {
		return actError("the act report cannot be made: " + err.Error())
	}
	defer func() { _ = os.RemoveAll(reportDir) }()
	var dir string
	if t.d != nil && t.d.cfg.Desk != nil {
		dir = reportDir
	} else {
		dir, err = t.actWorkDir()
		if err != nil {
			if errors.Is(err, coder.ErrWorkdirConflict) {
				t.cancel(coder.ErrWorkdirConflict)
			}
			return actError(err.Error())
		}
	}
	exe, err := actExe()
	if err != nil {
		return actError("the council cannot find its own tnctl")
	}
	reportPath := filepath.Join(reportDir, "report.json")
	env := append(coder.PassthroughEnv(os.Environ()),
		"TEKNOIRBOT_TURN="+t.work.ID,
		"TEKNOIRBOT_CLAIM="+t.work.ClaimID,
		"TEKNOIRBOT_MEMBER="+r.wire,
		"TNCTL_APPROVAL_WAIT="+plan.wait.String(),
		"TNCTL_ACT_REPORT="+reportPath,
	)
	exit, out, timedOut, err := actExec(t.ctx, exe, in.Args, env, dir, plan.timeout)
	if err != nil {
		return actError("tnctl did not run: " + err.Error())
	}
	report, hasReport := readActReport(reportPath)
	verb, isDeviceCheck := actReportVerb(path)
	if t.d != nil && t.d.cfg.Desk != nil {
		out = redact.Text(out)
	}
	res := tools.Output("tnctl", out)
	res.ActRead = hasReport && isDeviceCheck && report.Verb == verb && actReportRead(report)
	lead := fmt.Sprintf("exit %d", exit)
	if timedOut {
		lead = fmt.Sprintf("exit %d (timed out)", exit)
	}
	switch exit {
	case 10:
		if t.unattendedTurn() {
			// Nobody is in the chat: the owner reads the approval in Notices, when they choose to.
			lead += "\nWaiting for the owner's OK: the owner decides in Notices, not in the chat."
		} else {
			lead += "\nWaiting for the person's OK: the person decides in the bot's chat."
		}
	case 11:
		lead += "\nThe person said no, or the approval expired."
	}
	res.Lead = lead
	res.Exit = &exit
	return res
}

// isLocalCodeTnctlCommand reports whether a resolved tnctl command executes arbitrary local code
// or plugins from the work directory (ansible, ansible-playbook, port-forward). In shared-desktop
// mode these run as uid 1000 via the desk agent + relay task token so uid-1001 council never loads
// untrusted code from /work while holding the bot key.
func isLocalCodeTnctlCommand(path []string) bool {
	if len(path) == 0 {
		return false
	}
	switch path[0] {
	case "ansible", "ansible-playbook", "port-forward":
		return true
	}
	return false
}

const (
	// defaultDeskTnctlBinary is the pinned tnctl executable inside the shared desktop container.
	// Using an absolute path ensures a user-installed binary on login PATH cannot hijack a turn.
	defaultDeskTnctlBinary = "/usr/local/bin/tnctl"
	// deskExecGrace is the daemon-side deadline buffer added on top of ExecRequest.TimeoutSec so
	// a hung desk agent cannot hold a tool call open until the turn deadline.
	deskExecGrace = 15 * time.Second
)

// runTnctlViaDesk runs a local-code tnctl command (ansible, ansible-playbook, port-forward) inside
// the desktop container as uid 1000 via the desk agent with a short-lived relay task token.
// TNCTL_ACT_REPORT is intentionally omitted here because reportDir is council-private (0700);
// leaving ActRead=false errs on the safe side so the Critic still inspects ansible/port-forward runs.
func (t *turn) runTnctlViaDesk(r *runRole, args []string, plan actTimePlan) tools.Result {
	relayURL := strings.TrimRight(strings.TrimSpace(t.d.cfg.RelayURL), "/")
	if t.d.cfg.RelayTokens == nil || relayURL == "" {
		return actError("shared desktop relay is not configured for local-code tnctl commands")
	}
	dir, err := t.actWorkDir()
	if err != nil {
		if errors.Is(err, coder.ErrWorkdirConflict) {
			t.cancel(coder.ErrWorkdirConflict)
		}
		return actError(err.Error())
	}
	tok, revoke, err := t.d.cfg.RelayTokens.Issue(relay.TaskGrant{
		Turn:     t.work.ID,
		Claim:    t.work.ClaimID,
		Member:   r.wire,
		Deadline: t.d.cfg.Now().Add(plan.timeout + time.Minute),
	})
	if err != nil {
		return actError("failed to issue relay task token for tnctl")
	}
	defer revoke()

	timeoutSec := int(plan.timeout.Seconds())
	if timeoutSec < 1 {
		timeoutSec = 1
	}
	req := desktop.ExecRequest{
		Argv: append([]string{defaultDeskTnctlBinary}, args...),
		Dir:  dir,
		Env: map[string]string{
			"TEKNOIRBOT_RELAY":      relayURL,
			"TEKNOIRBOT_TASK_TOKEN": tok,
			"TEKNOIRBOT_TURN":       t.work.ID,
			"TEKNOIRBOT_MEMBER":     r.wire,
			"TNCTL_APPROVAL_WAIT":   plan.wait.String(),
			"TNCTL_BOT_KEY_FILE":    "",
			"TEKNOIRBOT_API":        "",
			"TEKNOIRBOT_CLAIM":      "",
			"TNCTL_PROFILE":         "",
		},
		TimeoutSec:     timeoutSec,
		LoginEnv:       true,
		RespectPrivacy: false,
	}
	execCtx, cancelExec := context.WithTimeout(t.ctx, time.Duration(timeoutSec)*time.Second+deskExecGrace)
	defer cancelExec()

	buf := &headBuffer{max: actOutputLimit}
	exit, execErr := t.d.cfg.Desk.Exec(execCtx, req, func(ch desktop.ExecChunk) {
		if ch.Out != "" {
			_, _ = buf.Write([]byte(ch.Out))
		}
		if ch.Err != "" {
			_, _ = buf.Write([]byte(ch.Err))
		}
	})
	if execErr != nil && errors.Is(execCtx.Err(), context.DeadlineExceeded) && t.ctx.Err() == nil {
		exit = timeoutExit
		execErr = nil
	}
	if execErr != nil && exit == 1 && len(buf.buf) == 0 {
		return actError("tnctl did not run: " + redact.Text(execErr.Error()))
	}
	out := buf.String()
	if buf.dropped > 0 {
		out += fmt.Sprintf("\n(the output was cut: %d more bytes)", buf.dropped)
	}
	res := tools.Output("tnctl", redact.Text(out))
	lead := fmt.Sprintf("exit %d", exit)
	if exit == timeoutExit {
		lead = fmt.Sprintf("exit %d (timed out)", exit)
	}
	switch exit {
	case 10:
		if t.unattendedTurn() {
			lead += "\nWaiting for the owner's OK: the owner decides in Notices, not in the chat."
		} else {
			lead += "\nWaiting for the person's OK: the person decides in the bot's chat."
		}
	case 11:
		lead += "\nThe person said no, or the approval expired."
	}
	res.Lead = lead
	res.Exit = &exit
	return res
}

// runHost is the run_host tool: one shell command as root on this bot's own computer, through its
// host agent.
func (t *turn) runHost(r *runRole, input json.RawMessage) tools.Result {
	in, err := parseRunHost(input)
	if err != nil {
		return actError(err.Error())
	}
	// A command that waits for the person keeps waiting for as long as a platform write would: the
	// same request is asked again (the hub dedupes it, and allows it once approved) until the turn's
	// approval wait is over. Answering "waiting" at once would end the turn and expire the approval.
	req := hostagent.RunRequest{
		Turn:       t.work.ID,
		Claim:      t.work.ClaimID,
		Member:     r.wire,
		Command:    in.Command,
		Cwd:        in.Cwd,
		TimeoutSec: in.TimeoutSec,
	}
	client := t.d.hostClient()
	wait := t.actApprovalWait()
	deadline := t.d.cfg.Now().Add(wait)
	var res hostagent.RunResult
	for {
		var err error
		res, err = client.Run(t.ctx, req)
		if err != nil {
			if errors.Is(err, hostagent.ErrUnreachable) {
				return actError(hostagent.MsgNotReady)
			}
			return actError(err.Error())
		}
		if res.State != hostagent.StateWaiting || wait <= 0 || !t.d.cfg.Now().Before(deadline) {
			break
		}
	}
	switch res.State {
	case hostagent.StateDone:
		text := res.Output
		if res.Truncated {
			text += "\n(the host agent kept the last 64 KiB of the output)"
		}
		out := tools.Output("host", text)
		exit := res.Exit
		out.Lead = fmt.Sprintf("exit %d", exit)
		out.Exit = &exit
		return out
	case hostagent.StateWaiting:
		msg := "Waiting for the person's OK"
		summary := ""
		if res.Approval != nil {
			if res.Approval.ID != "" {
				msg += " (approval " + res.Approval.ID + ")"
			}
			summary = strings.TrimSpace(res.Approval.Summary)
		}
		if summary != "" {
			msg += ": " + summary
		}
		if t.unattendedTurn() {
			msg += ". The owner decides in Notices, not in the chat; call run_host again later to keep waiting."
		} else {
			msg += ". Call run_host again with the same command to keep waiting."
		}
		return tools.Result{Text: msg, Digest: msg}
	case hostagent.StateRefused:
		msg := strings.TrimSpace(res.Message)
		if msg == "" {
			msg = "the host agent refused this command (" + res.Code + ")"
		}
		return actError(msg)
	}
	msg := strings.TrimSpace(res.Message)
	if msg == "" {
		msg = "the host agent answered an unknown state (" + res.State + ")"
	}
	return actError(msg)
}

// hostClient is the daemon's host agent client: the configured one, with the bot's key from the
// daemon's key file when it has none of its own.
func (d *Daemon) hostClient() hostagent.Client {
	c := d.cfg.Host
	if c.Key == nil && d.cfg.KeyFile != "" {
		keyFile := d.cfg.KeyFile
		c.Key = func() (string, error) { return hostagent.KeyFromFile(keyFile) }
	}
	return c
}

// recordAct keeps one of the lead's act calls, for the Critic and for needCritique.
func (t *turn) recordAct(e evidence) {
	t.actMu.Lock()
	t.acts = append(t.acts, e)
	t.actMu.Unlock()
}

// actEvidence is a copy of the lead's act calls.
func (t *turn) actEvidence() []evidence {
	t.actMu.Lock()
	defer t.actMu.Unlock()
	return append([]evidence{}, t.acts...)
}

// actEvidenceCommand is the head of what an act call ran, for its evidence: the tnctl arguments or
// the host command, cut to actEvidenceHead bytes.
func actEvidenceCommand(name string, input json.RawMessage) string {
	switch name {
	case toolRunTnctl:
		var in actInput
		if json.Unmarshal(input, &in) != nil {
			return ""
		}
		return cutUTF8(strings.Join(in.Args, " "), actEvidenceHead, "")
	case toolRunHost:
		var in hostInput
		if json.Unmarshal(input, &in) != nil {
			return ""
		}
		return cutUTF8(in.Command, actEvidenceHead, "")
	case toolRunDesktop:
		var in desktopInput
		if json.Unmarshal(input, &in) != nil {
			return ""
		}
		return cutUTF8(redact.Text(in.Command), actEvidenceHead, "")
	}
	return ""
}
