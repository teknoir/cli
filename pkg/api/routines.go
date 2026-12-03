package api

// Go mirror of a TeknoirBot's routines (Stage 2, design 7.1-7.3): the routes below
// <Base>/bots/<bot>/routines and <Base>/bots/<bot>/notices. Field order follows the hub's views; a
// value the hub may send as null is a pointer.

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
)

// RoutineSchedule is how a routine runs: a cron in a zone, on demand only, or when a problem opens
// on a robot the bot can see.
type RoutineSchedule struct {
	Kind     string `json:"kind"` // cron, manual or problem
	Cron     string `json:"cron,omitempty"`
	TimeZone string `json:"timeZone,omitempty"`
	// CatchUp is latest or skip; it is not part of a view.
	CatchUp string `json:"catchUp,omitempty"`
	// Text is the schedule in words ("Weekdays 06:00"); empty on a draft's spec.
	Text string `json:"text,omitempty"`
	// A problem schedule's fields; empty on a cron or manual one.
	Kinds          []string `json:"kinds,omitempty"`       // the problem kinds that start a run
	MinSeverity    string   `json:"minSeverity,omitempty"` // warning or critical
	Robots         []string `json:"robots,omitempty"`      // empty: every robot the bot can see
	OpenForMinutes int      `json:"openForMinutes,omitempty"`
	QuietMinutes   int      `json:"quietMinutes,omitempty"`
}

// RoutineOwner is who owns a routine.
type RoutineOwner struct {
	Email       string `json:"email"`
	DisplayName string `json:"displayName"`
}

// RoutineRoster names the council a routine's council view points at.
type RoutineRoster struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
}

// RoutineCouncil is the council a routine runs with: a roster, a pin of members, or both.
type RoutineCouncil struct {
	// Roster is nil when the routine follows the bot's default council at each run.
	Roster *RoutineRoster `json:"roster"`
	// Members is the pinned member slugs; nil when the routine pins none.
	Members []string `json:"members"`
}

// RoutineTokens is what a routine has spent.
type RoutineTokens struct {
	LastRun *int64 `json:"lastRun"`
	Avg10   *int64 `json:"avg10"`
	Today   int64  `json:"today"`
}

// RoutineBudget is a routine's soft cap and the hard cap the platform enforces.
type RoutineBudget struct {
	MaxTokens int64 `json:"maxTokens"`
	HardCap   int64 `json:"hardCap"`
}

// RoutineMayChangeActive is whether a routine that may make changes can act now, and why not when it
// cannot (the bot is no longer at Act as me, or its council is older). Older hubs send neither this
// nor MayChange.
type RoutineMayChangeActive struct {
	On     bool    `json:"on"`
	Reason *string `json:"reason"`
}

// RoutineWatch is a problem routine's watch: how its poll went, and what it sees.
type RoutineWatch struct {
	Status       string `json:"status"`       // watching, or waiting on the platform
	CheckedAt    *int64 `json:"checkedAt"`    // the last check, in milliseconds; nil when none
	Open         int    `json:"open"`         // matching problems open now
	BeforeArmed  int    `json:"beforeArmed"`  // problems already open when the routine was armed
	DroppedToday int    `json:"droppedToday"` // problems that got no run today
}

