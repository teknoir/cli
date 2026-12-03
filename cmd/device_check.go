package cmd

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/teknoir/cli/pkg/api"
)

// This file is the device half of a council turn: the one check every device command asks the
// platform first, the confirm loop around it, and the small side channels (the act report, the last
// output, the temporary directories) that go with it. See
// plans/teknoirbot/council-v2-stage3-act/stage3b-contracts.md, sections 1 and 8.

// deviceCheckRun is one device command through the check.
type deviceCheckRun struct {
	Fleet *api.Fleet
	Req   api.DeviceCheckRequest
	// Run is the command itself, with the grant the check allowed.
	Run func(grant string) error
	// Tail holds the run's last output, for an approval's result (nil: no output is posted).
	Tail *tailWriter
	// PostResult posts the approval's result after an approved run. Config wait does not: the
	// approval covers the whole wait, which runs after the check, and the waiter posts it.
	PostResult bool
	// Approved receives the approval id whose command this tnctl ran (nil: not kept).
	Approved *string
	// LastAnswer receives the verb, decision, class and approval of each check answer (nil: not
	// kept). Config wait rewrites the act report from it after its children have exited (contract 8).
	LastAnswer func(verb, decision, class, approval string)
}

// runDeviceChecked is one device command through the check: ask, follow a confirm to its answer,
// then run with the grant, and post the approval's result once after an approved run.
func runDeviceChecked(ctx context.Context, fl *api.Fleet, req api.DeviceCheckRequest, run func(grant string) error, tail *tailWriter) error {
	return deviceCheckRun{Fleet: fl, Req: req, Run: run, Tail: tail, PostResult: true}.do(ctx)
}

func (r deviceCheckRun) do(ctx context.Context) error {
	wait := api.ApprovalWait()
	approved := ""
	for {
		ans, _, err := r.Fleet.DeviceCheck(ctx, r.Req)
		if err != nil {
			return deviceCheckHTTPError(err)
		}
		writeActReport(r.Req.Verb, ans.Decision, ans.Class, approvalID(ans.Approval))
		if r.LastAnswer != nil {
			r.LastAnswer(r.Req.Verb, ans.Decision, ans.Class, approvalID(ans.Approval))
		}
		switch ans.Decision {
		case "allow":
			if ans.Grant == nil || strings.TrimSpace(ans.Grant.Token) == "" {
				return newErr(codeError, "the platform allowed the command without a device grant")
			}
			if ans.Approval != nil && ans.Approval.ID != "" {
				approved = ans.Approval.ID
			}
			runErr := r.Run(ans.Grant.Token)
			writeActReport(r.Req.Verb, ans.Decision, ans.Class, approved)
			if approved != "" {
				if r.Approved != nil {
					*r.Approved = approved
				}
				if r.PostResult {
					postApprovalResult(r.Fleet, approved, runErr, r.Tail)
				}
			}
			return deviceRunExit(runErr)
		case "confirm":
			if ans.Approval == nil || ans.Approval.ID == "" {
				return newErr(codeError, "the platform asked for an approval but sent none")
			}
			view, _, werr := r.Fleet.WaitApproval(ctx, ans.Approval.ID, wait)
			var ap *api.ApprovalApproved
			var pending *api.ApprovalPending
			var running *api.DeviceApprovalRunning
			var ran *api.DeviceApprovalRan
			var declined *api.ApprovalDeclined
			switch {
			case errors.As(werr, &ap):
				// The person approved it: the identical check, sent again, answers allow with the
				// grant and approval.state=executing.
				continue
			case errors.As(werr, &pending):
				return newErr(codeWaiting, "Waiting for the person's OK (approval %s): %s. Run the same command again to keep waiting.",
					pending.ID, approvalSummary(pending.Summary))
			case errors.As(werr, &running):
				return newErr(codeConflict, "already running for that approval")
			case errors.As(werr, &ran), errors.As(werr, &declined):
				return newErr(codeDeclined, "%s", werr)
			case werr != nil:
				return classify(werr)
			case view != nil && view.State == "approved":
				continue
			default:
				state := ""
				if view != nil {
					state = view.State
				}
				return newErr(codeDeclined, "the approval already ran (%s)", orDash(state))
			}
		case "refuse":
			msg := strings.TrimSpace(ans.Message)
			if msg == "" {
				msg = "the platform refused the command (" + orDash(ans.Code) + ")"
			}
			return newErr(deviceRefusalCode(ans.Code), "%s", msg)
		default:
			return newErr(codeError, "unexpected answer from the device check: %q", ans.Decision)
		}
	}
}

// approvalID is the id of an answer's approval, or "".
func approvalID(a *api.Approval) string {
	if a == nil {
		return ""
	}
	return a.ID
}

