package council

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func TestInboxRejectsPlantedSymlinkAndDirectoryWithoutLoggingNames(t *testing.T) {
	payload := []byte("real data")
	for _, kind := range []string{"symlink", "directory"} {
		t.Run(kind, func(t *testing.T) {
			work := newWork(kindAsk, "", "Inspect file")
			work.Files = []hub.WorkFile{{
				ID: "fil_planted", Name: "private-doc.txt", Size: int64(len(payload)), SHA256: sha256Of(payload),
			}}
			h := newHarness(t, work)
			h.hub.files = map[string][]byte{"fil_planted": payload}

			dir, err := coder.ThreadDir(h.cfg.WorkRoot, work.ThreadID)
			if err != nil {
				t.Fatal(err)
			}
			inbox := filepath.Join(dir, "inbox")
			if err := os.MkdirAll(inbox, 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(inbox, "private-doc.txt")
			outside := filepath.Join(dir, "outside.txt")
			if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
				t.Fatal(err)
			}
			if kind == "symlink" {
				if err := os.Symlink(outside, target); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Mkdir(target, 0o700); err != nil {
					t.Fatal(err)
				}
			}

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
			if logs := strings.Join(h.logs.all(), "\n"); strings.Contains(logs, "private-doc.txt") {
				t.Fatalf("logs leaked attachment filename:\n%s", logs)
			}
			// Ensure outside file was untouched.
			gotOut, err := os.ReadFile(outside)
			if err != nil || string(gotOut) != "outside" {
				t.Fatalf("outside modified: %q err=%v", gotOut, err)
			}
		})
	}
}

func TestOutboxEnforcesFiveFileAnd25MiBCaps(t *testing.T) {
	t.Run("5 file cap", func(t *testing.T) {
		work := newWork(kindMember, memberCoder, "Make many files")
		h := newHarness(t, work)
		dir, err := coder.ThreadDir(h.cfg.WorkRoot, work.ThreadID)
		if err != nil {
			t.Fatal(err)
		}
		outbox := filepath.Join(dir, "outbox")
		h.coder.run = func(_ context.Context, _ coder.Task) coder.Report {
			for i := 1; i <= 7; i++ {
				_ = os.WriteFile(filepath.Join(outbox, fmt.Sprintf("f%d.txt", i)), []byte("x"), 0o600)
			}
			return coder.Report{State: coder.StateDone, Text: "done"}
		}
		h.start(t)
		h.waitFinish(t)
		h.stop(t)

		if len(h.hub.uploads) != 5 {
			t.Fatalf("uploads = %d, want 5", len(h.hub.uploads))
		}
		if h.hub.uploads[0].Name != "f1.txt" || h.hub.uploads[4].Name != "f5.txt" {
			t.Fatalf("unexpected upload order: %+v", h.hub.uploads)
		}
	})

	t.Run("25 MiB total cap", func(t *testing.T) {
		work := newWork(kindMember, memberCoder, "Make large files")
		h := newHarness(t, work)
		dir, err := coder.ThreadDir(h.cfg.WorkRoot, work.ThreadID)
		if err != nil {
			t.Fatal(err)
		}
		outbox := filepath.Join(dir, "outbox")
		chunk := bytes.Repeat([]byte("A"), 8<<20) // 8 MiB each -> 3 fit (24 MiB), 4th exceeds 25 MiB
		h.coder.run = func(_ context.Context, _ coder.Task) coder.Report {
			for i := 1; i <= 4; i++ {
				_ = os.WriteFile(filepath.Join(outbox, fmt.Sprintf("big%d.bin", i)), chunk, 0o600)
			}
			return coder.Report{State: coder.StateDone, Text: "done"}
		}
		h.start(t)
		h.waitFinish(t)
		h.stop(t)

		if len(h.hub.uploads) != 3 {
			t.Fatalf("uploads = %d, want 3 (24 MiB <= 25 MiB)", len(h.hub.uploads))
		}
		if logs := strings.Join(h.logs.all(), "\n"); !strings.Contains(logs, "turn_bytes_cap") {
			t.Fatalf("expected turn_bytes_cap log, got:\n%s", logs)
		}
	})
}

