package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/teknoir/cli/pkg/api"
	"github.com/teknoir/cli/pkg/hostagent"
)

// newHostCmd is "tnctl host": a bot's own commands for the computer it runs on. It runs only inside
// a TeknoirBot.
func newHostCmd(e *cliEnv) *cobra.Command {
	c := &cobra.Command{
		Use:          "host",
		Short:        "Run a command on the bot's own computer (inside a TeknoirBot only)",
		SilenceUsage: true,
		Long: `Run a command on the bot's own computer.

A TeknoirBot's computer has a host agent: a small server that runs one shell command at a time as
root on the bot's VM, and obeys only the platform's answer for every command. "tnctl host run" asks
it to run a command inside a council turn.

  tnctl host run [--timeout 2m] [--cwd /root] -- <command…>

The words after -- are one shell command: one word is sent as it is (so a pipe or a redirect works
inside it), and several words are each quoted before they are joined, so a path with a space stays
one word. For pipes, redirects or && pass one quoted string.

The command's exit code is tnctl's, except that its own 6, 8, 9, 10 and 11 become 1: those always
mean tnctl's own answers (a refusal, a conflict, too many requests, or an approval), never the
command's. A risky command waits for the bot's creator to approve it in the chat: tnctl keeps asking
again for up to $TNCTL_APPROVAL_WAIT (100s by default, 0 for one ask), and exits 10 while it still
waits. Running the same "tnctl host run" again later continues the wait, or runs the command once the
person approved it.`,
		Example: `  tnctl host run -- systemctl status k3s
  tnctl host run --timeout 5m --cwd /root -- make build
  tnctl host run -- 'apt-get update && apt-get install -y jq'`,
		RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}
	c.AddCommand(newHostRunCmd(e))
	return c
}

// hostRunOutsideTurn is the refusal of "tnctl host run" outside a council turn.
func hostRunOutsideTurn() error {
	return usageErr("tnctl host run works only inside a council turn")
}

// newHostRunCmd is "tnctl host run -- <command…>".
func newHostRunCmd(e *cliEnv) *cobra.Command {
	var timeout time.Duration
	var cwd string
	c := &cobra.Command{
		Use:          "run [--timeout 2m] [--cwd /root] -- <command…>",
		Short:        "Run one shell command as root on the bot's computer",
		SilenceUsage: true,
		Args:         cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			on, _, _, keyFile, err := botMode()
			if err != nil {
				return err
			}
			if !on {
				return errHostRunOutsideBot()
			}
			turn := strings.TrimSpace(os.Getenv("TEKNOIRBOT_TURN"))
			claim := strings.TrimSpace(os.Getenv("TEKNOIRBOT_CLAIM"))
			if keyFile == "" {
				// Relay mode: a task token is required; the relay overwrites turn, claim, and member.
				if _, _, _, taskToken := relayEnabled(); taskToken == "" {
					return hostRunOutsideTurn()
				}
			} else if turn == "" || claim == "" {
				return hostRunOutsideTurn()
			}
			if timeout < time.Second || timeout > 10*time.Minute {
				return usageErr("--timeout must be 1s to 10m")
			}
			if len(args) == 0 {
				return usageErr(`host run needs a command after --, for example: tnctl host run -- uptime`)
			}
			command := shellCommand(args)
			req := hostagent.RunRequest{
				Turn:    turn,
				Claim:   claim,
				Member:  strings.TrimSpace(os.Getenv("TEKNOIRBOT_MEMBER")),
				Command: command,
			}
			if cmd.Flags().Changed("cwd") {
				req.Cwd = cwd
			}
			// Seconds, rounded up: the agent takes whole seconds, 1 to 600.
			secs := int((timeout + time.Second - 1) / time.Second)
			if secs > hostagent.MaxTimeoutSec {
				secs = hostagent.MaxTimeoutSec
			}
			if secs != hostagent.DefaultTimeoutSec {
				req.TimeoutSec = secs
			}
			return runHostRepeating(cmd, e, req)
		},
	}
	c.Flags().DurationVar(&timeout, "timeout", 2*time.Minute, "how long the command may run (at most 10m)")
	c.Flags().StringVar(&cwd, "cwd", hostagent.DefaultCwd, "the command's working directory")
	return c
}

// runHostRepeating asks the agent for the command for as long as it answers that a person's OK is
// still awaited and $TNCTL_APPROVAL_WAIT (counted from the start of this process) allows. Each ask
// is identical — same command, cwd, turn, claim and member — so the agent and the hub treat it as
// the same request: the person's answer, not a new approval. A wait of 0 asks once.
func runHostRepeating(cmd *cobra.Command, e *cliEnv, req hostagent.RunRequest) error {
	wait := api.ApprovalWait()
	deadline := api.ApprovalDeadline(wait)
	for {
		res, err := e.runHost(cmd.Context(), req)
		if err != nil {
			return err
		}
		if res.State != hostagent.StateWaiting || wait <= 0 || !time.Now().Before(deadline) {
			return answerHostRun(cmd, res)
		}
	}
}

