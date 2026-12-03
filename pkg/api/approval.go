package api

// A TeknoirBot's writes may wait for a person's OK: the platform answers a risky write with HTTP 428
// and an approval the person decides in the bot's chat. The client polls the approval, and when it
// is approved the platform runs the stored request itself and this client returns that result as the
// call's own.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// The approval wait: how long a bot's command waits for a person's answer, counted from the start of
// the tnctl process so the whole command stays inside the caller's own time limit.
const (
	// DefaultApprovalWait is how long a bot's command waits when $TNCTL_APPROVAL_WAIT is not set.
	DefaultApprovalWait = 100 * time.Second
	// MaxApprovalWait caps the wait, whatever the variable or --timeout asks.
	MaxApprovalWait = 20 * time.Minute
	// envApprovalWait is the variable that sets the wait (a Go duration; 0 means do not wait).
	envApprovalWait = "TNCTL_APPROVAL_WAIT"
)

// ApprovalPollInterval is how long the client waits between two reads of an approval. It is a
// variable so tests need not sleep.
var ApprovalPollInterval = 2 * time.Second

// ProcessStart is when this tnctl process started. The approval wait counts from it, so a command's
// whole run stays inside the caller's time limit. cmd's Execute sets it; a zero value means now.
var ProcessStart time.Time

// ApprovalPending is a risky write the platform holds for a person's OK. It is what the bot client
// returns for a 428 with an approval body that is not yet decided.
type ApprovalPending struct {
	ID        string
	Kind      string // platform, host or device; "" when the 428 body carried none
	Live      bool
	Summary   string
	Reason    string
	ExpiresAt Time
	// Message is the platform's own message (error.message), cleaned for a terminal.
	Message string
}

// Error is what tnctl prints: where the approval is, and what to do next.
func (e *ApprovalPending) Error() string {
	summary := e.summary()
	if e.Live {
		if e.Kind == "device" {
			// A device approval is not a stored write the platform runs: the same device command,
			// sent again, is what keeps waiting and what runs once the person approves.
			return "Waiting for the person's OK on approval " + e.ID + ": " + summary +
				". Run the same device command again (tnctl exec, logs, ansible, ...) to keep waiting; do not use tnctl approval wait for it."
		}
		return "Waiting for the person's OK on approval " + e.ID + ": " + summary +
			`. Run "tnctl approval wait ` + e.ID + `" to keep waiting; do not run the command again.`
	}
	return "Asked for the person's OK on approval " + e.ID + ": " + summary +
		". It runs when they approve it; nothing to do now."
}

func (e *ApprovalPending) summary() string {
	if s := cleanMessage(e.Summary); s != "" {
		return s
	}
	return "no summary"
}

// ApprovalDeclined is an approval a person refused, or one that expired before anyone answered.
type ApprovalDeclined struct {
	ID        string
	State     string // denied or expired
	Summary   string
	DecidedBy string
}

// Error is what tnctl prints.
func (e *ApprovalDeclined) Error() string {
	summary := cleanMessage(e.Summary)
	if summary == "" {
		summary = "no summary"
	}
	if e.State == "expired" {
		return "Approval " + e.ID + " expired before anyone answered (" + summary + ")."
	}
	return "The person said no to approval " + e.ID + " (" + summary + ")."
}

// ApprovalApproved is a host or device approval the person approved. The bot's computer runs a host
// command, and a device command runs from the same check sent again, once: so the wait ends at the
// approval.
type ApprovalApproved struct {
	ID   string
	Kind string // host or device
}

// Error is what tnctl prints: the one step that runs the command.
func (e *ApprovalApproved) Error() string {
	if e.Kind == "device" {
		return "Approved: run the same device command again now; it runs once."
	}
	return `Approved: run the same "tnctl host run" again now; it runs once.`
}

// Time is a timestamp the hub may send as an ISO 8601 string or as epoch milliseconds; it keeps the
// text it was sent as.
type Time string

// UnmarshalJSON takes a string, a number or null.
func (t *Time) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*t = Time(s)
		return nil
	}
	var n json.Number
	if json.Unmarshal(b, &n) == nil {
		*t = Time(n.String())
		return nil
	}
	if string(bytes.TrimSpace(b)) == "null" {
		*t = ""
		return nil
	}
	return errors.New("a timestamp is not text or a number")
}

