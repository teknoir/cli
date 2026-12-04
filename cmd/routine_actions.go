package cmd

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/teknoir/cli/pkg/api"
)

// errRoutineStreamLost is a run's stream that ended before its turn did.
var errRoutineStreamLost = errors.New("the chat stream ended before the turn did")

// ---------- routine run ----------

// defaultRoutineStartTimeout is how long run --wait waits for a queued run to start.
const defaultRoutineStartTimeout = 11 * time.Minute

func newRoutineRunCmd(e *cliEnv) *cobra.Command {
	var bot string
	var problem string
	var wait bool
	var timeout time.Duration
	c := &cobra.Command{
		Use:   "run <name> --bot <bot>",
		Short: "Run a routine now, and with --wait follow its answer",
		Long: `Start a run of one of a bot's routines now. tnctl prints the run's id and its turn; with --wait
it first waits for the run to start (the hub queues the run and a later tick dispatches it, once the
bot is online), then follows the turn as tnctl chat does, prints the answer, and exits 0 when the run
succeeded and 1 when it failed, was skipped or was cancelled.

--problem <id> tries a problem routine with one of the problems that are open now: the run carries
that problem as if it had just opened. The platform refuses one that is not open, or that the
routine does not watch.

--timeout bounds the wait for the run to start (11m by default): exit 4 when it runs out, and the run
goes on. The platform refuses a run that is too soon after the last one, while another run is open,
while the routine is paused, or when the bot's run limits are used up (exit 5, with the hub's words).`,
		Example: "  tnctl routine run morning-fleet-digest --bot scout --wait\n" +
			"  tnctl routine run morning-fleet-digest --bot scout\n" +
			"  tnctl routine run crash-watch --bot scout --problem 3fa9c2d1",
		SilenceUsage: true,
		Args:         argsRange(1, 1, "routine run needs one routine's name, for example: tnctl routine run morning-fleet-digest --bot scout"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rosterNeedsBot(cmd, bot, "routine run needs --bot <bot>: a routine belongs to one bot, for example: tnctl routine run morning-fleet-digest --bot scout"); err != nil {
				return err
			}
			name := args[0]
			if err := routineCheckName(name); err != nil {
				return err
			}
			if cmd.Flags().Changed("problem") && problem == "" {
				return usageErr("--problem is a problem's id, such as 3fa9c2d1")
			}
			fl, _, _, err := e.targetClient()
			if err != nil {
				return err
			}
			run, _, err := fl.RunRoutineWithProblem(cmd.Context(), bot, name, problem)
			if err != nil {
				return routineError(err)
			}
			turnID := ""
			turn := "-"
			if run.TurnID != nil && *run.TurnID != "" {
				turnID = *run.TurnID
				turn = escapeLine(turnID)
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "run %s (turn %s)\n", escapeLine(run.ID), turn)
			if !wait {
				return nil
			}
			if turnID == "" {
				// The hub only queues the run (a pending run has no turn); a later tick dispatches it.
				if turnID, err = waitRoutineStart(cmd, e, fl, bot, name, run.ID, timeout); err != nil {
					return err
				}
				if turnID == "" {
					return nil // settled without a turn: a success that needed none
				}
			}
			return runRoutineWait(cmd, fl, bot, name, run.ID, turnID)
		},
	}
	c.Flags().StringVar(&bot, "bot", "", "the TeknoirBot whose routine to run")
	c.Flags().StringVar(&problem, "problem", "", "try a problem routine with this open problem's id")
	c.Flags().BoolVar(&wait, "wait", false, "wait for the run to start, follow its turn, print its answer and exit by its outcome")
	c.Flags().DurationVar(&timeout, "timeout", defaultRoutineStartTimeout, "how long --wait waits for the run to start (exit code 4 when it runs out)")
	return c
}

// routineStartPollInterval is how often run --wait polls a queued run for its turn; tests shorten it.
var routineStartPollInterval = 3 * time.Second

