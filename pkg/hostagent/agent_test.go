package hostagent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeExec is an Executor for tests: it answers with res, records the calls, and never runs nsenter.
type fakeExec struct {
	mu    sync.Mutex
	calls []call
	res   ExecResult
	err   error
	// block, when set, keeps the call running until the context ends.
	block bool
}

type call struct {
	command, cwd string
	timeout      time.Duration
}

func (f *fakeExec) Run(ctx context.Context, command, cwd string, timeout time.Duration) (ExecResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, call{command: command, cwd: cwd, timeout: timeout})
	f.mu.Unlock()
	if f.block {
		<-ctx.Done()
		return ExecResult{}, ctx.Err()
	}
	return f.res, f.err
}

func (f *fakeExec) callList() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]call{}, f.calls...)
}

// fakeHub is the bot API's host routes.
type fakeHub struct {
	t  *testing.T
	mu sync.Mutex
	// checks answers the host check requests, in order (the last repeats).
	checks []checkReply
	// approvals answers GET approvals/<id>; nil is 404.
	appr map[string]func() (int, string)
	// results are the bodies posted to approvals/<id>/result.
	results   []map[string]any
	checksGot []map[string]any
	auths     []string
	down      bool
	srv       *httptest.Server
}

type checkReply struct {
	status int
	body   string
}

func newFakeHub(t *testing.T) *fakeHub {
	h := &fakeHub{t: t, appr: map[string]func() (int, string){}}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.auths = append(h.auths, r.Header.Get("Authorization"))
		down := h.down
		h.mu.Unlock()
		if down {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		body, _ := io.ReadAll(r.Body)
		p := r.URL.Path
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		switch {
		case r.Method == "POST" && p == "/api/device/bot/v1/council/host/check":
			h.mu.Lock()
			h.checksGot = append(h.checksGot, m)
			var reply checkReply
			if len(h.checks) == 0 {
				reply = checkReply{200, `{"decision":"allow"}`}
			} else {
				i := len(h.checksGot) - 1
				if i >= len(h.checks) {
					i = len(h.checks) - 1
				}
				reply = h.checks[i]
			}
			h.mu.Unlock()
			w.WriteHeader(reply.status)
			_, _ = io.WriteString(w, reply.body)
		case r.Method == "GET" && strings.HasPrefix(p, "/api/device/bot/v1/council/approvals/"):
			id := strings.TrimPrefix(p, "/api/device/bot/v1/council/approvals/")
			h.mu.Lock()
			f := h.appr[id]
			h.mu.Unlock()
			if f == nil {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"name":"NotFoundError","message":"no such approval"}}`)
				return
			}
			status, b := f()
			w.WriteHeader(status)
			_, _ = io.WriteString(w, b)
		case r.Method == "POST" && strings.HasSuffix(p, "/result"):
			h.mu.Lock()
			h.results = append(h.results, m)
			h.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"name":"NotFoundError"}}`)
		}
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *fakeHub) url() string { return h.srv.URL + "/api/device/bot/v1" }

// newTestServer wires an agent to h and ex, with no polling delay and a log of its own.
func newTestServer(t *testing.T, h *fakeHub, ex Executor) (*Server, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	s := NewServer(h.url(), ex, log.New(&buf, "", 0))
	s.Poll = time.Millisecond
	return s, &buf
}

const okReq = `{"turn":"trn_abc","claim":"clm_1","member":"coder","command":"id"}`

// runAgent posts a run request to the agent and returns its answer.
func runAgent(t *testing.T, s *Server, body, bearer string) (int, RunResult) {
	t.Helper()
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	req, _ := http.NewRequest("POST", srv.URL+"/v1/run", strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out RunResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("%v (status %d)", err, resp.StatusCode)
	}
	return resp.StatusCode, out
}

func TestHealthz(t *testing.T) {
	s, _ := newTestServer(t, newFakeHub(t), &fakeExec{})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Errorf("status %d", resp.StatusCode)
	}
}