// ApprovalResult is what the platform ran for an approval, or why it could not.
type ApprovalResult struct {
	// Status is the stored request's HTTP status (a platform approval), or the command's exit code
	// (a host approval, `by: computer`).
	Status int `json:"status"`
	// Body is the stored request's response body, as text or as JSON: for a host approval, the
	// command's output.
	Body json.RawMessage `json:"body"`
	// By says who ran it: the hub (a platform write) or the bot's computer (a host command).
	By string `json:"by,omitempty"`
	// Exit and Output are the host command's answers, from an answer that carries them directly.
	// A host approval that sends them as status and body is read into these too (hostResultOf).
	Exit   *int   `json:"exit,omitempty"`
	Output string `json:"output,omitempty"`
}

// hostResultOf reads a host approval's result as tnctl shows it: the hub keeps the command's exit
// code in status and its output in body (`by: computer`). An answer that carries exit and output
// itself is kept as it came, so both shapes read the same.
func hostResultOf(r *ApprovalResult) *ApprovalResult {
	if r == nil {
		return nil
	}
	if r.Exit == nil && (r.By == "computer" || r.Status != 0) {
		exit := r.Status
		r.Exit = &exit
	}
	if r.Output == "" && len(bytes.TrimSpace(r.Body)) > 0 && string(bytes.TrimSpace(r.Body)) != "null" {
		r.Output = string(rawResultBody(r.Body))
	}
	return r
}

// RawBody is the stored response body: a JSON string is its content, anything else the body itself.
func (r *ApprovalResult) RawBody() json.RawMessage { return rawResultBody(r.Body) }

// Approval is one approval as the bot API's GET /council/approvals/<id> shows it.
type Approval struct {
	ID        string          `json:"id"`
	Kind      string          `json:"kind"` // platform, host or device
	State     string          `json:"state"`
	Live      bool            `json:"live"`
	ExpiresAt Time            `json:"expiresAt"`
	Summary   string          `json:"summary"`
	Reason    string          `json:"reason"`
	DecidedBy string          `json:"decidedBy"`
	DecidedAt Time            `json:"decidedAt"`
	Result    *ApprovalResult `json:"result"`
}

// parseApprovalPending reads the 428 body of a held write. It reports false for a 428 that carries no
// approval, which stays a plain *Error.
func parseApprovalPending(body []byte) (*ApprovalPending, bool) {
	var v struct {
		Error    *struct{ Name, Message string } `json:"error"`
		Approval *struct {
			ID        string `json:"id"`
			Kind      string `json:"kind"`
			Live      bool   `json:"live"`
			ExpiresAt Time   `json:"expiresAt"`
			Summary   string `json:"summary"`
			Reason    string `json:"reason"`
		} `json:"approval"`
	}
	if json.Unmarshal(body, &v) != nil || v.Approval == nil || v.Approval.ID == "" {
		return nil, false
	}
	p := &ApprovalPending{
		ID:        v.Approval.ID,
		Kind:      v.Approval.Kind,
		Live:      v.Approval.Live,
		Summary:   cleanMessage(v.Approval.Summary),
		Reason:    cleanMessage(v.Approval.Reason),
		ExpiresAt: v.Approval.ExpiresAt,
	}
	if v.Error != nil {
		p.Message = cleanMessage(v.Error.Message)
	}
	return p, true
}

// ApprovalWait is the wait $TNCTL_APPROVAL_WAIT asks for: the default when it is unset or unreadable,
// 0 for no wait, and at most MaxApprovalWait. It is for the commands that wait without polling an
// approval, such as a host command's own re-send loop.
func ApprovalWait() time.Duration { return approvalWait() }

// ApprovalDeadline is when a wait of d ends, counted from the start of this tnctl process.
func ApprovalDeadline(d time.Duration) time.Time { return approvalDeadline(d) }