// postApprovalResult posts the outcome of an approved run once (contract 7.4). A failed post is
// not the command's failure: the card can still be read from the bot's chat.
func postApprovalResult(fl *api.Fleet, id string, runErr error, tail *tailWriter) {
	out := ""
	if tail != nil {
		out = tail.String()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = fl.ApprovalResult(ctx, id, resultExit(runErr), out)
}

// resultExit is the exit status an approval's card shows. A command killed by --timeout posts 124
// (as timeout(1) does), never the killed process's -1; a run through ansible posts the tool's own
// status, never the code tnctl mapped it to; a command a signal interrupted posts 130.
func resultExit(err error) int {
	var to *commandTimedOut
	if errors.As(err, &to) {
		return 124
	}
	var te *botToolExit
	if errors.As(err, &te) {
		return te.code
	}
	return exitCodeOf(err)
}

// codeInterrupted is the exit status of a command that a signal to tnctl ended (the council turn
// ended, or the run's time was up): the shell's convention, never a command's own answer.
const codeInterrupted = 130

// interrupted is a device command that a signal ended. Its killed ssh says nothing, so it is never
// the -1 or the 255 the side channel could make of it.
func interrupted() error { return newErr(codeInterrupted, "interrupted") }

// commandTimedOut is a device command that ran past --timeout and was killed. As a *cliError it is
// exit 4; an approval's result posts 124 for it.
type commandTimedOut struct{ d time.Duration }

func (e *commandTimedOut) Error() string {
	return fmt.Sprintf("the command ran past --timeout %s", e.d)
}

// timedOut is commandTimedOut as tnctl returns it: exit code 4.
func timedOut(d time.Duration) error {
	return &cliError{code: codeTimeout, err: &commandTimedOut{d: d}}
}

// deviceRunExit maps a command's own exit code: 6, 8, 9, 10 and 11 always mean tnctl's own answers,
// never a command's, so a remote one of them becomes exit 1 (as for tnctl host run).
func deviceRunExit(err error) error {
	if err == nil {
		return nil
	}
	var ee *exitError
	if errors.As(err, &ee) && hostReservedExit(ee.code) {
		return newErr(codeError, "the command itself exited %d", ee.code)
	}
	return err
}

// newDeviceCheckRequest builds the body of a check from the turn's environment.
func newDeviceCheckRequest(verb string, devices []string, root bool, command string, seconds int) api.DeviceCheckRequest {
	turn, claim, _ := deviceTurn()
	req := api.DeviceCheckRequest{
		Turn:         turn,
		Claim:        claim,
		BotNamespace: strings.TrimSpace(os.Getenv(envBotNamespace)),
		BotName:      strings.TrimSpace(os.Getenv(envBotName)),
		Verb:         verb,
		Devices:      devices,
		Root:         root,
		Command:      command,
		Seconds:      seconds,
	}
	if m := strings.TrimSpace(os.Getenv("TEKNOIRBOT_MEMBER")); botMember.MatchString(m) {
		req.Member = m
	}
	return req
}

// botMember is the form of $TEKNOIRBOT_MEMBER the check takes (contract 1.2).
var botMember = regexp.MustCompile(`^[a-z0-9][a-z0-9:_-]{0,63}$`)

// deviceSeconds turns a duration into the check's whole seconds, 1 to 600.
func deviceSeconds(d time.Duration) int {
	secs := int((d + time.Second - 1) / time.Second)
	return min(max(secs, 1), 600)
}

// deviceRefusalCode is the exit code of a device check refusal (contract 1.6).
func deviceRefusalCode(code string) int {
	switch code {
	case "turn_closed", "device_access_off", "no_device_access", "bot_computer", "no_exec", "forbidden_path", "unattended":
		return codeAuth
	case "device_unknown":
		return codeNotFound
	case "already_running":
		return codeConflict
	case "too_many_approvals", "too_many_grants":
		return codeRateLimit
	case "declined_recently":
		return codeDeclined
	}
	return codeError
}

// deviceCheckHTTPError maps a failed device check call (contracts 1.6 and 2.2).
func deviceCheckHTTPError(err error) error {
	if errors.Is(err, api.ErrDeviceAccessUnsupported) {
		return newErr(codeAuth, "%s", err)
	}
	var ae *api.Error
	if errors.As(err, &ae) {
		switch {
		case ae.Status == 400 || ae.Status == 413:
			return newErr(codeUsage, "%s", deviceMessage(ae, "the platform refused the device check as malformed"))
		case ae.Status == 429:
			return &cliError{code: codeRateLimit, err: err}
		case ae.Status == 503 || ae.Status >= 500:
			return newErr(codeError, "device access is not available right now; try again")
		}
	}
	return classify(err)
}

// deviceMessage is the platform's own sentence, or def.
func deviceMessage(ae *api.Error, def string) string {
	if s := strings.TrimSpace(ae.Message); s != "" {
		return s
	}
	return def
}

// deviceGrantError maps a failed in-process grant route (login, ssh-sign, tunnel-ticket) to tnctl's
// answer (contracts 2.2 and 5.3), shaped like deviceCheckHTTPError: a 400 is tnctl's own mistake
// (exit 2, not classify's 5), a 403 with a code is that code's text, and a 5xx is "try again".
func deviceGrantError(err error, namespace, device string) error {
	if errors.Is(err, api.ErrDeviceAccessUnsupported) {
		return newErr(codeAuth, "%s", err)
	}
	var ae *api.Error
	if errors.As(err, &ae) {
		switch {
		case ae.Status == 400 || ae.Status == 413:
			return newErr(codeUsage, "%s", deviceMessage(ae, "the platform refused the device request as malformed"))
		case ae.Status == 401:
			// The bot's key was refused: only a person can re-create the bot.
			if detail := strings.TrimSpace(ae.Detail); detail != "" {
				return newErr(codeAuth, "the bot API did not accept the bot's key (%s): ask a person to re-create the bot", detail)
			}
			return newErr(codeAuth, "the bot API did not accept the bot's key: ask a person to re-create the bot")
		case ae.Status == 403:
			if ae.Code != "" {
				return deviceRefusal(ae.Status, ae.Code, ae.Message, namespace, device)
			}
			return newErr(codeAuth, "%s", deviceMessage(ae, "the bot may not reach this device"))
		case ae.Status == 429:
			return &cliError{code: codeRateLimit, err: err}
		case ae.Status == 503 || ae.Status >= 500:
			return newErr(codeError, "device tunnels are not available right now; try again")
		}
	}
	return classify(err)
}

// deviceRefusal maps a {status, code} refusal from a device route or the hub (contracts 2.2 and
// 5.3) to tnctl's answer. A known code's own text and exit code win; the status picks the code only
// for a code tnctl does not know (an old or newer hub).
func deviceRefusal(status int, code, message, namespace, device string) error {
	switch code {
	case "bot_clients_off", "device_access_off", "device_tunnels_off":
		return newErr(codeAuth, "device tunnels for TeknoirBots are off on this platform")
	case "device_tunnels_unavailable":
		return newErr(codeError, "device tunnels are not available right now; try again")
	case "ticket_invalid":
		return newErr(codeAuth, "the device tunnel ticket was not accepted; run the command again")
	case "bot_access", "forbidden", "posture":
		// The hub's refusal of this bot client session: the hint says what to do about it.
		return newErr(codeAuth, "%s", wgHint(code, namespace, device))
	case "session_limit", "rate_limited":
		return newErr(codeRateLimit, "too many bot tunnels; try again")
	}
	switch {
	case strings.HasPrefix(code, "grant_"), code == "no_write", code == "no_exec", code == "no_device_access",
		code == "device_tunnel_refused":
		// Backstage's definitive refusal of a tunnel ticket: each code has its own text.
		return newErr(codeAuth, "%s", (&botAccessDenied{code: code, message: message}).Error())
	case strings.HasPrefix(code, "device_"), strings.HasPrefix(code, "service_"), strings.HasPrefix(code, "session_"),
		code == "not_enrolled", code == "reenroll", code == "enroll_closed", code == "enroll_conflict",
		code == "pending_approval", code == "attest_required", code == "port_not_allowed", code == "replay",
		code == "unauthenticated":
		// The hub refused the device, not the bot: a transport answer (exit 1), or 6 when the hub
		// itself said the caller may not (403).
		c := codeError
		if status == http.StatusForbidden || status == http.StatusUnauthorized {
			c = codeAuth
		}
		return newErr(c, "%s", wgHint(code, namespace, device))
	}
	def := "device tunnels are not available right now; try again"
	if strings.TrimSpace(message) != "" {
		def = strings.TrimSpace(message)
	}
	switch status {
	case 400, 413:
		return newErr(codeUsage, "%s", def)
	case 401, 403:
		return newErr(codeAuth, "%s", def)
	case 404:
		return newErr(codeNotFound, "%s", def)
	case 409:
		return newErr(codeConflict, "%s", def)
	case 429:
		return newErr(codeRateLimit, "%s", def)
	}
	return newErr(codeError, "%s", def)
}

// parseSSHSignature parses the platform's signature blob: string alg || string sig, nothing after.
func parseSSHSignature(b []byte, alg string) (*ssh.Signature, error) {
	read := func(off int) (string, int, error) {
		if off+4 > len(b) {
			return "", 0, errors.New("the signature blob is short")
		}
		n := int(binary.BigEndian.Uint32(b[off : off+4]))
		off += 4
		if n < 0 || off+n > len(b) {
			return "", 0, errors.New("the signature blob is not well formed")
		}
		return string(b[off : off+n]), off + n, nil
	}
	format, off, err := read(0)
	if err != nil {
		return nil, err
	}
	blob, off, err := read(off)
	if err != nil {
		return nil, err
	}
	if off != len(b) {
		return nil, errors.New("the signature blob has trailing bytes")
	}
	if format != alg {
		return nil, fmt.Errorf("the platform signed with %q, want %q", format, alg)
	}
	return &ssh.Signature{Format: format, Blob: []byte(blob)}, nil
}

// tailWriter keeps the last max bytes written to it.
type tailWriter struct {
	mu  sync.Mutex
	buf []byte
	max int
}

const approvalOutputBytes = 16 << 10

func (t *tailWriter) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.max <= 0 {
		t.max = approvalOutputBytes
	}
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tailWriter) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// actReport is the side channel the council daemon reads after a turn's tnctl exits (contract 8).
type actReport struct {
	V        int     `json:"v"`
	Verb     string  `json:"verb"`
	Decision string  `json:"decision"`
	Class    *string `json:"class"`
	Approval *string `json:"approval"`
}