// waitRoutineStart polls a run the hub only queued until it gets a turn, reporting the turn's id, or
// the run's own end (invoked before it would start) as exit 1. A run that settles succeeded without a
// turn returns "", nil. A run that drops out of the newest page is an error.
func waitRoutineStart(cmd *cobra.Command, e *cliEnv, fl *api.Fleet, bot, name, runID string, timeout time.Duration) (string, error) {
	ctx := cmd.Context()
	deadline := e.clock().Add(timeout)
	for {
		if !e.clock().Before(deadline) {
			return "", newErr(codeTimeout, "the run %s has not started yet; it goes on: tnctl routine runs %s --bot %s",
				escapeLine(runID), escapeLine(name), escapeLine(bot))
		}
		pause := routineStartPollInterval
		if left := deadline.Sub(e.clock()); left < pause {
			pause = left
		}
		if err := e.sleepFor(ctx, pause); err != nil {
			return "", newErr(codeError, "interrupted while waiting for the run %s to start; it goes on: tnctl routine runs %s --bot %s",
				escapeLine(runID), escapeLine(name), escapeLine(bot))
		}
		runs, _, err := fl.RoutineRuns(ctx, bot, name, 20, "")
		if err != nil {
			return "", routineError(err)
		}
		var run *api.RunView
		for i := range runs.Runs {
			if runs.Runs[i].ID == runID {
				run = &runs.Runs[i]
				break
			}
		}
		if run == nil {
			return "", newErr(codeError, "the run %s is no longer among the newest runs of %s: tnctl routine runs %s --bot %s",
				escapeLine(runID), escapeLine(name), escapeLine(name), escapeLine(bot))
		}
		if run.TurnID != nil && *run.TurnID != "" {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "run %s (turn %s)\n", escapeLine(run.ID), escapeLine(*run.TurnID))
			return *run.TurnID, nil
		}
		if !routineRunAwaitingTurn(run.State) {
			return "", routineRunEndedBeforeTurn(run)
		}
	}
}

// routineRunAwaitingTurn reports whether a run may still get a turn: pending, or dispatched.
func routineRunAwaitingTurn(state string) bool {
	return state == "pending" || state == "dispatched"
}

// routineRunEndedBeforeTurn turns a run that settled without a turn into the command's exit: nil for
// a success that needed no turn, and exit 1 with the run's state and why (its reason, its wait gate or
// its error) for any other.
func routineRunEndedBeforeTurn(run *api.RunView) error {
	if run.State == "succeeded" {
		return nil
	}
	detail := ""
	switch {
	case run.Reason != nil && *run.Reason != "":
		detail = escapeLine(*run.Reason)
	case run.WaitGate != nil && *run.WaitGate != "":
		detail = escapeLine(*run.WaitGate)
	case run.Error != nil && run.Error.Message != "":
		detail = terminalText(cleanBotText(run.Error.Message))
	case run.Error != nil && run.Error.Code != "":
		detail = escapeLine(run.Error.Code)
	}
	if detail != "" {
		return newErr(codeError, "the run %s ended %s: %s", escapeLine(run.ID), escapeLine(run.State), detail)
	}
	return newErr(codeError, "the run %s ended %s", escapeLine(run.ID), escapeLine(run.State))
}

// runRoutineWait follows the turn of a run the hub started and exits by the run's outcome.
func runRoutineWait(cmd *cobra.Command, fl *api.Fleet, bot, name, runID, turnID string) error {
	d, _, err := fl.Routine(cmd.Context(), bot, name)
	if err != nil {
		return routineError(err)
	}
	if d.ThreadID == "" {
		return newErr(codeError, "the run %s has no chat to follow", escapeLine(runID))
	}
	state, turnErr, cut, err := followRoutineTurn(cmd, fl, bot, d.ThreadID, turnID)
	if errors.Is(err, errRoutineStreamLost) {
		return newErr(codeTimeout, "lost the chat stream before the run ended; the run goes on: tnctl routine runs %s --bot %s",
			escapeLine(name), escapeLine(bot))
	}
	if err != nil {
		return err
	}
	if cut && state == "done" {
		printRoutineWholeFinal(cmd, fl, bot, d.ThreadID, turnID)
	}
	return routineWaitOutcome(cmd, fl, bot, name, runID, state, turnErr)
}

