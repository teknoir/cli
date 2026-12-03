package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"

	"github.com/teknoir/cli/pkg/api"
	"github.com/teknoir/cli/pkg/auth"
	"github.com/teknoir/cli/pkg/config"
)

// Exit codes of the commands that agents drive (robots, config, exec, logs, approval, host). They
// are part of the interface: scripts branch on them. Listed in `tnctl config --help` and
// `tnctl approval --help`.
//
// 10 and 11 are the approval codes: 10 means a risky write waits for a person's OK (live: run
// "tnctl approval wait <id>"; not live: it runs when they approve it), 11 means the person said no
// or the approval expired, including a write refused a moment after their no (a 429
// ApprovalDeclinedRecently). "tnctl host run" is the one command whose result is another command's
// exit code: it turns a command's own 6, 8, 9, 10 or 11 into 1, so those codes always mean the
// refusals and approvals they mean for tnctl.
const (
	codeOK        = 0
	codeError     = 1 // anything else
	codeUsage     = 2 // wrong arguments or flags, ambiguous resource name
	codeNotFound  = 3 // robot, device or resource does not exist
	codeTimeout   = 4 // --wait or the request timed out
	codeRejected  = 5 // the platform refused the change: validation, invalid, no-target
	codeAuth      = 6 // not logged in, login expired (JSON code "session_expired"), token rejected, or not allowed
	codeUnhealthy = 7 // applied, but the workload fails (Job failed, CrashLoopBackOff, ImagePullBackOff)
	codeConflict  = 8 // someone else changed the same thing; try again
	codeRateLimit = 9 // too many requests: wait the Retry-After time and run it again
	// codeWaiting is a risky write the platform holds for a person's OK: the bot waits, or asks again
	// later with "tnctl approval wait".
	codeWaiting = 10
	// codeDeclined is an approval the person said no to, or one that expired before anyone answered.
	codeDeclined = 11
)

var codeNames = map[int]string{
	codeError:     "error",
	codeUsage:     "usage",
	codeNotFound:  "not_found",
	codeTimeout:   "timeout",
	codeRejected:  "rejected",
	codeAuth:      "auth",
	codeUnhealthy: "unhealthy",
	codeConflict:  "conflict",
	codeRateLimit: "rate_limited",
	codeWaiting:   "approval_pending",
	codeDeclined:  "approval_declined",
}

// codeSessionExpiredName is the JSON error code of an expired login (exit code codeAuth).
const codeSessionExpiredName = "session_expired"

// approvalDeclinedRecentlyName is the platform's error name of a write refused because the person
// said no to the same request a moment ago (a 429, exit code codeDeclined).
const approvalDeclinedRecentlyName = "ApprovalDeclinedRecently"

// msgApprovalDeclinedRecently is what tnctl prints for that refusal.
const msgApprovalDeclinedRecently = "The person said no to this a moment ago; ask them before you try again."

// codeDeviceDisabledName is the JSON error code of a device that a teamspace admin disabled.
const codeDeviceDisabledName = "device_disabled"

// cliError is an error with an exit code.
type cliError struct {
	code int
	err  error
}

func (e *cliError) Error() string { return e.err.Error() }
func (e *cliError) Unwrap() error { return e.err }

func newErr(code int, format string, args ...any) *cliError {
	return &cliError{code: code, err: fmt.Errorf(format, args...)}
}

func usageErr(format string, args ...any) *cliError { return newErr(codeUsage, format, args...) }

