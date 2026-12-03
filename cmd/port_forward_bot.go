package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/teknoir/cli/pkg/api"
	wgapi "github.com/teknoir/wg-tunnel/pkg/api"
	"github.com/teknoir/wg-tunnel/pkg/svc"
	"github.com/teknoir/wg-tunnel/pkg/wgclient"
)

// port-forward in bot mode: a bot reaches one published service of a device, either for one local
// command (which sees TNCTL_FORWARD_PORT and TNCTL_FORWARD_URL) or for a while. It never opens the
// legacy SSH tunnel and never forwards ssh. See stage3b-contracts.md 1.3 and 8.

const (
	// envForwardPort and envForwardURL tell the run-through command where the forward listens.
	envForwardPort = "TNCTL_FORWARD_PORT"
	envForwardURL  = "TNCTL_FORWARD_URL"

	// botForwardCheckSeconds is the check's time for the -- form: the command's own 2m cap.
	botForwardCheckSeconds = 120
)

// botForwardCommandCap is the longest a port-forward run-through command runs. A test shortens it.
var botForwardCommandCap = 2 * time.Minute

// botForwardTunnel opens a bot's tunnel to one service of a device; a test replaces it, so the
// relay is tested without a hub.
var botForwardTunnel = openBotForwardTunnel

// openBotForwardTunnel creates the hub session of a bot's forward: the ticket is minted for the
// grant, the device and the service on every create and renew (contract 5.2), and a bot never asks
// for a direct path (contract 5.1).
func openBotForwardTunnel(ctx context.Context, fl *api.Fleet, grant string, o wgForwardOptions) (forwardSession, error) {
	if err := o.validate(); err != nil {
		return nil, usageErr("%s", oneLine(err.Error()))
	}
	cred := newBotWGCredential(fl, grant, o.device, o.service)
	opts := wgclient.Options{
		HubURL:     o.hubURL,
		Kind:       wgapi.KindClient,
		Credential: cred.credential,
		ClientRequest: &wgapi.ClientSessionRequest{
			Namespace: o.namespace, Device: o.device, Service: o.service, Posture: wgPosture(),
		},
		TURNServerOverride: o.turnServer,
		P2P:                false,
	}
	if err := opts.Validate(); err != nil {
		return nil, usageErr("%s", oneLine(err.Error()))
	}
	cctx, cancel := context.WithTimeout(ctx, wgCreateTimeout)
	defer cancel()
	sess, err := createWGClient(cctx, opts, true)
	if err != nil {
		return nil, botWGStatusError(err, cred)
	}
	return sess, nil
}

// botForwardOptions are one bot port-forward run.
type botForwardOptions struct {
	domain, namespace, device, service string
	// duration is the --for run's length; command is the -- form's argv (nil for --for).
	duration time.Duration
	command  []string

	stdin          io.Reader
	stdout, stderr io.Writer

	// dial opens the tunnel; listening, when set, is told the local port once it is bound.
	dial      func(ctx context.Context) (forwardSession, error)
	listening func(port int)
}

// runBotForward serves the forward until the command ends (-- <cmd>) or the duration runs out
// (--for). It never sees the grant: the dialer carries it.
func runBotForward(ctx context.Context, o botForwardOptions) error {
	sess, err := o.dial(ctx)
	if err != nil {
		return err
	}
	if c, ok := sess.(io.Closer); ok {
		defer func() { _ = c.Close() }()
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", "0"))
	if err != nil {
		return newErr(codeError, "cannot listen on 127.0.0.1: %s", oneLine(err.Error()))
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if o.listening != nil {
		o.listening(port)
	}
	fctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- serveForward(fctx, sess, ln, o.service, &wgForwardOptions{
			domain: o.domain, namespace: o.namespace, device: o.device, service: o.service,
		}, o.stderr)
	}()

	if o.command == nil {
		_, _ = fmt.Fprintln(o.stdout, forwardURL(port))
		timer := time.NewTimer(o.duration)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
		case ferr := <-done:
			return botForwardEnded(ferr, o)
		}
		// --for running out, and a signal that cancels ctx, both end the forward at exit 0: nothing
		// ran whose own status the answer would be, and the tunnel is closed either way.
		cancel()
		<-done
		return nil
	}
	return runForwardCommand(ctx, fctx, cancel, done, port, o)
}