// approvalWait is the wait $TNCTL_APPROVAL_WAIT asks for: the default when it is unset or unreadable,
// 0 for no wait, and at most MaxApprovalWait.
func approvalWait() time.Duration {
	v := strings.TrimSpace(os.Getenv(envApprovalWait))
	if v == "" {
		return DefaultApprovalWait
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return DefaultApprovalWait
	}
	return capApprovalWait(d)
}

// capApprovalWait keeps a wait within 0 … MaxApprovalWait.
func capApprovalWait(d time.Duration) time.Duration {
	if d < 0 {
		return 0
	}
	if d > MaxApprovalWait {
		return MaxApprovalWait
	}
	return d
}

// approvalDeadline is when a wait of d ends, counted from the start of the process.
func approvalDeadline(d time.Duration) time.Time {
	start := ProcessStart
	if start.IsZero() {
		start = time.Now()
	}
	return start.Add(d)
}

// apiBase is the bot API's base (https://…/api/device/bot/v1): the fleet root without its /fleet.
func (f *Fleet) apiBase() string {
	return strings.TrimSuffix(f.rootURL(), "/fleet")
}

// approvalURL is the route of one approval.
func (f *Fleet) approvalURL(id string) string {
	return f.apiBase() + "/council/approvals/" + url.PathEscape(id)
}

// Approval reads one approval. It is the bot's own: a person's fleet client has no such route.
func (f *Fleet) Approval(ctx context.Context, id string) (*Approval, json.RawMessage, error) {
	if !f.bot {
		return nil, nil, ErrNotBotFleet
	}
	token, err := f.Token(ctx)
	if err != nil {
		return nil, nil, err
	}
	v, raw, err := decode[Approval](f.do(ctx, "GET", f.approvalURL(id), token, nil))
	if err == nil && (v.Kind == "host" || v.Kind == "device") {
		v.Result = hostResultOf(v.Result)
	}
	return &v, raw, err
}

// WaitApproval polls one approval until it is decided or timeout is over (< 0: the environment's
// wait). It returns the approval as last read. A decided one returns no error but the caller must
// read its state: done, failed, denied or expired. One that is still pending returns
// *ApprovalPending; a refused or unknown one returns the platform's *Error.
func (f *Fleet) WaitApproval(ctx context.Context, id string, timeout time.Duration) (*Approval, json.RawMessage, error) {
	if timeout < 0 {
		timeout = approvalWait()
	} else {
		timeout = capApprovalWait(timeout)
	}
	return f.awaitApproval(ctx, "GET", f.approvalURL(id), id, timeout)
}

// waitApproval is what Do and DoRoot call after a live 428: it polls the approval and returns what
// the held request itself would have answered.
func (f *Fleet) waitApproval(ctx context.Context, method, heldURL, id string, wait time.Duration) (json.RawMessage, error) {
	_, raw, err := f.awaitApproval(ctx, method, heldURL, id, wait)
	return raw, err
}

// awaitApproval polls id every ApprovalPollInterval until it is final or wait is over. method and
// heldURL name the request that was held, for a failed result's error.
func (f *Fleet) awaitApproval(ctx context.Context, method, heldURL, id string, wait time.Duration) (*Approval, json.RawMessage, error) {
	deadline := approvalDeadline(wait)
	var last *Approval
	for {
		if f.OnApprovalPoll != nil {
			f.OnApprovalPoll()
		}
		view, _, err := f.Approval(ctx, id)
		if err == nil {
			last = view
			if done, raw, oerr := f.approvalOutcome(method, heldURL, view); done {
				return view, raw, oerr
			}
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			return last, nil, ctxErr
		} else if !retryablePoll(err) {
			return last, nil, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return last, nil, pendingOf(id, last)
		}
		pause := ApprovalPollInterval
		if pause > remaining {
			pause = remaining
		}
		if err := sleepContext(ctx, pause); err != nil {
			return last, nil, err
		}
	}
}