// followRoutineTurn reads the thread's event stream until the turn ends: the turn's state, its
// failure, whether its final came cut, and an error when the stream itself failed. The answer is
// printed as tnctl chat prints it.
func followRoutineTurn(cmd *cobra.Command, fl *api.Fleet, bot, thread, turnID string) (string, *api.ChatError, bool, error) {
	ctx := cmd.Context()
	s, err := fl.ChatEvents(ctx, bot, thread, 0)
	if err != nil {
		return "", nil, false, classify(err)
	}
	defer func() { _ = s.Close() }()
	p := &chatTurnPrinter{out: cmd.OutOrStdout(), errw: cmd.ErrOrStderr(), tty: stdoutIsTerminal(), lastNewline: true}
	defer p.endLine()
	var turnErr *api.ChatError
	cut := false
	for {
		ev, err := s.Next()
		if err != nil {
			if errors.Is(err, api.ErrMalformedChatEvent) {
				continue // the frame is lost, the rest of the stream is not
			}
			if errors.Is(err, io.EOF) {
				return "", turnErr, cut, errRoutineStreamLost
			}
			return "", turnErr, cut, classify(err)
		}
		if ev.Type == "access_lost" {
			var d struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(ev.Data, &d)
			msg := terminalText(cleanBotText(d.Message))
			if msg == "" {
				msg = "you may no longer read this bot's chat"
			}
			return "", turnErr, cut, newErr(codeAuth, "%s", msg)
		}
		if ev.TurnID == "" {
			if ev.Type == "stream_expired" || ev.Type == "error" {
				return "", turnErr, cut, errRoutineStreamLost
			}
			continue
		}
		if ev.TurnID != turnID {
			continue // another turn of the thread
		}
		switch ev.Type {
		case "error":
			var d struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				return "", turnErr, cut, fmt.Errorf("malformed chat event: %w", err)
			}
			turnErr = &api.ChatError{Code: d.Code, Message: d.Message}
		case "final":
			var d struct {
				Text string `json:"text"`
				Cut  bool   `json:"cut"`
			}
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				return "", turnErr, cut, fmt.Errorf("malformed chat event: %w", err)
			}
			if d.Cut {
				cut = true
				continue
			}
			p.final(d.Text)
		case "text_delta":
			var d struct {
				Member string `json:"member"`
				Text   string `json:"text"`
			}
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				return "", turnErr, cut, fmt.Errorf("malformed chat event: %w", err)
			}
			p.delta(d.Member, d.Text)
		case "turn_end":
			var d struct {
				State string `json:"state"`
			}
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				return "", turnErr, cut, fmt.Errorf("malformed chat event: %w", err)
			}
			return d.State, turnErr, cut, nil
		}
	}
}

// printRoutineWholeFinal prints the turn's answer from the thread's record, after its stream carried a
// shortened one.
func printRoutineWholeFinal(cmd *cobra.Command, fl *api.Fleet, bot, thread, turnID string) {
	d, _, err := fl.ChatThread(cmd.Context(), bot, thread)
	if err != nil {
		return
	}
	for _, t := range d.Turns {
		if t.ID == turnID && t.Final != nil {
			_, _ = fmt.Fprint(cmd.OutOrStdout(), endWithNewline(cleanBotText(*t.Final)))
		}
	}
}

// routineRunSettled reports whether a run's state is one it cannot leave.
func routineRunSettled(state string) bool {
	switch state {
	case "succeeded", "failed", "cancelled", "skipped", "missed":
		return true
	}
	return false
}

// routineWaitOutcome turns a finished turn into the command's exit: 0 when the run succeeded, 1 (with
// the run's state and reason) otherwise.
func routineWaitOutcome(cmd *cobra.Command, fl *api.Fleet, bot, name, runID, turnState string, turnErr *api.ChatError) error {
	runs, _, err := fl.RoutineRuns(cmd.Context(), bot, name, 50, "")
	if err == nil {
		for _, r := range runs.Runs {
			if r.ID != runID {
				continue
			}
			if !routineRunSettled(r.State) {
				break
			}
			if r.State == "succeeded" {
				return nil
			}
			reason := ""
			if r.Reason != nil {
				reason = escapeLine(*r.Reason)
			}
			if reason != "" {
				return newErr(codeError, "the run %s ended %s: %s", escapeLine(runID), escapeLine(r.State), reason)
			}
			return newErr(codeError, "the run %s ended %s", escapeLine(runID), escapeLine(r.State))
		}
	}
	if turnState == "done" {
		return nil
	}
	detail := escapeLine(turnState)
	if turnErr != nil {
		if code := escapeLine(turnErr.Code); code != "" {
			detail += ": " + code
		}
		if msg := terminalText(cleanBotText(turnErr.Message)); msg != "" {
			detail += ": " + msg
		}
	}
	return newErr(codeError, "the run %s did not succeed: the turn ended %s", escapeLine(runID), detail)
}