func TestOutboxEmptyFailureSkipsUpload(t *testing.T) {
	work := newWork(kindMember, memberCoder, "Do task")
	h := newHarness(t, work)
	dir, err := coder.ThreadDir(h.cfg.WorkRoot, work.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	// Make outbox a symlink to a real directory holding a stale file; emptyOutbox fails and
	// uploadOutboxArtifacts must NOT run even if Coder replaces the symlink with a real dir.
	realDir := filepath.Join(dir, "real-outbox")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "stale.txt"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	outbox := filepath.Join(dir, "outbox")
	if err := os.Symlink(realDir, outbox); err != nil {
		t.Fatal(err)
	}

	h.coder.run = func(_ context.Context, _ coder.Task) coder.Report {
		// Even if Coder replaces outbox with a real dir containing a file, upload is skipped
		// because emptyOutbox failed at task start.
		_ = os.Remove(outbox)
		_ = os.MkdirAll(outbox, 0o700)
		_ = os.WriteFile(filepath.Join(outbox, "after.txt"), []byte("after"), 0o600)
		return coder.Report{State: coder.StateDone, Text: "done"}
	}

	h.start(t)
	h.waitFinish(t)
	h.stop(t)

	if len(h.hub.uploads) != 0 {
		t.Fatalf("uploads = %+v, want 0 when emptyOutbox failed", h.hub.uploads)
	}
}

func TestOutboxUploadStopsOn409Conflict(t *testing.T) {
	work := newWork(kindMember, memberCoder, "Write 3 files")
	h := newHarness(t, work)
	h.hub.uploadErr = &hub.Error{Method: "POST", URL: "/files", Status: http.StatusConflict, Code: "turn_closed"}
	dir, err := coder.ThreadDir(h.cfg.WorkRoot, work.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	outbox := filepath.Join(dir, "outbox")
	h.coder.run = func(_ context.Context, _ coder.Task) coder.Report {
		for i := 1; i <= 3; i++ {
			_ = os.WriteFile(filepath.Join(outbox, fmt.Sprintf("a%d.txt", i)), []byte("x"), 0o600)
		}
		return coder.Report{State: coder.StateDone, Text: "done"}
	}

	h.start(t)
	h.waitFinish(t)
	h.stop(t)

	if h.hub.uploadAttempts != 1 {
		t.Fatalf("uploadAttempts = %d, want 1 (stop early on 409)", h.hub.uploadAttempts)
	}
}

func TestOutboxUploadBudgetAfterWorkCtxExpiry(t *testing.T) {
	t.Run("uploads after workCtx expires while turn deadline remains", func(t *testing.T) {
		work := newWork(kindMember, memberCoder, "Slow coder")
		work.Deadline = time.Now().Add(900 * time.Millisecond).UnixMilli()
		h := newHarness(t, work)
		h.cfg.WorkReserve = 850 * time.Millisecond // workCtx expires after ~50ms; ~850ms remains until D
		dir, err := coder.ThreadDir(h.cfg.WorkRoot, work.ThreadID)
		if err != nil {
			t.Fatal(err)
		}
		outbox := filepath.Join(dir, "outbox")
		h.coder.run = func(workCtx context.Context, _ coder.Task) coder.Report {
			<-workCtx.Done()
			_ = os.WriteFile(filepath.Join(outbox, "saved.txt"), []byte("made it"), 0o600)
			return coder.Report{State: coder.StateDone, Text: "done right at budget"}
		}

		h.start(t)
		h.waitFinish(t)
		h.stop(t)

		if len(h.hub.uploads) != 1 || h.hub.uploads[0].Name != "saved.txt" {
			t.Fatalf("uploads = %+v, want [saved.txt]", h.hub.uploads)
		}
	})

	t.Run("logs no_time when turn deadline itself passed", func(t *testing.T) {
		work := newWork(kindMember, memberCoder, "Very slow coder")
		work.Deadline = time.Now().Add(60 * time.Millisecond).UnixMilli()
		h := newHarness(t, work)
		h.cfg.WorkReserve = 20 * time.Millisecond
		h.cfg.AnswerGrace = 500 * time.Millisecond
		dir, err := coder.ThreadDir(h.cfg.WorkRoot, work.ThreadID)
		if err != nil {
			t.Fatal(err)
		}
		outbox := filepath.Join(dir, "outbox")
		h.coder.run = func(_ context.Context, _ coder.Task) coder.Report {
			time.Sleep(90 * time.Millisecond)
			_ = os.WriteFile(filepath.Join(outbox, "late.txt"), []byte("too late"), 0o600)
			return coder.Report{State: coder.StateDone, Text: "late"}
		}

		h.start(t)
		h.waitFinish(t)
		h.stop(t)

		if len(h.hub.uploads) != 0 {
			t.Fatalf("uploads = %+v, want 0", h.hub.uploads)
		}
		logs := strings.Join(h.logs.all(), "\n")
		if !strings.Contains(logs, "outbox skipped: no_time") {
			t.Fatalf("expected no_time log, got:\n%s", logs)
		}
		if strings.Contains(logs, "late.txt") {
			t.Fatalf("logs leaked filename:\n%s", logs)
		}
	})
}

func TestRouteAnswerlessIncludesCoderWhenFilesAttached(t *testing.T) {
	payload := []byte("a,b\n1,2\n")
	work := newWork(kindAsk, "", "What is in this CSV?")
	work.Options.Mode = modeCouncil
	work.Files = []hub.WorkFile{{
		ID: "fil_csv", Name: "data.csv", Size: int64(len(payload)), SHA256: sha256Of(payload),
	}}
	h := newHarness(t, work)
	h.hub.files = map[string][]byte{"fil_csv": payload}
	// Lead answers without calling convene — council-mode answerless fallback must still include Coder.
	h.model.push(roleRoute, textStep("Let me check.", "end_turn"))
	answerAfterConvene(h, 0)

	h.start(t)
	h.waitFinish(t)
	h.stop(t)

	if len(h.coder.started()) != 1 {
		t.Fatalf("coder tasks = %d, want 1 in council answerless fallback with files", len(h.coder.started()))
	}
}

func fmtMessages(msgs any) string {
	b, _ := json.Marshal(msgs)
	return strings.ReplaceAll(strings.ReplaceAll(string(b), `\n`, "\n"), `\"`, `"`)
}
