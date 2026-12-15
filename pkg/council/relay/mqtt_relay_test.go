package relay

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestMQTTRelay(t *testing.T, ns string, upstreamHandler http.HandlerFunc) (*httptest.Server, *MQTTServer, *[]string, *sync.Mutex) {
	t.Helper()
	up := httptest.NewServer(upstreamHandler)
	t.Cleanup(up.Close)

	keyPath := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyPath, []byte("tb_secret_bot_key_for_mqtt_relay\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var logs []string
	srv, err := NewMQTT(MQTTConfig{
		APIBase:   up.URL + "/api/device/bot/v1",
		KeyFile:   keyPath,
		Namespace: ns,
		Logf: func(format string, args ...any) {
			mu.Lock()
			logs = append(logs, format)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewMQTT: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, srv, &logs, &mu
}

func TestMQTTRelayStreamsSSEAndStripsCallerHeaders(t *testing.T) {
	var gotAuth, gotAccept, gotMember, gotCookie, gotCustom, gotPath, gotQuery string
	ts, _, _, _ := newTestMQTTRelay(t, "teknoir-demo", func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		gotMember = r.Header.Get("X-Teknoir-Member")
		gotCookie = r.Header.Get("Cookie")
		gotCustom = r.Header.Get("X-Teknoir-Turn")
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "event: message\ndata: {\"topic\":\"/devices/r1/state/ros/kitti\",\"payload\":\"e30=\"}\n\n")
		if fl != nil {
			fl.Flush()
		}
	})

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/fleet/teknoir-demo/mqtt/stream?topic=/devices/r1/state/ros/kitti", nil)
	req.Header.Set("Authorization", "Bearer attacker-token")
	req.Header.Set("Cookie", "session=evil")
	req.Header.Set("X-Teknoir-Turn", "forged-turn")
	req.Header.Set("X-Teknoir-Member", "coder")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET mqtt stream: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	sc := bufio.NewScanner(resp.Body)
	var lines []string
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "event: message") || !strings.Contains(joined, "/devices/r1/state/ros/kitti") {
		t.Fatalf("unexpected SSE body: %q", joined)
	}
	if gotAuth != "Bearer tb_secret_bot_key_for_mqtt_relay" {
		t.Errorf("upstream Authorization = %q", gotAuth)
	}
	if gotAccept != "text/event-stream" {
		t.Errorf("upstream Accept = %q", gotAccept)
	}
	if gotMember != "apps-mqtt-relay" {
		t.Errorf("upstream X-Teknoir-Member = %q, want apps-mqtt-relay", gotMember)
	}
	if gotCookie != "" || gotCustom != "" {
		t.Errorf("caller headers leaked: Cookie=%q X-Teknoir-Turn=%q", gotCookie, gotCustom)
	}
	if gotPath != "/api/device/bot/v1/fleet/teknoir-demo/mqtt/stream" {
		t.Errorf("upstream path = %q", gotPath)
	}
	if gotQuery != "topic=%2Fdevices%2Fr1%2Fstate%2Fros%2Fkitti" {
		t.Errorf("upstream query = %q", gotQuery)
	}
}

func TestMQTTRelayDeniesOtherRoutesMethodsAndNamespaces(t *testing.T) {
	upstreamHit := false
	ts, _, _, _ := newTestMQTTRelay(t, "teknoir-demo", func(w http.ResponseWriter, r *http.Request) {
		upstreamHit = true
		w.WriteHeader(http.StatusOK)
	})

	cases := []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodPost, "/v1/fleet/teknoir-demo/mqtt/stream?topic=/devices/+/state/%23", http.StatusNotFound},
		{http.MethodGet, "/v1/fleet/other-ns/mqtt/stream?topic=/devices/+/state/%23", http.StatusNotFound},
		{http.MethodGet, "/v1/whoami", http.StatusNotFound},
		{http.MethodGet, "/v1/fleet/teknoir-demo/devices", http.StatusNotFound},
		{http.MethodPost, "/v1/model/v1/messages", http.StatusNotFound},
		{http.MethodPost, "/v1/host/run", http.StatusNotFound},
		{http.MethodGet, "/v1/fleet/teknoir-demo/mqtt/stream/extra?topic=/devices/+/state/%23", http.StatusNotFound},
		{http.MethodGet, "/v1/fleet/teknoir-demo/mqtt/stream/../devices", http.StatusNotFound},
		{http.MethodGet, "/v1/fleet/teknoir-demo/mqtt/stream", http.StatusBadRequest},
		{http.MethodGet, "/v1/fleet/teknoir-demo/mqtt/stream?topic=/devices/r1/config", http.StatusBadRequest},
		{http.MethodGet, "/v1/fleet/teknoir-demo/mqtt/stream?topic=/devices/r1/commands/restart", http.StatusBadRequest},
		{http.MethodGet, "/v1/fleet/teknoir-demo/mqtt/stream?topic=%23", http.StatusBadRequest},
		{http.MethodGet, "/v1/fleet/teknoir-demo/mqtt/stream?topic=/devices/+/state/%23&extra=1", http.StatusBadRequest},
	}

	for _, tc := range cases {
		req, _ := http.NewRequest(tc.method, ts.URL+tc.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s %s: status=%d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
	}
	if upstreamHit {
		t.Error("upstream was hit on denied requests")
	}
}

