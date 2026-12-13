package council

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/teknoir/cli/pkg/council/coder"
	"github.com/teknoir/cli/pkg/council/hub"
	"github.com/teknoir/cli/pkg/council/internal/textsafe"
)

const (
	maxFileBytes             = hub.MaxFileBytes // 10 MiB
	maxAttachmentsPerTurn    = 5
	maxArtifactsPerTurn      = 5
	maxArtifactsBytesPerTurn = 25 << 20 // 25 MiB
	inboxDirName             = "inbox"
	outboxDirName            = "outbox"
	outboxInstruction        = "Put files the person should download in ./outbox/."
)

var (
	// fileNameRe matches the exact hub filename contract: 1..100 safe ASCII basename characters.
	fileNameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ -]{0,99}$`)
	sha256HexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// formatFileBytes formats a file size concisely for the council prompt block.
func formatFileBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	}
}

// attachedFilesLine builds `"Attached files: inbox/<name> (<size>), ..."` or `""` when empty.
func attachedFilesLine(files []hub.WorkFile) string {
	if len(files) == 0 {
		return ""
	}
	parts := make([]string, len(files))
	for i, f := range files {
		parts[i] = fmt.Sprintf("inbox/%s (%s)", f.Name, formatFileBytes(f.Size))
	}
	return "Attached files: " + strings.Join(parts, ", ")
}

// leadFilesBlock returns the fixed prompt block appended to the lead's user message when files
// are attached. Only the Coder can read files; the lead is told so explicitly.
func leadFilesBlock(files []hub.WorkFile) string {
	if len(files) == 0 {
		return ""
	}
	return "\n\n" + attachedFilesLine(files) + "\nOnly the Coder can read attached files. " + outboxInstruction
}

// coderAttachedBlock returns the fixed attached-files block for a Coder prompt when files are
// attached (empty when there are no attachments; coderWorkRule always carries outboxInstruction).
func coderAttachedBlock(files []hub.WorkFile) string {
	if len(files) == 0 {
		return ""
	}
	return "\n\n" + attachedFilesLine(files)
}

// coderMemberFilesBlock returns the fixed prompt block appended to a direct `@coder` member turn.
func coderMemberFilesBlock(files []hub.WorkFile) string {
	if len(files) == 0 {
		return "\n\n" + outboxInstruction
	}
	return "\n\n" + attachedFilesLine(files) + "\n" + outboxInstruction
}

// validateWorkFiles re-validates every WorkTurn.Files entry from the hub before touching disk or
// network, failing closed on bad names, duplicates, invalid sizes, or malformed digests.
func validateWorkFiles(files []hub.WorkFile) error {
	if len(files) > maxAttachmentsPerTurn {
		return fmt.Errorf("too many attachments (%d > %d)", len(files), maxAttachmentsPerTurn)
	}
	seen := make(map[string]bool, len(files))
	for _, f := range files {
		if strings.TrimSpace(f.ID) == "" {
			return errors.New("attachment id is empty")
		}
		if !fileNameRe.MatchString(f.Name) {
			return errors.New("attachment name is not valid")
		}
		lower := strings.ToLower(f.Name)
		if seen[lower] {
			return errors.New("duplicate attachment name")
		}
		seen[lower] = true
		if f.Size < 0 || f.Size > maxFileBytes {
			return errors.New("attachment size out of range")
		}
		if !sha256HexRe.MatchString(f.SHA256) {
			return errors.New("attachment sha256 is not valid")
		}
	}
	return nil
}

// prepareInboxFiles validates and materializes all bound attachments into `<threadDir>/inbox/`
// via os.Root before any model call. Existing files matching size and sha256 are reused (Retry).
// Returns nil on success, or an error wrapping coder.ErrWorkdirConflict (workdir_conflict) or
// another error (files_failed).
func (t *turn) prepareInboxFiles() error {
	if len(t.work.Files) == 0 {
		return nil
	}
	if err := validateWorkFiles(t.work.Files); err != nil {
		return err
	}
	dir, err := coder.ThreadDir(t.d.cfg.WorkRoot, t.work.ThreadID)
	if err != nil {
		return err
	}
	threadRoot, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open thread dir: %w", err)
	}
	defer func() { _ = threadRoot.Close() }()

	if err := threadRoot.Mkdir(inboxDirName, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("make inbox: %w", err)
	}
	info, err := threadRoot.Lstat(inboxDirName)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("inbox is not a directory")
	}
	inboxRoot, err := threadRoot.OpenRoot(inboxDirName)
	if err != nil {
		return fmt.Errorf("open inbox: %w", err)
	}
	defer func() { _ = inboxRoot.Close() }()

	for _, f := range t.work.Files {
		if existingMatches(inboxRoot, f) {
			continue
		}
		// Never overwrite a directory or symlink planted at inbox/<name>.
		if st, err := inboxRoot.Lstat(f.Name); err == nil {
			if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
				return errors.New("inbox target is not a regular file")
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect inbox target: %w", err)
		}

		data, err := t.d.cfg.Hub.DownloadFile(t.ctx, t.work.ID, t.work.ClaimID, f.ID)
		if err != nil {
			return fmt.Errorf("download attachment %s: %w", f.ID, err)
		}
		if int64(len(data)) != f.Size || len(data) > maxFileBytes {
			return fmt.Errorf("attachment %s size mismatch", f.ID)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != f.SHA256 {
			return fmt.Errorf("attachment %s sha256 mismatch", f.ID)
		}
		if err := writeFileAtomicRoot(inboxRoot, f.Name, data); err != nil {
			return fmt.Errorf("write attachment %s: %w", f.ID, err)
		}
		t.d.cfg.Logf("turn=%s attachment fetched file=%s bytes=%d", t.work.ID, f.ID, len(data))
	}
	return nil
}

// existingMatches checks whether inbox/<f.Name> is already a regular single-link file with exact
// size and sha256 (Retry without re-downloading a cleared hub blob).
func existingMatches(inboxRoot *os.Root, f hub.WorkFile) bool {
	rf, err := coder.OpenNoFollow(inboxRoot, f.Name)
	if err != nil {
		return false
	}
	defer func() { _ = rf.Close() }()
	fi, err := rf.Stat()
	if err != nil || !fi.Mode().IsRegular() || !coder.IsSingleLink(fi) || fi.Size() != f.Size {
		return false
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(rf, maxFileBytes+1))
	if err != nil || n != f.Size {
		return false
	}
	return hex.EncodeToString(h.Sum(nil)) == f.SHA256
}

// writeFileAtomicRoot writes data to a fresh temporary file inside root and renames it to name.
func writeFileAtomicRoot(root *os.Root, name string, data []byte) error {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	tmp := ".tmp-" + hex.EncodeToString(suffix[:])
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil {
		_ = root.Remove(tmp)
		return werr
	}
	if cerr != nil {
		_ = root.Remove(tmp)
		return cerr
	}
	if err := root.Rename(tmp, name); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	return nil
}

// emptyOutbox ensures `<dir>/outbox/` exists as a real directory and removes every entry inside it
// through os.Root at the start of a Coder task.
func emptyOutbox(dir string) error {
	threadRoot, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open thread dir: %w", err)
	}
	defer func() { _ = threadRoot.Close() }()

	st, err := threadRoot.Lstat(outboxDirName)
	if errors.Is(err, os.ErrNotExist) {
		return threadRoot.Mkdir(outboxDirName, 0o700)
	}
	if err != nil {
		return fmt.Errorf("inspect outbox: %w", err)
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return errors.New("outbox is not a directory")
	}

	outboxRoot, err := threadRoot.OpenRoot(outboxDirName)
	if err != nil {
		return fmt.Errorf("open outbox: %w", err)
	}
	defer func() { _ = outboxRoot.Close() }()

	dirFile, err := outboxRoot.Open(".")
	if err != nil {
		return fmt.Errorf("list outbox: %w", err)
	}
	entries, rerr := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if rerr != nil {
		return fmt.Errorf("read outbox: %w", rerr)
	}
	for _, entry := range entries {
		if err := outboxRoot.RemoveAll(entry.Name()); err != nil {
			return fmt.Errorf("clear outbox: %w", err)
		}
	}
	return nil
}

// uploadOutboxArtifacts reads regular single-link files from `<dir>/outbox/` via os.Root, rejects
// symlinks, hardlinks, directories, invalid names, >10 MB files, and `tbk1.` bot keys, and uploads
// up to 5 files / 25 MB total to the hub. Logs ids, counts and sizes only (never file names).
func (t *turn) uploadOutboxArtifacts(ctx context.Context, dir string) {
	threadRoot, err := os.OpenRoot(dir)
	if err != nil {
		t.d.cfg.Logf("turn=%s outbox open thread dir failed: %v", t.work.ID, err)
		return
	}
	defer func() { _ = threadRoot.Close() }()

	st, err := threadRoot.Lstat(outboxDirName)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			t.d.cfg.Logf("turn=%s outbox inspect failed: %v", t.work.ID, err)
		}
		return
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		t.d.cfg.Logf("turn=%s outbox skipped: not a directory", t.work.ID)
		return
	}

	outboxRoot, err := threadRoot.OpenRoot(outboxDirName)
	if err != nil {
		t.d.cfg.Logf("turn=%s outbox open failed: %v", t.work.ID, err)
		return
	}
	defer func() { _ = outboxRoot.Close() }()

	dirFile, err := outboxRoot.Open(".")
	if err != nil {
		t.d.cfg.Logf("turn=%s outbox list failed: %v", t.work.ID, err)
		return
	}
	entries, rerr := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if rerr != nil {
		t.d.cfg.Logf("turn=%s outbox read failed: %v", t.work.ID, rerr)
		return
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)

	uploaded := 0
	var totalBytes int64
	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		if uploaded >= maxArtifactsPerTurn {
			t.d.cfg.Logf("turn=%s outbox limit reached count=%d", t.work.ID, uploaded)
			break
		}
		if !fileNameRe.MatchString(name) {
			t.d.cfg.Logf("turn=%s outbox skipped: invalid_name", t.work.ID)
			continue
		}
		f, err := coder.OpenNoFollow(outboxRoot, name)
		if err != nil {
			t.d.cfg.Logf("turn=%s outbox skipped: open_refused", t.work.ID)
			continue
		}
		fi, serr := f.Stat()
		if serr != nil || !fi.Mode().IsRegular() || !coder.IsSingleLink(fi) {
			_ = f.Close()
			t.d.cfg.Logf("turn=%s outbox skipped: not_regular_single_link", t.work.ID)
			continue
		}
		data, rerr := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
		_ = f.Close()
		if rerr != nil {
			t.d.cfg.Logf("turn=%s outbox skipped: read_error", t.work.ID)
			continue
		}
		if len(data) > maxFileBytes {
			t.d.cfg.Logf("turn=%s outbox skipped: too_large", t.work.ID)
			continue
		}
		if totalBytes+int64(len(data)) > maxArtifactsBytesPerTurn {
			t.d.cfg.Logf("turn=%s outbox skipped: turn_bytes_cap", t.work.ID)
			continue
		}
		if textsafe.BotKeyPattern.Match(data) {
			t.d.cfg.Logf("turn=%s outbox rejected: bot_key_detected bytes=%d", t.work.ID, len(data))
			continue
		}
		up, uerr := t.d.cfg.Hub.UploadArtifact(ctx, t.work.ID, t.work.ClaimID, name, data)
		if uerr != nil {
			t.d.cfg.Logf("turn=%s outbox upload failed bytes=%d status=%d", t.work.ID, len(data), hub.StatusOf(uerr))
			continue
		}
		uploaded++
		totalBytes += int64(len(data))
		id := ""
		if up != nil {
			id = up.ID
		}
		t.d.cfg.Logf("turn=%s outbox uploaded file=%s bytes=%d", t.work.ID, id, len(data))
	}
}
