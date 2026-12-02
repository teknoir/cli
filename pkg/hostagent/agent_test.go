package hostagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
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
	if len(h.checksGot) != 1 {
		t.Errorf("%d checks for a plain allow, want one", len(h.checksGot))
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

// ---------- the findings of the B1 review ----------

// The hub's allow may name the approval as an object or as a bare id string; after a confirm, a
// second allow without one still reports the result to the id the agent waited on.
func TestAllowApprovalShape(t *testing.T) {
	cases := map[string]struct {
		checks []checkReply
		wantID string
	}{
		"object": {
			checks: []checkReply{{200, `{"decision":"allow","approval":{"id":"apr_obj"}}`}},
			wantID: "apr_obj",
		},
		"string": {
			checks: []checkReply{{200, `{"decision":"allow","approval":"apr_str"}`}},
			wantID: "apr_str",
		},
		"none after a confirm": {
			checks: []checkReply{
				{200, `{"decision":"confirm","approval":{"id":"apr_waited","live":true}}`},
				{200, `{"decision":"allow"}`},
			},
			wantID: "apr_waited",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newFakeHub(t)
			h.checks = tc.checks
			h.appr["apr_waited"] = func() (int, string) { return 200, `{"id":"apr_waited","state":"approved"}` }
			ex := &fakeExec{res: ExecResult{Exit: 0, Output: "ok"}}
			s, _ := newTestServer(t, h, ex)
			_, out := runAgent(t, s, okReq, "k")
			if out.State != StateDone {
				t.Fatalf("%+v", out)
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if len(h.results) != 1 {
				t.Fatalf("results %v, want one for %s", h.results, tc.wantID)
			}
			if out.Approval == nil || out.Approval.ID != tc.wantID {
				t.Errorf("the answer names the approval %+v, want %s", out.Approval, tc.wantID)
			}
		})
	}
	// The result is posted to the approval the caller waited on, not to a missing one.
	h := newFakeHub(t)
	h.checks = []checkReply{
		{200, `{"decision":"confirm","approval":{"id":"apr_waited","live":true}}`},
		{200, `{"decision":"allow"}`},
	}
	h.appr["apr_waited"] = func() (int, string) { return 200, `{"id":"apr_waited","state":"approved"}` }
	s, _ := newTestServer(t, h, &fakeExec{res: ExecResult{Exit: 0}})
	runAgent(t, s, okReq, "k")
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.results) != 1 || h.results[0]["exit"] != float64(0) {
		t.Errorf("results %v", h.results)
	}
}

func TestApprovalRefUnmarshal(t *testing.T) {
	var a ApprovalRef
	if err := json.Unmarshal([]byte(`{"id":"apr_1","kind":"host","live":true}`), &a); err != nil || a.ID != "apr_1" || a.Kind != "host" || !a.Live {
		t.Errorf("object: %+v %v", a, err)
	}
	a = ApprovalRef{}
	if err := json.Unmarshal([]byte(`"apr_2"`), &a); err != nil || a.ID != "apr_2" {
		t.Errorf("string: %+v %v", a, err)
	}
}