// RoutineView is one routine as the list shows it, never its prompt.
type RoutineView struct {
	ID                  string          `json:"id"`
	Name                string          `json:"name"`
	DisplayName         string          `json:"displayName"`
	State               string          `json:"state"` // active, paused or expired
	PausedReason        *string         `json:"pausedReason"`
	PausedDetail        *string         `json:"pausedDetail"`
	Owner               RoutineOwner    `json:"owner"`
	Schedule            RoutineSchedule `json:"schedule"`
	Council             RoutineCouncil  `json:"council"`
	NextRunAt           *int64          `json:"nextRunAt"`
	LastRun             *RunView        `json:"lastRun"`
	ConsecutiveFailures int             `json:"consecutiveFailures"`
	ConsecutiveRunCaps  int             `json:"consecutiveRunCaps"`
	Tokens              RoutineTokens   `json:"tokens"`
	Budget              RoutineBudget   `json:"budget"`
	ExpiresAt           int64           `json:"expiresAt"`
	Notify              string          `json:"notify"` // always or never
	// MayChange is the routine's "Can make changes": it runs at the bot's level, and its risky
	// changes wait for the owner's OK in Notices. False on an older hub that does not send it.
	MayChange bool `json:"mayChange"`
	// MayChangeActive is whether that setting acts now, and why not; nil on an older hub.
	MayChangeActive *RoutineMayChangeActive `json:"mayChangeActive"`
	// Watch is a problem routine's watch; nil for a cron or manual routine and on an older hub.
	Watch   *RoutineWatch  `json:"watch,omitempty"`
	Unread  int            `json:"unread"`
	Version int            `json:"version"`
	CanEdit CouncilCanEdit `json:"canEdit"`
}

// RoutineVersion is one saved version of a routine.
type RoutineVersion struct {
	Version   int    `json:"version"`
	CreatedBy string `json:"createdBy"`
	CreatedAt int64  `json:"createdAt"`
}

// RoutineTemplateRef names the premade routine a routine was made from.
type RoutineTemplateRef struct {
	Name string `json:"name"`
}

// RoutineDetail is one routine with everything the inspector shows; Prompt is absent unless the
// viewer may drive the bot.
type RoutineDetail struct {
	RoutineView
	Prompt      *string             `json:"prompt"`
	ThreadID    string              `json:"threadId"`
	NextRuns    []int64             `json:"nextRuns"`
	DSTNote     *string             `json:"dstNote"`
	Versions    []RoutineVersion    `json:"versions"`
	CreatedBy   string              `json:"createdBy"`
	UpdatedBy   string              `json:"updatedBy"`
	UpdatedAt   int64               `json:"updatedAt"`
	TemplateRef *RoutineTemplateRef `json:"templateRef"`
	Warnings    []string            `json:"warnings"`
}

// RoutineRunError is a run's failure.
type RoutineRunError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// RoutineRunRole is one member's share of a run.
type RoutineRunRole struct {
	Role   string `json:"role"`
	Name   string `json:"name"`
	Tokens int64  `json:"tokens"`
}

// RoutineRunProblem is one problem that started a problem run, as the run's view lists it: never its
// title or its Prometheus labels, only the values the hub lets through.
type RoutineRunProblem struct {
	Ref      string `json:"ref"`
	Kind     string `json:"kind"`
	Severity string `json:"severity"`
	Robot    string `json:"robot"`
	App      string `json:"app,omitempty"`
	Since    string `json:"since,omitempty"` // RFC 3339, as the hub wrote it
}

// RunView is one run of a routine.
type RunView struct {
	ID           string           `json:"id"`
	Trigger      string           `json:"trigger"` // cron, catchup, manual, retry or problem
	SlotAt       *int64           `json:"slotAt"`
	MissedBefore int              `json:"missedBefore"`
	Attempt      int              `json:"attempt"`
	RetryOf      *string          `json:"retryOf"`
	RetryRunID   *string          `json:"retryRunId"`
	State        string           `json:"state"`
	TurnState    *string          `json:"turnState"`
	Reason       *string          `json:"reason"`
	Class        *string          `json:"class"`
	Partial      bool             `json:"partial"`
	Error        *RoutineRunError `json:"error"`
	TurnID       *string          `json:"turnId"`
	Tokens       int64            `json:"tokens"`
	Calls        int              `json:"calls"`
	CreatedAt    int64            `json:"createdAt"`
	DispatchedAt *int64           `json:"dispatchedAt"`
	SettledAt    *int64           `json:"settledAt"`
	DurationMs   *int64           `json:"durationMs"`
	RequestedBy  *string          `json:"requestedBy"`
	WaitGate     *string          `json:"waitGate"`
	// Roles is filled only for the bot's creator or a teamspace admin.
	Roles []RoutineRunRole `json:"roles"`
	// Problems are the problems that started a trigger=problem run; empty for any other run.
	Problems []RoutineRunProblem `json:"problems,omitempty"`
}

