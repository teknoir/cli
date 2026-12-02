// Package hostagent is the host agent of a TeknoirBot's computer: it runs one shell command at a
// time as root on the bot's VM, inside a privileged pod with hostPID, and obeys only the hub's answer
// for every command. It holds no key of its own: it forwards the caller's bearer token to the hub
// and asks the hub whether the command may run.
//
// The hub's contract (all bodies JSON, the bot's key as a bearer token):
//
//	POST {api}/council/host/check {turn, claim, member, command, cwd}
//	  → {"decision":"allow","approval":{…}} | {"decision":"confirm","approval":{…}} |
//	    {"decision":"refuse","code","message"}
//	GET  {api}/council/approvals/{id}  → an approval view
//	POST {api}/council/approvals/{id}/result {exit, output}  → 204
package hostagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// The limits of one request.
const (
	// MaxCommandBytes is the longest command the agent runs.
	MaxCommandBytes = 16384
	// MaxCwdBytes is the longest working directory.
	MaxCwdBytes = 4096
	// DefaultCwd is the working directory when a request names none.
	DefaultCwd = "/root"
	// DefaultTimeoutSec is how long a command may run when a request names no timeout.
	DefaultTimeoutSec = 120
	// MinTimeoutSec and MaxTimeoutSec bound a request's timeout.
	MinTimeoutSec = 1
	MaxTimeoutSec = 600
	// MaxOutputBytes is the most of a command's output the agent keeps (the tail) and reports.
	MaxOutputBytes = 64 << 10
	// MaxReportedOutput is the most of that output the agent sends the hub.
	MaxReportedOutput = 16 << 10
	// DefaultListen is the address the agent serves on.
	DefaultListen = ":8790"
)

// The states and decisions of the contract.
const (
	StateDone    = "done"
	StateWaiting = "waiting"
	StateRefused = "refused"

	DecisionAllow   = "allow"
	DecisionConfirm = "confirm"
	DecisionRefuse  = "refuse"

	// CodeBadRequest, CodeBusy and CodeHub are the agent's own refusals.
	CodeBadRequest = "bad_request"
	CodeBusy       = "busy"
	CodeHub        = "hub_unreachable"
	// CodeDeclined is a host approval the person refused or that expired.
	CodeDeclined = "declined"
)

// How long the agent waits.
var (
	// LockWait is how long a second request waits for the running command before it is refused busy.
	LockWait = 30 * time.Second
	// ConfirmWait is how long the agent polls a host approval the hub asked a person to decide.
	ConfirmWait = 100 * time.Second
)

