package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/teknoir/cli/pkg/config"
)

// deviceServer is a fake bot API for the device routes: it keeps every request and answers what
// the test set.
type deviceServer struct {
	mu     sync.Mutex
	reqs   []*http.Request
	bodies []string
	auths  []string
	grants []string
	paths  []string
	answer func(w http.ResponseWriter, r *http.Request, body string)
	srv    *httptest.Server
}

func newDeviceServer(t *testing.T) *deviceServer {
	t.Helper()
	s := &deviceServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.reqs = append(s.reqs, r)
		s.bodies = append(s.bodies, string(b))
		s.auths = append(s.auths, r.Header.Get("Authorization"))
		s.grants = append(s.grants, r.Header.Get("X-Teknoir-Device-Grant"))
		s.paths = append(s.paths, r.URL.Path)
		answer := s.answer
		s.mu.Unlock()
		if answer != nil {
			answer(w, r, string(b))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *deviceServer) fleet() *Fleet {
	return &Fleet{
		Base:  s.srv.URL + "/api/device/bot/v1/fleet/teknoir-demo",
		Root:  s.srv.URL + "/api/device/bot/v1/fleet",
		Token: func(context.Context) (string, error) { return "bot-key", nil },
		bot:   true,
	}
}

func (s *deviceServer) last() (path, body, grant string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.paths) - 1
	return s.paths[n], s.bodies[n], s.grants[n]
}

