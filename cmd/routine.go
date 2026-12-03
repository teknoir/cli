package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/teknoir/cli/pkg/api"
)

// routineError maps an error of a routine route to tnctl's exit code and the hub's own words. A
// run_open refusal names the open run, and a too_soon its next start; routines_off is the hub's
// closed switch, which no retry fixes.
func routineError(err error) error {
	ce, ok := api.CouncilErrorOf(err)
	if !ok {
		return councilError(err)
	}
	switch ce.Code {
	case "routines_off":
		return newErr(codeNotFound, "routines are off on this hub")
	case "problem_triggers_off":
		return newErr(codeNotFound, "problem triggers are off on this hub")
	case "problem_closed":
		return newErr(codeRejected, "That problem is not open, or this routine does not watch it.")
	case "run_open":
		mapped := councilError(err)
		if ce.Run != nil && ce.Run.ID != "" {
			return newErr(exitCodeOf(mapped), "%s\nThe open run is %s.", mapped.Error(), escapeLine(ce.Run.ID))
		}
		return mapped
	case "too_soon":
		mapped := councilError(err)
		if ce.NextAt != nil {
			return newErr(exitCodeOf(mapped), "%s\nThe next run can start at %s.", mapped.Error(), councilTime(*ce.NextAt))
		}
		return mapped
	}
	return councilError(err)
}

// routineCheckName checks a routine's name as the person typed it.
func routineCheckName(name string) error {
	if !councilSlugRE.MatchString(name) {
		return usageErr("%q is not a routine's name: 2 to 24 lowercase letters, digits and dashes, starting with a letter", name)
	}
	return nil
}

// routineDisplayName is the display name tnctl derives from the routine's name: its words, with the
// first letter capitalized ("morning-fleet-digest" is "Morning fleet digest").
func routineDisplayName(slug string) string {
	s := strings.ReplaceAll(slug, "-", " ")
	r := []rune(s)
	if len(r) > 0 {
		r[0] = unicode.ToUpper(r[0])
	}
	return string(r)
}

// routineTokenText is a token count as the hub's own notices write it: 999, 41k, 41.5k, 1.25M.
func routineTokenText(n int64) string {
	round := func(v float64) string {
		return strconv.FormatFloat(math.Round(v*100)/100, 'f', -1, 64)
	}
	abs := n
	if abs < 0 {
		abs = -abs
	}
	switch {
	case abs >= 1_000_000:
		return round(float64(n)/1_000_000) + "M"
	case abs >= 1_000:
		return round(float64(n)/1_000) + "k"
	}
	return strconv.FormatInt(n, 10)
}

// routineTokenOr is routineTokenText, or "-" for an absent count.
func routineTokenOr(n *int64) string {
	if n == nil {
		return "-"
	}
	return routineTokenText(*n)
}

// routineEstimateText is the estimate in the web UI's words: "≈ 200k a run · ≈ 16% of the routine
// tokens a day".
func routineEstimateText(e api.RoutineEstimate) string {
	percent := e.PoolShare * 100
	shown := "< 1%"
	if percent >= 1 {
		shown = fmt.Sprintf("%.0f%%", percent)
	}
	return "≈ " + routineTokenText(e.TokensPerRun) + " a run · ≈ " + shown + " of the routine tokens a day"
}

// routineScheduleText is a schedule in the hub's words, or its own fields when the hub sent no words
// (a draft's spec).
func routineScheduleText(s api.RoutineSchedule) string {
	if s.Text != "" {
		return escapeLine(s.Text)
	}
	switch s.Kind {
	case "manual":
		return "only when I run it"
	case "problem":
		return routineProblemScheduleText(s)
	}
	text := escapeLine(s.Cron)
	if s.TimeZone != "" {
		text += " (" + escapeLine(s.TimeZone) + ")"
	}
	return text
}

// routineProblemScheduleText is a problem schedule in words: what starts a run, on which robots, and
// after how long, and how often at most.
func routineProblemScheduleText(s api.RoutineSchedule) string {
	kinds := "any problem"
	if len(s.Kinds) > 0 {
		kinds = escapeLine(strings.Join(s.Kinds, ", "))
	}
	severity := s.MinSeverity
	if severity == "" {
		severity = "warning"
	}
	robots := "all robots"
	if len(s.Robots) > 0 {
		robots = escapeLine(strings.Join(s.Robots, ", "))
	}
	openFor := s.OpenForMinutes
	if openFor == 0 {
		openFor = 10
	}
	quiet := s.QuietMinutes
	if quiet == 0 {
		quiet = 30
	}
	return fmt.Sprintf("%s, at least %s, %s, open for %d min, quiet %d min", kinds, escapeLine(severity), robots, openFor, quiet)
}