// RoutinePool is the bot's routine token pool for the day.
type RoutinePool struct {
	TokensToday int64  `json:"tokensToday"`
	PerDay      int64  `json:"perDay"`
	HeldUntil   *int64 `json:"heldUntil"`
}

// RoutinesSummary is the list's summary line.
type RoutinesSummary struct {
	Active           int         `json:"active"`
	ActiveLimit      int         `json:"activeLimit"`
	RunsLastHour     int         `json:"runsLastHour"`
	RunsPerHourLimit int         `json:"runsPerHourLimit"`
	Pool             RoutinePool `json:"pool"`
	NextRunAt        *int64      `json:"nextRunAt"`
	Attention        int         `json:"attention"`
}

// RoutineTemplate is one premade routine, as the list offers it.
type RoutineTemplate struct {
	Name        string          `json:"name"`
	DisplayName string          `json:"displayName"`
	Description string          `json:"description"`
	Schedule    RoutineSchedule `json:"schedule"`
	Estimate    int64           `json:"estimate"`
	Budget      int64           `json:"budget"`
}

// RoutinesList is the answer of GET bots/<bot>/routines.
type RoutinesList struct {
	Routines  []RoutineView     `json:"routines"`
	Summary   RoutinesSummary   `json:"summary"`
	Templates []RoutineTemplate `json:"templates"`
	CanCreate CouncilCanEdit    `json:"canCreate"`
}

// Notice is one notice a routine's runs wrote for this viewer.
type Notice struct {
	ID          string  `json:"id"`
	Topic       string  `json:"topic"`
	Severity    string  `json:"severity"`
	Title       string  `json:"title"`
	Description *string `json:"description"`
	Link        *string `json:"link"`
	RoutineID   *string `json:"routineId"`
	CreatedAt   int64   `json:"createdAt"`
	ReadAt      *int64  `json:"readAt"`
	SavedAt     *int64  `json:"savedAt"`
}

// RoutineDraftCouncil is the council a draft is made with.
type RoutineDraftCouncil struct {
	Roster  string   `json:"roster,omitempty"`
	Members []string `json:"members,omitempty"`
}

// RoutineDraftSchedule is the schedule a draft is made with.
type RoutineDraftSchedule struct {
	Kind     string `json:"kind"`
	Cron     string `json:"cron,omitempty"`
	TimeZone string `json:"timeZone,omitempty"`
	// A problem schedule's fields: each is left out unless given, so the template's own stands.
	Kinds          []string `json:"kinds,omitempty"`
	MinSeverity    string   `json:"minSeverity,omitempty"`
	Robots         []string `json:"robots,omitempty"`
	OpenForMinutes int      `json:"openForMinutes,omitempty"`
	QuietMinutes   int      `json:"quietMinutes,omitempty"`
}

// MarshalJSON writes a manual schedule with its cron, zone and catch-up explicitly null: the draft
// overlays what it is sent on the template's schedule, and a null clears the template's, where a
// missing key would keep it (and the hub refuses a manual schedule that has one). A problem schedule
// carries only its kind and the problem fields that are set: the hub refuses every key a problem
// schedule does not have, nulls included, and a kind change there replaces the template's schedule.
func (s RoutineDraftSchedule) MarshalJSON() ([]byte, error) {
	switch s.Kind {
	case "manual":
		return []byte(`{"kind":"manual","cron":null,"timeZone":null,"catchUp":null}`), nil
	case "problem":
		type problem struct {
			Kind           string   `json:"kind"`
			Kinds          []string `json:"kinds,omitempty"`
			MinSeverity    string   `json:"minSeverity,omitempty"`
			Robots         []string `json:"robots,omitempty"`
			OpenForMinutes int      `json:"openForMinutes,omitempty"`
			QuietMinutes   int      `json:"quietMinutes,omitempty"`
		}
		return json.Marshal(problem{
			Kind: s.Kind, Kinds: s.Kinds, MinSeverity: s.MinSeverity, Robots: s.Robots,
			OpenForMinutes: s.OpenForMinutes, QuietMinutes: s.QuietMinutes,
		})
	}
	type plain struct {
		Kind     string `json:"kind"`
		Cron     string `json:"cron,omitempty"`
		TimeZone string `json:"timeZone,omitempty"`
	}
	return json.Marshal(plain{Kind: s.Kind, Cron: s.Cron, TimeZone: s.TimeZone})
}