// botForwardGrace is how long the run-through command's group has to end after tnctl forwards a
// signal to it, before the group is killed.
var botForwardGrace = 5 * time.Second

// runForwardCommand runs the run-through command with the forward up, stops the forward when the
// command exits, and answers with the command's exit code.
func runForwardCommand(ctx context.Context, fctx context.Context, cancelForward context.CancelFunc, done chan error, port int, o botForwardOptions) error {
	defer func() { cancelForward(); <-done }()
	runCtx, cancelRun := context.WithTimeout(fctx, botForwardCommandCap)
	defer cancelRun()
	c := exec.Command(o.command[0], o.command[1:]...)
	c.Env = botForwardEnv(port)
	c.Stdin, c.Stdout, c.Stderr = o.stdin, o.stdout, o.stderr
	// The command gets a process group of its own, so every path below ends the whole group: a shell
	// that leaves a background child must not outlive the forward.
	setProcessGroup(c)
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	if err := c.Start(); err != nil {
		return newErr(codeError, "cannot run %s: %s", o.command[0], oneLine(err.Error()))
	}
	pid := c.Process.Pid
	defer killProcessGroup(pid)
	waited := make(chan error, 1)
	go func() { waited <- c.Wait() }()

	signalled := false
	var err error
	select {
	case err = <-waited:
	case sig := <-sigs:
		// A signal to tnctl goes to the command's whole group, which gets botForwardGrace to end;
		// then the group is killed.
		signalled = true
		signalProcessGroup(pid, sig)
		err = waitForwardGrace(waited, pid)
	case <-runCtx.Done():
		if ctx.Err() != nil {
			// tnctl itself was stopped: the command's group gets the signal and the same grace, and
			// the command's own status is not the answer.
			signalled = true
			signalProcessGroup(pid, syscall.SIGTERM)
			err = waitForwardGrace(waited, pid)
			break
		}
		// The 2m cap: the group is killed, and the cap's own text is the answer.
		killProcessGroup(pid)
		err = <-waited
	}
	if signalled {
		return interrupted()
	}
	if runCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		return newErr(codeError, "the command did not finish within %s", botForwardCommandCap)
	}
	var ee *exec.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &ee):
		return &exitError{code: ee.ExitCode()}
	}
	return newErr(codeError, "cannot run %s: %s", o.command[0], oneLine(err.Error()))
}

// waitForwardGrace waits for the command's group to end after a forwarded signal, and kills the
// group once botForwardGrace is over.
func waitForwardGrace(waited <-chan error, pid int) error {
	timer := time.NewTimer(botForwardGrace)
	defer timer.Stop()
	select {
	case err := <-waited:
		return err
	case <-timer.C:
		killProcessGroup(pid)
		return <-waited
	}
}

// botForwardEnded maps a forward that ended on its own: a refusal first, then the transport.
func botForwardEnded(err error, o botForwardOptions) error {
	if err == nil {
		return nil
	}
	if st, code, msg, ok := refusalOf(err); ok {
		return deviceRefusal(st, code, msg, o.namespace, o.device)
	}
	po := wgProxyOptions{domain: o.domain, namespace: o.namespace, device: o.device}
	return newErr(codeError, "the device tunnel ended: %s", describeWGError(err, &po))
}

// forwardURL is the URL printed for --for and put in TNCTL_FORWARD_URL.
func forwardURL(port int) string { return "http://127.0.0.1:" + strconv.Itoa(port) }