func TestDeviceCheckSendsTheRequestAndReadsTheAnswer(t *testing.T) {
	s := newDeviceServer(t)
	s.answer = func(w http.ResponseWriter, r *http.Request, _ string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"decision":"allow","class":"read","grant":{"token":"tbg_x","expiresAt":1,"devices":["vdev-1"],"root":false}}`))
	}
	fl := s.fleet()
	req := DeviceCheckRequest{Turn: "trn_a", Claim: "clm_b", Verb: "exec", Devices: []string{"vdev-1"}, Command: "df -h", Seconds: 120}
	ans, raw, err := fl.DeviceCheck(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if ans.Decision != "allow" || ans.Grant == nil || ans.Grant.Token != "tbg_x" || !bytes.Contains(raw, []byte("tbg_x")) {
		t.Errorf("answer %+v raw %s", ans, raw)
	}
	path, body, grant := s.last()
	if path != "/api/device/bot/v1/council/device/check" {
		t.Errorf("path %q", path)
	}
	if grant != "" {
		t.Errorf("the check carries no grant header, got %q", grant)
	}
	var got DeviceCheckRequest
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if got.Turn != "trn_a" || got.Claim != "clm_b" || got.Verb != "exec" || len(got.Devices) != 1 || got.Command != "df -h" || got.Seconds != 120 {
		t.Errorf("body %s", body)
	}
	if s.auths[0] != "Bearer bot-key" {
		t.Errorf("Authorization %q", s.auths[0])
	}
}

func TestDeviceCheck404IsUnsupported(t *testing.T) {
	s := newDeviceServer(t)
	s.answer = func(w http.ResponseWriter, r *http.Request, _ string) {
		http.Error(w, `{"code":"not_found"}`, http.StatusNotFound)
	}
	if _, _, err := s.fleet().DeviceCheck(context.Background(), DeviceCheckRequest{Verb: "exec"}); !errors.Is(err, ErrDeviceAccessUnsupported) {
		t.Fatalf("error %v, want ErrDeviceAccessUnsupported", err)
	}
}

// The grant goes in the header, never in the URL, on all three fleet routes.
func TestDeviceRoutesSendTheGrantInTheHeader(t *testing.T) {
	s := newDeviceServer(t)
	s.answer = func(w http.ResponseWriter, r *http.Request, _ string) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/login"):
			_, _ = w.Write([]byte(`{"devices":[{"name":"vdev-1","namespace":"teknoir-demo","username":"tn","publicSshKey":"ssh-rsa AAA="}],"missing":[],"notReady":[]}`))
		case strings.HasSuffix(r.URL.Path, "/ssh-sign"):
			_, _ = w.Write([]byte(`{"signature":"` + base64.StdEncoding.EncodeToString([]byte("x")) + `"}`))
		case strings.HasSuffix(r.URL.Path, "/tunnel-ticket"):
			_, _ = w.Write([]byte(`{"ticket":"tbh_x","expiresAt":"2026-12-03T10:01:00Z"}`))
		}
	}
	fl := s.fleet()
	ctx := context.Background()
	const grant = "tbg_GRANTSECRET"
	if _, _, err := fl.BotLogin(ctx, grant, []string{"vdev-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := fl.SSHSign(ctx, grant, "vdev-1", "ZGF0YQ==", "rsa-sha2-256"); err != nil {
		t.Fatal(err)
	}
	if _, err := fl.TunnelTicket(ctx, grant, "vdev-1", "ssh", "m3Ul="); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	want := []string{
		"/api/device/bot/v1/fleet/teknoir-demo/devices/login",
		"/api/device/bot/v1/fleet/teknoir-demo/devices/vdev-1/ssh-sign",
		"/api/device/bot/v1/fleet/teknoir-demo/devices/vdev-1/tunnel-ticket",
	}
	for i, p := range want {
		if s.paths[i] != p {
			t.Errorf("path %d %q, want %q", i, s.paths[i], p)
		}
		if s.grants[i] != grant {
			t.Errorf("request %d grant header %q", i, s.grants[i])
		}
		if strings.Contains(s.paths[i], "tbg_") {
			t.Errorf("request %d put the grant in the URL", i)
		}
	}
	if !strings.Contains(s.bodies[0], `"names":["vdev-1"]`) {
		t.Errorf("login body %s", s.bodies[0])
	}
	if !strings.Contains(s.bodies[1], `"alg":"rsa-sha2-256"`) || !strings.Contains(s.bodies[1], `"data":"ZGF0YQ=="`) {
		t.Errorf("sign body %s", s.bodies[1])
	}
	if !strings.Contains(s.bodies[2], `"service":"ssh"`) || !strings.Contains(s.bodies[2], `"wgPublicKey":"m3Ul="`) {
		t.Errorf("ticket body %s", s.bodies[2])
	}
}

// The device routes are a bot's: a person's fleet client never calls them.
func TestDeviceRoutesNeedABotClient(t *testing.T) {
	person := &Fleet{Base: "https://example.invalid/x", Token: func(context.Context) (string, error) { return "t", nil }}
	ctx := context.Background()
	if _, _, err := person.DeviceCheck(ctx, DeviceCheckRequest{}); !errors.Is(err, ErrNotBotFleet) {
		t.Errorf("DeviceCheck: %v", err)
	}
	if _, _, err := person.BotLogin(ctx, "g", []string{"d"}); !errors.Is(err, ErrNotBotFleet) {
		t.Errorf("BotLogin: %v", err)
	}
	if _, err := person.SSHSign(ctx, "g", "d", "x", "y"); !errors.Is(err, ErrNotBotFleet) {
		t.Errorf("SSHSign: %v", err)
	}
	if _, err := person.TunnelTicket(ctx, "g", "d", "s", "k"); !errors.Is(err, ErrNotBotFleet) {
		t.Errorf("TunnelTicket: %v", err)
	}
}

func TestSSHSignParsesTheBlob(t *testing.T) {
	s := newDeviceServer(t)
	blob := []byte("\x00\x00\x00\x0crsa-sha2-256\x00\x00\x00\x03sig")
	s.answer = func(w http.ResponseWriter, r *http.Request, _ string) {
		_, _ = w.Write([]byte(`{"signature":"` + base64.StdEncoding.EncodeToString(blob) + `"}`))
	}
	got, err := s.fleet().SSHSign(context.Background(), "g", "vdev-1", "ZGF0YQ==", "rsa-sha2-256")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, blob) {
		t.Errorf("signature %q", got)
	}
}

func TestDeviceErrorBodyKeepsTheCode(t *testing.T) {
	s := newDeviceServer(t)
	s.answer = func(w http.ResponseWriter, r *http.Request, _ string) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"grant_mismatch","message":"the grant does not cover this device"}`))
	}
	_, err := s.fleet().TunnelTicket(context.Background(), "g", "vdev-1", "ssh", "k")
	var ae *Error
	if !errors.As(err, &ae) || ae.Status != http.StatusForbidden || ae.Code != "grant_mismatch" {
		t.Fatalf("error %v", err)
	}
}