// RoutineDraftBudget is the budget a draft is made with.
type RoutineDraftBudget struct {
	MaxTokens int64 `json:"maxTokens"`
}

// RoutineDraftRequest is the body of POST bots/<bot>/routines/draft. Empty fields are left out so the
// template's own values show through.
type RoutineDraftRequest struct {
	Template    string                `json:"template,omitempty"`
	Name        string                `json:"name,omitempty"`
	DisplayName string                `json:"displayName,omitempty"`
	Prompt      string                `json:"prompt,omitempty"`
	Council     *RoutineDraftCouncil  `json:"council,omitempty"`
	Schedule    *RoutineDraftSchedule `json:"schedule,omitempty"`
	Budget      *RoutineDraftBudget   `json:"budget,omitempty"`
}

// RoutineEstimate is what a routine is expected to cost.
type RoutineEstimate struct {
	TokensPerRun int64   `json:"tokensPerRun"`
	PerDay       int64   `json:"perDay"`
	PoolShare    float64 `json:"poolShare"`
	Source       string  `json:"source"` // runs, template or budget
}

// RoutineDraft is the answer of POST bots/<bot>/routines/draft. Spec is the normalized spec to send
// back unchanged in a RoutinePut.
type RoutineDraft struct {
	Name     string          `json:"name"`
	Spec     json.RawMessage `json:"spec"`
	NextRuns []string        `json:"nextRuns"`
	DSTNote  *string         `json:"dstNote"`
	Estimate RoutineEstimate `json:"estimate"`
	Warnings []string        `json:"warnings"`
	Fields   []CouncilField  `json:"fields"`
}

// RoutinePut is the body of a routine's PUT. ExpectVersion nil leaves the key out; 0 refuses an
// existing routine.
type RoutinePut struct {
	Spec          json.RawMessage `json:"spec"`
	ExpectVersion *int            `json:"expectVersion,omitempty"`
}

// RoutineSave is the answer of a routine's PUT: the routine as it now is, and what the write did.
type RoutineSave struct {
	Routine RoutineDetail `json:"routine"`
	Action  string        `json:"action"`
}

// RoutineTakeover is the answer of a routine's takeover: the routine and the save's warnings.
type RoutineTakeover struct {
	Routine  RoutineView `json:"routine"`
	Warnings []string    `json:"warnings"`
}

// RoutineRuns is one page of a routine's runs; Next is the cursor for the next page, nil at the end.
type RoutineRuns struct {
	Runs []RunView `json:"runs"`
	Next *string   `json:"next"`
}

// RoutinePauseAll is the answer of Pause all: how many routines were paused and runs cancelled.
type RoutinePauseAll struct {
	Paused    int `json:"paused"`
	Cancelled int `json:"cancelled"`
}

// BotRoutinePath is the path of a bot's routine routes below Base.
func BotRoutinePath(bot string, rest ...string) string {
	return strings.Join(append([]string{"bots", url.PathEscape(bot), "routines"}, rest...), "/")
}

// botNoticePath is the path of a bot's notices below Base.
func botNoticePath(bot string, rest ...string) string {
	return strings.Join(append([]string{"bots", url.PathEscape(bot), "notices"}, rest...), "/")
}

// routineAnswer is an answer that carries one routine view under "routine".
type routineAnswer struct {
	Routine RoutineView `json:"routine"`
}