// classify gives err an exit code: API statuses, a missing login and timeouts.
func classify(err error) error {
	if err == nil {
		return nil
	}
	var ce *cliError
	if errors.As(err, &ce) {
		return err
	}
	var ee *exitError
	if errors.As(err, &ee) {
		return err
	}
	var de *deviceDisabledError
	if errors.As(err, &de) {
		// the device is not reachable until an admin enables it: a refusal, not a transport failure
		return &cliError{code: codeRejected, err: err}
	}
	if errors.Is(err, auth.ErrSessionExpired) {
		// the refresh token is dead: same exit code as "not logged in", the action is the same
		return &cliError{code: codeAuth, err: &auth.SessionExpiredError{Cause: err}}
	}
	if errors.Is(err, auth.ErrNotLoggedIn) {
		return &cliError{code: codeAuth, err: errors.New("not logged in: run tnctl login")}
	}
	if errors.Is(err, api.ErrBotKey) || errors.Is(err, api.ErrBotAPIInsecure) {
		// A bot's key problem is an auth problem: the same action as a dead login, the bot is re-created
		// or its API address fixed.
		return &cliError{code: codeAuth, err: err}
	}
	var af *api.ApprovalFailed
	if errors.As(err, &af) {
		// An approved write the platform ran and refused: its stored status picks the code as for a
		// normal write, and it is never the "re-create the bot" advice, whatever the status is.
		return &cliError{code: approvalFailureCode(af.Status), err: af}
	}
	if on, _, _, _ := botEnabled(); on {
		var ae *api.Error
		if errors.As(err, &ae) && ae.Status == http.StatusUnauthorized {
			// "run tnctl login" is advice a bot cannot take: its key comes from its computer, and only a
			// person can re-create the bot. The platform's own words say why it refused.
			if ae.Detail != "" {
				return newErr(codeAuth, "the bot API did not accept the bot's key (%s): ask a person to re-create the bot", ae.Detail)
			}
			return newErr(codeAuth, "the bot API did not accept the bot's key: ask a person to re-create the bot")
		}
	}
	var ap *api.ApprovalPending
	if errors.As(err, &ap) {
		return &cliError{code: codeWaiting, err: err}
	}
	var aa *api.ApprovalApproved
	if errors.As(err, &aa) {
		// A host approval the person approved: the same host command, asked again, runs it. Exit 10,
		// as for a write still waiting, with its own message.
		return &cliError{code: codeWaiting, err: err}
	}
	var ad *api.ApprovalDeclined
	if errors.As(err, &ad) {
		return &cliError{code: codeDeclined, err: err}
	}
	var dar *api.DeviceApprovalRan
	if errors.As(err, &dar) {
		// A device approval that already ran is never a successful wait: the same code as a no.
		return &cliError{code: codeDeclined, err: err}
	}
	var drun *api.DeviceApprovalRunning
	if errors.As(err, &drun) {
		// The same approved command is already running: this one must not run it too.
		return &cliError{code: codeConflict, err: err}
	}
	var up *api.UnsupportedPlatformError
	if errors.As(err, &up) {
		// not a mistake in the arguments, but the exit code scripts expect for "this cannot work as asked"
		return &cliError{code: codeUsage, err: err}
	}
	var ae *api.Error
	if errors.As(err, &ae) {
		if ae.Status == http.StatusTooManyRequests && ae.Code == approvalDeclinedRecentlyName {
			// The person said no to this request a moment ago: the same answer as their no, and never
			// the plain 429's wait-and-retry.
			return newErr(codeDeclined, "%s", msgApprovalDeclinedRecently)
		}
		code := codeError
		switch {
		case ae.IsAuth():
			code = codeAuth
		case ae.Status == http.StatusNotFound:
			code = codeNotFound
		case ae.Status == http.StatusConflict:
			code = codeConflict
		case ae.Status == http.StatusTooManyRequests:
			code = codeRateLimit
		case ae.Status == http.StatusBadRequest, ae.Status == http.StatusUnprocessableEntity:
			code = codeRejected
		case ae.Status == http.StatusRequestTimeout, ae.Status == http.StatusGatewayTimeout:
			code = codeTimeout
		}
		return &cliError{code: code, err: err}
	}
	if errors.Is(err, context.Canceled) {
		return &cliError{code: codeError, err: errors.New("interrupted")}
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return &cliError{code: codeTimeout, err: fmt.Errorf("the request timed out: %w", err)}
	}
	return err
}

// approvalFailureCode is the exit code of a failed replay's stored status, as the same status
// answers for a normal write: 404 is 3, 400 and 422 are 5, 401 and 403 are 6, 409 is 8, 429 is 9,
// anything else 1.
func approvalFailureCode(status int) int {
	switch status {
	case http.StatusNotFound:
		return codeNotFound
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return codeRejected
	case http.StatusUnauthorized, http.StatusForbidden:
		return codeAuth
	case http.StatusConflict:
		return codeConflict
	case http.StatusTooManyRequests:
		return codeRateLimit
	}
	return codeError
}

// exitCodeOf is the process exit code for an error returned by a command.
func exitCodeOf(err error) int {
	if err == nil {
		return codeOK
	}
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	var ce *cliError
	if errors.As(classify(err), &ce) {
		return ce.code
	}
	return codeError
}

// writeError prints err as `Error: message`, or as {"error":{"code","message"}} for -o json.
func writeError(w io.Writer, err error, format string) {
	code := exitCodeOf(err)
	expired := errors.Is(err, auth.ErrSessionExpired)
	detail := ""
	if expired {
		var se *auth.SessionExpiredError
		if errors.As(err, &se) {
			detail = se.Detail() // what the platform answered, for --debug
		}
		err = classify(err) // the fixed "run tnctl login" message, not the token endpoint's text
	}
	if format == "json" {
		name := codeNames[code]
		if name == "" {
			name = "error"
		}
		if expired {
			// same exit code as "auth", its own name: agents can tell "log in again" from "not allowed"
			name = codeSessionExpiredName
		}
		var de *deviceDisabledError
		if errors.As(err, &de) {
			// same exit code as "rejected", its own name: the device can be enabled again
			name = codeDeviceDisabledName
		}
		body := map[string]any{"code": name, "message": err.Error()}
		var ae *api.Error
		if errors.As(err, &ae) && ae.RetryAfter > 0 {
			body["retryAfter"] = ae.RetryAfter
		}
		b, _ := json.Marshal(map[string]any{"error": body})
		fmt.Fprintln(w, string(b))
		return
	}
	fmt.Fprintln(w, "Error:", err)
	if detail != "" && config.Debug {
		_, _ = fmt.Fprintln(w, "Debug: login service said:", detail)
	}
}