// ---------- routine pause, resume, renew, takeover ----------

// routineActionCmd builds pause and resume: one POST, and the routine's new state.
func routineActionCmd(e *cliEnv, resume bool) *cobra.Command {
	var bot string
	verb, done, short := "pause", "paused", "Pause a routine's schedule"
	argsText := "routine pause needs one routine's name, for example: tnctl routine pause morning-fleet-digest --bot scout"
	if resume {
		verb, done, short = "resume", "resumed", "Resume a routine's paused schedule"
		argsText = "routine resume needs one routine's name, for example: tnctl routine resume morning-fleet-digest --bot scout"
	}
	explain := "Pause a routine's schedule: its runs stop being queued (a run in progress goes on).\n" +
		"The routine keeps its prompt and its history. Only the routine's owner, the bot's creator or a\n" +
		"teamspace admin may do this."
	if resume {
		explain = "Resume a routine's schedule after a pause: its next slots run again.\n" +
			"Only the routine's owner, the bot's creator or a teamspace admin may do this; a pause for\n" +
			"lost access is resumed by the routine's owner."
	}
	c := &cobra.Command{
		Use:          verb + " <name> --bot <bot>",
		Short:        short,
		Long:         explain,
		Example:      fmt.Sprintf("  tnctl routine %s morning-fleet-digest --bot scout", verb),
		SilenceUsage: true,
		Args:         argsRange(1, 1, argsText),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rosterNeedsBot(cmd, bot, fmt.Sprintf("routine %s needs --bot <bot>: a routine belongs to one bot, for example: tnctl routine %s morning-fleet-digest --bot scout", verb, verb)); err != nil {
				return err
			}
			name := args[0]
			if err := routineCheckName(name); err != nil {
				return err
			}
			fl, _, _, err := e.targetClient()
			if err != nil {
				return err
			}
			var v *api.RoutineView
			if resume {
				v, _, err = fl.ResumeRoutine(cmd.Context(), bot, name)
			} else {
				v, _, err = fl.PauseRoutine(cmd.Context(), bot, name)
			}
			if err != nil {
				return routineError(err)
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "%s routine %s (%s)\n", done, escapeLine(name), routineState(*v))
			return nil
		},
	}
	c.Flags().StringVar(&bot, "bot", "", "the TeknoirBot whose routine to change")
	return c
}

func newRoutinePauseCmd(e *cliEnv) *cobra.Command { return routineActionCmd(e, false) }

func newRoutineResumeCmd(e *cliEnv) *cobra.Command { return routineActionCmd(e, true) }

// newRoutineRenewCmd is "tnctl routine renew": extend a routine's expiry.
func newRoutineRenewCmd(e *cliEnv) *cobra.Command {
	var bot string
	var days int
	c := &cobra.Command{
		Use:   "renew <name> --bot <bot>",
		Short: "Extend a routine's expiry, and start it again when it expired",
		Long: `Extend a routine's expiry by --days days (1 to 90; the platform's own default without it). A
routine stops at its expiry and shows as expired; renewing it makes it active again through the
same checks as resuming it.`,
		Example:      "  tnctl routine renew morning-fleet-digest --bot scout --days 30",
		SilenceUsage: true,
		Args:         argsRange(1, 1, "routine renew needs one routine's name, for example: tnctl routine renew morning-fleet-digest --bot scout"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rosterNeedsBot(cmd, bot, "routine renew needs --bot <bot>: a routine belongs to one bot, for example: tnctl routine renew morning-fleet-digest --bot scout"); err != nil {
				return err
			}
			name := args[0]
			if err := routineCheckName(name); err != nil {
				return err
			}
			var d *int
			if cmd.Flags().Changed("days") {
				if days < 1 || days > 90 {
					return usageErr("--days is a whole number of days from 1 to 90")
				}
				d = &days
			}
			fl, _, _, err := e.targetClient()
			if err != nil {
				return err
			}
			v, _, err := fl.RenewRoutine(cmd.Context(), bot, name, d)
			if err != nil {
				return routineError(err)
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "renewed routine %s until %s (%s)\n", escapeLine(name), councilTime(v.ExpiresAt), routineState(*v))
			return nil
		},
	}
	c.Flags().StringVar(&bot, "bot", "", "the TeknoirBot whose routine to renew")
	c.Flags().IntVar(&days, "days", 0, "days to add to the expiry (1 to 90; default: the platform's)")
	return c
}