// routineDetailAnswer is an answer that carries a routine detail under "routine".
type routineDetailAnswer struct {
	Routine RoutineDetail `json:"routine"`
}

// routineRunAnswer is an answer that carries one run under "run".
type routineRunAnswer struct {
	Run RunView `json:"run"`
}

// Routines lists the bot's routines with the summary, the premade routines and whether the viewer
// may create one.
func (f *Fleet) Routines(ctx context.Context, bot string) (*RoutinesList, json.RawMessage, error) {
	l, raw, err := decode[RoutinesList](f.Do(ctx, "GET", BotRoutinePath(bot), nil, nil))
	return &l, raw, err
}

// DraftRoutine costs a routine from the fields a create sends and answers its normalized spec. It
// writes nothing.
func (f *Fleet) DraftRoutine(ctx context.Context, bot string, req RoutineDraftRequest) (*RoutineDraft, json.RawMessage, error) {
	d, raw, err := decode[RoutineDraft](f.Do(ctx, "POST", BotRoutinePath(bot, "draft"), nil, req))
	return &d, raw, err
}

// PutRoutine creates or updates one of the bot's routines.
func (f *Fleet) PutRoutine(ctx context.Context, bot, name string, body RoutinePut) (*RoutineSave, json.RawMessage, error) {
	s, raw, err := decode[RoutineSave](f.Do(ctx, "PUT", BotRoutinePath(bot, url.PathEscape(name)), nil, body))
	return &s, raw, err
}

// Routine returns one of the bot's routines with its next runs and versions.
func (f *Fleet) Routine(ctx context.Context, bot, name string) (*RoutineDetail, json.RawMessage, error) {
	a, raw, err := decode[routineDetailAnswer](f.Do(ctx, "GET", BotRoutinePath(bot, url.PathEscape(name)), nil, nil))
	return &a.Routine, raw, err
}

// DeleteRoutine deletes one of the bot's routines; its chat stays.
func (f *Fleet) DeleteRoutine(ctx context.Context, bot, name string) error {
	_, err := f.Do(ctx, "DELETE", BotRoutinePath(bot, url.PathEscape(name)), nil, nil)
	return err
}

// PauseRoutine pauses one of the bot's routines.
func (f *Fleet) PauseRoutine(ctx context.Context, bot, name string) (*RoutineView, json.RawMessage, error) {
	a, raw, err := decode[routineAnswer](f.Do(ctx, "POST", BotRoutinePath(bot, url.PathEscape(name), "pause"), nil, nil))
	return &a.Routine, raw, err
}

// ResumeRoutine resumes one of the bot's paused routines.
func (f *Fleet) ResumeRoutine(ctx context.Context, bot, name string) (*RoutineView, json.RawMessage, error) {
	a, raw, err := decode[routineAnswer](f.Do(ctx, "POST", BotRoutinePath(bot, url.PathEscape(name), "resume"), nil, nil))
	return &a.Routine, raw, err
}

// RenewRoutine extends one of the bot's routines' expiry; days nil keeps the platform's default.
func (f *Fleet) RenewRoutine(ctx context.Context, bot, name string, days *int) (*RoutineView, json.RawMessage, error) {
	var body any
	if days != nil {
		body = struct {
			Days int `json:"days"`
		}{Days: *days}
	}
	a, raw, err := decode[routineAnswer](f.Do(ctx, "POST", BotRoutinePath(bot, url.PathEscape(name), "renew"), nil, body))
	return &a.Routine, raw, err
}

// TakeOverRoutine makes the viewer a routine's owner; expectVersion is the version it was read at.
func (f *Fleet) TakeOverRoutine(ctx context.Context, bot, name string, expectVersion int) (*RoutineTakeover, json.RawMessage, error) {
	body := struct {
		ExpectVersion int `json:"expectVersion"`
	}{ExpectVersion: expectVersion}
	t, raw, err := decode[RoutineTakeover](f.Do(ctx, "POST", BotRoutinePath(bot, url.PathEscape(name), "takeover"), nil, body))
	return &t, raw, err
}