// routineAgo is a hub time as how long ago it was, in the web UI's words: "just now", "20 s ago",
// "5 min ago", "2 h ago", "3 d ago".
func routineAgo(now time.Time, ms int64) string {
	d := now.Sub(time.UnixMilli(ms))
	switch {
	case d < time.Minute:
		if d < 10*time.Second {
			return "just now"
		}
		return fmt.Sprintf("%d s ago", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d h ago", int(d/time.Hour))
	}
	return fmt.Sprintf("%d d ago", int(d/(24*time.Hour)))
}

// routineWatchText is a problem routine's watch for routine get: its status and when it last checked.
func routineWatchText(w api.RoutineWatch, now time.Time) string {
	status := escapeLine(w.Status)
	if status == "" {
		status = "watching"
	}
	if w.CheckedAt == nil {
		return status + ", not checked yet"
	}
	return status + ", checked " + routineAgo(now, *w.CheckedAt)
}

// routineNextRun is a time the hub may leave out: "-" for none.
func routineNextRun(ms *int64) string {
	if ms == nil {
		return "-"
	}
	return councilTime(*ms)
}

// routineRunState is a run's state with its partial marker, which is the success that was cut short.
func routineRunState(r *api.RunView) string {
	state := escapeLine(r.State)
	if r.Partial {
		state += " (partial)"
	}
	return state
}

// routineRunReason is a run's reason (why it was skipped or how it ended), its error's code when it
// has one and no reason, or "-".
func routineRunReason(r *api.RunView) string {
	if r.Reason != nil && *r.Reason != "" {
		return escapeLine(*r.Reason)
	}
	if r.Error != nil && r.Error.Code != "" {
		return escapeLine(r.Error.Code)
	}
	return "-"
}

// routineRunDuration is a run's duration in the hub's words, or "-" while it has none.
func routineRunDuration(ms *int64) string {
	if ms == nil {
		return "-"
	}
	return (time.Duration(*ms) * time.Millisecond).Round(time.Second).String()
}

// routineLastRun is the LIST's LAST cell: the state and the slot (or the start) it ran for.
func routineLastRun(r *api.RunView) string {
	if r == nil {
		return "-"
	}
	at := r.CreatedAt
	if r.SlotAt != nil {
		at = *r.SlotAt
	}
	return routineRunState(r) + " " + councilTime(at)
}

// routineAttention is the LIST's ATTENTION cell: the unread notices, and why a routine that needs a
// person does (design 7.2's attention reasons).
func routineAttention(v api.RoutineView) string {
	var parts []string
	if v.Unread > 0 {
		parts = append(parts, fmt.Sprintf("%d unread", v.Unread))
	}
	switch v.State {
	case "expired":
		parts = append(parts, "expired")
	case "paused":
		if v.PausedReason != nil {
			switch *v.PausedReason {
			case "failures", "config", "access", "bot_gone":
				parts = append(parts, "paused: "+escapeLine(*v.PausedReason))
			}
		}
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, " ")
}

// routineOwner is the LIST's OWNER cell.
func routineOwner(o api.RoutineOwner) string {
	if o.Email != "" {
		return escapeLine(o.Email)
	}
	if o.DisplayName != "" {
		return escapeLine(o.DisplayName)
	}
	return "-"
}

// routineState is a state with the pause's reason: "paused (failures)".
func routineState(v api.RoutineView) string {
	state := escapeLine(v.State)
	if v.State == "paused" && v.PausedReason != nil && *v.PausedReason != "" {
		state += " (" + escapeLine(*v.PausedReason) + ")"
	}
	return state
}

// routineMayChangeText is a routine's "Can make changes" for routine get: yes or no, and when the
// setting is on but cannot act now, why it runs read-only.
func routineMayChangeText(v api.RoutineView) string {
	if !v.MayChange {
		return "no"
	}
	if v.MayChangeActive != nil && !v.MayChangeActive.On {
		if v.MayChangeActive.Reason != nil && *v.MayChangeActive.Reason != "" {
			return "yes (runs read-only: " + escapeLine(*v.MayChangeActive.Reason) + ")"
		}
		return "yes (runs read-only)"
	}
	return "yes"
}

// routineMayChangeCell is the LIST's CHANGES cell: "-" when the routine does not make changes, "yes"
// when it may, "read-only" when it may but cannot act now (the bot left Act as me, or its council is
// older).
func routineMayChangeCell(v api.RoutineView) string {
	if !v.MayChange {
		return "-"
	}
	if v.MayChangeActive != nil && !v.MayChangeActive.On {
		return "read-only"
	}
	return "yes"
}

// routineCouncilText is a routine's council: the roster's display name, the pinned members, or the
// bot's default.
func routineCouncilText(c api.RoutineCouncil) string {
	var parts []string
	if c.Roster != nil {
		name := c.Roster.DisplayName
		if name == "" {
			name = c.Roster.Name
		}
		parts = append(parts, escapeLine(name))
	}
	if len(c.Members) > 0 {
		parts = append(parts, "pinned: "+routineJoined(c.Members))
	}
	if len(parts) == 0 {
		return "the bot's default"
	}
	return strings.Join(parts, " · ")
}

// routineJoined is a list of hub strings for one cell.
func routineJoined(list []string) string {
	parts := make([]string, 0, len(list))
	for _, s := range list {
		parts = append(parts, councilCell(s))
	}
	return strings.Join(parts, ",")
}

// routineLocalTimeZone is the local zone's IANA name when Go knows it, else UTC.
func routineLocalTimeZone() string {
	name := time.Local.String()
	if name == "" || name == "Local" {
		return "UTC"
	}
	if _, err := time.LoadLocation(name); err != nil {
		return "UTC"
	}
	return name
}

// ---------- routine list ----------

func newRoutineListCmd(e *cliEnv) *cobra.Command {
	var bot string
	var asJSON bool
	c := &cobra.Command{
		Use:   "list --bot <bot>",
		Short: "List a bot's routines: state, schedule, next and last run, tokens",
		Long: `List the routines of a TeknoirBot: each one's name, state, schedule, next and last run, the
tokens of the last run and the average of the last ten, the owner, and what needs attention (unread
notices, or a pause only a person can lift). A line on stderr sums up the bot's routines: how many
are active, the next run, the routine tokens spent today and the runs of the last hour.

--json prints the routines as the platform sent them.`,
		Example:      "  tnctl routine list --bot scout",
		SilenceUsage: true,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usageErr("routine list takes no arguments; name the bot with --bot, for example: tnctl routine list --bot scout")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rosterNeedsBot(cmd, bot, "routine list needs --bot <bot>: a routine belongs to one bot, for example: tnctl routine list --bot scout"); err != nil {
				return err
			}
			fl, _, _, err := e.targetClient()
			if err != nil {
				return err
			}
			l, raw, err := fl.Routines(cmd.Context(), bot)
			if err != nil {
				return routineError(err)
			}
			out, errw := cmd.OutOrStdout(), cmd.ErrOrStderr()
			if asJSON {
				return writeStructured(out, "json", raw)
			}
			return printRoutineList(out, errw, l, bot)
		},
	}
	c.Flags().StringVar(&bot, "bot", "", "the TeknoirBot whose routines to list")
	c.Flags().BoolVar(&asJSON, "json", false, "print the routines as the platform sent them, as JSON")
	return c
}

