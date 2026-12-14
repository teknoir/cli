package relay

import (
	"bufio"
	"context"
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