// RunRoutine starts a run of one of the bot's routines now and returns it.
func (f *Fleet) RunRoutine(ctx context.Context, bot, name string) (*RunView, json.RawMessage, error) {
	return f.RunRoutineWithProblem(ctx, bot, name, "")
}

// RunRoutineWithProblem is RunRoutine for a problem routine: problem names the problem the run is to
// try, and the hub refuses one that is not open or that the routine does not watch. An empty problem
// sends no body, as RunRoutine does.
func (f *Fleet) RunRoutineWithProblem(ctx context.Context, bot, name, problem string) (*RunView, json.RawMessage, error) {
	var body any
	if problem != "" {
		body = struct {
			Problem string `json:"problem"`
		}{Problem: problem}
	}
	a, raw, err := decode[routineRunAnswer](f.Do(ctx, "POST", BotRoutinePath(bot, url.PathEscape(name), "run"), nil, body))
	return &a.Run, raw, err
}

// RoutineRuns lists one of the bot's routine's runs, newest first. Limit is 1 to 50 (0: the hub's
// default); before is a run id to continue after, "" for the first page.
func (f *Fleet) RoutineRuns(ctx context.Context, bot, name string, limit int, before string) (*RoutineRuns, json.RawMessage, error) {
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if before != "" {
		q.Set("before", before)
	}
	r, raw, err := decode[RoutineRuns](f.Do(ctx, "GET", BotRoutinePath(bot, url.PathEscape(name), "runs"), q, nil))
	return &r, raw, err
}

// CancelRoutineRun cancels one of a routine's pending or dispatched runs.
func (f *Fleet) CancelRoutineRun(ctx context.Context, bot, name, run string) (*RunView, json.RawMessage, error) {
	a, raw, err := decode[routineRunAnswer](f.Do(ctx, "POST", BotRoutinePath(bot, url.PathEscape(name), "runs", url.PathEscape(run), "cancel"), nil, nil))
	return &a.Run, raw, err
}

// RoutineExport returns the hub's export of one of the bot's routines as YAML; version 0 exports the
// current one.
func (f *Fleet) RoutineExport(ctx context.Context, bot, name string, version int) ([]byte, error) {
	q := url.Values{}
	if version > 0 {
		q.Set("version", strconv.Itoa(version))
	}
	raw, err := f.Do(ctx, "GET", BotRoutinePath(bot, url.PathEscape(name), "export"), q, nil)
	if err != nil {
		return nil, err
	}
	return []byte(raw), nil
}

// PauseAllRoutines pauses every active routine of the bot and cancels its running work.
func (f *Fleet) PauseAllRoutines(ctx context.Context, bot string) (*RoutinePauseAll, json.RawMessage, error) {
	p, raw, err := decode[RoutinePauseAll](f.Do(ctx, "POST", BotRoutinePath(bot, "pause-all"), nil, nil))
	return &p, raw, err
}

// RoutineNotices lists the viewer's notices for the bot, newest first; unread asks only the unread
// ones.
func (f *Fleet) RoutineNotices(ctx context.Context, bot string, unread bool) ([]Notice, json.RawMessage, error) {
	q := url.Values{}
	if unread {
		q.Set("unread", "1")
	}
	a, raw, err := decode[struct {
		Notices []Notice `json:"notices"`
	}](f.Do(ctx, "GET", botNoticePath(bot), q, nil))
	return a.Notices, raw, err
}

// MarkRoutineNoticesRead marks notices read: those in ids, or every notice the viewer can see when
// all is true.
func (f *Fleet) MarkRoutineNoticesRead(ctx context.Context, bot string, ids []string, all bool) error {
	body := struct {
		IDs []string `json:"ids,omitempty"`
		All bool     `json:"all,omitempty"`
	}{IDs: ids, All: all}
	_, err := f.Do(ctx, "POST", botNoticePath(bot, "read"), nil, body)
	return err
}