// newRoutineTakeOverCmd is "tnctl routine takeover": become a routine's owner.
func newRoutineTakeOverCmd(e *cliEnv) *cobra.Command {
	var bot string
	c := &cobra.Command{
		Use:   "takeover <name> --bot <bot>",
		Short: "Make yourself a routine's owner",
		Long: `Make yourself a routine's owner: a new version, and the right to pause, change, renew and
delete it. tnctl reads the routine first and sends the version it read, so a routine someone changed
meanwhile is refused (exit 8) instead of taken over unseen.`,
		Example:      "  tnctl routine takeover morning-fleet-digest --bot scout",
		SilenceUsage: true,
		Args:         argsRange(1, 1, "routine takeover needs one routine's name, for example: tnctl routine takeover morning-fleet-digest --bot scout"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rosterNeedsBot(cmd, bot, "routine takeover needs --bot <bot>: a routine belongs to one bot, for example: tnctl routine takeover morning-fleet-digest --bot scout"); err != nil {
				return err
			}
			name := args[0]
			if err := routineCheckName(name); err != nil {
				return err
			}
			fl, _, _, err := e.targetClient()
			if err != nil {
				return err
			}
			read, _, err := fl.Routine(cmd.Context(), bot, name)
			if err != nil {
				return routineError(err)
			}
			t, _, err := fl.TakeOverRoutine(cmd.Context(), bot, name, read.Version)
			if err != nil {
				return routineError(err)
			}
			out, errw := cmd.OutOrStdout(), cmd.ErrOrStderr()
			_, _ = fmt.Fprintf(out, "took over routine %s (version %d)\n", escapeLine(name), t.Routine.Version)
			for _, w := range t.Warnings {
				if text := hubText(w); text != "" {
					_, _ = fmt.Fprintf(errw, "· warning: %s\n", text)
				}
			}
			return nil
		},
	}
	c.Flags().StringVar(&bot, "bot", "", "the TeknoirBot whose routine to take over")
	return c
}

// ---------- routine delete and pause-all ----------

// newRoutineDeleteCmd is "tnctl routine delete": asks on a terminal, needs --yes otherwise.
func newRoutineDeleteCmd(e *cliEnv) *cobra.Command {
	var bot string
	var yes bool
	c := &cobra.Command{
		Use:   "delete <name> --bot <bot>",
		Short: "Delete a routine; its chat stays",
		Long: `Delete one of a bot's routines. Its chat stays, as an ordinary chat, and its history stays
readable there. Deleting cancels its running work. tnctl asks on a terminal; without one it needs
--yes and deletes nothing otherwise.

To keep the routine, export it first: tnctl routine export <name> --bot <bot> > <name>.yaml makes
it again with tnctl routine apply -f <name>.yaml.`,
		Example:      "  tnctl routine delete morning-fleet-digest --bot scout",
		SilenceUsage: true,
		Args:         argsRange(1, 1, "routine delete needs one routine's name, for example: tnctl routine delete morning-fleet-digest --bot scout"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rosterNeedsBot(cmd, bot, "routine delete needs --bot <bot>: a routine belongs to one bot, for example: tnctl routine delete morning-fleet-digest --bot scout"); err != nil {
				return err
			}
			name := args[0]
			if err := routineCheckName(name); err != nil {
				return err
			}
			if !yes {
				if !stdinIsTerminal() {
					return usageErr("routine delete needs --yes without a terminal: nothing was deleted")
				}
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Delete routine %s of %s? Its chat stays. [y/N] ", escapeLine(name), escapeLine(bot))
				line, readErr := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
				if !strings.HasSuffix(line, "\n") {
					_, _ = fmt.Fprintln(cmd.ErrOrStderr())
				}
				answer := strings.ToLower(strings.TrimSpace(line))
				if (readErr != nil && !errors.Is(readErr, io.EOF)) || (answer != "y" && answer != "yes") {
					return newErr(codeError, "not confirmed: nothing was deleted")
				}
			}
			fl, _, _, err := e.targetClient()
			if err != nil {
				return err
			}
			if err := fl.DeleteRoutine(cmd.Context(), bot, name); err != nil {
				return routineError(err)
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "deleted routine %s of %s\n", escapeLine(name), escapeLine(bot))
			return nil
		},
	}
	c.Flags().StringVar(&bot, "bot", "", "the TeknoirBot whose routine to delete")
	c.Flags().BoolVar(&yes, "yes", false, "delete without asking (needed without a terminal)")
	return c
}