func TestAllowRunsAndAnswersDone(t *testing.T) {
	h := newFakeHub(t)
	ex := &fakeExec{res: ExecResult{Exit: 0, Output: "hello\n"}}
	s, logs := newTestServer(t, h, ex)
	status, out := runAgent(t, s, okReq, "bot-key")
	if status != 200 || out.State != StateDone || out.Exit != 0 || out.Output != "hello\n" {
		t.Fatalf("status %d out %+v", status, out)
	}
	calls := ex.callList()
	if len(calls) != 1 || calls[0].command != "id" || calls[0].cwd != "/root" || calls[0].timeout != DefaultTimeoutSec*time.Second {
		t.Errorf("calls %+v", calls)
	}
	h.mu.Lock()
	if len(h.auths) == 0 || h.auths[0] != "Bearer bot-key" {
		t.Errorf("the hub saw %v", h.auths)
	}
	got := h.checksGot[0]
	if got["turn"] != "trn_abc" || got["claim"] != "clm_1" || got["member"] != "coder" || got["command"] != "id" || got["cwd"] != "/root" {
		t.Errorf("check %v", got)
	}
	h.mu.Unlock()
	if len(h.results) != 0 {
		t.Errorf("a result was reported without an approval: %v", h.results)
	}
	if !strings.Contains(logs.String(), "decision=done") {
		t.Errorf("log %q", logs.String())
	}
}

// An allow that carries an approval reports the result to the hub.
func TestAllowWithAnApprovalReportsTheResult(t *testing.T) {
	h := newFakeHub(t)
	h.checks = []checkReply{{200, `{"decision":"allow","approval":{"id":"apr_1","kind":"host"}}`}}
	ex := &fakeExec{res: ExecResult{Exit: 3, Output: "boom\n"}}
	s, _ := newTestServer(t, h, ex)
	_, out := runAgent(t, s, okReq, "k")
	if out.State != StateDone || out.Exit != 3 {
		t.Fatalf("%+v", out)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.results) != 1 || h.results[0]["exit"] != float64(3) || h.results[0]["output"] != "boom\n" {
		t.Errorf("results %v", h.results)
	}
}

func TestConfirmApprovedRunsAndReports(t *testing.T) {
	h := newFakeHub(t)
	h.checks = []checkReply{
		{200, `{"decision":"confirm","approval":{"id":"apr_7","live":true,"summary":"reboot"}}`},
		{200, `{"decision":"allow","approval":{"id":"apr_7","kind":"host"}}`},
	}
	polls := 0
	h.appr["apr_7"] = func() (int, string) {
		h.mu.Lock()
		defer h.mu.Unlock()
		polls++
		if polls < 2 {
			return 200, `{"id":"apr_7","state":"pending"}`
		}
		return 200, `{"id":"apr_7","state":"approved"}`
	}
	ex := &fakeExec{res: ExecResult{Exit: 0, Output: "ok"}}
	s, _ := newTestServer(t, h, ex)
	_, out := runAgent(t, s, okReq, "k")
	if out.State != StateDone || out.Output != "ok" {
		t.Fatalf("%+v", out)
	}
	if n := len(ex.callList()); n != 1 {
		t.Errorf("%d runs", n)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.checksGot) != 2 {
		t.Errorf("%d checks, want the confirm and then the allow", len(h.checksGot))
	}
	if len(h.results) != 1 {
		t.Errorf("results %v", h.results)
	}
}

func TestConfirmDeniedRefusesDeclined(t *testing.T) {
	h := newFakeHub(t)
	h.checks = []checkReply{{200, `{"decision":"confirm","approval":{"id":"apr_8","live":true}}`}}
	h.appr["apr_8"] = func() (int, string) { return 200, `{"id":"apr_8","state":"denied"}` }
	ex := &fakeExec{}
	s, _ := newTestServer(t, h, ex)
	status, out := runAgent(t, s, okReq, "k")
	if status != 200 || out.State != StateRefused || out.Code != CodeDeclined {
		t.Fatalf("status %d out %+v", status, out)
	}
	if len(ex.callList()) != 0 {
		t.Error("the command ran")
	}
}

func TestConfirmExpiredRefuses(t *testing.T) {
	h := newFakeHub(t)
	h.checks = []checkReply{{200, `{"decision":"confirm","approval":{"id":"apr_8"}}`}}
	h.appr["apr_8"] = func() (int, string) { return 200, `{"id":"apr_8","state":"expired"}` }
	ex := &fakeExec{}
	s, _ := newTestServer(t, h, ex)
	_, out := runAgent(t, s, okReq, "k")
	if out.State != StateRefused || out.Code != CodeDeclined || len(ex.callList()) != 0 {
		t.Fatalf("%+v", out)
	}
}

