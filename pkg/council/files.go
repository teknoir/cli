package council

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/teknoir/cli/pkg/council/coder"
	"github.com/teknoir/cli/pkg/council/hub"
	"github.com/teknoir/cli/pkg/council/internal/textsafe"
	"github.com/teknoir/cli/pkg/desktop"
)

const (
	maxFileBytes             = hub.MaxFileBytes // 10 MiB
	maxAttachmentsPerTurn    = 5
	maxArtifactsPerTurn      = 5
	maxArtifactsBytesPerTurn = 25 << 20 // 25 MiB
	inboxDirName             = "inbox"
	outboxDirName            = "outbox"
	outboxInstruction        = "Put files the person should download in ./outbox/."

	deskOutboxShBinary = "/bin/sh"
	deskOutboxTimeout  = 10 * time.Second
	// deskOutboxScript clears ./outbox/ as uid 1000 when uid 1001 hits EACCES on a subdirectory
	// created by OpenCode or the person with default 0755 permissions. Uses fixed literals only,
	// refuses a symlinked outbox, and relies on POSIX find (-P default) never following symlinks.
	deskOutboxScript = `set -e
[ -d outbox ] && [ ! -L outbox ] || exit 1
find outbox -mindepth 1 -type d -exec chmod u+rwx -- {} + 2>/dev/null || true
find outbox -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +`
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

// safeOSErr strips paths and filenames from *os.PathError / *os.LinkError so attachment
// or artifact names never reach daemon logs.
func safeOSErr(err error) string {
	if err == nil {
		return ""
	}
	var pe *os.PathError
	if errors.As(err, &pe) && pe.Err != nil {
		return pe.Err.Error()
	}
	var le *os.LinkError
	if errors.As(err, &le) && le.Err != nil {
		return le.Err.Error()
	}
	return "io_error"
}

// prepareInboxFiles validates and materializes all bound attachments into `<threadDir>/inbox/`
// via os.Root before any model call. Existing files matching size and sha256 are reused (Retry).
// Returns nil on success, or an error wrapping coder.ErrWorkdirConflict (workdir_conflict) or
// another error (files_failed). Errors never contain attachment filenames.
func (t *turn) prepareInboxFiles() error {
	if len(t.work.Files) == 0 {
		return nil
	}
	if err := validateWorkFiles(t.work.Files); err != nil {
		return err
	}
	_, threadRoot, err := coder.OpenThreadDir(t.d.cfg.WorkRoot, t.work.ThreadID)
	if err != nil {
		return err
	}
	defer func() { _ = threadRoot.Close() }()

	if err := threadRoot.Mkdir(inboxDirName, 0o770); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("make inbox: %s", safeOSErr(err))
	}
	info, err := threadRoot.Lstat(inboxDirName)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("inbox is not a directory")
	}
	inboxRoot, err := threadRoot.OpenRoot(inboxDirName)
	if err != nil {
		return fmt.Errorf("open inbox: %s", safeOSErr(err))
	}
	defer func() { _ = inboxRoot.Close() }()

	for _, f := range t.work.Files {
		if existingMatches(inboxRoot, f) {
			continue
		}
		// Never overwrite a directory, symlink, FIFO, or other non-regular file planted at inbox/<name>.
		if st, err := inboxRoot.Lstat(f.Name); err == nil {
			if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
				return fmt.Errorf("attachment %s: inbox target is not a regular file", f.ID)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect inbox target %s: %s", f.ID, safeOSErr(err))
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
		if err := coder.WriteFileAtomicRoot(inboxRoot, f.Name, data); err != nil {
			return fmt.Errorf("write attachment %s: %s", f.ID, safeOSErr(err))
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

// emptyOutbox ensures `outbox/` exists as a real directory inside threadRoot and removes every
// entry inside it through os.Root at the start of a Coder task. Errors never include filenames.
func emptyOutbox(threadRoot *os.Root) error {
	st, err := threadRoot.Lstat(outboxDirName)
	if errors.Is(err, os.ErrNotExist) {
		if err := threadRoot.Mkdir(outboxDirName, 0o770); err != nil {
			return fmt.Errorf("make outbox: %s", safeOSErr(err))
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect outbox: %s", safeOSErr(err))
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return errors.New("outbox is not a directory")
	}

	outboxRoot, err := threadRoot.OpenRoot(outboxDirName)
	if err != nil {
		return fmt.Errorf("open outbox: %s", safeOSErr(err))
	}
	defer func() { _ = outboxRoot.Close() }()

	dirFile, err := outboxRoot.Open(".")
	if err != nil {
		return fmt.Errorf("list outbox: %s", safeOSErr(err))
	}
	entries, rerr := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if rerr != nil {
		return fmt.Errorf("read outbox: %s", safeOSErr(rerr))
	}
	var permErr error
	for _, entry := range entries {
		if err := outboxRoot.RemoveAll(entry.Name()); err != nil {
			if errors.Is(err, os.ErrPermission) {
				if permErr == nil {
					permErr = err
				}
				continue
			}
			return fmt.Errorf("clear outbox: %s", safeOSErr(err))
		}
	}
	if permErr != nil {
		return fmt.Errorf("clear outbox: %w: %s", os.ErrPermission, safeOSErr(permErr))
	}
	return nil
}

// emptyOutbox empties ./outbox/ via os.Root, falling back to the desk agent (uid 1000) in
// shared-desktop mode when a uid-1000 subdirectory (e.g. mode 0755) causes a permission error,
// then re-verifies outbox/ is a real empty directory via os.Root.
func (t *turn) emptyOutbox(ctx context.Context, threadDir string, threadRoot *os.Root) error {
	err := emptyOutbox(threadRoot)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrPermission) || t.d.cfg.Desk == nil || threadDir == "" {
		return err
	}
	if derr := t.clearOutboxViaDesk(ctx, threadDir); derr != nil {
		return fmt.Errorf("clear outbox via desk: %w", derr)
	}
	return emptyOutbox(threadRoot)
}

func (t *turn) clearOutboxViaDesk(ctx context.Context, threadDir string) error {
	execCtx, cancel := context.WithTimeout(ctx, deskOutboxTimeout)
	defer cancel()
	exitCode, err := t.d.cfg.Desk.Exec(execCtx, desktop.ExecRequest{
		Argv:     []string{deskOutboxShBinary, "-c", deskOutboxScript},
		Dir:      threadDir,
		LoginEnv: false,
		Env: map[string]string{
			"TNCTL_BOT_KEY_FILE": "",
			"TEKNOIRBOT_API":     "",
			"TEKNOIRBOT_CLAIM":   "",
			"TNCTL_PROFILE":      "",
		},
		TimeoutSec: int(deskOutboxTimeout.Seconds()),
	}, nil)
	if err != nil {
		return errors.New("desk exec failed")
	}
	if exitCode != 0 {
		return fmt.Errorf("desk exec exited %d", exitCode)
	}
	return nil
}

// uploadOutboxArtifacts reads regular single-link files from `outbox/` inside threadRoot via
// os.Root, rejects symlinks, hardlinks, FIFOs, directories, invalid names, >10 MB files, and
// `tbk1.` bot keys, and uploads up to 5 files / 25 MB total to the hub. Logs ids, counts and sizes
// only (never file names).
func (t *turn) uploadOutboxArtifacts(ctx context.Context, threadRoot *os.Root) {
	st, err := threadRoot.Lstat(outboxDirName)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			t.d.cfg.Logf("turn=%s outbox inspect failed: %s", t.work.ID, safeOSErr(err))
		}
		return
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		t.d.cfg.Logf("turn=%s outbox skipped: not a directory", t.work.ID)
		return
	}

	outboxRoot, err := threadRoot.OpenRoot(outboxDirName)
	if err != nil {
		t.d.cfg.Logf("turn=%s outbox open failed: %s", t.work.ID, safeOSErr(err))
		return
	}
	defer func() { _ = outboxRoot.Close() }()

	dirFile, err := outboxRoot.Open(".")
	if err != nil {
		t.d.cfg.Logf("turn=%s outbox list failed: %s", t.work.ID, safeOSErr(err))
		return
	}
	entries, rerr := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if rerr != nil {
		t.d.cfg.Logf("turn=%s outbox read failed: %s", t.work.ID, safeOSErr(rerr))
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
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.d.cfg.Logf("turn=%s outbox skipped: no_time", t.work.ID)
			}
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
			status := hub.StatusOf(uerr)
			t.d.cfg.Logf("turn=%s outbox upload failed bytes=%d status=%d", t.work.ID, len(data), status)
			if status == http.StatusConflict {
				return
			}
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