// newRoutinePauseAllCmd is "tnctl routine pause-all": the kill switch, --yes only.
func newRoutinePauseAllCmd(e *cliEnv) *cobra.Command {
	var bot string
	var yes bool
	c := &cobra.Command{
		Use:   "pause-all --bot <bot> --yes",
		Short: "Pause every routine of a bot and cancel its running work",
		Long: `Pause every active routine of a bot and cancel the runs that are queued or in progress. It is
the kill switch: --yes is always needed, even on a terminal, because it cancels work that is
running. Each routine stays paused until it is resumed.`,
		Example:      "  tnctl routine pause-all --bot scout --yes",
		SilenceUsage: true,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usageErr("routine pause-all takes no arguments; name the bot with --bot, for example: tnctl routine pause-all --bot scout --yes")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rosterNeedsBot(cmd, bot, "routine pause-all needs --bot <bot>, for example: tnctl routine pause-all --bot scout --yes"); err != nil {
				return err
			}
			if !yes {
				return usageErr("routine pause-all needs --yes: it pauses every routine of the bot and cancels their running work")
			}
			fl, _, _, err := e.targetClient()
			if err != nil {
				return err
			}
			r, _, err := fl.PauseAllRoutines(cmd.Context(), bot)
			if err != nil {
				return routineError(err)
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "paused %d routines and cancelled %d runs of %s\n", r.Paused, r.Cancelled, escapeLine(bot))
			return nil
		},
	}
	c.Flags().StringVar(&bot, "bot", "", "the TeknoirBot whose routines to pause")
	c.Flags().BoolVar(&yes, "yes", false, "confirm: pause every routine and cancel running work")
	return c
}

// ---------- routine runs ----------