// writeActReport writes the report of one check answer, when the daemon gave a path. A failure is
// ignored: the file is a side channel, never the command's answer.
func writeActReport(verb, decision, class, approval string) {
	path := strings.TrimSpace(os.Getenv(envActReport))
	if path == "" {
		return
	}
	r := actReport{V: 1, Verb: verb, Decision: decision}
	if class != "" {
		r.Class = &class
	}
	if approval != "" {
		r.Approval = &approval
	}
	b, err := json.Marshal(r)
	if err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(b)
	_ = f.Close()
}

// writeStatusFile writes a wg-proxy refusal for the parent: {"status":<http>,"code":"<code>|hub
// reason"} (contract 5.4). O_NOFOLLOW means a planted symlink is neither followed nor replaced.
func writeStatusFile(path string, status int, code string) {
	if path == "" {
		return
	}
	b, err := json.Marshal(struct {
		Status int    `json:"status"`
		Code   string `json:"code"`
	}{status, code})
	if err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(b)
	_ = f.Close()
}

// readStatusFile reads what a wg-proxy child wrote. ok is false when nothing usable is there.
func readStatusFile(path string) (status int, code string, ok bool) {
	if path == "" {
		return 0, "", false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, "", false
	}
	var v struct {
		Status int    `json:"status"`
		Code   string `json:"code"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return 0, "", false
	}
	if v.Status == 0 && v.Code == "" {
		return 0, "", false
	}
	return v.Status, v.Code, true
}

// botChildEnv is the environment of a child that may reach a device: the grant is added (and only
// there), and the act report and the user's own ssh agent are taken out. ssh never forwards a
// variable, so the grant does not reach the device.
func botChildEnv(grant string) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case envBotDeviceGrant, envActReport, "SSH_AUTH_SOCK":
			continue
		}
		env = append(env, kv)
	}
	return append(env, envBotDeviceGrant+"="+grant)
}

// deviceGrantKey carries a grant from a command that passed the check to the shell it opens.
type deviceGrantKey struct{}

func withDeviceGrant(ctx context.Context, grant string) context.Context {
	return context.WithValue(ctx, deviceGrantKey{}, grant)
}

func deviceGrantFromContext(ctx context.Context) string {
	s, _ := ctx.Value(deviceGrantKey{}).(string)
	return s
}

// botTmpMaxAge is how old a device command's temporary directory may be before the next command
// removes it: a killed tnctl leaves its directory behind.
const botTmpMaxAge = 15 * time.Minute

// botTmpPrefixes are the per-run directories a bot's device commands make: SSH shells and port
// forwards (tnctl-wg-*), and ansible runs (tnctl-ansible-*, contract 8).
var botTmpPrefixes = []string{"tnctl-wg-", "tnctl-ansible-"}

// sweepBotTmpDirs removes this user's stale device temporary directories older than 15 minutes, at
// the start of a bot's device command. A symlink is never followed.
func sweepBotTmpDirs() {
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-botTmpMaxAge)
	for _, e := range entries {
		stale := false
		for _, p := range botTmpPrefixes {
			if strings.HasPrefix(e.Name(), p) {
				stale = true
				break
			}
		}
		if !stale {
			continue
		}
		p := filepath.Join(os.TempDir(), e.Name())
		info, err := os.Lstat(p)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !info.ModTime().Before(cutoff) {
			continue
		}
		if !ownedByMe(info) {
			continue
		}
		_ = os.RemoveAll(p)
	}
}

// signDataB64 is the standard base64 of an SSH user auth payload, as the sign route takes it.
func signDataB64(data []byte) string { return base64.StdEncoding.EncodeToString(data) }
