package council

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teknoir/cli/pkg/council/coder"
	"github.com/teknoir/cli/pkg/council/hub"
)

func sha256Of(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

func TestFilesInboxDownloadReuseAndPromptBlocks(t *testing.T) {
	payload := []byte("robot,status\nr1,online\n")
	work := newWork(kindAsk, "", "Summarize this file")
	// Include prior history so historyToolData() is true — attached files must still allow Coder!
	work.History = []hub.History{{Prompt: "status?", Final: "r1 is online"}}
	work.Files = []hub.WorkFile{
		{ID: "fil_1", Name: "fleet.csv", Size: int64(len(payload)), SHA256: sha256Of(payload)},
	}

	h := newHarness(t, work)
	h.hub.files = map[string][]byte{"fil_1": payload}
	h.model.push(roleRoute, toolStep("tool_use", conveneCall("tu_1", taskOf(memberCoder, "inspect inbox/fleet.csv", "person attached file"))))
	answerAfterConvene(h, 0)

	h.start(t)
	h.waitFinish(t)
	h.stop(t)

	p := h.poster(t)
	if p.state != stateDone {
		t.Fatalf("state = %q errCode=%q errMsg=%q, want done", p.state, p.errCode, p.errMsg)
	}
	// Verify file written to <workRoot>/chat-<8>/inbox/fleet.csv.
	dir, err := coder.ThreadDir(h.cfg.WorkRoot, work.ThreadID)
	if err != nil {
		t.Fatalf("ThreadDir: %v", err)
	}
	gotDisk, err := os.ReadFile(filepath.Join(dir, "inbox", "fleet.csv"))
	if err != nil || !bytes.Equal(gotDisk, payload) {
		t.Fatalf("inbox/fleet.csv = %q err=%v", gotDisk, err)
	}
	if len(h.hub.downloads) != 1 || h.hub.downloads[0] != "fil_1" {
		t.Fatalf("downloads = %v, want [fil_1]", h.hub.downloads)
	}

	// Lead user message carries attached files block and tells lead only Coder can read files.
	reqs := h.model.requests(roleRoute)
	if len(reqs) < 1 {
		t.Fatal("expected at least 1 model request")
	}
	leadMsg := fmtMessages(reqs[0].Messages)
	for _, want := range []string{
		"Attached files: inbox/fleet.csv (23 B)",
		"Only the Coder can read attached files.",
		"Put files the person should download in ./outbox/.",
	} {
		if !strings.Contains(leadMsg, want) {
			t.Errorf("lead prompt missing %q:\n%s", want, leadMsg)
		}
	}

	// Coder task prompt carries attached files block and outbox instruction.
	tasks := h.coder.started()
	if len(tasks) != 1 {
		t.Fatalf("coder tasks = %d, want 1", len(tasks))
	}
	for _, want := range []string{
		"Attached files: inbox/fleet.csv (23 B)",
		"Put files the person should download in ./outbox/.",
	} {
		if !strings.Contains(tasks[0].Prompt, want) {
			t.Errorf("coder prompt missing %q:\n%s", want, tasks[0].Prompt)
		}
	}

	// Retry on the same thread reuses inbox/fleet.csv without calling DownloadFile again!
	work2 := newWork(kindAsk, "", "Retry summary")
	work2.ID = "trn_retry00000000000000001"
	work2.ThreadID = work.ThreadID
	work2.Files = work.Files
	h2 := newHarness(t, work2)
	h2.cfg.WorkRoot = h.cfg.WorkRoot
	h2.hub.downloadErr = errors.New("hub blob was already cleared (410)")
	h2.model.push(roleRoute, textStep("Quick retry ok.", "end_turn"))
	h2.start(t)
	h2.waitFinish(t)
	h2.stop(t)
	if h2.poster(t).state != stateDone {
		t.Fatalf("retry state = %q errCode=%q, want done", h2.poster(t).state, h2.poster(t).errCode)
	}
	if len(h2.hub.downloads) != 0 {
		t.Fatalf("retry called DownloadFile %v, want 0 calls", h2.hub.downloads)
	}
}

func TestFilesDeliveryFailureFailsBeforeAnyModelCall(t *testing.T) {
	payload := []byte("hello")
	cases := []struct {
		name  string
		files []hub.WorkFile
		blobs map[string][]byte
	}{
		{
			name:  "invalid traversal name",
			files: []hub.WorkFile{{ID: "fil_1", Name: "../escape.txt", Size: 5, SHA256: sha256Of(payload)}},
		},
		{
			name: "duplicate names case-insensitive",
			files: []hub.WorkFile{
				{ID: "fil_1", Name: "Report.csv", Size: 5, SHA256: sha256Of(payload)},
				{ID: "fil_2", Name: "report.csv", Size: 5, SHA256: sha256Of(payload)},
			},
		},
		{
			name:  "sha256 mismatch",
			files: []hub.WorkFile{{ID: "fil_1", Name: "bad.txt", Size: 5, SHA256: sha256Of([]byte("other"))}},
			blobs: map[string][]byte{"fil_1": payload},
		},
		{
			name:  "download 404",
			files: []hub.WorkFile{{ID: "fil_missing", Name: "gone.txt", Size: 5, SHA256: sha256Of(payload)}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			work := newWork(kindAsk, "", "Read file")
			work.Files = tc.files
			h := newHarness(t, work)
			h.hub.files = tc.blobs
			h.start(t)
			h.waitFinish(t)
			h.stop(t)

			p := h.poster(t)
			if p.state != stateFailed || p.errCode != codeFilesFailed {
				t.Fatalf("finish = (%q, %q), want (failed, files_failed)", p.state, p.errCode)
			}
			if got := len(h.model.requests("")); got != 0 {
				t.Fatalf("model called %d times, want 0", got)
			}
		})
	}
}

func TestFilesWorkdirConflictFailsClosed(t *testing.T) {
	payload := []byte("data")
	work := newWork(kindAsk, "", "Read file")
	work.Files = []hub.WorkFile{{ID: "fil_1", Name: "a.txt", Size: 4, SHA256: sha256Of(payload)}}
	h := newHarness(t, work)
	h.hub.files = map[string][]byte{"fil_1": payload}

	// Pre-claim the chat-<8> directory with a colliding thread id.
	otherThread := work.ThreadID[:len("thr_")+8] + "DIFFERENT_THREAD"
	if _, err := coder.ThreadDir(h.cfg.WorkRoot, otherThread); err != nil {
		t.Fatalf("seed colliding ThreadDir: %v", err)
	}

	h.start(t)
	h.waitFinish(t)
	h.stop(t)

	p := h.poster(t)
	if p.state != stateFailed || p.errCode != codeWorkdirConflict {
		t.Fatalf("finish = (%q, %q), want (failed, workdir_conflict)", p.state, p.errCode)
	}
	if got := len(h.model.requests("")); got != 0 {
		t.Fatalf("model called %d times, want 0", got)
	}
}

func TestOutboxEmptiedAndSecurityFilteredOnUpload(t *testing.T) {
	work := newWork(kindMember, memberCoder, "Generate report")
	h := newHarness(t, work)

	// Pre-populate stale file in outbox/ before Coder starts.
	dir, err := coder.ThreadDir(h.cfg.WorkRoot, work.ThreadID)
	if err != nil {
		t.Fatalf("ThreadDir: %v", err)
	}
	outbox := filepath.Join(dir, "outbox")
	if err := os.MkdirAll(outbox, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outbox, "stale.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Secret file outside outbox for symlink/hardlink escape tests.
	outside := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(outside, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	var stalePresentAtStart bool
	h.coder.run = func(_ context.Context, _ coder.Task) coder.Report {
		if _, err := os.Stat(filepath.Join(outbox, "stale.txt")); err == nil {
			stalePresentAtStart = true
		}
		// 1. Valid artifact.
		_ = os.WriteFile(filepath.Join(outbox, "report.csv"), []byte("k,v\n1,2\n"), 0o600)
		// 2. Symlink pointing outside outbox -> MUST be skipped.
		_ = os.Symlink(outside, filepath.Join(outbox, "sym.txt"))
		// 3. Hardlink (nlink == 2) -> MUST be skipped.
		_ = os.Link(outside, filepath.Join(outbox, "hard.txt"))
		// 4. Subdirectory -> MUST be skipped.
		_ = os.Mkdir(filepath.Join(outbox, "subdir"), 0o700)
		// 5. File containing a tbk1. bot key -> MUST be rejected.
		botKey := "tbk1.teknoir-demo.scout." + strings.Repeat("Z", 43)
		_ = os.WriteFile(filepath.Join(outbox, "leak.txt"), []byte("key="+botKey), 0o600)
		// 6. Invalid dotfile name -> MUST be skipped.
		_ = os.WriteFile(filepath.Join(outbox, ".hidden"), []byte("nope"), 0o600)
		return coder.Report{State: coder.StateDone, Text: "Generated report.csv"}
	}

	h.start(t)
	h.waitFinish(t)
	h.stop(t)

	if stalePresentAtStart {
		t.Fatal("stale.txt was not emptied from outbox/ before Coder ran")
	}
	if h.poster(t).state != stateDone {
		t.Fatalf("state = %q err=%q", h.poster(t).state, h.poster(t).errCode)
	}
	if len(h.hub.uploads) != 1 {
		t.Fatalf("uploaded %d artifacts (%+v), want exactly 1 (report.csv)", len(h.hub.uploads), h.hub.uploads)
	}
	if h.hub.uploads[0].Name != "report.csv" || string(h.hub.uploads[0].Data) != "k,v\n1,2\n" {
		t.Fatalf("uploaded = %+v", h.hub.uploads[0])
	}
	// Verify logs never leak filenames.
	logs := strings.Join(h.logs.all(), "\n")
	for _, forbidden := range []string{"report.csv", "sym.txt", "hard.txt", "leak.txt"} {
		if strings.Contains(logs, forbidden) {
			t.Errorf("log leaked filename %q:\n%s", forbidden, logs)
		}
	}
}

func fmtMessages(msgs any) string {
	b, _ := json.Marshal(msgs)
	return strings.ReplaceAll(strings.ReplaceAll(string(b), `\n`, "\n"), `\"`, `"`)
}
