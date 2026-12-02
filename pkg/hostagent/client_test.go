package hostagent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func keyFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(p, []byte("bot-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestClientRun(t *testing.T) {
	var got RunRequest
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/run" {
			t.Errorf("path %s", r.URL.Path)
		}
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(RunResult{State: StateDone, Exit: 0, Output: "hi\n"})
	}))
	defer srv.Close()
	t.Setenv(EnvURL, "")
	c := Client{BaseURL: srv.URL, Key: func() (string, error) { return "k1", nil }}
	out, err := c.Run(context.Background(), RunRequest{Turn: "trn_a", Claim: "c", Member: "m", Command: "echo hi"})
	if err != nil || out.State != StateDone || out.Output != "hi\n" {
		t.Fatalf("%+v %v", out, err)
	}
	if auth != "Bearer k1" || got.Command != "echo hi" || got.Turn != "trn_a" {
		t.Errorf("auth %q req %+v", auth, got)
	}
}

func TestClientBaseFirstOfThree(t *testing.T) {
	t.Setenv(EnvURL, "")
	if b := (Client{}).Base(); b != DefaultURL {
		t.Errorf("default %q", b)
	}
	t.Setenv(EnvURL, "http://from-env:8790/")
	if b := (Client{}).Base(); b != "http://from-env:8790" {
		t.Errorf("env %q", b)
	}
	if b := (Client{BaseURL: "http://flag:1/"}).Base(); b != "http://flag:1" {
		t.Errorf("flag %q", b)
	}
}

func TestClientKeyFromFile(t *testing.T) {
	t.Setenv("TNCTL_BOT_KEY_FILE", keyFile(t))
	k, err := (Client{}).key()
	if err != nil || k != "bot-key" {
		t.Errorf("%q %v", k, err)
	}
}

// An unreachable agent is ErrUnreachable: this bot's computer has none yet.
func TestClientUnreachable(t *testing.T) {
	t.Setenv(EnvURL, "")
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c := Client{BaseURL: url, Key: func() (string, error) { return "k", nil }}
	_, err := c.Run(context.Background(), RunRequest{Turn: "trn_a", Claim: "c", Member: "m", Command: "id"})
	if err == nil || !strings.Contains(err.Error(), "has no host agent yet") {
		t.Errorf("err = %v", err)
	}
}

func TestClient401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(RunResult{State: StateRefused, Code: "unauthorized", Message: "no key"})
	}))
	defer srv.Close()
	c := Client{BaseURL: srv.URL, Key: func() (string, error) { return "k", nil }}
	_, err := c.Run(context.Background(), RunRequest{Turn: "trn_a", Claim: "c", Member: "m", Command: "id"})
	if err == nil || !strings.Contains(err.Error(), "refused the bot's key") {
		t.Errorf("err = %v", err)
	}
}