func TestNewMQTTValidation(t *testing.T) {
	if _, err := NewMQTT(MQTTConfig{APIBase: "http://example.com/api", KeyFile: "/tmp/k", Namespace: "ns"}); err == nil {
		t.Error("expected error for non-https non-loopback APIBase")
	}
	if _, err := NewMQTT(MQTTConfig{APIBase: "https://example.com/api", KeyFile: "", Namespace: "ns"}); err == nil {
		t.Error("expected error for empty KeyFile")
	}
	if _, err := NewMQTT(MQTTConfig{APIBase: "https://example.com/api", KeyFile: "/tmp/k", Namespace: "../bad"}); err == nil {
		t.Error("expected error for invalid Namespace")
	}
}

func TestMQTTRelayShutdownCancelsActiveStream(t *testing.T) {
	started := make(chan struct{})
	upstreamDone := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			_, _ = io.WriteString(w, ": open\n\n")
			fl.Flush()
		}
		close(started)
		<-r.Context().Done()
		close(upstreamDone)
	}))
	defer up.Close()

	keyPath := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyPath, []byte("tb_key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, err := NewMQTT(MQTTConfig{
		APIBase:   up.URL + "/api/device/bot/v1",
		KeyFile:   keyPath,
		Namespace: "teknoir-demo",
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()

	req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/v1/fleet/teknoir-demo/mqtt/stream?topic=/devices/%2B/state/%23", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET stream status=%d body=%s", resp.StatusCode, body)
	}
	<-started

	start := time.Now()
	shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Shutdown blocked for %v, want fast cancellation", elapsed)
	}
	select {
	case <-upstreamDone:
	case <-time.After(time.Second):
		t.Fatal("upstream SSE request was not cancelled on Shutdown")
	}
}

func TestMQTTRelayDefaultAliasRoute(t *testing.T) {
	var gotPath, gotQuery, gotAuth string
	ts, _, _, _ := newTestMQTTRelay(t, "teknoir-demo", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: message\ndata: {\"topic\":\"/devices/r1/state\",\"payload\":\"{}\"}\n\n")
	})

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/mqtt/stream?topic=/devices/%2B/state/%23", nil)
	req.Host = "teknoirbot-mqtt-relay.teknoir-desktop.svc.cluster.local:8092"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET alias route: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "event: message") {
		t.Fatalf("unexpected SSE body: %s", body)
	}
	if gotPath != "/api/device/bot/v1/fleet/teknoir-demo/mqtt/stream" {
		t.Errorf("upstream path = %q, want teamspace-implied fleet path", gotPath)
	}
	if gotQuery != "topic=%2Fdevices%2F%2B%2Fstate%2F%23" {
		t.Errorf("upstream query = %q", gotQuery)
	}
	if gotAuth != "Bearer tb_secret_bot_key_for_mqtt_relay" {
		t.Errorf("upstream auth = %q", gotAuth)
	}

	// Trailing path or traversal on the alias route must still be denied.
	for _, bad := range []string{
		"/v1/mqtt/stream/extra?topic=/devices/%2B/state/%23",
		"/v1/mqtt/stream/../whoami",
	} {
		r2, _ := http.NewRequest(http.MethodGet, ts.URL+bad, nil)
		resp2, err := http.DefaultClient.Do(r2)
		if err != nil {
			t.Fatalf("GET %s: %v", bad, err)
		}
		_, _ = io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()
		if resp2.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s status=%d, want 404", bad, resp2.StatusCode)
		}
	}
}

