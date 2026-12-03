package cmd

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"
)

func newExecCmd(e *cliEnv) *cobra.Command {
	var timeout time.Duration
	var asRoot bool
	c := &cobra.Command{
		SilenceUsage: true,
		Use:          "exec [--root] <device> -- <command...>",
		Short:        "Run a command on a device over its WireGuard tunnel and pass its exit code through",
		Long: `Run one command on a device (the robot's server computer) over its WireGuard tunnel and print
its output. Not interactive: no terminal, ssh BatchMode, so it never waits for a password. The exit
status of the command is the exit status of tnctl, whatever it is (so 3 to 9 can be the command's
own, not tnctl's). tnctl exits 1 when the device cannot be reached, also when ssh reports it with
255, and 3 when the robot or device is unknown.

The command goes after -- . Several words are passed as separate arguments (quoted for you);
one word is a shell command line, so pipes and && work:
  tnctl exec vision-station-01 -- uname -a
  tnctl exec vision-station-01 -- 'df -h / | tail -1'

The command runs as the device's login user. --root runs it as root (with sh, through sudo); the
robot's k3s needs that: 'tnctl exec --root <device> -- k3s kubectl ...'. On most devices sudo asks
for the login user's password. With --root tnctl answers with the password the platform holds for
the login, on stdin of the ssh session only (never in a command line, the environment or a log),
and sends it once: a password that sudo does not accept ends the command. A device whose login has
passwordless sudo is not sent a password to check. Without --root there is no terminal for sudo to
ask on, so 'tnctl exec <device> -- sudo ...' only works where sudo needs no password.

In a TeknoirBot at Act as me, exec works only inside a council turn. tnctl asks the platform for the
device first (a read runs at once, a dangerous command waits for the bot's creator to approve it in
the chat), and runs it with the device's login key only on the platform: no private key reaches the
bot's computer. --timeout there defaults to 2m and is at most 10m (1s to 10m). The exit codes 2 (outside a
turn), 6 (refused), 8 (already running), 9 (too many), 10 (waiting: run the same command again) and
11 (declined) are tnctl's, so a command of the device that exits with one of them is exit 1 with "the
command itself exited N".`,
		Example: `  tnctl exec vision-station-01 -- uname -a
  tnctl exec --root vision-station-01 -- k3s kubectl -n kube-system get helmcharts
  tnctl exec --root vision-station-01 -- 'journalctl -u k3s -n 20 --no-pager'
  tnctl exec --root vision-station-01 -- k3s kubectl apply -f - < manifest.yaml
  tnctl --device vision-station-01 exec -- hostname`,
		DisableFlagsInUseLine: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			dash := cmd.ArgsLenAtDash()
			if dash < 0 {
				return usageErr("put -- before the command, for example: tnctl exec vision-station-01 -- uname -a")
			}
			dev, command := "", args[dash:]
			switch dash {
			case 1:
				dev = args[0]
			case 0:
				dev = device // --device / TNCTL_DEVICE
			default:
				return usageErr("exec takes one device before --")
			}
			if dev == "" {
				return usageErr("which device? tnctl exec <device> -- <command...>")
			}
			if len(command) == 0 {
				return usageErr("no command after --")
			}
			line := command[0]
			if len(command) > 1 {
				line = shJoin(command)
			}
			cmd.SilenceUsage = true
			botOn, _, _, _ := botEnabled()
			if botOn {
				// A device command runs only inside a council turn, and only there may it ask for a
				// device grant: refused before any call.
				if err := deviceOutsideTurn(); err != nil {
					return err
				}
				sweepBotTmpDirs()
				if !cmd.Flags().Changed("timeout") {
					timeout = 2 * time.Minute // a bot's default; it may ask for up to 10m
				}
				if timeout <= 0 || timeout > 10*time.Minute {
					return usageErr("--timeout must be 1s to 10m in bot mode")
				}
			}
			fl, domain, ns, err := e.targetClient()
			if err != nil {
				return err
			}
			// The command's own context carries no timeout: --timeout bounds the command, never the
			// device check or the wait for a person's approval (contract 1.7).
			ctx := cmd.Context()
			// Connecting writes the device key to a temporary directory: a signal must not skip the cleanup.
			// Once the command runs, Stream forwards the signals to it instead.
			sctx, stop := signalContext(ctx)
			defer stop()
			// A robot name and a device name both work: the platform says which device it is.
			view, _, err := fl.ConfigTarget(sctx, dev)
			if err != nil {
				return classify(err)
			}
			if view.Target.Device != "" {
				dev = view.Target.Device
			}
			// streamTo runs the command under base. base is not sctx: a signal reaches ssh through
			// runForwarding (which forwards it to the child); cancelling the command's context would
			// kill ssh outright instead. sctx stays for the check, the target lookup and the
			// approval wait.
			streamTo := func(base context.Context, stdout, stderr io.Writer) error {
				runCtx := base
				if timeout > 0 {
					var cancel context.CancelFunc
					runCtx, cancel = context.WithTimeout(base, timeout)
					defer cancel()
				}
				ex, err := e.newExec(runCtx, domain, ns, dev)
				if err != nil {
					return classify(err)
				}
				defer ex.Close()
				run := ex.Stream
				if asRoot {
					run = ex.StreamRoot
				}
				code, err := run(runCtx, line, cmd.InOrStdin(), stdout, stderr)
				if deadlineExceeded(runCtx, sctx) {
					// A killed ssh says nothing: the run was ended by --timeout, whatever its status.
					return timedOut(timeout)
				}
				if runCtx.Err() != nil || (err != nil && sctx.Err() != nil) {
					// The command's own context was cancelled (the daemon ended the turn), or a signal
					// reached tnctl and ssh died without an answer: exit 130 "interrupted", never the
					// killed ssh's -1 or its side channel (contract 1.6). A signalled ssh that still
					// answered keeps its own status.
					return interrupted()
				}
				if err != nil {
					return classify(fmt.Errorf("cannot run the command on %s: %w", dev, err))
				}
				if code == sshConnectFailed {
					// The tunnel or the signer may have said why: the status file, then the agent.
					if berr := sshFailedBot(ex); berr != nil {
						return berr
					}
					return newErr(codeError, "ssh could not reach %s over WireGuard, or the command itself exited 255 (see: tnctl wg status %s)", dev, dev)
				}
				if code != 0 {
					return &exitError{code: code}
				}
				return nil
			}
			if botOn {
				req := newDeviceCheckRequest("exec", []string{dev}, asRoot, line, deviceSeconds(timeout))
				tail := &tailWriter{}
				out := io.MultiWriter(cmd.OutOrStdout(), tail)
				errOut := io.MultiWriter(cmd.ErrOrStderr(), tail)
				return runDeviceChecked(sctx, fl, req, func(grant string) error {
					// The grant is in the context only: newDeviceExec reads it there, never argv.
					return streamTo(withDeviceGrant(ctx, grant), out, errOut)
				}, tail)
			}
			return streamTo(ctx, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	c.Flags().DurationVar(&timeout, "timeout", 0, "stop the command after this long (exit code 4); 0 means no limit")
	c.Flags().BoolVar(&asRoot, "root", false, "run the command as root (sudo, with the platform's password for the device login when sudo asks for one)")
	return c
}

func init() { rootCmd.AddCommand(newExecCmd(defaultEnv)) }