// runHost calls the bot's host agent, or the fake a test set.
func (e *cliEnv) runHost(ctx context.Context, req hostagent.RunRequest) (hostagent.RunResult, error) {
	if e != nil && e.hostRun != nil {
		return e.hostRun(ctx, req)
	}
	var client hostagent.Client
	if on, relayBase, _, taskToken := relayEnabled(); on {
		if !api.RelayAllowed(relayBase) {
			return hostagent.RunResult{}, api.ErrRelayInsecure
		}
		client = hostagent.Client{
			BaseURL: relayBase,
			RunPath: "/v1/host/run",
			Key:     func() (string, error) { return taskToken, nil },
		}
	} else {
		client = hostagent.Client{Key: func() (string, error) {
			_, _, _, keyFile, err := botMode()
			if err != nil {
				return "", err
			}
			return hostagent.KeyFromFile(keyFile)
		}}
	}
	res, err := client.Run(ctx, req)
	if err != nil {
		if errors.Is(err, hostagent.ErrUnreachable) {
			// The bot's computer has no host agent yet: not a usage error, and nothing ran.
			return hostagent.RunResult{}, newErr(codeError, "%s", hostagent.MsgNotReady)
		}
		return hostagent.RunResult{}, classify(err)
	}
	return res, nil
}

// answerHostRun prints what the agent answered and ends with the exit code it carries.
func answerHostRun(cmd *cobra.Command, res hostagent.RunResult) error {
	out := cmd.OutOrStdout()
	switch res.State {
	case hostagent.StateDone:
		if res.Output != "" {
			if _, err := fmt.Fprint(out, res.Output); err != nil {
				return err
			}
			if !strings.HasSuffix(res.Output, "\n") {
				_, _ = fmt.Fprintln(out)
			}
		}
		if hostReservedExit(res.Exit) {
			// tnctl's own codes always mean that answer, never the command's: the note says so.
			return newErr(codeError, "the command itself exited %d", res.Exit)
		}
		if res.Exit != 0 {
			return &exitError{code: res.Exit}
		}
		return nil
	case hostagent.StateWaiting:
		switch {
		case res.Approval == nil:
			return newErr(codeWaiting, `Waiting for the person's OK. Run the same "tnctl host run" again to keep waiting.`)
		case res.Approval.Live:
			return newErr(codeWaiting, `Waiting for the person's OK (approval %s): %s. Run the same "tnctl host run" again to keep waiting.`,
				res.Approval.ID, approvalSummary(res.Approval.Summary))
		default:
			return newErr(codeWaiting, `Asked for the person's OK (approval %s): %s. Run the same "tnctl host run" again to keep waiting.`,
				res.Approval.ID, approvalSummary(res.Approval.Summary))
		}
	case hostagent.StateRefused:
		if res.Code == hostagent.CodeDeclined {
			return newErr(codeDeclined, "%s", approvalSummary(res.Message))
		}
		msg := res.Message
		if msg == "" {
			msg = "the platform refused the command (" + orDash(res.Code) + ")"
		}
		return newErr(hostRefusalCode(res.Code), "%s", msg)
	}
	return newErr(codeError, "unexpected answer from the host agent: %q", res.State)
}

// hostReservedExit reports whether a host command's own exit code is one tnctl uses for its own
// answers: 6, 8, 9, 10 and 11 always mean a refusal, a conflict, too many requests or an approval.
func hostReservedExit(n int) bool {
	switch n {
	case codeAuth, codeConflict, codeRateLimit, codeWaiting, codeDeclined:
		return true
	}
	return false
}

// hostRefusalCode is the exit code of a refusal the host agent answered: the key and the bot's own
// limits are 6, a recent no is 11, busy and an approval already running are 8, too many open
// approvals is 9, a bad request is 2, and the rest is a failure to get an answer or to start the
// command (1).
func hostRefusalCode(code string) int {
	switch code {
	case "declined_recently":
		// The person said no a moment ago, as for a platform write refused for the same reason.
		return codeDeclined
	case "forbidden_path", "no_host_access", "not_admin", "unattended", "turn_closed", hostagent.CodeUnauthorized:
		return codeAuth
	case hostagent.CodeBusy, hostagent.CodeAlreadyRunning:
		return codeConflict
	case "too_many_approvals":
		return codeRateLimit
	case hostagent.CodeBadRequest:
		return codeUsage
	case hostagent.CodeHub, hostagent.CodeHubError, hostagent.CodeExecFailed:
		return codeError
	}
	return codeError
}

// approvalSummary is a summary that is never empty.
func approvalSummary(s string) string {
	if s = strings.TrimSpace(s); s != "" {
		return s
	}
	return "no summary"
}

// shellCommand is the command line the agent runs: one word is sent as it came (a whole shell
// command), several words are each shell-quoted and joined with one space, so a word with a space
// or a quote stays one word.
func shellCommand(words []string) string {
	if len(words) == 1 {
		return words[0]
	}
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = shellQuote(w)
	}
	return strings.Join(quoted, " ")
}

// shellQuote quotes one word for bash -lc: a word of only [A-Za-z0-9_@%+=:,./-] is left as it is,
// every other is single-quoted. Inside the quotes a single quote is written close-quote, an escaped
// quote, open-quote, so the word stays one word.
func shellQuote(w string) string {
	if w != "" && strings.IndexFunc(w, func(r rune) bool { return !shellSafeRune(r) }) < 0 {
		return w
	}
	return "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
}

// shellSafeRune reports whether r needs no quoting.
func shellSafeRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	}
	return strings.ContainsRune("_@%+=:,./-", r)
}