func TestMQTTRelayRateLimit(t *testing.T) {
	upHits := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upHits++
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, ": open\n\n")
	}))
	defer up.Close()

	keyPath := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyPath, []byte("tb_key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	srv, err := NewMQTT(MQTTConfig{
		APIBase:   up.URL + "/api/device/bot/v1",
		KeyFile:   keyPath,
		Namespace: "teknoir-demo",
		RateLimit: 2,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	get := func() *http.Response {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/mqtt/stream?topic=/devices/%2B/state/%23", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		return resp
	}

	for i := 0; i < 2; i++ {
		resp := get()
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("req %d status=%d, want 200", i+1, resp.StatusCode)
		}
	}

	resp := get()
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("3rd req status=%d body=%s, want 429", resp.StatusCode, body)
	}
	ra, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	if err != nil || ra < 1 {
		t.Fatalf("Retry-After = %q, want positive integer", resp.Header.Get("Retry-After"))
	}
	var payload map[string]string
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal 429 body: %v", err)
	}
	if payload["code"] != "rate_limited" || !strings.Contains(payload["message"], "2/min") {
		t.Fatalf("unexpected 429 payload: %+v", payload)
	}
	if upHits != 2 {
		t.Fatalf("upstream hits = %d, want 2", upHits)
	}

	// Advancing past the 1-minute window restores capacity.
	now = now.Add(61 * time.Second)
	resp = get()
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post-window status=%d, want 200", resp.StatusCode)
	}
}

func TestMQTTRelayConcurrentStreamLimit(t *testing.T) {
	opened := make(chan struct{}, 10)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			_, _ = io.WriteString(w, ": open\n\n")
			fl.Flush()
		}
		opened <- struct{}{}
		<-r.Context().Done()
	}))
	defer up.Close()

	keyPath := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyPath, []byte("tb_key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, err := NewMQTT(MQTTConfig{
		APIBase:    up.URL + "/api/device/bot/v1",
		KeyFile:    keyPath,
		Namespace:  "teknoir-demo",
		MaxStreams: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	var cancels []context.CancelFunc
	var resps []*http.Response
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/mqtt/stream?topic=/devices/%2B/state/%23", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			t.Fatalf("open stream %d: %v", i+1, err)
		}
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			cancel()
			t.Fatalf("stream %d status=%d body=%s", i+1, resp.StatusCode, body)
		}
		<-opened
		cancels = append(cancels, cancel)
		resps = append(resps, resp)
	}

	// 4th concurrent stream must be rejected with 429 and Retry-After.
	req4, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/mqtt/stream?topic=/devices/%2B/state/%23", nil)
	resp4, err := http.DefaultClient.Do(req4)
	if err != nil {
		t.Fatalf("4th stream: %v", err)
	}
	body4, _ := io.ReadAll(resp4.Body)
	_ = resp4.Body.Close()
	if resp4.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("4th stream status=%d body=%s, want 429", resp4.StatusCode, body4)
	}
	if resp4.Header.Get("Retry-After") == "" {
		t.Fatal("4th stream 429 missing Retry-After header")
	}
	var payload map[string]string
	if err := json.Unmarshal(body4, &payload); err != nil {
		t.Fatalf("unmarshal 429 body: %v", err)
	}
	if payload["code"] != "stream_limit" || !strings.Contains(payload["message"], "limit 3") {
		t.Fatalf("unexpected stream_limit payload: %+v", payload)
	}

	// Closing one stream frees its slot.
	cancels[0]()
	_ = resps[0].Body.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		ctx5, cancel5 := context.WithCancel(context.Background())
		req5, _ := http.NewRequestWithContext(ctx5, http.MethodGet, ts.URL+"/v1/mqtt/stream?topic=/devices/%2B/state/%23", nil)
		resp5, err := http.DefaultClient.Do(req5)
		if err != nil {
			cancel5()
			t.Fatalf("5th stream: %v", err)
		}
		if resp5.StatusCode == http.StatusOK {
			<-opened
			cancel5()
			_ = resp5.Body.Close()
			break
		}
		_, _ = io.ReadAll(resp5.Body)
		_ = resp5.Body.Close()
		cancel5()
		if time.Now().After(deadline) {
			t.Fatalf("slot was not freed after closing stream 1 (last status=%d)", resp5.StatusCode)
		}
		time.Sleep(25 * time.Millisecond)
	}
	for i := 1; i < len(cancels); i++ {
		cancels[i]()
		_ = resps[i].Body.Close()
	}
}