// A command waiting for a person does not hold the lock: a second, allowed command runs.
func TestWaitingForAPersonDoesNotBlock(t *testing.T) {
	h := newFakeHub(t)
	old := ConfirmWait
	ConfirmWait = 3 * time.Second
	t.Cleanup(func() { ConfirmWait = old })
	// The first check asks a person (the approval stays pending); every other check allows.
	h.checks = []checkReply{
		{200, `{"decision":"confirm","approval":{"id":"apr_wait","live":true}}`},
		{200, `{"decision":"allow"}`},
	}
	h.appr["apr_wait"] = func() (int, string) { return 200, `{"id":"apr_wait","state":"pending"}` }
	ex := &fakeExec{res: ExecResult{Exit: 0, Output: "ran\n"}}
	s, _ := newTestServer(t, h, ex)

	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	start := make(chan struct{})
	first := make(chan RunResult, 1)
	go func() {
		close(start)
		req, _ := http.NewRequest("POST", srv.URL+"/v1/run", strings.NewReader(okReq))
		req.Header.Set("Authorization", "Bearer k")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			first <- RunResult{State: "error: " + err.Error()}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		var out RunResult
		_ = json.NewDecoder(resp.Body).Decode(&out)
		first <- out
	}()
	<-start
	// Let the first request enter its wait.
	time.Sleep(200 * time.Millisecond)
	second := make(chan RunResult, 1)
	go func() {
		req, _ := http.NewRequest("POST", srv.URL+"/v1/run", strings.NewReader(okReq))
		req.Header.Set("Authorization", "Bearer k")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			second <- RunResult{State: "error: " + err.Error()}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		var out RunResult
		_ = json.NewDecoder(resp.Body).Decode(&out)
		second <- out
	}()
	select {
	case out := <-second:
		if out.State != StateDone {
			t.Fatalf("the second command got %+v; a wait for a person made it busy", out)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the second command waited on the first one's approval")
	}
	select {
	case out := <-first:
		if out.State != StateWaiting {
			t.Errorf("the first command got %+v, want waiting", out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the first command never ended its wait")
	}
}

// An approval another call is executing is refused, not re-checked.
func TestExecutingIsAlreadyRunning(t *testing.T) {
	h := newFakeHub(t)
	h.checks = []checkReply{{200, `{"decision":"confirm","approval":{"id":"apr_x","live":true}}`}}
	h.appr["apr_x"] = func() (int, string) { return 200, `{"id":"apr_x","state":"executing"}` }
	ex := &fakeExec{}
	s, _ := newTestServer(t, h, ex)
	_, out := runAgent(t, s, okReq, "k")
	if out.State != StateRefused || out.Code != CodeAlreadyRunning || out.Message != "This command is already running for that approval." {
		t.Fatalf("%+v", out)
	}
	if len(ex.callList()) != 0 {
		t.Error("the command ran")
	}
	if n := len(h.checksGot); n != 1 {
		t.Errorf("%d checks, want only the first", n)
	}
}

// The agent says what the hub answered.
func TestHubAnswerRefusals(t *testing.T) {
	cases := []struct {
		status  int
		code    string
		message string
	}{
		{401, CodeUnauthorized, "The platform refused this bot's key."},
		{403, CodeUnauthorized, "The platform refused this bot's key."},
		{429, CodeBusy, "The platform is busy; try again shortly."},
		{404, CodeHubError, "the platform answered HTTP 404"},
		{409, CodeHubError, "the platform answered HTTP 409"},
		{500, CodeHub, "the platform could not reach a decision (HTTP 500)"},
		{502, CodeHub, "the platform could not reach a decision (HTTP 502)"},
	}
	for _, tc := range cases {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			h := newFakeHub(t)
			h.checks = []checkReply{{tc.status, `{"error":{"name":"X"}}`}}
			ex := &fakeExec{}
			s, _ := newTestServer(t, h, ex)
			_, out := runAgent(t, s, okReq, "k")
			if out.State != StateRefused || out.Code != tc.code || out.Message != tc.message {
				t.Fatalf("%d: %+v, want %s %q", tc.status, out, tc.code, tc.message)
			}
			if len(ex.callList()) != 0 {
				t.Error("the command ran")
			}
		})
	}
}

// A hub refusal with its own message passes that message through: a 503 HostUseUnavailable says
// what the person and the bot should do, and it stays hub_unreachable (the command did not run).
func TestHubMessagePassesThrough(t *testing.T) {
	h := newFakeHub(t)
	h.checks = []checkReply{{503, `{"error":{"name":"HostUseUnavailable","message":"The computer's root record could not be kept just now. Try again."}}`}}
	ex := &fakeExec{}
	s, _ := newTestServer(t, h, ex)
	_, out := runAgent(t, s, okReq, "k")
	if out.State != StateRefused || out.Code != CodeHub {
		t.Fatalf("%+v", out)
	}
	if out.Message != "The computer's root record could not be kept just now. Try again." {
		t.Errorf("message %q, want the hub's own", out.Message)
	}
	if len(ex.callList()) != 0 {
		t.Error("the command ran")
	}

	// A 4xx with a message keeps its code (hub_error) and the hub's words.
	h2 := newFakeHub(t)
	h2.checks = []checkReply{{409, `{"code":"already_running","message":"This command is already running for that approval."}`}}
	s2, _ := newTestServer(t, h2, &fakeExec{})
	_, out = runAgent(t, s2, okReq, "k")
	if out.Code != CodeHubError || out.Message != "This command is already running for that approval." {
		t.Errorf("%+v", out)
	}
}

// A command the executor cannot start is refused exec_failed.
func TestExecFailed(t *testing.T) {
	h := newFakeHub(t)
	ex := &fakeExec{err: errors.New("no such binary")}
	s, _ := newTestServer(t, h, ex)
	_, out := runAgent(t, s, okReq, "k")
	if out.State != StateRefused || out.Code != CodeExecFailed {
		t.Fatalf("%+v", out)
	}
}

// A caller that goes away stops the command, reports exit 124 with its own line, and still posts
// the result.
func TestCallerGoneStillReports(t *testing.T) {
	h := newFakeHub(t)
	h.checks = []checkReply{{200, `{"decision":"allow","approval":{"id":"apr_gone"}}`}}
	// The caller's request ends while the command runs.
	ctx, cancel := context.WithCancel(context.Background())
	ex := &fakeExec{block: true}
	s, _ := newTestServer(t, h, ex)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/v1/run", strings.NewReader(okReq))
	req.Header.Set("Authorization", "Bearer k")
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	// The agent answers asynchronously; wait for the posted result.
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.mu.Lock()
		got := len(h.results)
		var res map[string]any
		if got > 0 {
			res = h.results[0]
		}
		h.mu.Unlock()
		if got > 0 {
			if res["exit"] != float64(TimeoutExit) {
				t.Errorf("reported exit %v, want %d", res["exit"], TimeoutExit)
			}
			out, _ := res["output"].(string)
			if !strings.Contains(out, "stopped: the caller went away") {
				t.Errorf("reported output %q", out)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no result was posted after the caller went away")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Every check names the bot the agent belongs to.
func TestCheckNamesTheBot(t *testing.T) {
	h := newFakeHub(t)
	s, _ := newTestServer(t, h, &fakeExec{res: ExecResult{}})
	s.BotNamespace, s.BotName = "teknoir-demo", "scout"
	runAgent(t, s, okReq, "k")
	h.mu.Lock()
	defer h.mu.Unlock()
	got := h.checksGot[0]
	if got["botNamespace"] != "teknoir-demo" || got["botName"] != "scout" {
		t.Errorf("check %v", got)
	}
}

// A cwd with a control character is refused; a command full of shell characters still fits.
func TestCwdControlBytesAndBodySize(t *testing.T) {
	s, _ := newTestServer(t, newFakeHub(t), &fakeExec{})
	for _, cwd := range []string{"/tmp/a\u0000b", "/tmp/a\tb", "/tmp/a\rb"} {
		body := jsonBody(t, RunRequest{Turn: "trn_a", Claim: "c", Member: "m", Command: "id", Cwd: cwd})
		status, out := runAgent(t, s, body, "k")
		if status != http.StatusBadRequest || out.State != StateRefused || out.Code != CodeBadRequest {
			t.Errorf("cwd %q: status %d out %+v", cwd, status, out)
		}
	}
	// A 16 KiB command of <, > and & is six times as long once JSON-escapes it.
	h := newFakeHub(t)
	ex := &fakeExec{res: ExecResult{Exit: 0}}
	s2, _ := newTestServer(t, h, ex)
	cmd := strings.Repeat("<>&<", MaxCommandBytes/6) + strings.Repeat("<", MaxCommandBytes%6)
	body := jsonBody(t, RunRequest{Turn: "trn_a", Claim: "c", Member: "m", Command: cmd})
	if len(body) > MaxBodyBytes {
		t.Fatalf("the test body is %d bytes, over the agent's own limit", len(body))
	}
	status, out := runAgent(t, s2, body, "k")
	if status != http.StatusOK || out.State != StateDone {
		t.Fatalf("a body of %d bytes: status %d out %+v", len(body), status, out)
	}
	// A body past the limit is refused explicitly.
	over := `{"turn":"trn_a","claim":"c","member":"m","command":"id","pad":"` + strings.Repeat("x", MaxBodyBytes) + `"}`
	status, out = runAgent(t, s2, over, "k")
	if status != http.StatusBadRequest || out.Code != CodeBadRequest {
		t.Errorf("an oversized body: status %d out %+v", status, out)
	}
}

// The agent's hub client follows no redirect: the bearer never leaves for another host.
func TestAgentHubClientNoRedirect(t *testing.T) {
	var hits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("the bearer reached the redirect target: %q", r.Header.Get("Authorization"))
		}
		hits++
		w.WriteHeader(200)
		_, _ = io.WriteString(w, `{"decision":"allow"}`)
	}))
	defer target.Close()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer hub.Close()
	s := NewServer(hub.URL, &fakeExec{}, nil)
	_, err := s.check(context.Background(), &RunRequest{Turn: "trn_a", Claim: "c", Command: "id"}, "secret-bearer")
	if err == nil || hits != 0 {
		t.Fatalf("err %v, the redirect target was hit %d times", err, hits)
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