// A confirm whose person has not answered by the wait is the agent's waiting answer.
func TestConfirmStillPendingIsWaiting(t *testing.T) {
	h := newFakeHub(t)
	h.checks = []checkReply{{200, `{"decision":"confirm","approval":{"id":"apr_9","live":true,"summary":"reboot"}}`}}
	h.appr["apr_9"] = func() (int, string) { return 200, `{"id":"apr_9","state":"pending"}` }
	ex := &fakeExec{}
	s, _ := newTestServer(t, h, ex)
	old := ConfirmWait
	ConfirmWait = 50 * time.Millisecond
	t.Cleanup(func() { ConfirmWait = old })
	_, out := runAgent(t, s, okReq, "k")
	if out.State != StateWaiting || out.Approval == nil || out.Approval.ID != "apr_9" {
		t.Fatalf("%+v", out)
	}
	if len(ex.callList()) != 0 {
		t.Error("the command ran")
	}
}

func TestRefuseIsRefused(t *testing.T) {
	h := newFakeHub(t)
	h.checks = []checkReply{{200, `{"decision":"refuse","code":"not_admin","message":"your creator is not a teamspace admin"}`}}
	ex := &fakeExec{}
	s, _ := newTestServer(t, h, ex)
	_, out := runAgent(t, s, okReq, "k")
	if out.State != StateRefused || out.Code != "not_admin" || !strings.Contains(out.Message, "not a teamspace admin") {
		t.Fatalf("%+v", out)
	}
	if len(ex.callList()) != 0 {
		t.Error("the command ran")
	}
}

func TestHubDownFailsClosed(t *testing.T) {
	for _, mode := range []string{"5xx", "unreadable", "down"} {
		t.Run(mode, func(t *testing.T) {
			h := newFakeHub(t)
			switch mode {
			case "5xx":
				h.checks = []checkReply{{500, `{"error":{"name":"Boom"}}`}}
			case "unreadable":
				h.checks = []checkReply{{200, `not json`}}
			case "down":
				h.down = true
			}
			ex := &fakeExec{}
			s, _ := newTestServer(t, h, ex)
			_, out := runAgent(t, s, okReq, "k")
			if out.State != StateRefused || out.Code != CodeHub {
				t.Fatalf("%+v", out)
			}
			if len(ex.callList()) != 0 {
				t.Error("the command ran")
			}
		})
	}
}

func TestRunNeedsABearer(t *testing.T) {
	s, _ := newTestServer(t, newFakeHub(t), &fakeExec{})
	status, out := runAgent(t, s, okReq, "")
	if status != http.StatusUnauthorized || out.State != StateRefused {
		t.Fatalf("status %d out %+v", status, out)
	}
}

