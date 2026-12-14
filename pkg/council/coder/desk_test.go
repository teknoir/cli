package coder

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teknoir/cli/pkg/council/model"
	"github.com/teknoir/cli/pkg/council/relay"
	"github.com/teknoir/cli/pkg/desktop"
)

type fakeDeskExec struct {
	mu      sync.Mutex
	calls   []desktop.ExecRequest
	handler func(ctx context.Context, req desktop.ExecRequest, onChunk func(desktop.ExecChunk)) (int, error)
}

func (f *fakeDeskExec) Exec(ctx context.Context, req desktop.ExecRequest, onChunk func(desktop.ExecChunk)) (int, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	h := f.handler
	f.mu.Unlock()
	if h != nil {
		return h(ctx, req, onChunk)
	}
	return 0, nil
}

func (f *fakeDeskExec) openCodeCall() (desktop.ExecRequest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if len(c.Argv) > 0 && c.Argv[0] == "opencode" {
			return c, true
		}
	}
	return desktop.ExecRequest{}, false
}

func TestRunViaDeskEnvTokenLifecycleAndIsolation(t *testing.T) {
	workRoot := t.TempDir()
	home := t.TempDir()
	tokens := relay.NewTokenStore(4, nil)

	var logsMu sync.Mutex
	var logs []string
	var seenToken string
	var tokenValidDuringExec bool

	desk := &fakeDeskExec{
		handler: func(ctx context.Context, req desktop.ExecRequest, onChunk func(desktop.ExecChunk)) (int, error) {
			if len(req.Argv) > 0 && req.Argv[0] == "git" {
				return 0, nil
			}
			seenToken = req.Env["TEKNOIRBOT_TASK_TOKEN"]
			_, tokenValidDuringExec = tokens.Validate(seenToken)

			// Emit a valid OpenCode JSON stream on stdout.
			emit := func(v any) {
				b, _ := json.Marshal(v)
				onChunk(desktop.ExecChunk{Out: string(b) + "\n"})
			}
			emit(map[string]any{"type": "step_start", "sessionID": "ses_desk001"})
			emit(map[string]any{"type": "text", "sessionID": "ses_desk001", "part": map[string]any{"type": "text", "text": "done via desk"}})
			emit(map[string]any{
				"type":      "step_finish",
				"sessionID": "ses_desk001",
				"part": map[string]any{
					"tokens": map[string]any{"input": 100, "output": 50},
				},
			})
			return 0, nil
		},
	}

	r := New(Config{
		WorkRoot:    workRoot,
		Home:        home,
		Desk:        desk,
		RelayTokens: tokens,
		RelayURL:    "http://127.0.0.1:8091/",
		Logf: func(format string, args ...any) {
			logsMu.Lock()
			logs = append(logs, format)
			logsMu.Unlock()
		},
	})

	const claim = "clm_secret_claim_123"
	rep := r.Run(context.Background(), Task{
		TurnID:        testTurn,
		ThreadID:      testThread,
		Claim:         claim,
		Prompt:        "write hello world",
		ConfigVariant: "creator",
		Effort:        "high",
		ApprovalWait:  "30s",
	})
	if rep.State != StateDone {
		t.Fatalf("rep = %+v, want done", rep)
	}
	if rep.Text != "done via desk" || rep.SessionID != "ses_desk001" || rep.Steps != 1 {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if !tokenValidDuringExec {
		t.Fatal("relay task token was not valid while OpenCode was running")
	}
	if !strings.HasPrefix(seenToken, relay.TokenPrefix) {
		t.Fatalf("task token = %q, want %s prefix", seenToken, relay.TokenPrefix)
	}
	if _, stillValid := tokens.Validate(seenToken); stillValid {
		t.Fatal("relay task token remained valid after Coder task returned")
	}

	req, ok := desk.openCodeCall()
	if !ok {
		t.Fatal("no opencode exec call recorded")
	}
	if !req.LoginEnv || !req.CleanOpenCodeAuth || req.RespectPrivacy {
		t.Errorf("flags LoginEnv=%v CleanOpenCodeAuth=%v RespectPrivacy=%v", req.LoginEnv, req.CleanOpenCodeAuth, req.RespectPrivacy)
	}
	wantEnv := map[string]string{
		"OPENCODE_CONFIG":                 "/etc/teknoirbot/opencode-creator-shared.json",
		"XDG_CONFIG_HOME":                 DefaultConfigHome,
		"XDG_DATA_HOME":                   workRoot + "/.coder/opencode",
		"OPENCODE_DISABLE_PROJECT_CONFIG": "1",
		"TEKNOIRBOT_RELAY":                "http://127.0.0.1:8091",
		"TEKNOIRBOT_MEMBER":               "coder",
		"TEKNOIRBOT_TURN":                 testTurn,
		"TNCTL_APPROVAL_WAIT":             "30s",
	}
	for k, want := range wantEnv {
		if got := req.Env[k]; got != want {
			t.Errorf("Env[%q] = %q, want %q", k, got, want)
		}
	}
	for _, forbidden := range []string{"TNCTL_BOT_KEY_FILE", "TEKNOIRBOT_CLAIM", "TEKNOIRBOT_API"} {
		if _, present := req.Env[forbidden]; present {
			t.Errorf("forbidden env var %q leaked into desktop container", forbidden)
		}
	}
	joinedLogs := strings.Join(logs, "\n")
	if strings.Contains(joinedLogs, seenToken) || strings.Contains(joinedLogs, claim) {
		t.Errorf("sensitive token or claim appeared in coder logs")
	}
}

func TestRunViaDeskFailsClosedWithoutRelay(t *testing.T) {
	desk := &fakeDeskExec{}
	r := New(Config{
		WorkRoot: t.TempDir(),
		Home:     t.TempDir(),
		Desk:     desk,
	})
	rep := r.Run(context.Background(), Task{
		TurnID:   testTurn,
		ThreadID: testThread,
		Claim:    "clm_1",
		Prompt:   "hello",
	})
	if rep.State != StateFailed || rep.Reason != ReasonStart {
		t.Fatalf("rep = %+v, want failed/start", rep)
	}
	if _, ok := desk.openCodeCall(); ok {
		t.Fatal("opencode should not have started without relay configuration")
	}
}

func TestRunViaDeskRevokesTokenOnCancelAndBudget(t *testing.T) {
	t.Run("context cancel", func(t *testing.T) {
		tokens := relay.NewTokenStore(4, nil)
		started := make(chan string, 1)
		desk := &fakeDeskExec{
			handler: func(ctx context.Context, req desktop.ExecRequest, onChunk func(desktop.ExecChunk)) (int, error) {
				if req.Argv[0] == "git" {
					return 0, nil
				}
				started <- req.Env["TEKNOIRBOT_TASK_TOKEN"]
				<-ctx.Done()
				return 137, ctx.Err()
			},
		}
		r := New(Config{
			WorkRoot:    t.TempDir(),
			Home:        t.TempDir(),
			Desk:        desk,
			RelayTokens: tokens,
			RelayURL:    "http://127.0.0.1:8091",
		})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan Report, 1)
		go func() {
			done <- r.Run(ctx, Task{TurnID: testTurn, ThreadID: testThread, Claim: "clm_cancel", Prompt: "wait", ConfigVariant: "read"})
		}()
		tok := <-started
		cancel()
		rep := <-done
		if rep.Reason != ReasonCancelled {
			t.Fatalf("reason = %q, want %q", rep.Reason, ReasonCancelled)
		}
		if _, ok := tokens.Validate(tok); ok {
			t.Fatal("token was not revoked on cancel")
		}
	})

	t.Run("budget stop revokes token", func(t *testing.T) {
		tokens := relay.NewTokenStore(4, nil)
		var tok string
		desk := &fakeDeskExec{
			handler: func(ctx context.Context, req desktop.ExecRequest, onChunk func(desktop.ExecChunk)) (int, error) {
				if req.Argv[0] == "git" {
					return 0, nil
				}
				tok = req.Env["TEKNOIRBOT_TASK_TOKEN"]
				b, _ := json.Marshal(map[string]any{
					"type": "step_finish",
					"part": map[string]any{"tokens": map[string]any{"input": 500, "output": 100}},
				})
				onChunk(desktop.ExecChunk{Out: string(b) + "\n"})
				<-ctx.Done()
				return 137, errors.New("killed")
			},
		}
		r := New(Config{
			WorkRoot:    t.TempDir(),
			Home:        t.TempDir(),
			Desk:        desk,
			RelayTokens: tokens,
			RelayURL:    "http://127.0.0.1:8091",
		})
		rep := r.Run(context.Background(), Task{
			TurnID:   testTurn,
			ThreadID: testThread,
			Claim:    "clm_budget",
			Prompt:   "run",
			OnStep:   func(model.Usage) bool { return false },
		})
		if rep.Reason != ReasonBudget {
			t.Fatalf("reason = %q, want %q", rep.Reason, ReasonBudget)
		}
		if _, ok := tokens.Validate(tok); ok {
			t.Fatal("token was not revoked on budget stop")
		}
	})
}

func TestSharedConfigVariantDefaultsFailClosedToNone(t *testing.T) {
	r := New(Config{ConfigFile: "/etc/teknoirbot/opencode.json"})
	if got := r.sharedConfigFile(Task{ConfigVariant: ""}); got != "/etc/teknoirbot/opencode-none-shared.json" {
		t.Fatalf("got %q, want none-shared", got)
	}
	if got := r.sharedConfigFile(Task{ConfigVariant: "creator-device"}); got != "/etc/teknoirbot/opencode-creator-device-shared.json" {
		t.Fatalf("got %q, want creator-device-shared", got)
	}
	_ = time.Second
}
