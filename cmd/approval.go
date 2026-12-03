package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/teknoir/cli/pkg/api"
)

// errApprovalOutsideBot is the refusal of "tnctl approval" outside bot mode: only a bot waits for an
// approval; a person answers approvals in the bot's chat.
func errApprovalOutsideBot() error {
	return usageErr("only a TeknoirBot waits for approvals; people answer them in the bot's chat")
}

// errHostRunOutsideBot is the refusal of "tnctl host run" outside bot mode.
func errHostRunOutsideBot() error {
	return usageErr("only a TeknoirBot runs commands on its own computer: a person has a shell there")
}

// newApprovalCmd is "tnctl approval": the bot's own commands for the writes that wait for a person's
// OK. It runs only inside a TeknoirBot, with the bot's key.
func newApprovalCmd(e *cliEnv) *cobra.Command {
	c := &cobra.Command{
		Use:          "approval",
		Short:        "Read and wait for a risky write's approval (inside a TeknoirBot only)",
		SilenceUsage: true,
		Long: `Read and wait for the approval of a write the platform holds for a person's OK.

A TeknoirBot's risky writes (a delete, a disable, turning something off) wait for the bot's creator
to approve them in the bot's chat. A write that is held answers exit 10 with the approval's id; the
bot then runs "tnctl approval wait <id>" to keep waiting for the answer.

  tnctl approval get <id>            one approval: its state, summary, who decided and the result
  tnctl approval wait <id>           poll it until it is decided or --timeout is over

These are a bot's own commands: a person answers approvals in the bot's chat.

Exit codes:
  0   done: the write ran (its result is printed), or the approval was read
  1   the stored write failed, with no code of its own (an error, or a 5xx)
  2   usage: a missing or extra argument, a bad --timeout
  3   no such approval (404); also a stored write that answered 404
  5   the stored write was refused by validation (400, 422)
  6   the platform refused the write (401, 403)
  8   the stored write conflicted (409)
  9   too many requests (429)
  10  waiting for a person's OK: the approval is still pending, or (a host or device command)
      approved: run the same command again — "tnctl host run" for a host command, the same device
      command for a device one
  11  the person said no (now, or to the same write a moment ago), or the approval expired

A failed write exits with the code of its stored status: 3, 5, 6, 8, 9, or 1.

The wait is 100s by default, counted from the start of this tnctl; $TNCTL_APPROVAL_WAIT sets it (a
Go duration, 0 for no wait) and --timeout overrides both, up to 20m.`,
		Example: `  tnctl approval get apr_01JABCDEF
  tnctl approval wait apr_01JABCDEF
  tnctl approval wait apr_01JABCDEF --timeout 10m -o json`,
		RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usageErr("approval %s needs an approval id, for example: tnctl approval wait apr_01JABCDEF", approvalSubName(args))
			}
			return nil
		},
	}
	c.AddCommand(newApprovalGetCmd(e), newApprovalWaitCmd(e))
	return c
}

// approvalSubName is the subcommand a bad argument line names, or "" when it names none.
func approvalSubName(args []string) string {
	if len(args) == 0 {
		return ""
	}
	switch args[0] {
	case "get", "wait":
		return args[0]
	}
	return ""
}

// approvalAnswer is what the bot API's approval routes say, kept typed for the table.
type approvalAnswer struct {
	raw json.RawMessage
	v   *api.Approval
}

// readApproval reads one approval as the bot.
func readApproval(ctx context.Context, e *cliEnv, id string) (*approvalAnswer, error) {
	fl, _, err := approvalFleet(e)
	if err != nil {
		return nil, err
	}
	v, raw, err := fl.Approval(ctx, id)
	if err != nil {
		return nil, classify(err)
	}
	return &approvalAnswer{raw: raw, v: v}, nil
}

// approvalFleet is the bot's fleet client, or the refusal outside bot mode.
func approvalFleet(e *cliEnv) (*api.Fleet, bool, error) {
	on, apiBase, ns, keyFile, err := botMode()
	if err != nil {
		return nil, false, err
	}
	if !on {
		return nil, false, errApprovalOutsideBot()
	}
	if err := checkBotNamespace(ns); err != nil {
		return nil, false, err
	}
	fl := e.getBotFleet(apiBase, ns, keyFile)
	return fl, true, nil
}

// getBotFleet is the bot's fleet client: e's own when a test replaces it.
func (e *cliEnv) getBotFleet(apiBase, ns, keyFile string) *api.Fleet {
	if e != nil && e.botFleet != nil {
		return e.botFleet(apiBase, ns, keyFile)
	}
	return botFleet(apiBase, ns, keyFile)
}

// newApprovalGetCmd is "tnctl approval get".
func newApprovalGetCmd(e *cliEnv) *cobra.Command {
	return &cobra.Command{
		Use:          "get <id>",
		Short:        "Show one approval: its state, summary, who decided and the result",
		SilenceUsage: true,
		Args:         oneApprovalID("get"),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := readApproval(cmd.Context(), e, args[0])
			if err != nil {
				return err
			}
			if format, err := outputFormat(); err != nil {
				return err
			} else if format != "table" {
				return writeStructured(cmd.OutOrStdout(), format, a.raw)
			}
			printApproval(cmd.OutOrStdout(), a.v)
			return nil
		},
	}
}

