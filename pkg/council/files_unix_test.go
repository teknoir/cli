//go:build unix

package council

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/teknoir/cli/pkg/council/coder"
	"github.com/teknoir/cli/pkg/council/hub"
	"github.com/teknoir/cli/pkg/desktop"
)

func TestInboxRejectsPlantedFIFOWithoutBlocking(t *testing.T) {
	payload := []byte("hello")
	work := newWork(kindAsk, "", "Read file")
	work.Files = []hub.WorkFile{{ID: "fil_fifo", Name: "secret-pipe.csv", Size: int64(len(payload)), SHA256: sha256Of(payload)}}
	h := newHarness(t, work)
	h.hub.files = map[string][]byte{"fil_fifo": payload}

	dir, err := coder.ThreadDir(h.cfg.WorkRoot, work.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	inbox := filepath.Join(dir, "inbox")
	if err := os.MkdirAll(inbox, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(inbox, "secret-pipe.csv"), 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	h.start(t)
	done := make(chan struct{})
	go func() {
		h.waitFinish(t)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("prepareInboxFiles blocked on FIFO in inbox/")
	}
	h.stop(t)

	p := h.poster(t)
	if p.state != stateFailed || p.errCode != codeFilesFailed {
		t.Fatalf("finish = (%q, %q), want (failed, files_failed)", p.state, p.errCode)
	}
	if got := len(h.model.requests("")); got != 0 {
		t.Fatalf("model called %d times, want 0", got)
	}
	if logs := strings.Join(h.logs.all(), "\n"); strings.Contains(logs, "secret-pipe.csv") {
		t.Fatalf("logs leaked attachment filename:\n%s", logs)
	}
}

func TestOutboxSkipsFIFOWithoutBlocking(t *testing.T) {
	work := newWork(kindMember, memberCoder, "Write report")
	h := newHarness(t, work)
	dir, err := coder.ThreadDir(h.cfg.WorkRoot, work.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	outbox := filepath.Join(dir, "outbox")

	h.coder.run = func(_ context.Context, _ coder.Task) coder.Report {
		_ = syscall.Mkfifo(filepath.Join(outbox, "trap-pipe.txt"), 0o600)
		_ = os.WriteFile(filepath.Join(outbox, "good.txt"), []byte("ok"), 0o600)
		return coder.Report{State: coder.StateDone, Text: "done"}
	}

	h.start(t)
	done := make(chan struct{})
	go func() {
		h.waitFinish(t)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("uploadOutboxArtifacts blocked on FIFO in outbox/")
	}
	h.stop(t)

	if len(h.hub.uploads) != 1 || h.hub.uploads[0].Name != "good.txt" {
		t.Fatalf("uploads = %+v, want [good.txt]", h.hub.uploads)
	}
	if logs := strings.Join(h.logs.all(), "\n"); strings.Contains(logs, "trap-pipe.txt") || strings.Contains(logs, "good.txt") {
		t.Fatalf("logs leaked outbox filename:\n%s", logs)
	}
}

func TestOutboxEmptyPermissionFallsBackToDesk(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0555 directory permission checks")
	}
	work := newWork(kindMember, memberCoder, "Write report")
	h := newHarness(t, work)
	desk := &fakeDesk{}
	desk.execFn = func(ctx context.Context, req desktop.ExecRequest, _ func(desktop.ExecChunk)) (int, error) {
		if req.LoginEnv {
			t.Errorf("desk outbox cleanup requested LoginEnv=true")
		}
		if len(req.Argv) == 0 || req.Argv[0] != deskOutboxShBinary {
			t.Errorf("desk outbox argv[0] = %v, want %q", req.Argv, deskOutboxShBinary)
		}
		cmd := exec.CommandContext(ctx, req.Argv[0], req.Argv[1:]...)
		cmd.Dir = req.Dir
		err := cmd.Run()
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode(), nil
			}
			return -1, err
		}
		return 0, nil
	}
	h.cfg.Desk = desk

	dir, err := coder.ThreadDir(h.cfg.WorkRoot, work.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	outbox := filepath.Join(dir, "outbox")
	sub := filepath.Join(outbox, "nested")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "stale.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Plant a symlink pointing outside outbox to prove the desk script never follows it.
	outside := t.TempDir()
	outsideKeep := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(outsideKeep, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(outbox, "outside-link")); err != nil {
		t.Fatal(err)
	}
	// Mode 0555 causes outboxRoot.RemoveAll("nested") to fail with EACCES, exercising the desk fallback.
	if err := os.Chmod(sub, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })

	h.coder.run = func(_ context.Context, _ coder.Task) coder.Report {
		if entries, rerr := os.ReadDir(outbox); rerr != nil || len(entries) != 0 {
			t.Errorf("outbox before coder run = %v (err=%v), want empty", entries, rerr)
		}
		_ = os.WriteFile(filepath.Join(outbox, "fresh.txt"), []byte("new-artifact"), 0o600)
		return coder.Report{State: coder.StateDone, Text: "done"}
	}

	h.start(t)
	h.waitFinish(t)
	h.stop(t)

	if len(desk.execCalls) != 1 {
		t.Fatalf("desk exec calls = %d, want 1", len(desk.execCalls))
	}
	if len(h.hub.uploads) != 1 || h.hub.uploads[0].Name != "fresh.txt" {
		t.Fatalf("uploads = %+v, want [fresh.txt]", h.hub.uploads)
	}
	if got, err := os.ReadFile(outsideKeep); err != nil || string(got) != "precious" {
		t.Fatalf("outside symlink target was modified: %q, err=%v", got, err)
	}
}

func TestOutboxEmptySymlinkNeverInvokesDesk(t *testing.T) {
	work := newWork(kindMember, memberCoder, "Do task")
	h := newHarness(t, work)
	desk := &fakeDesk{}
	h.cfg.Desk = desk

	dir, err := coder.ThreadDir(h.cfg.WorkRoot, work.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	realDir := filepath.Join(dir, "real-outbox")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, filepath.Join(dir, "outbox")); err != nil {
		t.Fatal(err)
	}
	h.coder.run = func(_ context.Context, _ coder.Task) coder.Report {
		return coder.Report{State: coder.StateDone, Text: "done"}
	}

	h.start(t)
	h.waitFinish(t)
	h.stop(t)

	if len(desk.execCalls) != 0 {
		t.Fatalf("desk exec calls = %d, want 0 for symlinked outbox", len(desk.execCalls))
	}
}