// The shapes the agent matches the section 1 header and request rules with.
var (
	turnPattern   = regexp.MustCompile(`^trn_[A-Za-z0-9_-]{1,64}$`)
	claimPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	memberPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9:_-]{0,63}$`)
)

// RunRequest is what POST /v1/run takes, and what the client sends.
type RunRequest struct {
	Turn       string `json:"turn"`
	Claim      string `json:"claim"`
	Member     string `json:"member"`
	Command    string `json:"command"`
	Cwd        string `json:"cwd,omitempty"`
	TimeoutSec int    `json:"timeoutSec,omitempty"`
}

// Validation is why a request cannot run: "" when it is valid.
func (r *RunRequest) validate() string {
	switch {
	case !turnPattern.MatchString(r.Turn):
		return "turn must be trn_ and 1 to 64 letters, digits, _ or -"
	case !claimPattern.MatchString(r.Claim):
		return "claim is required: 1 to 128 letters, digits, _ or -"
	case r.Member != "" && !memberPattern.MatchString(r.Member):
		return "member must be 1 to 64 lower-case letters, digits, :, _ or -"
	case len(r.Command) == 0:
		return "command is empty"
	case len(r.Command) > MaxCommandBytes:
		return fmt.Sprintf("command is longer than %d bytes", MaxCommandBytes)
	case !utf8.ValidString(r.Command):
		return "command is not valid UTF-8"
	case strings.ContainsRune(r.Command, 0):
		return "command holds a NUL byte"
	case r.Cwd != "" && !path.IsAbs(r.Cwd):
		return "cwd must be an absolute path"
	case len(r.Cwd) > MaxCwdBytes:
		return fmt.Sprintf("cwd is longer than %d bytes", MaxCwdBytes)
	case r.TimeoutSec != 0 && (r.TimeoutSec < MinTimeoutSec || r.TimeoutSec > MaxTimeoutSec):
		return fmt.Sprintf("timeoutSec must be %d to %d", MinTimeoutSec, MaxTimeoutSec)
	}
	return ""
}

// cwd is the working directory the command runs in.
func (r *RunRequest) cwd() string {
	if r.Cwd == "" {
		return DefaultCwd
	}
	return r.Cwd
}

// timeout is how long the command may run.
func (r *RunRequest) timeout() time.Duration {
	sec := r.TimeoutSec
	if sec == 0 {
		sec = DefaultTimeoutSec
	}
	return time.Duration(sec) * time.Second
}

// RunResult is what POST /v1/run answers.
type RunResult struct {
	State     string       `json:"state"`
	Exit      int          `json:"exit,omitempty"`
	Output    string       `json:"output,omitempty"`
	Truncated bool         `json:"truncated,omitempty"`
	Ms        int64        `json:"ms,omitempty"`
	Approval  *ApprovalRef `json:"approval,omitempty"`
	Code      string       `json:"code,omitempty"`
	Message   string       `json:"message,omitempty"`
}

// ApprovalRef is the approval a person decides, as the hub sends it on a 428 or a confirm.
type ApprovalRef struct {
	ID        string `json:"id"`
	Kind      string `json:"kind,omitempty"`
	State     string `json:"state,omitempty"`
	Live      bool   `json:"live"`
	ExpiresAt any    `json:"expiresAt,omitempty"`
	Summary   string `json:"summary,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// ExecResult is what one run of the executor answered.
type ExecResult struct {
	Exit   int
	Output string // the tail of the combined stdout and stderr
	// Truncated says whether more output came than Output holds.
	Truncated bool
}

// Executor runs one command. The real one is NSEnter; tests use a fake.
type Executor interface {
	Run(ctx context.Context, command, cwd string, timeout time.Duration) (ExecResult, error)
}

// Server is the agent's HTTP server.
type Server struct {
	// Hub is where the check, approval and result requests go: the bot API's base.
	Hub string
	// Exec runs the commands.
	Exec Executor
	// HTTP is the client of the hub; nil for a new one.
	HTTP *http.Client
	// Log is where the one line per request goes; nil for the standard logger.
	Log *log.Logger
	// Poll is how often a confirm's approval is read; 0 for ConfirmWait/50, 1s in the real server.
	Poll time.Duration

	// mu serialises the commands: one at a time. A second request waits LockWait for it.
	mu sync.Mutex
}

// NewServer returns the agent's server for the bot API at hub.
func NewServer(hub string, exec Executor, logger *log.Logger) *Server {
	return &Server{Hub: strings.TrimRight(hub, "/"), Exec: exec, Log: logger, Poll: time.Second}
}

// Handler is the agent's whole HTTP surface.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("/v1/run", s.run)
	return mux
}

// run is POST /v1/run: validate, take the lock, check the command with the hub and run it.
func (s *Server) run(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeRefused(w, http.StatusMethodNotAllowed, CodeBadRequest, "POST /v1/run only")
		return
	}
	bearer, ok := bearerOf(r)
	if !ok {
		writeRefused(w, http.StatusUnauthorized, "unauthorized", "a bearer token (the bot's key) is required")
		return
	}
	var req RunRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, 4*MaxCommandBytes))
	if err != nil {
		writeRefused(w, http.StatusBadRequest, CodeBadRequest, "the body could not be read")
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeRefused(w, http.StatusBadRequest, CodeBadRequest, "the body is not a run request")
		return
	}
	if why := req.validate(); why != "" {
		writeRefused(w, http.StatusBadRequest, CodeBadRequest, why)
		return
	}
	if !s.lock(LockWait) {
		s.logf(&req, "refused", 0, 0, "busy")
		writeRefused(w, http.StatusConflict, CodeBusy, "another command is running")
		return
	}
	defer s.mu.Unlock()

	res := s.execute(r.Context(), &req, bearer)
	status := http.StatusOK
	if res.State == StateRefused {
		status = http.StatusOK // a refusal is the contract's answer, not an HTTP failure
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(res)
}