// oneApprovalID is the Args rule of the two approval commands: exactly one id.
func oneApprovalID(what string) cobra.PositionalArgs {
	return func(_ *cobra.Command, args []string) error {
		if len(args) != 1 {
			return usageErr("approval %s needs an approval id, for example: tnctl approval %s apr_01JABCDEF", what, what)
		}
		return nil
	}
}

// printApproval prints an approval as a small table: one row per field.
func printApproval(w interface{ Write([]byte) (int, error) }, v *api.Approval) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	row := func(k, val string) { _, _ = fmt.Fprintf(tw, "%s\t%s\n", k, val) }
	row("ID", v.ID)
	row("STATE", orDash(v.State))
	row("SUMMARY", orDash(v.Summary))
	row("DECIDED BY", orDash(v.DecidedBy))
	row("RESULT", approvalResultLine(v.Kind, v.Result))
	if v.Reason != "" {
		row("REASON", v.Reason)
	}
	_ = tw.Flush()
}

// approvalResultLine is the result's line: a host command's exit code, or the stored HTTP status of
// a platform write, and how it ended.
func approvalResultLine(kind string, r *api.ApprovalResult) string {
	if r == nil {
		return "-"
	}
	switch {
	case r.Exit != nil:
		return fmt.Sprintf("exit %d", *r.Exit)
	case kind == "host":
		// A host approval's status is its command's exit code, 0 included.
		return fmt.Sprintf("exit %d", r.Status)
	case r.Status > 0:
		return fmt.Sprintf("HTTP %d", r.Status)
	}
	return "-"
}

// newApprovalWaitCmd is "tnctl approval wait": the same polling a held write does.
func newApprovalWaitCmd(e *cliEnv) *cobra.Command {
	var timeout time.Duration
	c := &cobra.Command{
		Use:          "wait <id> [--timeout 100s]",
		Short:        "Wait for a person's OK on an approval, and print the write's result",
		SilenceUsage: true,
		Long: `Wait for a person's OK on an approval.

The bot polls the approval every 2s until it is decided or the wait is over: 100s by default,
counted from the start of this tnctl; $TNCTL_APPROVAL_WAIT sets it (a Go duration; 0 does not wait)
and --timeout overrides both, up to 20m. When a platform write is approved, the platform runs the
stored write itself and its result is printed; the bot exits with the write's status.

A host approval and a device approval run nothing here: the same command, sent again once it is
approved, is what runs, so the wait ends at the approval (exit 10). For a device approval, run the
same device command again — do not use "tnctl approval wait" for it. Still pending is exit 10;
denied or expired is exit 11.`,
		Example: `  tnctl approval wait apr_01JABCDEF
  tnctl approval wait apr_01JABCDEF --timeout 10m`,
		Args: oneApprovalID("wait"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if timeout < 0 {
				return usageErr("--timeout must not be negative")
			}
			fl, _, err := approvalFleet(e)
			if err != nil {
				return err
			}
			v, _, err := fl.WaitApproval(cmd.Context(), args[0], waitTimeout(timeout))
			if err != nil {
				return classify(err)
			}
			// Decided: print the write's result (or the reason it failed).
			out := cmd.OutOrStdout()
			if v.State == "done" {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Approved by %s; done.\n", orDash(v.DecidedBy))
				if v.Kind == "host" {
					return hostApprovalResult(cmd, v.Result)
				}
				if v.Result != nil && len(v.Result.Body) > 0 {
					if body, prettyErr := prettyJSON(v.Result.RawBody()); prettyErr == nil {
						_, _ = fmt.Fprintln(out, body)
					}
				}
				return nil
			}
			if v.State == "failed" {
				if v.Kind == "host" {
					// A host command that exited non-zero: its output and exit code are the answer.
					return hostApprovalResult(cmd, v.Result)
				}
				return classify(api.FailedApprovalError("", v))
			}
			return nil
		},
	}
	c.Flags().DurationVar(&timeout, "timeout", 0, "how long to wait (overrides $TNCTL_APPROVAL_WAIT; at most 20m)")
	return c
}

// hostApprovalResult prints a host command's output and ends with its exit code, as "tnctl host
// run" does: a command's own 6, 8, 9, 10 or 11 become 1 with the stderr note.
func hostApprovalResult(cmd *cobra.Command, r *api.ApprovalResult) error {
	if r == nil || r.Exit == nil {
		return nil
	}
	if r.Output != "" {
		out := cmd.OutOrStdout()
		if _, err := fmt.Fprint(out, r.Output); err != nil {
			return err
		}
		if !strings.HasSuffix(r.Output, "\n") {
			_, _ = fmt.Fprintln(out)
		}
	}
	exit := *r.Exit
	if hostReservedExit(exit) {
		return newErr(codeError, "the command itself exited %d", exit)
	}
	if exit != 0 {
		return &exitError{code: exit}
	}
	return nil
}

// waitTimeout is the --timeout of approval wait: the flag when it is set, else the environment's.
func waitTimeout(flag time.Duration) time.Duration {
	if flag > 0 {
		return flag
	}
	return -1 // the environment's, or the default
}

// prettyJSON indents a JSON body; a body that is not JSON is printed as it is.
func prettyJSON(b json.RawMessage) (string, error) {
	var buf strings.Builder
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return strings.TrimSpace(string(b)), nil
	}
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}