// botForwardEnv is the environment of the run-through command: the forward's port and URL are
// added, and the device grant and the act report are taken out, so the command can never reach the
// device itself or write the report (contract 8).
func botForwardEnv(port int) []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k == envBotDeviceGrant || k == envActReport {
			continue
		}
		env = append(env, kv)
	}
	return append(env, envForwardPort+"="+strconv.Itoa(port), envForwardURL+"="+forwardURL(port))
}

// botForwardRequest is the check one bot port-forward asks (contract 1.3): no root, no command, the
// service, and the local command for the -- form.
func botForwardRequest(dev, service string, command []string, forDur time.Duration) api.DeviceCheckRequest {
	seconds := botForwardCheckSeconds
	if forDur != 0 {
		seconds = deviceSeconds(forDur)
	}
	req := newDeviceCheckRequest("port-forward", []string{dev}, false, "", seconds)
	req.Service = service
	if len(command) > 0 {
		req.LocalCommand = shJoin(command)
	}
	return req
}

// runBotPortForwardCmd is `tnctl port-forward` in bot mode.
func runBotPortForwardCmd(cmd *cobra.Command, args []string, deviceFlag string, forDur time.Duration) error {
	dash := cmd.ArgsLenAtDash()
	dev, service := "", ""
	var command []string
	if dash >= 0 {
		switch dash {
		case 2:
			dev, service = args[0], args[1]
		case 1:
			service, dev = args[0], deviceFlag
		default:
			return usageErr("port-forward takes one device and one service before --")
		}
		command = args[dash:]
		if len(command) == 0 {
			return usageErr("no command after --")
		}
		if forDur != 0 {
			return usageErr("use either -- <command> or --for, not both")
		}
	} else {
		switch len(args) {
		case 2:
			dev, service = args[0], args[1]
		case 1:
			service, dev = args[0], deviceFlag
		default:
			return usageErr("port-forward takes one device and one service")
		}
		if forDur == 0 {
			return usageErr("a bot forwards with -- <command>, or for a while with --for 5m")
		}
		if forDur < time.Second || forDur > 10*time.Minute {
			return usageErr("--for must be 1s to 10m in bot mode")
		}
	}
	if dev == "" {
		return usageErr("which device? tnctl port-forward <device> <service> -- <command>")
	}
	if cmd.Flags().Changed("to") || strings.Contains(service, ":") {
		return usageErr("a bot forwards over WireGuard only: --to and the legacy local-port:host:port form are not available")
	}
	if service == wgapi.ServiceSSHID || service == "22" {
		return usageErr("a bot reaches ssh through tnctl exec")
	}
	if !svc.ValidID(service) {
		return usageErr("%q is not a service ID (lowercase letters, digits and '-'); list them with the person's tnctl port-forward %s", service, dev)
	}
	if cmd.Flags().Changed("port") {
		return usageErr("a bot's forward listens on a free local port (TNCTL_FORWARD_PORT), not --port")
	}
	if err := deviceOutsideTurn(); err != nil {
		return err
	}
	sweepBotTmpDirs()
	if err := validateWGTarget(botNamespace(), dev, 22); err != nil {
		return usageErr("%v", err)
	}
	fl, domain, ns, err := defaultEnv.targetClient()
	if err != nil {
		return err
	}
	req := botForwardRequest(dev, service, command, forDur)
	ctx, stop := signalContext(cmd.Context())
	defer stop()
	hub, turn := hubSettings("", "", domain)
	wgOpts := wgForwardOptions{
		domain: domain, namespace: ns, device: dev, service: service,
		hubURL: hub, turnServer: turn, p2p: false,
	}
	return runDeviceChecked(ctx, fl, req, func(grant string) error {
		return runBotForward(ctx, botForwardOptions{
			domain: domain, namespace: ns, device: dev, service: service,
			duration: forDur, command: command,
			stdin: cmd.InOrStdin(), stdout: cmd.OutOrStdout(), stderr: cmd.ErrOrStderr(),
			dial: func(ctx context.Context) (forwardSession, error) {
				return botForwardTunnel(ctx, fl, grant, wgOpts)
			},
		})
	}, nil)
}
