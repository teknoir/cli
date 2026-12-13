//go:build unix

package council

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/teknoir/cli/pkg/council/coder"
	"github.com/teknoir/cli/pkg/council/hub"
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