// lock takes the command lock, waiting up to wait for it.
func (s *Server) lock(wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if s.mu.TryLock() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// execute is the check, the possible wait for a person, and the run.
func (s *Server) execute(ctx context.Context, req *RunRequest, bearer string) RunResult {
	check, err := s.check(ctx, req, bearer)
	if err != nil {
		s.logf(req, "refused", 0, 0, "hub_unreachable")
		return RunResult{State: StateRefused, Code: CodeHub, Message: "the platform could not be reached to check this command"}
	}
	switch check.Decision {
	case DecisionRefuse:
		s.logf(req, "refused", 0, 0, check.Code)
		return RunResult{State: StateRefused, Code: firstNonEmpty(check.Code, "refused"), Message: check.Message}
	case DecisionConfirm:
		return s.awaitConfirm(ctx, req, bearer, check)
	case DecisionAllow:
		// nothing more; the approval, if any, is reported below
	default:
		s.logf(req, "refused", 0, 0, "hub_unreachable")
		return RunResult{State: StateRefused, Code: CodeHub, Message: "the platform's answer could not be read"}
	}
	return s.runAllowed(ctx, req, bearer, check.Approval)
}

// awaitConfirm polls the approval the hub asked a person to decide, then runs the command when it
// is approved (through a second check the hub allows once) or refuses it.
func (s *Server) awaitConfirm(ctx context.Context, req *RunRequest, bearer string, check checkAnswer) RunResult {
	if check.Approval == nil || check.Approval.ID == "" {
		s.logf(req, "refused", 0, 0, "hub_unreachable")
		return RunResult{State: StateRefused, Code: CodeHub, Message: "the platform's answer names no approval"}
	}
	id := check.Approval.ID
	deadline := time.Now().Add(ConfirmWait)
	for {
		v, err := s.readApproval(ctx, id, bearer)
		if err == nil {
			switch v.State {
			case "approved", "executing":
				// The hub answers the same check with allow once, for the approved command.
				again, err := s.check(ctx, req, bearer)
				if err != nil {
					s.logf(req, "refused", 0, 0, "hub_unreachable")
					return RunResult{State: StateRefused, Code: CodeHub, Message: "the platform could not be reached to check this command"}
				}
				if again.Decision == DecisionAllow {
					return s.runAllowed(ctx, req, bearer, again.Approval)
				}
				if again.Decision == DecisionRefuse {
					s.logf(req, "refused", 0, 0, again.Code)
					return RunResult{State: StateRefused, Code: firstNonEmpty(again.Code, "refused"), Message: again.Message}
				}
			case "denied", "expired", "failed":
				s.logf(req, "refused", 0, 0, CodeDeclined)
				return RunResult{State: StateRefused, Code: CodeDeclined, Message: "the person said no, or the approval expired"}
			case "pending":
				// keep polling
			case "done":
				// An approval that already ran must not run again.
				s.logf(req, "refused", 0, 0, CodeDeclined)
				return RunResult{State: StateRefused, Code: CodeDeclined, Message: "the approval already ran"}
			}
		}
		if time.Now().After(deadline) {
			s.logf(req, "waiting", 0, 0, "")
			return RunResult{State: StateWaiting, Approval: check.Approval}
		}
		if !sleepCtx(ctx, s.poll()) {
			return RunResult{State: StateWaiting, Approval: check.Approval}
		}
	}
}

// runAllowed runs a command the hub allowed, and reports its result to the hub when the allow came
// with an approval (a host approval the person approved).
func (s *Server) runAllowed(ctx context.Context, req *RunRequest, bearer string, approval *ApprovalRef) RunResult {
	start := time.Now()
	res, err := s.Exec.Run(ctx, req.Command, req.cwd(), req.timeout())
	ms := time.Since(start).Milliseconds()
	if err != nil {
		s.logf(req, "failed", res.Exit, ms, "")
		return RunResult{State: StateRefused, Code: CodeHub, Message: "the command could not be started: " + err.Error()}
	}
	out, cut := tailText(res.Output, MaxOutputBytes)
	truncated := res.Truncated || cut
	s.logf(req, "done", res.Exit, ms, "")
	if approval != nil && approval.ID != "" {
		s.reportResult(ctx, approval.ID, bearer, res.Exit, out)
	}
	return RunResult{State: StateDone, Exit: res.Exit, Output: out, Truncated: truncated, Ms: ms, Approval: approval}
}

// checkAnswer is the hub's answer to a host check.
type checkAnswer struct {
	Decision string       `json:"decision"`
	Approval *ApprovalRef `json:"approval"`
	Code     string       `json:"code"`
	Message  string       `json:"message"`
}

// check asks the hub whether the command may run.
func (s *Server) check(ctx context.Context, req *RunRequest, bearer string) (checkAnswer, error) {
	body := map[string]string{"turn": req.Turn, "claim": req.Claim, "member": req.Member, "command": req.Command, "cwd": req.cwd()}
	var out checkAnswer
	if err := s.do(ctx, http.MethodPost, "/council/host/check", bearer, body, &out); err != nil {
		return checkAnswer{}, err
	}
	switch out.Decision {
	case DecisionAllow, DecisionConfirm, DecisionRefuse:
		return out, nil
	}
	return checkAnswer{}, errors.New("unknown decision")
}

// approvalView is the part of an approval the agent reads.
type approvalView struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Result *struct {
		Exit   *int   `json:"exit"`
		Output string `json:"output"`
	} `json:"result"`
}