func newRoutineRunsCmd(e *cliEnv) *cobra.Command {
	var bot string
	var limit int
	var asJSON bool
	c := &cobra.Command{
		Use:   "runs <name> --bot <bot>",
		Short: "List a routine's runs, newest first",
		Long: `List one of a bot's routines' runs, newest first: when it was for, its trigger, state, the reason
it was skipped or how it ended, its tokens, its duration and its turn. A run that succeeded at its
soft cap or its deadline is marked partial.

--limit takes 1 to 50 runs (default 20). --json prints the page as the platform sent it, with next,
the cursor for the older page.`,
		Example:      "  tnctl routine runs morning-fleet-digest --bot scout --limit 10",
		SilenceUsage: true,
		Args:         argsRange(1, 1, "routine runs needs one routine's name, for example: tnctl routine runs morning-fleet-digest --bot scout"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rosterNeedsBot(cmd, bot, "routine runs needs --bot <bot>: a routine belongs to one bot, for example: tnctl routine runs morning-fleet-digest --bot scout"); err != nil {
				return err
			}
			name := args[0]
			if err := routineCheckName(name); err != nil {
				return err
			}
			if cmd.Flags().Changed("limit") && (limit < 1 || limit > 50) {
				return usageErr("--limit is a whole number of runs from 1 to 50")
			}
			fl, _, _, err := e.targetClient()
			if err != nil {
				return err
			}
			page, raw, err := fl.RoutineRuns(cmd.Context(), bot, name, limit, "")
			if err != nil {
				return routineError(err)
			}
			out, errw := cmd.OutOrStdout(), cmd.ErrOrStderr()
			if asJSON {
				return writeStructured(out, "json", raw)
			}
			if len(page.Runs) == 0 {
				_, _ = fmt.Fprintf(errw, "· no runs of %s yet\n", escapeLine(name))
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintf(tw, "WHEN\tTRIGGER\tPROBLEMS\tSTATE\tREASON\tTOKENS\tDURATION\tTURN\n")
			for i := range page.Runs {
				r := &page.Runs[i]
				at := r.CreatedAt
				if r.SlotAt != nil {
					at = *r.SlotAt
				}
				turn := "-"
				if r.TurnID != nil && *r.TurnID != "" {
					turn = councilCell(*r.TurnID)
				}
				problems := "0"
				if r.Trigger == "problem" || len(r.Problems) > 0 {
					problems = strconv.Itoa(len(r.Problems))
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", councilTime(at), councilCell(r.Trigger),
					problems, councilCell(routineRunState(r)), councilCell(routineRunReason(r)), routineTokenText(r.Tokens),
					routineRunDuration(r.DurationMs), turn)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			if page.Next != nil && *page.Next != "" {
				_, _ = fmt.Fprintf(errw, "· more runs: tnctl routine runs %s --bot %s has the older ones from %s\n",
					escapeLine(name), escapeLine(bot), escapeLine(*page.Next))
			}
			return nil
		},
	}
	c.Flags().StringVar(&bot, "bot", "", "the TeknoirBot whose routine to list")
	c.Flags().IntVar(&limit, "limit", 20, "how many runs to show (1 to 50)")
	c.Flags().BoolVar(&asJSON, "json", false, "print the page as the platform sent it, as JSON")
	return c
}

// ---------- routine notices ----------

func newRoutineNoticesCmd(e *cliEnv) *cobra.Command {
	var bot string
	var unread bool
	c := &cobra.Command{
		Use:   "notices --bot <bot>",
		Short: "Show the notices a bot's routines wrote for you",
		Long: `Show the notices the bot's routines wrote for you, newest first: a run that failed, the routine
tokens for the day being used, a routine about to expire. --unread shows only the unread ones. An
admin also sees the teamspace's own notices.`,
		Example:      "  tnctl routine notices --bot scout --unread",
		SilenceUsage: true,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usageErr("routine notices takes no arguments; name the bot with --bot, for example: tnctl routine notices --bot scout")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rosterNeedsBot(cmd, bot, "routine notices needs --bot <bot>, for example: tnctl routine notices --bot scout"); err != nil {
				return err
			}
			fl, _, _, err := e.targetClient()
			if err != nil {
				return err
			}
			list, _, err := fl.RoutineNotices(cmd.Context(), bot, unread)
			if err != nil {
				return routineError(err)
			}
			out, errw := cmd.OutOrStdout(), cmd.ErrOrStderr()
			if len(list) == 0 {
				if unread {
					_, _ = fmt.Fprintf(errw, "· no unread notices for %s\n", escapeLine(bot))
				} else {
					_, _ = fmt.Fprintf(errw, "· no notices for %s\n", escapeLine(bot))
				}
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintf(tw, "WHEN\tSEVERITY\tROUTINE\tTITLE\n")
			for i := range list {
				n := &list[i]
				routine := "-"
				if n.RoutineID != nil && *n.RoutineID != "" {
					routine = councilCell(*n.RoutineID)
				}
				title := councilCell(n.Title)
				if n.ReadAt == nil {
					title = "● " + title
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", councilTime(n.CreatedAt), councilCell(n.Severity), routine, title)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			for i := range list {
				n := &list[i]
				if n.Description == nil || *n.Description == "" {
					continue
				}
				_, _ = fmt.Fprintf(out, "%s: %s\n", escapeLine(n.Title), hubText(*n.Description))
				if n.Link != nil && *n.Link != "" {
					_, _ = fmt.Fprintf(out, "  %s\n", escapeLine(*n.Link))
				}
			}
			return nil
		},
	}
	c.Flags().StringVar(&bot, "bot", "", "the TeknoirBot whose notices to show")
	c.Flags().BoolVar(&unread, "unread", false, "show only the unread notices")
	return c
}
