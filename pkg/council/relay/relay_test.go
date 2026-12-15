package relay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testBotKey = "tbk1.secret_bot_key_never_leaked_1234"

type capturedReq struct {
	Method  string
	Path    string
	Query   string
	Headers http.Header
	Body    string
}

type testRig struct {
	t         *testing.T
	keyFile   string
	mu        sync.Mutex
	botReqs   []capturedReq
	hostReqs  []capturedReq
	logs      []string
	now       time.Time
	botSrv    *httptest.Server
	hostSrv   *httptest.Server
	relay     *Server
	relaySrv  *httptest.Server
	streamCh  chan struct{}
	streamCtx chan struct{}
}

func newTestRig(t *testing.T, rateLimit int) *testRig {
	t.Helper()
	rig := &testRig{
		t:         t,
		now:       time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC),
		streamCh:  make(chan struct{}),
		streamCtx: make(chan struct{}),
	}
	rig.keyFile = filepath.Join(t.TempDir(), "bot-key")
	if err := os.WriteFile(rig.keyFile, []byte(testBotKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	rig.botSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		rig.mu.Lock()
		rig.botReqs = append(rig.botReqs, capturedReq{
			Method:  r.Method,
			Path:    r.URL.Path,
			Query:   r.URL.RawQuery,
			Headers: r.Header.Clone(),
			Body:    string(bodyBytes),
		})
		rig.mu.Unlock()

		if r.URL.Path == "/api/device/bot/v1/fleet/teknoir-demo/mqtt/stream" && r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("data: fleet-sse-1\n\n"))
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-time.After(150 * time.Millisecond):
				_, _ = w.Write([]byte("data: fleet-sse-2\n\n"))
				if fl != nil {
					fl.Flush()
				}
			case <-r.Context().Done():
				return
			}
			<-r.Context().Done()
			return
		}

		if r.URL.Path == "/api/device/bot/v1/model/v1/messages" && r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("data: chunk1\n\n"))
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-rig.streamCh:
				_, _ = w.Write([]byte("data: chunk2\n\n"))
				if fl != nil {
					fl.Flush()
				}
			case <-r.Context().Done():
				select {
				case <-rig.streamCtx:
				default:
					close(rig.streamCtx)
				}
			}
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "upstream=secret")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(rig.botSrv.Close)

	rig.hostSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		rig.mu.Lock()
		rig.hostReqs = append(rig.hostReqs, capturedReq{
			Method:  r.Method,
			Path:    r.URL.Path,
			Headers: r.Header.Clone(),
			Body:    string(bodyBytes),
		})
		rig.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"state":"done","exit":0,"output":"ok\n"}`))
	}))
	t.Cleanup(rig.hostSrv.Close)

	srv, err := New(Config{
		APIBase:          rig.botSrv.URL + "/api/device/bot/v1",
		KeyFile:          rig.keyFile,
		HostAgentURL:     rig.hostSrv.URL,
		DesktopRateLimit: rateLimit,
		Now: func() time.Time {
			rig.mu.Lock()
			defer rig.mu.Unlock()
			return rig.now
		},
		Logf: func(format string, args ...any) {
			rig.mu.Lock()
			defer rig.mu.Unlock()
			rig.logs = append(rig.logs, format)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rig.relay = srv
	rig.relaySrv = httptest.NewServer(srv)
	t.Cleanup(rig.relaySrv.Close)
	return rig
}

func (r *testRig) advance(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.now = r.now.Add(d)
}

func (r *testRig) lastBotReq() capturedReq {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.botReqs[len(r.botReqs)-1]
}

func (r *testRig) lastHostReq() capturedReq {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hostReqs[len(r.hostReqs)-1]
}

func TestAllowlistMatrix(t *testing.T) {
	rig := newTestRig(t, 100)
	tok, revoke, err := rig.relay.Tokens().Issue(TaskGrant{
		Turn:     "trn_1",
		Claim:    "clm_secret_99",
		Member:   "coder",
		Deadline: rig.now.Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()

	cases := []struct {
		name       string
		method     string
		path       string
		cred       string // "", "bearer", "x-api-key", "bad"
		body       string
		wantStatus int
		wantPath   string
	}{
		{"whoami no token", "GET", "/v1/whoami", "", "", 200, "/api/device/bot/v1/whoami"},
		{"whoami with token", "GET", "/v1/whoami", "bearer", "", 200, "/api/device/bot/v1/whoami"},
		{"whoami wrong method", "POST", "/v1/whoami", "", "", 404, ""},
		{"whoami bad token", "GET", "/v1/whoami", "bad", "", 401, ""},

		{"fleet GET no token", "GET", "/v1/fleet/teknoir-demo/robots", "", "", 200, "/api/device/bot/v1/fleet/teknoir-demo/robots"},
		{"fleet POST with token", "POST", "/v1/fleet/teknoir-demo/robots", "bearer", `{"name":"r1"}`, 200, "/api/device/bot/v1/fleet/teknoir-demo/robots"},
		{"fleet ssh-sign", "POST", "/v1/fleet/teknoir-demo/devices/dev1/ssh-sign", "", `{"data":"a"}`, 200, "/api/device/bot/v1/fleet/teknoir-demo/devices/dev1/ssh-sign"},
		{"fleet empty rest", "GET", "/v1/fleet/", "", "", 404, ""},
		{"fleet bad token", "GET", "/v1/fleet/teknoir-demo/robots", "bad", "", 401, ""},

		{"approval GET no token", "GET", "/v1/council/approvals/apr_01JABC", "", "", 200, "/api/device/bot/v1/council/approvals/apr_01JABC"},
		{"approval POST denied", "POST", "/v1/council/approvals/apr_01JABC", "bearer", `{}`, 404, ""},
		{"approval nested path denied", "GET", "/v1/council/approvals/apr_1/decide", "bearer", "", 404, ""},

		{"model messages no token", "POST", "/v1/model/v1/messages", "", `{"model":"x"}`, 401, ""},
		{"model messages bad token", "POST", "/v1/model/v1/messages", "bad", `{"model":"x"}`, 401, ""},
		{"model messages x-api-key", "POST", "/v1/model/v1/messages", "x-api-key", `{"model":"x"}`, 200, "/api/device/bot/v1/model/v1/messages"},
		{"model messages bearer", "POST", "/v1/model/v1/messages", "bearer", `{"model":"x"}`, 200, "/api/device/bot/v1/model/v1/messages"},
		{"model messages GET denied", "GET", "/v1/model/v1/messages", "bearer", "", 404, ""},
		{"model count_tokens no token", "POST", "/v1/model/v1/messages/count_tokens", "", `{}`, 401, ""},
		{"model count_tokens with token", "POST", "/v1/model/v1/messages/count_tokens", "x-api-key", `{}`, 200, "/api/device/bot/v1/model/v1/messages/count_tokens"},

		{"host run no token", "POST", "/v1/host/run", "", `{"command":"uptime"}`, 401, ""},
		{"host run bad token", "POST", "/v1/host/run", "bad", `{"command":"uptime"}`, 401, ""},
		{"host run with token", "POST", "/v1/host/run", "bearer", `{"command":"uptime"}`, 200, ""},
		{"host run GET denied", "GET", "/v1/host/run", "bearer", "", 404, ""},

		{"device check no token", "POST", "/v1/council/device/check", "", `{"verb":"exec"}`, 401, ""},
		{"device check with token", "POST", "/v1/council/device/check", "bearer", `{"verb":"exec"}`, 200, "/api/device/bot/v1/council/device/check"},

		// Council protocol & key routes must ALWAYS return 404, even with a valid task token.
		{"council work denied", "GET", "/v1/council/work", "bearer", "", 404, ""},
		{"council turns denied", "GET", "/v1/council/turns", "bearer", "", 404, ""},
		{"council claims denied", "POST", "/v1/council/claims", "bearer", `{}`, 404, ""},
		{"council events denied", "POST", "/v1/council/turns/trn_1/events", "bearer", `{}`, 404, ""},
		{"council files denied", "GET", "/v1/council/files/fil_1", "bearer", "", 404, ""},
		{"council host check denied", "POST", "/v1/council/host/check", "bearer", `{}`, 404, ""},
		{"key route denied", "GET", "/v1/key", "bearer", "", 404, ""},
		{"unknown prefix denied", "GET", "/council/turns", "bearer", "", 404, ""},

		// Traversal & smuggling attempts must return 404.
		{"traversal dotdot", "GET", "/v1/fleet/../council/turns", "bearer", "", 404, ""},
		{"traversal encoded dot", "GET", "/v1/fleet/%2e%2e/council/turns", "bearer", "", 404, ""},
		{"traversal encoded slash", "GET", "/v1/fleet/ns%2f..%2fcouncil", "bearer", "", 404, ""},
		{"double slash", "GET", "//v1/whoami", "", "", 404, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, rig.relaySrv.URL+tc.path, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			switch tc.cred {
			case "bearer":
				req.Header.Set("Authorization", "Bearer "+tok)
			case "x-api-key":
				req.Header.Set("X-Api-Key", tok)
			case "bad":
				req.Header.Set("Authorization", "Bearer tbt_invalid_token_value")
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("%s %s: status %d, want %d", tc.method, tc.path, resp.StatusCode, tc.wantStatus)
			}
			if tc.wantPath != "" {
				got := rig.lastBotReq().Path
				if got != tc.wantPath {
					t.Fatalf("upstream path = %q, want %q", got, tc.wantPath)
				}
			}
		})
	}
}

func TestHeaderStrippingAndInjection(t *testing.T) {
	rig := newTestRig(t, 100)

	// 1. Desktop (no token): spoofed turn/claim/member/auth/cookie/verified-jwt are stripped; member=desktop.
	if got := sanitizeIntent("hello\r\nEvil: injected\x00world"); got != "helloEvil: injectedworld" {
		t.Fatalf("sanitizeIntent did not strip control chars: %q", got)
	}
	longIntent := strings.Repeat("a", 1200)
	req, _ := http.NewRequest("GET", rig.relaySrv.URL+"/v1/fleet/teknoir-demo/robots", nil)
	req.Header.Set("X-Teknoir-Turn", "trn_spoof")
	req.Header.Set("X-Teknoir-Claim", "clm_spoof")
	req.Header.Set("X-Teknoir-Member", "captain")
	req.Header.Set("X-Teknoir-Role", "captain")
	req.Header.Set("Cookie", "session=evil")
	req.Header.Set("Verified-Jwt", "forged")
	req.Header.Set("X-Teknoir-Intent", longIntent)
	req.Header.Set("X-Teknoir-Device-Grant", "tbg_grant_ok")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if resp.Header.Get("Set-Cookie") != "" {
		t.Fatalf("Set-Cookie was not stripped from upstream response")
	}

	got := rig.lastBotReq()
	if got.Headers.Get("Authorization") != "Bearer "+testBotKey {
		t.Fatalf("upstream Authorization = %q", got.Headers.Get("Authorization"))
	}
	if got.Headers.Get("X-Teknoir-Member") != "desktop" {
		t.Fatalf("upstream member = %q, want desktop", got.Headers.Get("X-Teknoir-Member"))
	}
	if got.Headers.Get("X-Teknoir-Turn") != "" || got.Headers.Get("X-Teknoir-Claim") != "" {
		t.Fatalf("spoofed turn/claim leaked: turn=%q claim=%q", got.Headers.Get("X-Teknoir-Turn"), got.Headers.Get("X-Teknoir-Claim"))
	}
	if got.Headers.Get("Cookie") != "" || got.Headers.Get("Verified-Jwt") != "" {
		t.Fatalf("cookie or verified-jwt leaked")
	}
	if got.Headers.Get("X-Teknoir-Device-Grant") != "tbg_grant_ok" {
		t.Fatalf("device grant not forwarded on fleet route")
	}
	intent := got.Headers.Get("X-Teknoir-Intent")
	if len(intent) != MaxIntentLen || strings.ContainsAny(intent, "\r\n") {
		t.Fatalf("intent not truncated/sanitized: len=%d", len(intent))
	}

	// 2. With task token: authoritative turn/claim/member injected on fleet, model, host/run, and device/check.
	tok, revoke, err := rig.relay.Tokens().Issue(TaskGrant{
		Turn:     "trn_real",
		Claim:    "clm_real",
		Member:   "coder",
		Deadline: rig.now.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()

	// Model call
	mreq, _ := http.NewRequest("POST", rig.relaySrv.URL+"/v1/model/v1/messages", strings.NewReader(`{"model":"claude-sonnet-5-5"}`))
	mreq.Header.Set("X-Api-Key", tok)
	mreq.Header.Set("X-Teknoir-Turn", "trn_spoof")
	mreq.Header.Set("X-Teknoir-Role", "captain")
	mreq.Header.Set("Anthropic-Version", "2023-06-01")
	mresp, err := http.DefaultClient.Do(mreq)
	if err != nil {
		t.Fatal(err)
	}
	_ = mresp.Body.Close()
	if mresp.StatusCode != 200 {
		t.Fatalf("model status = %d, want 200", mresp.StatusCode)
	}
	mgot := rig.lastBotReq()
	if mgot.Headers.Get("X-Api-Key") != testBotKey || mgot.Headers.Get("Authorization") != "" {
		t.Fatalf("model auth wrong: x-api-key=%q auth=%q", mgot.Headers.Get("X-Api-Key"), mgot.Headers.Get("Authorization"))
	}
	if mgot.Headers.Get("X-Teknoir-Turn") != "trn_real" || mgot.Headers.Get("X-Teknoir-Role") != "coder" {
		t.Fatalf("model headers wrong: turn=%q role=%q", mgot.Headers.Get("X-Teknoir-Turn"), mgot.Headers.Get("X-Teknoir-Role"))
	}

	// Host run rewrites JSON turn/claim/member
	hreq, _ := http.NewRequest("POST", rig.relaySrv.URL+"/v1/host/run", strings.NewReader(`{"turn":"trn_evil","claim":"clm_evil","member":"captain","command":"uptime"}`))
	hreq.Header.Set("Authorization", "Bearer "+tok)
	hresp, err := http.DefaultClient.Do(hreq)
	if err != nil {
		t.Fatal(err)
	}
	_ = hresp.Body.Close()
	if hresp.StatusCode != 200 {
		t.Fatalf("host run status = %d, want 200", hresp.StatusCode)
	}
	hgot := rig.lastHostReq()
	if hgot.Headers.Get("Authorization") != "Bearer "+testBotKey {
		t.Fatalf("host run auth = %q", hgot.Headers.Get("Authorization"))
	}
	var hbody map[string]any
	if err := json.Unmarshal([]byte(hgot.Body), &hbody); err != nil {
		t.Fatal(err)
	}
	if hbody["turn"] != "trn_real" || hbody["claim"] != "clm_real" || hbody["member"] != "coder" {
		t.Fatalf("host run body not rewritten: %+v", hbody)
	}

	// Device check rewrites JSON turn/claim/member
	dreq, _ := http.NewRequest("POST", rig.relaySrv.URL+"/v1/council/device/check", strings.NewReader(`{"turn":"trn_evil","claim":"clm_evil","member":"captain","verb":"exec","devices":["r1"]}`))
	dreq.Header.Set("Authorization", "Bearer "+tok)
	dresp, err := http.DefaultClient.Do(dreq)
	if err != nil {
		t.Fatal(err)
	}
	_ = dresp.Body.Close()
	if dresp.StatusCode != 200 {
		t.Fatalf("device check status = %d, want 200", dresp.StatusCode)
	}
	var dbody map[string]any
	if err := json.Unmarshal([]byte(rig.lastBotReq().Body), &dbody); err != nil {
		t.Fatal(err)
	}
	if dbody["turn"] != "trn_real" || dbody["claim"] != "clm_real" || dbody["member"] != "coder" {
		t.Fatalf("device check body not rewritten: %+v", dbody)
	}

	// POST /v1/council/approvals/:id/result requires a task token; /decide stays 404.
	reqNoTok, _ := http.NewRequest("POST", rig.relaySrv.URL+"/v1/council/approvals/apr_123/result", bytes.NewReader([]byte(`{"exit":0,"output":"ok"}`)))
	respNoTok, err := http.DefaultClient.Do(reqNoTok)
	if err != nil {
		t.Fatal(err)
	}
	_ = respNoTok.Body.Close()
	if respNoTok.StatusCode != http.StatusUnauthorized {
		t.Fatalf("approval result without token = %d, want 401", respNoTok.StatusCode)
	}
	reqDecide, _ := http.NewRequest("POST", rig.relaySrv.URL+"/v1/council/approvals/apr_123/decide", bytes.NewReader([]byte(`{"decision":"approve"}`)))
	reqDecide.Header.Set("Authorization", "Bearer "+tok)
	respDecide, err := http.DefaultClient.Do(reqDecide)
	if err != nil {
		t.Fatal(err)
	}
	_ = respDecide.Body.Close()
	if respDecide.StatusCode != http.StatusNotFound {
		t.Fatalf("approval decide = %d, want 404", respDecide.StatusCode)
	}
	reqRes, _ := http.NewRequest("POST", rig.relaySrv.URL+"/v1/council/approvals/apr_123/result", bytes.NewReader([]byte(`{"exit":0,"output":"ok"}`)))
	reqRes.Header.Set("Authorization", "Bearer "+tok)
	reqRes.Header.Set("Content-Type", "application/json")
	reqRes.Header.Set("X-Teknoir-Turn", "forged")
	respRes, err := http.DefaultClient.Do(reqRes)
	if err != nil {
		t.Fatal(err)
	}
	_ = respRes.Body.Close()
	if respRes.StatusCode != 200 {
		t.Fatalf("approval result with token = %d, want 200", respRes.StatusCode)
	}
	if got := rig.lastBotReq(); got.Path != "/api/device/bot/v1/council/approvals/apr_123/result" ||
		got.Headers.Get("X-Teknoir-Turn") != "trn_real" ||
		got.Headers.Get("X-Teknoir-Claim") != "clm_real" ||
		got.Headers.Get("X-Teknoir-Member") != "coder" {
		t.Fatalf("approval result upstream mismatch: %+v", got)
	}
}

func TestTokenLifecycleAndStreamCancel(t *testing.T) {
	rig := newTestRig(t, 100)
	ts := rig.relay.Tokens()

	// Max 4 live tokens enforced.
	var toks []string
	for i := 0; i < MaxLiveTokens; i++ {
		tok, _, err := ts.Issue(TaskGrant{
			Turn:     "trn_cap",
			Claim:    "clm_cap",
			Member:   "coder",
			Deadline: rig.now.Add(2 * time.Minute),
		})
		if err != nil {
			t.Fatalf("issue %d: %v", i, err)
		}
		if !strings.HasPrefix(tok, TokenPrefix) || len(tok) < 40 {
			t.Fatalf("unexpected token shape: len=%d", len(tok))
		}
		toks = append(toks, tok)
	}
	if _, _, err := ts.Issue(TaskGrant{
		Turn: "trn_cap", Claim: "clm_cap", Member: "coder", Deadline: rig.now.Add(2 * time.Minute),
	}); err != ErrTooManyTokens {
		t.Fatalf("expected ErrTooManyTokens, got %v", err)
	}

	// RevokeTurn clears them all.
	ts.RevokeTurn("trn_cap")
	if ts.LiveCount() != 0 {
		t.Fatalf("live count after RevokeTurn = %d, want 0", ts.LiveCount())
	}
	if _, ok := ts.Validate(toks[0]); ok {
		t.Fatalf("revoked token still validated")
	}

	// Expiry works under fake clock.
	expTok, _, err := ts.Issue(TaskGrant{
		Turn: "trn_exp", Claim: "clm_exp", Member: "coder", Deadline: rig.now.Add(30 * time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	rig.advance(31 * time.Second)
	if _, ok := ts.Validate(expTok); ok {
		t.Fatalf("expired token still validated")
	}

	// Streaming model response flushes chunk1 and cancels upstream when token is revoked mid-stream.
	streamTok, revokeStream, err := ts.Issue(TaskGrant{
		Turn: "trn_stream", Claim: "clm_stream", Member: "coder", Deadline: rig.now.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", rig.relaySrv.URL+"/v1/model/v1/messages", bytes.NewReader([]byte(`{"stream":true}`)))
	req.Header.Set("X-Api-Key", streamTok)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "data: chunk1" {
		t.Fatalf("first streamed chunk = %q (err=%v), want 'data: chunk1'", line, err)
	}
	revokeStream()
	select {
	case <-rig.streamCtx:
	case <-time.After(2 * time.Second):
		t.Fatalf("revoking task token did not cancel in-flight upstream stream")
	}
}

func TestDesktopRateBucket(t *testing.T) {
	rig := newTestRig(t, 3)

	// 3 unauthenticated desktop calls succeed; 4th returns 429.
	for i := 0; i < 3; i++ {
		resp, err := http.Get(rig.relaySrv.URL + "/v1/whoami")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("call %d status = %d, want 200", i+1, resp.StatusCode)
		}
	}
	resp, err := http.Get(rig.relaySrv.URL + "/v1/whoami")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("4th call status = %d, want 429", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatalf("429 missing Retry-After header")
	}

	// Task-token call is NOT blocked by the desktop bucket.
	tok, revoke, err := rig.relay.Tokens().Issue(TaskGrant{
		Turn: "trn_r", Claim: "clm_r", Member: "coder", Deadline: rig.now.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()
	treq, _ := http.NewRequest("GET", rig.relaySrv.URL+"/v1/whoami", nil)
	treq.Header.Set("Authorization", "Bearer "+tok)
	tresp, err := http.DefaultClient.Do(treq)
	if err != nil {
		t.Fatal(err)
	}
	_ = tresp.Body.Close()
	if tresp.StatusCode != 200 {
		t.Fatalf("task-token call blocked by desktop rate limit: status %d", tresp.StatusCode)
	}

	// After 1 minute window slides, desktop calls succeed again.
	rig.advance(61 * time.Second)
	resp2, err := http.Get(rig.relaySrv.URL + "/v1/whoami")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Fatalf("call after window expiry status = %d, want 200", resp2.StatusCode)
	}
}

func TestRelayFleetSSEStreamingAndDuplicateAuthRejection(t *testing.T) {
	rig := newTestRig(t, 100)

	// Duplicate X-Api-Key headers must be rejected with 401.
	dupReq, _ := http.NewRequest("GET", rig.relaySrv.URL+"/v1/whoami", nil)
	dupReq.Header.Add("X-Api-Key", "tbt_a")
	dupReq.Header.Add("X-Api-Key", "tbt_b")
	dupResp, err := http.DefaultClient.Do(dupReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = dupResp.Body.Close()
	if dupResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("duplicate X-Api-Key status = %d, want 401", dupResp.StatusCode)
	}

	// Unauthenticated SSE stream on /v1/fleet/** streams via streamClient and flushes immediately.
	// Use a short timeout on the non-streaming client to prove SSE uses streamClient.
	rig.relay.client.Timeout = 50 * time.Millisecond
	sseReq, _ := http.NewRequest("GET", rig.relaySrv.URL+"/v1/fleet/teknoir-demo/mqtt/stream", nil)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq = sseReq.WithContext(sseCtx)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	if sseResp.StatusCode != 200 {
		t.Fatalf("SSE fleet status = %d, want 200", sseResp.StatusCode)
	}
	br := bufio.NewReader(sseResp.Body)
	line1, err := br.ReadString('\n')
	if err != nil || strings.TrimSpace(line1) != "data: fleet-sse-1" {
		t.Fatalf("first fleet SSE line = %q (err=%v), want 'data: fleet-sse-1'", line1, err)
	}
	// Read past blank separator and require the second event sent at 150ms (>50ms non-streaming timeout).
	for {
		line2, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("second fleet SSE line err=%v (expected stream to survive past 50ms regular timeout)", err)
		}
		if strings.TrimSpace(line2) == "" {
			continue
		}
		if strings.TrimSpace(line2) != "data: fleet-sse-2" {
			t.Fatalf("second fleet SSE line = %q, want 'data: fleet-sse-2'", line2)
		}
		break
	}
	sseCancel()

	// Bidi override characters (U+202E RLO) are stripped from X-Teknoir-Intent.
	if got := sanitizeIntent("restart \u202eservice"); got != "restart service" {
		t.Fatalf("sanitizeIntent kept bidi override: %q", got)
	}
}

func TestListenLoopbackRejectsNonLoopback(t *testing.T) {
	for _, bad := range []string{"0.0.0.0:8091", ":8091", "192.168.1.10:8091", "example.com:8091", "not-an-addr"} {
		if ln, err := ListenLoopback(bad); err == nil {
			_ = ln.Close()
			t.Fatalf("ListenLoopback(%q) unexpectedly succeeded", bad)
		}
	}
	ln, err := ListenLoopback("127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenLoopback(127.0.0.1:0): %v", err)
	}
	addr := ln.Addr().(*net.TCPAddr)
	if !addr.IP.IsLoopback() {
		t.Fatalf("bound non-loopback IP %v", addr.IP)
	}
	_ = ln.Close()
}

func TestLoopbackRelayHostAllowlist(t *testing.T) {
	rig := newTestRig(t, 60)

	for _, okHost := range []string{
		"127.0.0.1:8091",
		"127.0.0.1",
		"localhost:8091",
		"localhost.",
		"[::1]:8091",
		"[::1]",
	} {
		req, _ := http.NewRequest(http.MethodGet, rig.relaySrv.URL+"/v1/whoami", nil)
		req.Host = okHost
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Host=%q: %v", okHost, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("Host=%q status=%d, want 200", okHost, resp.StatusCode)
		}
	}

	for _, badHost := range []string{
		"evil.example.com:8091",
		"127.0.0.1.evil.com:8091",
		"teknoirbot-mqtt-relay.teknoir-desktop.svc.cluster.local:8091",
		"192.168.1.5:8091",
		"localhost:0",
		"localhost:abc",
	} {
		req, _ := http.NewRequest(http.MethodGet, rig.relaySrv.URL+"/v1/whoami", nil)
		req.Host = badHost
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Host=%q: %v", badHost, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("Host=%q status=%d, want 403", badHost, resp.StatusCode)
		}
	}
}

func TestParseHostHeaderTable(t *testing.T) {
	cases := []struct {
		raw      string
		wantHost string
		wantOK   bool
	}{
		{"127.0.0.1", "127.0.0.1", true},
		{"127.0.0.1:8091", "127.0.0.1", true},
		{"LOCALHOST:8091", "localhost", true},
		{"localhost.", "localhost", true},
		{"[::1]", "::1", true},
		{"[::1]:8092", "::1", true},
		{"teknoirbot-mqtt-relay.teknoir-desktop.svc.cluster.local.:8092", "teknoirbot-mqtt-relay.teknoir-desktop.svc.cluster.local", true},
		{"", "", false},
		{"localhost..", "", false},
		{"127.0.0.1.:8091", "", false},
		{"::1", "", false},
		{"::1:8091", "", false},
		{"[::1%25lo]:8091", "", false},
		{"[127.0.0.1]:8091", "", false},
		{"localhost:", "", false},
		{"localhost:0", "", false},
		{"localhost:65536", "", false},
		{"localhost:+80", "", false},
		{"user@localhost:8091", "", false},
		{"localhost/path", "", false},
		{"localhost\r\n", "", false},
	}
	for _, tc := range cases {
		got, ok := parseHostHeader(tc.raw)
		if ok != tc.wantOK || got != tc.wantHost {
			t.Errorf("parseHostHeader(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.wantHost, tc.wantOK)
		}
	}
}