// readApproval reads one approval.
func (s *Server) readApproval(ctx context.Context, id, bearer string) (*approvalView, error) {
	var v approvalView
	if err := s.do(ctx, http.MethodGet, "/council/approvals/"+url.PathEscape(id), bearer, nil, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

// reportResult posts the command's result for the approval, with the caller's own token.
func (s *Server) reportResult(ctx context.Context, id, bearer string, exit int, output string) {
	tail, _ := tailText(output, MaxReportedOutput)
	body := map[string]any{"exit": exit, "output": tail}
	_ = s.do(ctx, http.MethodPost, "/council/approvals/"+url.PathEscape(id)+"/result", bearer, body, nil)
}

// do sends one request to the hub with the caller's bearer token, and decodes a JSON answer into out
// when out is not nil. A non-2xx answer is an error.
func (s *Server) do(ctx context.Context, method, p, bearer string, body, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.Hub+p, reader)
	if err != nil {
		return err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := s.HTTP
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("the platform answered HTTP %d", resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// poll is how long the agent waits between two reads of an approval.
func (s *Server) poll() time.Duration {
	if s.Poll > 0 {
		return s.Poll
	}
	return time.Second
}

// logf writes the one line a request gets: who, what was decided, how it ended, and the command's
// hash and first 200 characters. It never writes the output or the bearer token.
func (s *Server) logf(req *RunRequest, decision string, exit int, ms int64, code string) {
	line := fmt.Sprintf("host-agent: turn=%s member=%s decision=%s exit=%d ms=%d sha256=%s cmd=%q",
		req.Turn, req.Member, decision, exit, ms, sha256Hex(req.Command), headText(req.Command, 200))
	if code != "" {
		line += " code=" + code
	}
	if s.Log != nil {
		s.Log.Println(line)
		return
	}
	log.Println(line)
}

// bearerOf is the request's bearer token, and whether it has one.
func bearerOf(r *http.Request) (string, bool) {
	v := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(v) <= len(prefix) || !strings.EqualFold(v[:len(prefix)], prefix) {
		return "", false
	}
	t := strings.TrimSpace(v[len(prefix):])
	return t, t != ""
}

// writeRefused answers with a refusal.
func writeRefused(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(RunResult{State: StateRefused, Code: code, Message: message})
}

// ListenAndServe runs the agent until ctx ends.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	srv := &http.Server{Addr: addr, Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