// With --debug on, none of the four device calls shows a grant, a hub ticket, a password or the
// SSH user auth payload (contract Conventions).
func TestDeviceCallsAreRedactedFromDebugOutput(t *testing.T) {
	const (
		grant    = "tbg_GRANTSECRETGRANTSECRETGRANTSECRETGRANTSECRETGRAN"
		ticket   = "tbh_TICKETSECRETTICKETSECRETTICKETSECRETTICKETSECRE"
		password = "SUDO-PASSWORD"
		data     = "VVNFUkFVVEgtUEFZTE9BRA"
	)
	s := newDeviceServer(t)
	s.answer = func(w http.ResponseWriter, r *http.Request, _ string) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/check"):
			_, _ = w.Write([]byte(`{"decision":"allow","grant":{"token":"` + grant + `","expiresAt":1,"devices":["vdev-1"]}}`))
		case strings.HasSuffix(r.URL.Path, "/login"):
			_, _ = w.Write([]byte(`{"devices":[{"name":"vdev-1","username":"tn","publicSshKey":"ssh-rsa AAA=","password":"` + password + `"}],"missing":[],"notReady":[]}`))
		case strings.HasSuffix(r.URL.Path, "/ssh-sign"):
			_, _ = w.Write([]byte(`{"signature":""}`))
		case strings.HasSuffix(r.URL.Path, "/tunnel-ticket"):
			_, _ = w.Write([]byte(`{"ticket":"` + ticket + `","expiresAt":"2026-12-03T10:01:00Z"}`))
		}
	}
	fl := s.fleet()
	ctx := context.Background()

	config.Debug = true
	old := os.Stderr
	r, w, _ := os.Pipe()
	os.Stderr = w
	_, _, _ = fl.DeviceCheck(ctx, DeviceCheckRequest{Verb: "exec", Command: "true"})
	_, _, _ = fl.BotLogin(ctx, grant, []string{"vdev-1"})
	_, _ = fl.SSHSign(ctx, grant, "vdev-1", data, "rsa-sha2-256")
	_, _ = fl.TunnelTicket(ctx, grant, "vdev-1", "ssh", "m3Ul=")
	_ = w.Close()
	os.Stderr = old
	config.Debug = false

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	out := buf.String()
	for _, secret := range []string{grant, ticket, password, data} {
		if strings.Contains(out, secret) {
			t.Errorf("the debug output shows a secret (%q):\n%s", secret, out)
		}
	}
	// The check itself is still visible: the paths are what debug is for.
	if !strings.Contains(out, "/council/device/check") {
		t.Errorf("the debug output does not show the check request:\n%s", out)
	}
}

func TestDeviceApprovalStates(t *testing.T) {
	cases := []struct {
		state string
		kind  string
		check func(t *testing.T, err error)
	}{
		{"executing", "device", func(t *testing.T, err error) {
			var e *DeviceApprovalRunning
			if !errors.As(err, &e) {
				t.Errorf("error %v, want DeviceApprovalRunning", err)
			}
		}},
		{"done", "device", func(t *testing.T, err error) {
			var e *DeviceApprovalRan
			if !errors.As(err, &e) {
				t.Errorf("error %v, want DeviceApprovalRan", err)
			}
		}},
		{"failed", "device", func(t *testing.T, err error) {
			var e *DeviceApprovalRan
			if !errors.As(err, &e) {
				t.Errorf("error %v, want DeviceApprovalRan", err)
			}
		}},
		{"denied", "device", func(t *testing.T, err error) {
			var e *ApprovalDeclined
			if !errors.As(err, &e) {
				t.Errorf("error %v, want ApprovalDeclined", err)
			}
		}},
		{"approved", "device", func(t *testing.T, err error) {
			var e *ApprovalApproved
			if !errors.As(err, &e) {
				t.Errorf("error %v, want ApprovalApproved", err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.state, func(t *testing.T) {
			f := &Fleet{bot: true}
			done, _, err := f.approvalOutcome("POST", "u", &Approval{ID: "apr_1", Kind: c.kind, State: c.state, Summary: "s"})
			if !done {
				t.Fatalf("state %s is not final", c.state)
			}
			c.check(t, err)
		})
	}
}