func TestBadInput(t *testing.T) {
	cases := map[string]string{
		"no body":          `not json`,
		"no turn":          `{"claim":"c","member":"m","command":"id"}`,
		"bad turn":         `{"turn":"abc","claim":"c","member":"m","command":"id"}`,
		"no claim":         `{"turn":"trn_a","member":"m","command":"id"}`,
		"bad claim":        `{"turn":"trn_a","claim":"a b","member":"m","command":"id"}`,
		"upper member":     `{"turn":"trn_a","claim":"c","member":"Coder","command":"id"}`,
		"empty command":    `{"turn":"trn_a","claim":"c","member":"m","command":""}`,
		"command with NUL": `{"turn":"trn_a","claim":"c","member":"m","command":"a\u0000b"}`,
		"relative cwd":     `{"turn":"trn_a","claim":"c","member":"m","command":"id","cwd":"work"}`,
		"timeout 601":      `{"turn":"trn_a","claim":"c","member":"m","command":"id","timeoutSec":601}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestServer(t, newFakeHub(t), &fakeExec{})
			status, out := runAgent(t, s, body, "k")
			if status != http.StatusBadRequest || out.State != StateRefused || out.Code != CodeBadRequest {
				t.Fatalf("status %d out %+v", status, out)
			}
		})
	}
}

func TestCommandTooLong(t *testing.T) {
	s, _ := newTestServer(t, newFakeHub(t), &fakeExec{})
	body := jsonBody(t, RunRequest{Turn: "trn_a", Claim: "c", Member: "m", Command: strings.Repeat("a", MaxCommandBytes+1)})
	status, out := runAgent(t, s, body, "k")
	if status != http.StatusBadRequest || out.Code != CodeBadRequest {
		t.Fatalf("status %d out %+v", status, out)
	}
}

func jsonBody(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A second request while one runs is refused busy after LockWait.
func TestBusyRefused(t *testing.T) {
	h := newFakeHub(t)
	ex := &fakeExec{block: true}
	s, _ := newTestServer(t, h, ex)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	old := LockWait
	LockWait = 50 * time.Millisecond
	t.Cleanup(func() { LockWait = old })
	s.mu.Lock() // pretend a command runs
	done := make(chan RunResult, 1)
	statusCh := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("POST", srv.URL+"/v1/run", strings.NewReader(okReq))
		req.Header.Set("Authorization", "Bearer k")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			statusCh <- 0
			return
		}
		defer func() { _ = resp.Body.Close() }()
		var out RunResult
		_ = json.NewDecoder(resp.Body).Decode(&out)
		statusCh <- resp.StatusCode
		done <- out
	}()
	select {
	case status := <-statusCh:
		out := <-done
		if status != http.StatusConflict || out.Code != CodeBusy {
			t.Fatalf("status %d out %+v", status, out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the busy answer never came")
	}
	s.mu.Unlock()
}

// The log line carries the command's hash and first characters, and never the output or the bearer.
func TestLogHasNoOutputOrBearer(t *testing.T) {
	h := newFakeHub(t)
	ex := &fakeExec{res: ExecResult{Exit: 0, Output: "the-secret-output\n"}}
	s, logs := newTestServer(t, h, ex)
	if _, out := runAgent(t, s, `{"turn":"trn_a","claim":"c","member":"m","command":"echo hi"}`, "the-bearer-key"); out.State != StateDone {
		t.Fatalf("%+v", out)
	}
	line := logs.String()
	if strings.Contains(line, "the-bearer-key") || strings.Contains(line, "the-secret-output") {
		t.Errorf("the log leaks: %q", line)
	}
	if !strings.Contains(line, "sha256="+string(sha256Hex("echo hi"))) || !strings.Contains(line, `cmd="echo hi"`) {
		t.Errorf("log %q", line)
	}
}

// The reported output is the last 16 KiB.
func TestReportedOutputTail(t *testing.T) {
	h := newFakeHub(t)
	h.checks = []checkReply{{200, `{"decision":"allow","approval":{"id":"apr_1"}}`}}
	big := strings.Repeat("x", MaxOutputBytes+10) + "END"
	ex := &fakeExec{res: ExecResult{Output: big}}
	s, _ := newTestServer(t, h, ex)
	_, out := runAgent(t, s, okReq, "k")
	if len(out.Output) != MaxOutputBytes || !strings.HasSuffix(out.Output, "END") || !out.Truncated {
		t.Errorf("output %d bytes, truncated %v, tail %q", len(out.Output), out.Truncated, out.Output[len(out.Output)-10:])
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	reported, _ := h.results[0]["output"].(string)
	if len(reported) != MaxReportedOutput || !strings.HasSuffix(reported, "END") {
		t.Errorf("reported %d bytes", len(reported))
	}
}

// A small output is not truncated.
func TestOutputNotTruncated(t *testing.T) {
	h := newFakeHub(t)
	ex := &fakeExec{res: ExecResult{Output: "small"}}
	s, _ := newTestServer(t, h, ex)
	_, out := runAgent(t, s, okReq, "k")
	if out.Truncated || out.Output != "small" {
		t.Errorf("%+v", out)
	}
}

func TestValidateTimeoutAndCwd(t *testing.T) {
	r := RunRequest{Turn: "trn_a", Claim: "c", Member: "m", Command: "id", TimeoutSec: 600, Cwd: "/tmp"}
	if why := r.validate(); why != "" {
		t.Errorf("valid request: %q", why)
	}
	if r.timeout() != 600*time.Second || r.cwd() != "/tmp" {
		t.Errorf("%s %s", r.timeout(), r.cwd())
	}
	empty := RunRequest{Turn: "trn_a", Claim: "c", Member: "m", Command: "id"}
	if empty.timeout() != DefaultTimeoutSec*time.Second || empty.cwd() != DefaultCwd {
		t.Errorf("%s %s", empty.timeout(), empty.cwd())
	}
}