// printRoutineList prints the routines as a table, then the bot's summary line on stderr.
func printRoutineList(out, errw io.Writer, l *api.RoutinesList, bot string) error {
	if len(l.Routines) == 0 {
		_, _ = fmt.Fprintf(errw, "· no routines for %s\n", escapeLine(bot))
		if l.CanCreate.OK {
			_, _ = fmt.Fprintf(errw, "· tnctl routine create <name> --bot %s --prompt \"…\" --cron \"0 6 * * 1-5\" makes one\n", escapeLine(bot))
		}
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintf(tw, "NAME\tSTATE\tSCHEDULE\tNEXT\tLAST\tTOKENS\tOWNER\tCHANGES\tATTENTION\n")
	for _, v := range l.Routines {
		tokens := routineTokenOr(v.Tokens.LastRun) + "/" + routineTokenOr(v.Tokens.Avg10)
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", councilCell(v.Name), routineState(v),
			councilCell(routineScheduleText(v.Schedule)), routineNextRun(v.NextRunAt), councilCell(routineLastRun(v.LastRun)),
			tokens, routineOwner(v.Owner), routineMayChangeCell(v), councilCell(routineAttention(v)))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	parts := []string{fmt.Sprintf("%d of %d active", l.Summary.Active, l.Summary.ActiveLimit)}
	if l.Summary.NextRunAt != nil {
		parts = append(parts, "next run "+councilTime(*l.Summary.NextRunAt))
	}
	if l.Summary.Pool.PerDay > 0 {
		parts = append(parts, routineTokenText(l.Summary.Pool.TokensToday)+" of "+
			routineTokenText(l.Summary.Pool.PerDay)+" routine tokens today")
	}
	parts = append(parts, fmt.Sprintf("%d runs in the last hour of %d", l.Summary.RunsLastHour, l.Summary.RunsPerHourLimit))
	if l.Summary.Attention > 0 {
		parts = append(parts, fmt.Sprintf("%d need attention", l.Summary.Attention))
	}
	_, _ = fmt.Fprintf(errw, "· %s\n", strings.Join(parts, " · "))
	if l.Summary.Pool.HeldUntil != nil {
		_, _ = fmt.Fprintf(errw, "· the routine tokens for today are used; routines start again at %s\n",
			councilTime(*l.Summary.Pool.HeldUntil))
	}
	return nil
}

// ---------- routine get ----------

func newRoutineGetCmd(e *cliEnv) *cobra.Command {
	var bot string
	c := &cobra.Command{
		Use:   "get <name> --bot <bot>",
		Short: "Show one routine: its schedule, council, budget, next runs and prompt",
		Long: `Show one of a bot's routines: its state and owner, the schedule with the next 5 runs and the
daylight-saving note, the council and any pinned members, the budget, the tokens spent, the expiry,
the version, and the prompt when you may drive the bot.

-o json|yaml prints the routine as the platform answered it.`,
		Example:      "  tnctl routine get morning-fleet-digest --bot scout",
		SilenceUsage: true,
		Args:         argsRange(1, 1, "routine get needs one routine's name, for example: tnctl routine get morning-fleet-digest --bot scout"),
		RunE: func(cmd *cobra.Command, args []string) error {
			format, err := outputFormat()
			if err != nil {
				return err
			}
			if err := rosterNeedsBot(cmd, bot, "routine get needs --bot <bot>: a routine belongs to one bot, for example: tnctl routine get morning-fleet-digest --bot scout"); err != nil {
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
			d, raw, err := fl.Routine(cmd.Context(), bot, name)
			if err != nil {
				return routineError(err)
			}
			out := cmd.OutOrStdout()
			if format != "table" {
				return writeStructured(out, format, raw)
			}
			printRoutineGet(out, d, e.clock())
			return nil
		},
	}
	c.Flags().StringVar(&bot, "bot", "", "the TeknoirBot whose routine to show")
	return c
}

// printRoutineGet prints a routine as key: value lines, with the next runs below their own line. now
// is the time the relative age of the last check is counted from.
func printRoutineGet(out io.Writer, d *api.RoutineDetail, now time.Time) {
	line := func(key, value string) { _, _ = fmt.Fprintf(out, "%-12s%s\n", key+":", value) }
	shown := councilName(d.DisplayName)
	if shown == "" {
		shown = councilCell(d.Name)
	}
	line("routine", shown+" ("+councilCell(d.Name)+")")
	state := routineState(d.RoutineView)
	if d.State == "paused" && d.PausedDetail != nil && *d.PausedDetail != "" {
		state += ": " + hubText(*d.PausedDetail)
	}
	line("state", state)
	line("owner", routineOwner(d.Owner))
	schedule := routineScheduleText(d.Schedule)
	if d.Schedule.Kind == "cron" && d.Schedule.Text != "" {
		schedule += " (" + councilCell(d.Schedule.Cron) + ", " + councilCell(d.Schedule.TimeZone) + ")"
	}
	line("schedule", schedule)
	if d.Schedule.Kind == "problem" {
		line("Watches", routineProblemScheduleText(d.Schedule))
	}
	if d.Watch != nil {
		line("Watching", routineWatchText(*d.Watch, now))
	}
	line("council", routineCouncilText(d.Council))
	line("may change", routineMayChangeText(d.RoutineView))
	line("next run", routineNextRun(d.NextRunAt))
	if len(d.NextRuns) == 0 {
		line("next runs", "-")
	} else {
		line("next runs", councilTime(d.NextRuns[0]))
		for _, at := range d.NextRuns[1:] {
			_, _ = fmt.Fprintf(out, "%-12s%s\n", "", councilTime(at))
		}
	}
	if d.DSTNote != nil && *d.DSTNote != "" {
		line("dst", hubText(*d.DSTNote))
	}
	line("budget", routineTokenText(d.Budget.MaxTokens)+" tokens a run (hard cap "+
		routineTokenText(d.Budget.HardCap)+")")
	line("tokens", "last "+routineTokenOr(d.Tokens.LastRun)+", avg "+routineTokenOr(d.Tokens.Avg10)+
		", today "+routineTokenText(d.Tokens.Today))
	line("expires", councilTime(d.ExpiresAt))
	line("notify", escapeLine(d.Notify))
	line("version", strconv.Itoa(d.Version))
	if d.TemplateRef != nil {
		line("template", escapeLine(d.TemplateRef.Name))
	}
	if d.Prompt != nil && *d.Prompt != "" {
		text := terminalText(*d.Prompt)
		lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
		line("prompt", escapeLine(lines[0]))
		for _, l := range lines[1:] {
			_, _ = fmt.Fprintf(out, "%-12s%s\n", "", escapeLine(l))
		}
	}
}

// ---------- routine export ----------

func newRoutineExportCmd(e *cliEnv) *cobra.Command {
	var bot string
	var version int
	c := &cobra.Command{
		Use:   "export <name> --bot <bot>",
		Short: "Print one routine as YAML, to edit and apply again",
		Long: `Print one of a bot's routines as the council YAML file it was made from: its spec and its
status, as the platform exports it. --version exports an older version; the current one is exported
without it. Edit it and write it back with tnctl routine apply -f (the same as tnctl council apply).`,
		Example:      "  tnctl routine export morning-fleet-digest --bot scout > morning.yaml",
		SilenceUsage: true,
		Args:         argsRange(1, 1, "routine export needs one routine's name, for example: tnctl routine export morning-fleet-digest --bot scout"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rosterNeedsBot(cmd, bot, "routine export needs --bot <bot>: a routine belongs to one bot, for example: tnctl routine export morning-fleet-digest --bot scout"); err != nil {
				return err
			}
			name := args[0]
			if err := routineCheckName(name); err != nil {
				return err
			}
			if cmd.Flags().Changed("version") && version < 1 {
				return usageErr("--version is a whole number from 1")
			}
			fl, _, _, err := e.targetClient()
			if err != nil {
				return err
			}
			b, err := fl.RoutineExport(cmd.Context(), bot, name, version)
			if err != nil {
				return routineError(err)
			}
			_, err = cmd.OutOrStdout().Write(b)
			return err
		},
	}
	c.Flags().StringVar(&bot, "bot", "", "the TeknoirBot whose routine to export")
	c.Flags().IntVar(&version, "version", 0, "the version to export (default: the current one)")
	return c
}

// ---------- routine create ----------

// routineCreateFlags are routine create's flags.
type routineCreateFlags struct {
	bot, template, prompt, promptFile, cron, tz, roster, members string
	minSeverity                                                  string
	kinds, robots                                                []string
	openFor, quiet                                               time.Duration
	manual, noNotify, dryRun, mayChange, onProblem               bool
	maxTokens, expiresIn                                         int
}

// routineProblemKinds are the problem kinds a problem routine may watch, as the hub names them.
var routineProblemKinds = []string{
	"crash-loop", "image-pull", "not-running", "not-ready", "node-not-ready", "device-lost",
	"robot-offline", "high-memory", "high-cpu", "disk", "node-pressure", "other",
}

// routineProblemKind checks one --kinds value.
func routineProblemKind(kind string) error {
	for _, known := range routineProblemKinds {
		if kind == known {
			return nil
		}
	}
	return usageErr("%q is not a problem kind: use %s",
		kind, strings.Join(routineProblemKinds[:len(routineProblemKinds)-1], ", ")+" or "+routineProblemKinds[len(routineProblemKinds)-1])
}

// routineProblemFlagsCheck validates the problem flags routine create was given and trims their
// values. It runs whether or not --on-problem was given: a problem template may carry them too.
func routineProblemFlagsCheck(cmd *cobra.Command, f *routineCreateFlags) error {
	if cmd.Flags().Changed("kinds") {
		if len(f.kinds) == 0 {
			return usageErr("--kinds is a comma separated list of problem kinds")
		}
		for i, k := range f.kinds {
			f.kinds[i] = strings.TrimSpace(k)
			if err := routineProblemKind(f.kinds[i]); err != nil {
				return err
			}
		}
	}
	if cmd.Flags().Changed("min-severity") && f.minSeverity != "warning" && f.minSeverity != "critical" {
		return usageErr("--min-severity is warning or critical")
	}
	if cmd.Flags().Changed("robot") {
		if len(f.robots) == 0 {
			return usageErr("--robot is a robot's name")
		}
		if len(f.robots) > 20 {
			return usageErr("--robot takes at most 20 robots")
		}
		for _, r := range f.robots {
			if !isDNSLabel(r) {
				return usageErr("%q is not a robot name: use the robot's name, such as vision-station-01", r)
			}
		}
	}
	if cmd.Flags().Changed("open-for") && (f.openFor < 2*time.Minute || f.openFor > 240*time.Minute || f.openFor%time.Minute != 0) {
		return usageErr("--open-for is a whole number of minutes from 2 to 240")
	}
	if cmd.Flags().Changed("quiet") && (f.quiet < 15*time.Minute || f.quiet > 24*time.Hour || f.quiet%time.Minute != 0) {
		return usageErr("--quiet is a whole number of minutes from 15 to 1440")
	}
	return nil
}

// routineProblemDraft is the draft's problem schedule: only the kind and the fields the flags give, so
// the template's own stand where the routine has none of its own; the hub refuses a cron, zone or
// catch-up key on it.
func routineProblemDraft(cmd *cobra.Command, f routineCreateFlags) *api.RoutineDraftSchedule {
	s := &api.RoutineDraftSchedule{Kind: "problem"}
	if cmd.Flags().Changed("kinds") {
		s.Kinds = f.kinds
	}
	if cmd.Flags().Changed("min-severity") {
		s.MinSeverity = f.minSeverity
	}
	if cmd.Flags().Changed("robot") {
		s.Robots = f.robots
	}
	if cmd.Flags().Changed("open-for") {
		s.OpenForMinutes = int(f.openFor / time.Minute)
	}
	if cmd.Flags().Changed("quiet") {
		s.QuietMinutes = int(f.quiet / time.Minute)
	}
	return s
}

func newRoutineCreateCmd(e *cliEnv) *cobra.Command {
	var f routineCreateFlags
	c := &cobra.Command{
		Use:   "create <name> --bot <bot>",
		Short: "Create a routine from a prompt, a schedule and an optional template",
		Long: `Create a routine for a TeknoirBot: what it asks the bot's council, when it runs (a cron in a
time zone, when a problem opens on a robot the bot can see, or only when you run it), and which
council it asks. tnctl asks the platform to draft it, prints the draft (its name, schedule, next
runs, daylight-saving note, cost estimate and warnings), and saves it unless --dry-run.

A routine needs a prompt of at most 4000 characters, or a premade template that brings one; exactly
one of --cron, --manual and --on-problem, or a --template that brings a schedule. A routine's council
needs a reviewer (routines never run the Coder). Routines stop at their expiry (--expires-in days,
30 by default, 90 for --on-problem); renew one with tnctl routine renew.

--on-problem makes the routine run when a problem (an alert in the fleet's bell) opens on a robot the
bot can see, and stay open: --kinds picks which kinds start a run (the availability ones by default),
--min-severity warning (the default) or critical, --robot limits it to robots the routine watches,
--open-for how long a problem must be open first (2m to 240m, 10m by default), and --quiet the least
time between two of its problem runs (15m to 24h, 30m by default). A problem routine only reads: the
platform refuses --may-change.

--may-change is the routine's Can make changes: it runs at the bot's level and makes the changes its
prompt asks for, and a risky one waits for your OK in Notices. Only a bot at Act as me may run one,
so the platform refuses it otherwise.

The platform may refuse a field: tnctl prints each one as path: message and exits 5.`,
		Example: "  tnctl routine create fleet-digest --bot scout --prompt \"Summarize yesterday's fleet faults\" --cron \"0 6 * * 1-5\" --tz Europe/Stockholm\n" +
			"  tnctl routine create sweep --bot scout --template fleet-digest --cron \"0 */6 * * *\" --dry-run\n" +
			"  tnctl routine create triage --bot scout --template triage-problem\n" +
			"  tnctl routine create crash-watch --bot scout --prompt \"…\" --on-problem --kinds crash-loop,image-pull --open-for 5m",
		SilenceUsage: true,
		Args:         argsRange(1, 1, "routine create needs one routine's name, for example: tnctl routine create fleet-digest --bot scout --prompt \"…\" --cron \"0 6 * * 1-5\""),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRoutineCreate(cmd, e, args[0], f)
		},
	}
	c.Flags().StringVar(&f.bot, "bot", "", "the TeknoirBot to create the routine for")
	c.Flags().StringVar(&f.template, "template", "", "the premade routine to start from")
	c.Flags().StringVar(&f.prompt, "prompt", "", "what the routine asks the council")
	c.Flags().StringVar(&f.promptFile, "prompt-file", "", "read the prompt from a file (- for stdin)")
	c.Flags().StringVar(&f.cron, "cron", "", "when it runs, as a cron such as \"0 6 * * 1-5\"")
	c.Flags().BoolVar(&f.manual, "manual", false, "run only when asked: no schedule")
	c.Flags().BoolVar(&f.onProblem, "on-problem", false, "run when a problem opens on a robot the bot can see")
	c.Flags().StringSliceVar(&f.kinds, "kinds", nil, "the problem kinds that start a run, comma separated (default: the availability ones)")
	c.Flags().StringVar(&f.minSeverity, "min-severity", "", "the least severity that starts a run: warning or critical (default: warning)")
	c.Flags().StringArrayVar(&f.robots, "robot", nil, "limit the routine to this robot (repeatable; default: every robot the bot can see)")
	c.Flags().DurationVar(&f.openFor, "open-for", 0, "how long a problem must stay open before it starts a run, 2m to 240m (default: 10m)")
	c.Flags().DurationVar(&f.quiet, "quiet", 0, "the least time between two problem runs, 15m to 24h (default: 30m)")
	c.Flags().StringVar(&f.tz, "tz", "", "the schedule's time zone (default: this computer's)")
	c.Flags().StringVar(&f.roster, "roster", "", "the council it asks")
	c.Flags().StringVar(&f.members, "members", "", "pin these council members, comma separated")
	c.Flags().IntVar(&f.maxTokens, "max-tokens", 0, "the routine's soft token cap for one run (default: the platform's 250000)")
	c.Flags().BoolVar(&f.noNotify, "no-notify", false, "never send notices about its runs")
	c.Flags().BoolVar(&f.mayChange, "may-change", false,
		"let the routine make changes with the bot's access (Act as me only); risky changes wait for your OK in Notices")
	c.Flags().IntVar(&f.expiresIn, "expires-in", 0, "days until it stops (default: 30, 90 for --on-problem; 1 to 90)")
	c.Flags().BoolVar(&f.dryRun, "dry-run", false, "print the draft and write nothing")
	return c
}

// runRoutineCreate drafts a routine from the flags, prints the draft and saves it unless --dry-run.
func runRoutineCreate(cmd *cobra.Command, e *cliEnv, name string, f routineCreateFlags) error {
	if err := rosterNeedsBot(cmd, f.bot, "routine create needs --bot <bot>: a routine belongs to one bot, for example: tnctl routine create fleet-digest --bot scout --prompt \"…\" --cron \"0 6 * * 1-5\""); err != nil {
		return err
	}
	if err := routineCheckName(name); err != nil {
		return err
	}
	problemFlags := cmd.Flags().Changed("kinds") || cmd.Flags().Changed("min-severity") ||
		cmd.Flags().Changed("robot") || cmd.Flags().Changed("open-for") || cmd.Flags().Changed("quiet")
	if problemFlags {
		if err := routineProblemFlagsCheck(cmd, &f); err != nil {
			return err
		}
	}
	// Problem flags narrow a problem schedule only: without --on-problem they need a template that watches
	// problems and brings no --cron or --manual of its own, which would drop them.
	if problemFlags && !f.onProblem && (f.template == "" || f.cron != "" || f.manual) {
		return usageErr("--kinds, --min-severity, --robot, --open-for and --quiet are for a problem schedule: add --on-problem, or start from a template that watches problems")
	}
	schedules := 0
	for _, given := range []bool{f.cron != "", f.manual, f.onProblem} {
		if given {
			schedules++
		}
	}
	if schedules == 0 && f.template == "" {
		return usageErr("routine create needs a schedule: --cron \"0 6 * * 1-5\", --manual, --on-problem, or a --template that brings one")
	}
	if schedules > 1 {
		return usageErr("routine create takes one of --cron, --manual and --on-problem, not more than one")
	}
	promptChanged, fileChanged := cmd.Flags().Changed("prompt"), cmd.Flags().Changed("prompt-file")
	if promptChanged && fileChanged {
		return usageErr("routine create takes --prompt or --prompt-file, not both")
	}
	prompt := f.prompt
	if fileChanged {
		text, err := readManifest(cmd, f.promptFile)
		if err != nil {
			return err
		}
		prompt = text
	}
	if prompt == "" && f.template == "" {
		return usageErr("routine create needs a prompt (--prompt, or --prompt-file for a file or - for stdin), or a --template that brings one")
	}
	if f.onProblem && cmd.Flags().Changed("tz") {
		return usageErr("--tz is for a cron schedule: --on-problem runs when a problem opens")
	}
	if f.onProblem && f.mayChange {
		return usageErr("--may-change is for routines that make changes: routines started by a problem only read")
	}
	tz := f.tz
	if f.manual && cmd.Flags().Changed("tz") {
		return usageErr("--tz is for a cron schedule: --manual runs only when asked")
	}
	if f.manual || f.onProblem {
		tz = ""
	} else {
		if tz == "" {
			tz = routineLocalTimeZone()
		}
		if _, err := time.LoadLocation(tz); err != nil {
			return usageErr("--tz %q is not a time zone: use an IANA name such as Europe/Stockholm", tz)
		}
	}
	var members []string
	if cmd.Flags().Changed("members") {
		for _, m := range strings.Split(f.members, ",") {
			if m = strings.TrimSpace(m); m != "" {
				members = append(members, m)
			}
		}
		if len(members) == 0 {
			return usageErr("--members is a comma separated list of member slugs")
		}
	}
	if cmd.Flags().Changed("expires-in") && (f.expiresIn < 1 || f.expiresIn > 90) {
		return usageErr("--expires-in is a whole number of days from 1 to 90")
	}
	if cmd.Flags().Changed("max-tokens") && (f.maxTokens < 60_000 || f.maxTokens > 400_000) {
		return usageErr("--max-tokens is a whole number of tokens from 60000 to 400000")
	}
	req := api.RoutineDraftRequest{Template: f.template, Name: name, Prompt: prompt}
	if f.template == "" {
		req.DisplayName = routineDisplayName(name)
	}
	if f.roster != "" || len(members) > 0 {
		req.Council = &api.RoutineDraftCouncil{Roster: f.roster, Members: members}
	}
	if cmd.Flags().Changed("max-tokens") {
		req.Budget = &api.RoutineDraftBudget{MaxTokens: int64(f.maxTokens)}
	}
	fl, _, _, err := e.targetClient()
	if err != nil {
		return err
	}
	switch {
	case f.manual:
		req.Schedule = &api.RoutineDraftSchedule{Kind: "manual"}
	case f.cron != "":
		req.Schedule = &api.RoutineDraftSchedule{Kind: "cron", Cron: f.cron, TimeZone: tz}
	case f.onProblem:
		req.Schedule = routineProblemDraft(cmd, f)
	default:
		// The template's own schedule: a cron one runs in this zone, a manual one stays manual, and a
		// problem one keeps its fields but those the problem flags give.
		list, _, err := fl.Routines(cmd.Context(), f.bot)
		if err != nil {
			return routineError(err)
		}
		for _, t := range list.Templates {
			if t.Name != f.template {
				continue
			}
			switch t.Schedule.Kind {
			case "cron":
				req.Schedule = &api.RoutineDraftSchedule{Kind: "cron", TimeZone: tz}
			case "problem":
				if problemFlags {
					req.Schedule = routineProblemDraft(cmd, f)
				}
			}
		}
		if problemFlags && (req.Schedule == nil || req.Schedule.Kind != "problem") {
			return usageErr("--kinds, --min-severity, --robot, --open-for and --quiet are for a problem schedule: add --on-problem, or start from a template that watches problems")
		}
	}
	d, _, err := fl.DraftRoutine(cmd.Context(), f.bot, req)
	if err != nil {
		return routineError(err)
	}
	out, errw := cmd.OutOrStdout(), cmd.ErrOrStderr()
	if msg := routineDraftFields(d.Fields); msg != "" {
		return newErr(codeRejected, "%s", msg)
	}
	printRoutineDraft(out, errw, d, f.mayChange)
	if f.dryRun {
		_, _ = fmt.Fprintf(errw, "· dry run: nothing was written\n")
		return nil
	}
	spec := d.Spec
	if f.noNotify || cmd.Flags().Changed("expires-in") || f.mayChange {
		spec, err = routineSpecSet(spec, func(keys map[string]json.RawMessage) {
			if f.noNotify {
				keys["notify"] = json.RawMessage(`"never"`)
			}
			if cmd.Flags().Changed("expires-in") {
				keys["expiresInDays"] = json.RawMessage(strconv.Itoa(f.expiresIn))
			}
			// The hub's draft route does not take mayChange (a person's "Can make changes"); its spec
			// PUT does, and it alone decides whether the bot is at Act as me.
			if f.mayChange {
				keys["mayChange"] = json.RawMessage(`true`)
			}
		})
		if err != nil {
			return newErr(codeError, "the draft's spec could not be read: %v", err)
		}
	}
	zero := 0
	saved, _, err := fl.PutRoutine(cmd.Context(), f.bot, d.Name, api.RoutinePut{Spec: spec, ExpectVersion: &zero})
	if err != nil {
		return routineError(err)
	}
	action := hubText(saved.Action)
	if action == "" {
		action = "created"
	}
	_, _ = fmt.Fprintf(out, "%s routine %s (%s)\n", action, escapeLine(saved.Routine.Name), routineState(saved.Routine.RoutineView))
	return nil
}

// routineDraftFields is a draft's field refusals, one per line as "path: message"; "" for none.
func routineDraftFields(fields []api.CouncilField) string {
	lines := make([]string, 0, len(fields))
	for _, f := range fields {
		msg := hubText(f.Message)
		if msg == "" {
			continue
		}
		if f.Path == "" {
			lines = append(lines, msg)
			continue
		}
		lines = append(lines, escapeLine(f.Path)+": "+msg)
	}
	return strings.Join(lines, "\n")
}

// printRoutineDraft prints a draft: its name, schedule, next runs, daylight-saving note, whether it
// may make changes (when --may-change asked for that), estimate and the warnings, which go to stderr.
func printRoutineDraft(out, errw io.Writer, d *api.RoutineDraft, mayChange bool) {
	line := func(key, value string) { _, _ = fmt.Fprintf(out, "%-12s%s\n", key+":", value) }
	line("name", escapeLine(d.Name))
	schedule := api.RoutineSchedule{Kind: "manual"}
	var spec struct {
		Schedule api.RoutineSchedule `json:"schedule"`
	}
	if err := json.Unmarshal(d.Spec, &spec); err == nil {
		schedule = spec.Schedule
	}
	line("schedule", routineScheduleText(schedule))
	shown := make([]string, 0, len(d.NextRuns))
	for _, at := range d.NextRuns {
		if t, err := time.Parse(time.RFC3339, at); err == nil {
			shown = append(shown, councilTime(t.UnixMilli()))
			continue
		}
		shown = append(shown, escapeLine(at))
	}
	if len(shown) == 0 {
		line("next runs", "-")
	} else {
		line("next runs", shown[0])
		for _, at := range shown[1:] {
			_, _ = fmt.Fprintf(out, "%-12s%s\n", "", at)
		}
	}
	if d.DSTNote != nil && *d.DSTNote != "" {
		line("dst", hubText(*d.DSTNote))
	}
	if mayChange {
		line("may change", "yes")
	}
	line("estimate", routineEstimateText(d.Estimate))
	for _, w := range d.Warnings {
		if text := hubText(w); text != "" {
			_, _ = fmt.Fprintf(errw, "· warning: %s\n", text)
		}
	}
}

// routineSpecSet changes fields of a draft's spec and returns it as JSON.
func routineSpecSet(spec json.RawMessage, set func(map[string]json.RawMessage)) (json.RawMessage, error) {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(spec, &keys); err != nil {
		return nil, err
	}
	if keys == nil {
		keys = map[string]json.RawMessage{}
	}
	set(keys)
	return json.Marshal(keys)
}

// ---------- routine apply ----------

// newRoutineApplyCmd is "tnctl routine apply": the same command as tnctl council apply, under the
// routine group.
func newRoutineApplyCmd(e *cliEnv) *cobra.Command {
	c := newCouncilApplyCmd(e)
	c.Short = "Apply routines from a YAML file (the same as tnctl council apply)"
	c.Long = `Apply a routine file: routines (kind CouncilRoutine), with members and councils, as tnctl
routine export prints them. The platform checks every document and applies all of them or none;
tnctl sends the file as it is. This is the same command as tnctl council apply.`
	c.Example = "  tnctl routine export morning-fleet-digest --bot scout > morning.yaml\n" +
		"  tnctl routine apply -f morning.yaml"
	return c
}

// ---------- the group ----------

// newRoutineCmd is "tnctl routine": a person's commands for a TeknoirBot's routines.
func newRoutineCmd(e *cliEnv) *cobra.Command {
	c := &cobra.Command{
		Use:   "routine",
		Short: "Read and change a TeknoirBot's routines: its scheduled council runs",
		Long: `A routine is a question a TeknoirBot's council answers on a schedule: a prompt, a schedule in
a time zone (or none), and a council. Its runs are read-only and checked by the council's reviewer;
each run's chat stays after the routine is deleted.

  tnctl routine list|get|runs        a bot's routines and their runs
  tnctl routine create|apply|export  make one, write one from YAML, read one as YAML
  tnctl routine run|pause|resume     start one now, or stop and start its schedule
  tnctl routine renew|takeover       extend its expiry, or make yourself its owner
  tnctl routine delete|pause-all     delete one, or pause every routine of the bot
  tnctl routine notices              the notices its runs wrote for you

These are a person's commands: a TeknoirBot cannot run them.`,
		SilenceUsage: true,
		RunE:         func(cmd *cobra.Command, args []string) error { return cmd.Help() },
		Args:         councilGroupArgs,
	}
	c.AddCommand(newRoutineListCmd(e), newRoutineGetCmd(e), newRoutineCreateCmd(e), newRoutineApplyCmd(e),
		newRoutineExportCmd(e), newRoutineRunCmd(e), newRoutinePauseCmd(e), newRoutineResumeCmd(e),
		newRoutineRenewCmd(e), newRoutineTakeOverCmd(e), newRoutineDeleteCmd(e), newRoutinePauseAllCmd(e),
		newRoutineRunsCmd(e), newRoutineNoticesCmd(e))
	return c
}

func init() { rootCmd.AddCommand(newRoutineCmd(defaultEnv)) }