func TestMQTTRelayHostAllowlist(t *testing.T) {
	ts, _, _, _ := newTestMQTTRelay(t, "teknoir-demo", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, ": open\n\n")
	})

	for _, okHost := range []string{
		"127.0.0.1:8092",
		"localhost:8092",
		"[::1]:8092",
		"teknoirbot-mqtt-relay:8092",
		"teknoirbot-mqtt-relay.teknoir-desktop:8092",
		"teknoirbot-mqtt-relay.teknoir-desktop.svc:8092",
		"teknoirbot-mqtt-relay.teknoir-desktop.svc.cluster.local:8092",
		"teknoirbot-mqtt-relay.teknoir-desktop.svc.cluster.local.:8092",
	} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/mqtt/stream?topic=/devices/%2B/state/%23", nil)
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
		"evil.example.com:8092",
		"teknoirbot-mqtt-relay.evil.com:8092",
		"10.43.0.10:8092",
		"localhost..:8092",
		"127.0.0.1:99999",
		"127.0.0.1:abc",
	} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/mqtt/stream?topic=/devices/%2B/state/%23", nil)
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

func TestMQTTRelayStreamLimitDoesNotBurnRateBudgetAndReleasesOnError(t *testing.T) {
	// 1. Stream-limit rejections must NOT consume open-rate tokens so a looping 4th pod
	//    cannot rate-limit reconnects of live streams.
	opened := make(chan struct{}, 10)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			_, _ = io.WriteString(w, ": open\n\n")
			fl.Flush()
		}
		opened <- struct{}{}
		<-r.Context().Done()
	}))
	defer up.Close()

	keyPath := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyPath, []byte("tb_key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, err := NewMQTT(MQTTConfig{
		APIBase:    up.URL + "/api/device/bot/v1",
		KeyFile:    keyPath,
		Namespace:  "teknoir-demo",
		MaxStreams: 1,
		RateLimit:  2,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	ctx1, cancel1 := context.WithCancel(context.Background())
	req1, _ := http.NewRequestWithContext(ctx1, http.MethodGet, ts.URL+"/v1/mqtt/stream?topic=/devices/%2B/state/%23", nil)
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		cancel1()
		t.Fatalf("stream 1: %v", err)
	}
	<-opened

	// Hammer 5 blocked requests while stream 1 holds the only slot (well above RateLimit=2).
	for i := 0; i < 5; i++ {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/mqtt/stream?topic=/devices/%2B/state/%23", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("blocked req %d: %v", i, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(body), "stream_limit") {
			t.Fatalf("blocked req %d status=%d body=%s, want 429 stream_limit", i, resp.StatusCode, body)
		}
	}

	// Close stream 1; a reconnect must still succeed using the untouched 2nd rate token.
	cancel1()
	_ = resp1.Body.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		ctx2, cancel2 := context.WithCancel(context.Background())
		req2, _ := http.NewRequestWithContext(ctx2, http.MethodGet, ts.URL+"/v1/mqtt/stream?topic=/devices/%2B/state/%23", nil)
		resp2, err := http.DefaultClient.Do(req2)
		if err != nil {
			cancel2()
			t.Fatalf("reconnect: %v", err)
		}
		if resp2.StatusCode == http.StatusOK {
			<-opened
			cancel2()
			_ = resp2.Body.Close()
			break
		}
		body, _ := io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()
		cancel2()
		if strings.Contains(string(body), "rate_limited") {
			t.Fatalf("blocked stream_limit attempts burned rate budget: %s", body)
		}
		if time.Now().After(deadline) {
			t.Fatalf("slot not freed before deadline: status=%d body=%s", resp2.StatusCode, body)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// 2. Slot is released immediately on missing key (503) and upstream failure (502).
	srvErr, err := NewMQTT(MQTTConfig{
		APIBase:    "http://127.0.0.1:1/api/device/bot/v1",
		KeyFile:    filepath.Join(t.TempDir(), "missing-key"),
		Namespace:  "teknoir-demo",
		MaxStreams: 1,
		RateLimit:  10,
	})
	if err != nil {
		t.Fatal(err)
	}
	tsErr := httptest.NewServer(srvErr)
	defer tsErr.Close()
	for i := 0; i < 3; i++ {
		req, _ := http.NewRequest(http.MethodGet, tsErr.URL+"/v1/mqtt/stream?topic=/devices/%2B/state/%23", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("missing key req %d: %v", i, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("missing key req %d status=%d, want 503 (slot leaked if 429)", i, resp.StatusCode)
		}
	}
}
