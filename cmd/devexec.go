package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/teknoir/cli/pkg/api"
	"github.com/teknoir/cli/pkg/config"
)

// execResult is the outcome of a command run on a device.
type execResult struct {
	Stdout string
	Stderr string
	// Code is the exit status of the remote command.
	Code int
}

// deviceExec runs commands on a device over its WireGuard SSH tunnel. The real one is wgExec;
// tests use a fake.
type deviceExec interface {
	// Run runs a shell command line and captures its output. A non-zero exit status of the
	// command is a result, not an error; an error means the device could not be reached.
	Run(ctx context.Context, cmdline string) (execResult, error)
	// Stream runs a shell command line with the given streams and returns its exit status.
	Stream(ctx context.Context, cmdline string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
	// RunRoot is Run for a sh script that runs as root: through sudo, with the platform's password
	// for the login user only when sudo asks for one (see devexec_root.go). The login user not
	// getting root is a *rootError, and it is final: the session does not try again.
	RunRoot(ctx context.Context, script string) (execResult, error)
	// StreamRoot is Stream for a sh script that runs as root. stdin is what the script reads.
	// Unlike Stream it knows whether the script started: an ssh that ends with 255 before that is
	// an error ("cannot reach ..."), as for RunRoot, and never a *rootError.
	StreamRoot(ctx context.Context, script string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
	Close()
}

// signalContext returns a context that ends on SIGINT, SIGTERM or SIGHUP. Commands that put the
// device login key in a temporary directory use it while they connect and poll, so that a
// terminated tnctl returns through its deferred cleanup instead of leaving the key behind.
func signalContext(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
}

// sshConnectFailed is the exit status ssh itself uses when it cannot connect.
const sshConnectFailed = 255

// shq quotes s for a POSIX shell.
func shq(s string) string {
	if s != "" && shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shJoin quotes each word and joins them: an argv as a shell command line.
func shJoin(words []string) string {
	q := make([]string, len(words))
	for i, w := range words {
		q[i] = shq(w)
	}
	return strings.Join(q, " ")
}

// buildSSHExecArgs turns the base ssh arguments (ending in user@device, see buildSSHArgs)
// into those of a non-interactive command: no tty, never a password prompt and, when
// controlPath is set, one multiplexed connection shared by all polls of a --wait.
func buildSSHExecArgs(base []string, controlPath, remote string) []string {
	dest := base[len(base)-1]
	args := append([]string{}, base[:len(base)-1]...)
	args = append(args, "-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=60")
	if controlPath != "" {
		args = append(args, "-o", "ControlMaster=auto", "-o", "ControlPersist=60", "-o", "ControlPath="+controlPath)
	}
	return append(args, dest, remote)
}

// wgExec is deviceExec over `ssh` with the WireGuard ProxyCommand.
type wgExec struct {
	sess        *wgSSHSession
	controlPath string
	// bot, when set, is the bot's remote-signing agent and side channels. A bot has no ControlMaster
	// (a --wait poll reconnects), and its grant travels only in ssh's environment.
	bot *botSSH

	// rootErr is the first failure to become root. It stays: see rootError. rootAsks: sudo on
	// this device asked for a password, so root commands carry it from then on (asRoot).
	rootMu   sync.Mutex
	rootErr  *rootError
	rootAsks bool
	// rootTurn lets one root command at a time ask sudo, until its script has started.
	rootTurn sync.Mutex
}

// newWGExec opens the WireGuard SSH channel to a device. It needs an active WireGuard
// tunnel: the legacy SSH tunnel is not supported for exec. The fleet client is the one every
// command uses (defaultEnv.fleet), so no code path here builds a human fleet of its own.
func newWGExec(ctx context.Context, domain, ns, deviceName string) (deviceExec, error) {
	fl, _, _, err := defaultEnv.fleet()
	if err != nil {
		return nil, err
	}
	return newWGExecWith(ctx, fl, domain, ns, deviceName)
}

// newWGExecWith is newWGExec with the fleet client given. It asks the platform for the device
// first (no secrets) and for its login only when the device can be reached.
func newWGExecWith(ctx context.Context, fl *api.Fleet, domain, ns, deviceName string) (deviceExec, error) {
	dev, err := fl.Device(ctx, deviceName)
	if err != nil {
		return nil, classify(err)
	}
	kind, err := selectTunnel(dev, deviceName, false, os.Stderr)
	if err != nil {
		return nil, err
	}
	if kind != tunnelWireGuard {
		return nil, fmt.Errorf("%s has no active WireGuard tunnel; running commands on a device needs it (see: tnctl wg status %s)", deviceName, deviceName)
	}
	login, err := loadLogin(ctx, fl, deviceName)
	if err != nil {
		return nil, err
	}
	sess, err := openWGSSH(domain, ns, deviceName, login)
	if err != nil {
		return nil, err
	}
	return &wgExec{sess: sess, controlPath: filepath.Join(sess.tmpDir, "cm")}, nil
}

// newBotWGExec opens the bot's device shell: the login comes from the platform for a device grant,
// and the session signs through it. No tunnel is opened here; wg-proxy does that as ssh's
// ProxyCommand, with the grant from ssh's environment.
func newBotWGExec(ctx context.Context, fl *api.Fleet, grant, domain, ns, deviceName string) (deviceExec, error) {
	login, err := botLoginFor(ctx, fl, grant, deviceName)
	if err != nil {
		// The login route's own answer: a 400 is tnctl's mistake, a 403 its code's text.
		return nil, deviceGrantError(err, ns, deviceName)
	}
	sess, bot, err := openBotWGSSH(domain, ns, deviceName, login, fl, grant)
	if err != nil {
		return nil, classify(err)
	}
	return &wgExec{sess: sess, bot: bot}, nil
}

func (w *wgExec) command(ctx context.Context, cmdline string, multiplex bool) *exec.Cmd {
	if w.bot != nil {
		// What an earlier run's wg-proxy or agent left must not answer for this one (contract 5.4).
		w.bot.forgetSideChannels()
	}
	cp := ""
	if multiplex {
		cp = w.controlPath
	}
	args := buildSSHExecArgs(w.sess.baseArgs, cp, cmdline)
	if config.Debug {
		fmt.Fprintf(os.Stderr, "DEBUG: Executing command: ssh %v\n", args)
	}
	if w.bot != nil {
		return botSSHCommand(ctx, args, w.bot.grant)
	}
	cmd := exec.CommandContext(ctx, "ssh", args...)
	// A person's ssh runs tnctl wg-proxy as its ProxyCommand too, and the child holds ssh's stderr
	// pipe: Wait must not wait for the proxy after ssh is gone (see sshWaitDelay).
	cmd.WaitDelay = sshWaitDelay
	return cmd
}

func (w *wgExec) Run(ctx context.Context, cmdline string) (execResult, error) {
	return w.capture(ctx, w.command(ctx, cmdline, true))
}

// capture runs cmd and collects its output and exit status.
func (w *wgExec) capture(ctx context.Context, cmd *exec.Cmd) (execResult, error) {
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := execResult{Stdout: out.String(), Stderr: errb.String()}
	var ee *exec.ExitError
	switch {
	case err == nil:
		return res, nil
	case ctx.Err() != nil:
		return res, ctx.Err()
	case errors.As(err, &ee):
		res.Code = ee.ExitCode()
		if res.Code == sshConnectFailed {
			// A bot's wg-proxy or agent says why in the side channel; otherwise ssh's own words.
			if berr := sshFailedBot(w); berr != nil {
				return res, berr
			}
			return res, fmt.Errorf("cannot reach %s over WireGuard: %s", w.sess.device, firstNonEmptyLine(res.Stderr))
		}
		return res, nil
	}
	return res, err
}

func (w *wgExec) Stream(ctx context.Context, cmdline string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	cmd := w.command(ctx, cmdline, false)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	err := runWithSignalForwarding(cmd)
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &ee):
		return ee.ExitCode(), nil
	}
	return 0, err
}

// Close stops the multiplexed ssh master (so it does not outlive tnctl) and removes the key. A bot
// has no master: it stops its agent and removes the public key and known_hosts.
func (w *wgExec) Close() {
	if w.controlPath != "" {
		if _, err := os.Stat(w.controlPath); err == nil {
			dest := w.sess.baseArgs[len(w.sess.baseArgs)-1]
			args := append([]string{}, w.sess.baseArgs[:len(w.sess.baseArgs)-1]...)
			args = append(args, "-o", "ControlPath="+w.controlPath, "-O", "exit", dest)
			// -F none: the cleanup is tnctl's own, and no config file may add to it.
			_ = exec.Command("ssh", append([]string{"-F", "none"}, args...)...).Run()
		}
	}
	if w.bot != nil {
		w.bot.Close()
	}
	w.sess.Close()
}

func firstNonEmptyLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return l
		}
	}
	return "ssh failed"
}
