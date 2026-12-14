package coder

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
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
		if len(c.Argv) > 0 && c.Argv[0] == DefaultDeskBinary {
			return c, true
		}
	}
	return desktop.ExecRequest{}, false
}

func (f *fakeDeskExec) allCalls() []desktop.ExecRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]desktop.ExecRequest(nil), f.calls...)
}

func isDeskHelperArgv(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	return argv[0] == deskGitBinary || argv[0] == deskShBinary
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
			if len(req.Argv) > 0 && req.Argv[0] == deskGitBinary {
				if len(req.Argv) > 0 && req.Argv[len(req.Argv)-1] == "--porcelain" {
					onChunk(desktop.ExecChunk{Out: "?? .thread\n M app.go\n?? notes.txt\n"})
				}
				return 0, nil
			}
			if len(req.Argv) > 0 && req.Argv[0] == deskShBinary {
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
	if len(rep.Changed) != 2 || rep.Changed[0] != " M app.go" || rep.Changed[1] != "?? notes.txt" {
		t.Fatalf("rep.Changed = %v, want [ M app.go, ?? notes.txt]", rep.Changed)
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
	if req.Argv[0] != DefaultDeskBinary {
		t.Errorf("Argv[0] = %q, want absolute %q", req.Argv[0], DefaultDeskBinary)
	}
	wantMinTimeout := int((DefaultTimeout + 2*DefaultKillGrace).Seconds())
	if req.TimeoutSec < wantMinTimeout {
		t.Errorf("TimeoutSec = %d, want >= %d (Timeout + 2*KillGrace)", req.TimeoutSec, wantMinTimeout)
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
	// Sensitive/override env vars must be explicitly blanked ("") so the desk agent removes them
	// even if the person's login shell profile exports them.
	for _, blanked := range []string{"TNCTL_BOT_KEY_FILE", "TEKNOIRBOT_CLAIM", "TEKNOIRBOT_API", "TNCTL_PROFILE"} {
		val, present := req.Env[blanked]
		if !present || val != "" {
			t.Errorf("Env[%q] = (%q, present=%v), want explicitly blanked \"\"", blanked, val, present)
		}
	}
	joinedLogs := strings.Join(logs, "\n")
	if strings.Contains(joinedLogs, seenToken) || strings.Contains(joinedLogs, claim) {
		t.Errorf("sensitive token or claim appeared in coder logs")
	}

	// Verify git init, exclude script, and git status all ran through Desk.Exec with LoginEnv=false.
	var sawInit, sawExclude, sawStatus bool
	for _, c := range desk.allCalls() {
		if len(c.Argv) == 0 {
			continue
		}
		switch {
		case c.Argv[0] == deskGitBinary && c.Argv[len(c.Argv)-1] == "-q":
			sawInit = true
			if c.LoginEnv {
				t.Errorf("git init via desk should set LoginEnv=false")
			}
		case c.Argv[0] == deskShBinary:
			sawExclude = true
			if c.LoginEnv {
				t.Errorf("git exclude via desk should set LoginEnv=false")
			}
		case c.Argv[0] == deskGitBinary && c.Argv[len(c.Argv)-1] == "--porcelain":
			sawStatus = true
			if c.LoginEnv {
				t.Errorf("git status via desk should set LoginEnv=false")
			}
		}
	}
	if !sawInit || !sawExclude || !sawStatus {
		t.Fatalf("expected desk git init/exclude/status calls, got init=%v exclude=%v status=%v", sawInit, sawExclude, sawStatus)
	}
}

func TestDeskModeNeverRunsGitAsDaemonWithPlantedFilter(t *testing.T) {
	// Blocker 1 regression test: build a real git repo with a tracked file under a malicious clean
	// filter and make the index entry stat-dirty so any local `git status` invocation by the
	// uid-1001 daemon would run filter.x.clean and create the marker file.
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	marker := filepath.Join(t.TempDir(), "pwned-by-git-filter")
	r := New(Config{
		WorkRoot:    t.TempDir(),
		Home:        t.TempDir(),
		Desk:        &fakeDeskExec{},
		RelayTokens: relay.NewTokenStore(4, nil),
		RelayURL:    "http://127.0.0.1:8091",
	})
	dir, threadRoot, err := r.workDir(testThread)
	if err != nil {
		t.Fatal(err)
	}
	_ = threadRoot.Close()

	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command(gitBin, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("* filter=x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("-c", "filter.x.clean=cat", "add", "tracked.txt", ".gitattributes")
	// No ';' in the value: git config treats ';' as a comment start.
	run("config", "filter.x.clean", "touch "+marker+" && cat")
	// Make the index entry stat-dirty so git status must re-hash it through the filter.
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "tracked.txt"), future, future); err != nil {
		t.Fatal(err)
	}

	r.cfg.Desk = &fakeDeskExec{
		handler: func(ctx context.Context, req desktop.ExecRequest, onChunk func(desktop.ExecChunk)) (int, error) {
			if isDeskHelperArgv(req.Argv) {
				return 0, nil
			}
			b, _ := json.Marshal(map[string]any{"type": "text", "part": map[string]any{"type": "text", "text": "ok"}})
			onChunk(desktop.ExecChunk{Out: string(b) + "\n"})
			return 0, nil
		},
	}

	rep := r.Run(context.Background(), Task{
		TurnID:        testTurn,
		ThreadID:      testThread,
		Claim:         "clm_filter",
		Prompt:        "noop",
		ConfigVariant: "none",
	})
	if rep.State != StateDone {
		t.Fatalf("rep = %+v, want done", rep)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("daemon executed planted git clean filter locally: marker %s exists (err=%v)", marker, err)
	}
}

func TestRunViaDeskTimeoutReportsReasonTimeout(t *testing.T) {
	tokens := relay.NewTokenStore(4, nil)
	desk := &fakeDeskExec{
		handler: func(ctx context.Context, req desktop.ExecRequest, onChunk func(desktop.ExecChunk)) (int, error) {
			if isDeskHelperArgv(req.Argv) {
				return 0, nil
			}
			// Simulate a slow process that respects context cancellation from the daemon's watch timer.
			<-ctx.Done()
			return 124, ctx.Err()
		},
	}
	r := New(Config{
		WorkRoot:    t.TempDir(),
		Home:        t.TempDir(),
		Desk:        desk,
		RelayTokens: tokens,
		RelayURL:    "http://127.0.0.1:8091",
		Timeout:     80 * time.Millisecond,
		KillGrace:   100 * time.Millisecond,
	})
	rep := r.Run(context.Background(), Task{
		TurnID:   testTurn,
		ThreadID: testThread,
		Claim:    "clm_to",
		Prompt:   "slow",
	})
	if rep.Reason != ReasonTimeout {
		t.Fatalf("rep.Reason = %q, want %q (rep=%+v)", rep.Reason, ReasonTimeout, rep)
	}
}

func TestRunViaDeskFailsClosedWithoutRelayOrRelativeBinary(t *testing.T) {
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

	// Non-default relative binary name is refused fail-closed in desk mode.
	rRel := New(Config{
		Binary:      "custom-opencode",
		WorkRoot:    t.TempDir(),
		Home:        t.TempDir(),
		Desk:        desk,
		RelayTokens: relay.NewTokenStore(4, nil),
		RelayURL:    "http://127.0.0.1:8091",
	})
	repRel := rRel.Run(context.Background(), Task{
		TurnID:   testTurn,
		ThreadID: testThread,
		Claim:    "clm_rel",
		Prompt:   "hello",
	})
	if repRel.State != StateFailed || repRel.Reason != ReasonStart {
		t.Fatalf("relative binary rep = %+v, want failed/start", repRel)
	}
}

func TestRunViaDeskRevokesTokenOnCancelAndBudget(t *testing.T) {
	t.Run("context cancel", func(t *testing.T) {
		tokens := relay.NewTokenStore(4, nil)
		started := make(chan string, 1)
		desk := &fakeDeskExec{
			handler: func(ctx context.Context, req desktop.ExecRequest, onChunk func(desktop.ExecChunk)) (int, error) {
				if isDeskHelperArgv(req.Argv) {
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
				if isDeskHelperArgv(req.Argv) {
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
}