// approvalOutcome classifies one read of an approval: done when it is final.
func (f *Fleet) approvalOutcome(method, heldURL string, v *Approval) (bool, json.RawMessage, error) {
	switch v.State {
	case "approved":
		// A host command is run by the bot's computer, not the hub: an approved one stays approved
		// until the same command is asked again, so there is nothing more to wait for. A device
		// command is the same: the caller sends the identical device check again, which the platform
		// answers with a grant and approval.state=executing. A platform write is approved and then
		// executed by the hub, which is the answer to wait for.
		if v.Kind == "host" || v.Kind == "device" {
			return true, nil, &ApprovalApproved{ID: v.ID, Kind: v.Kind}
		}
	case "executing":
		// A device approval's command is already running (the same command, from another ask):
		// this one must not run it too, and no answer will ever come.
		if v.Kind == "device" {
			return true, nil, &DeviceApprovalRunning{ID: v.ID, Summary: v.Summary}
		}
	case "done":
		if v.Kind == "device" {
			// An approval that already ran is never a successful wait: the command may have run
			// with its own result, but it was not this ask that ran it.
			return true, nil, &DeviceApprovalRan{ID: v.ID, Summary: v.Summary}
		}
		if v.Result == nil {
			return true, nil, nil
		}
		return true, rawResultBody(v.Result.Body), nil
	case "failed":
		if v.Kind == "host" {
			// A host command that exited non-zero: the stored status is its exit code and the body
			// its output, not a replay the platform refused.
			return true, nil, nil
		}
		if v.Kind == "device" {
			return true, nil, &DeviceApprovalRan{ID: v.ID, Summary: v.Summary}
		}
		return true, nil, FailedApprovalError(method, v)
	case "denied", "expired":
		return true, nil, &ApprovalDeclined{ID: v.ID, State: v.State, Summary: cleanMessage(v.Summary), DecidedBy: cleanMessage(v.DecidedBy)}
	}
	return false, nil, nil
}

// pendingOf is the error of an approval that is still pending when the wait is over.
func pendingOf(id string, v *Approval) *ApprovalPending {
	p := &ApprovalPending{ID: id}
	if v != nil {
		p = &ApprovalPending{ID: v.ID, Kind: v.Kind, Live: v.Live, Summary: cleanMessage(v.Summary), Reason: cleanMessage(v.Reason), ExpiresAt: v.ExpiresAt}
	}
	return p
}

// ApprovalFailed is a write the person approved and the platform ran, and that the platform then
// refused: the stored status is the answer, and nothing waits for a person. It is not a login
// problem, whatever the status is.
type ApprovalFailed struct {
	ID     string
	Status int
	Body   json.RawMessage
}

// Error is what tnctl prints: the platform's own message, never the advice to log in or re-create
// the bot.
func (e *ApprovalFailed) Error() string {
	_, msg := parseErrorBody(e.Body)
	if msg == "" {
		if body := cleanMessage(strings.TrimSpace(string(e.Body))); body != "" {
			msg = body
		}
	}
	if msg == "" {
		msg = "HTTP " + strconv.Itoa(e.Status)
	}
	msg = strings.TrimRight(msg, ".")
	return "The approved change failed: " + msg + "."
}

// FailedApprovalError builds the error of a failed approval from its stored status and body. method
// is kept for the call sites that name the held request; the failure itself is the stored answer.
func FailedApprovalError(method string, v *Approval) error {
	_ = method
	status, body := http.StatusInternalServerError, json.RawMessage(nil)
	if v.Result != nil {
		if v.Result.Status > 0 {
			status = v.Result.Status
		}
		body = rawResultBody(v.Result.Body)
	}
	return &ApprovalFailed{ID: v.ID, Status: status, Body: body}
}

// rawResultBody is the stored response body. A platform that stored it as text sends a JSON string;
// its content is the response body itself.
func rawResultBody(b json.RawMessage) json.RawMessage {
	t := bytes.TrimSpace(b)
	if len(t) >= 2 && t[0] == '"' {
		var s string
		if json.Unmarshal(t, &s) == nil {
			return json.RawMessage(s)
		}
	}
	return b
}

// retryablePoll reports whether a failed read of an approval is worth another try: a network error,
// a 5xx, a 429 or a 408. A 404 and the other refusals end the wait.
func retryablePoll(err error) bool {
	var ae *Error
	if errors.As(err, &ae) {
		return ae.Status >= 500 || ae.Status == http.StatusTooManyRequests || ae.Status == http.StatusRequestTimeout
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne)
}

// sleepContext waits d or until ctx ends.
func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
