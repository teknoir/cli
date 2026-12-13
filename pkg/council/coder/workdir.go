package coder

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ErrWorkdirConflict reports that a chat-<8> directory's .thread marker belongs to another thread
// or was tampered with (symlink, hardlink, directory, or unreadable). Callers fail closed as
// `workdir_conflict`.
var ErrWorkdirConflict = errors.New("workdir_conflict")

// threadDirIDPattern allows thr_ followed by 8..64 base64url chars so both production 22-char ids
// and test fixtures work while refusing traversal or control characters.
var threadDirIDPattern = regexp.MustCompile(`^thr_[A-Za-z0-9_-]{8,64}$`)

const (
	threadMarkerFile = ".thread"
	maxMarkerBytes   = 128
)

// ThreadDir returns the thread's work directory (`<workRoot>/chat-<8>`), creating it if absent,
// and writes or verifies a `.thread` marker containing the full thread id. All marker I/O runs
// through os.Root without following symlinks. A mismatch or tampered marker fails closed with
// ErrWorkdirConflict.
func ThreadDir(workRoot, threadID string) (string, error) {
	if strings.TrimSpace(workRoot) == "" {
		return "", errors.New("work root is empty")
	}
	if !threadDirIDPattern.MatchString(threadID) {
		return "", errors.New("the turn has no valid thread id")
	}
	sub := "chat-" + threadID[len("thr_"):len("thr_")+8]

	if err := os.MkdirAll(workRoot, 0o700); err != nil {
		return "", fmt.Errorf("make the work root: %w", err)
	}
	root, err := os.OpenRoot(workRoot)
	if err != nil {
		return "", fmt.Errorf("open the work root: %w", err)
	}
	defer func() { _ = root.Close() }()

	if err := root.Mkdir(sub, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", fmt.Errorf("make the work directory: %w", err)
	}
	info, err := root.Lstat(sub)
	if err != nil {
		return "", fmt.Errorf("inspect the work directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", errors.New("the work directory is not a directory")
	}

	subRoot, err := root.OpenRoot(sub)
	if err != nil {
		return "", fmt.Errorf("open the work directory: %w", err)
	}
	defer func() { _ = subRoot.Close() }()

	if err := ensureThreadMarker(subRoot, sub, threadID); err != nil {
		return "", err
	}
	return filepath.Join(workRoot, sub), nil
}

func ensureThreadMarker(subRoot *os.Root, sub, threadID string) error {
	f, err := subRoot.OpenFile(threadMarkerFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		_, werr := io.WriteString(f, threadID+"\n")
		cerr := f.Close()
		if werr != nil {
			_ = subRoot.Remove(threadMarkerFile)
			return fmt.Errorf("write %s marker: %w", threadMarkerFile, werr)
		}
		if cerr != nil {
			return fmt.Errorf("close %s marker: %w", threadMarkerFile, cerr)
		}
		return nil
	}
	if !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create %s marker: %w", threadMarkerFile, err)
	}

	rf, err := OpenNoFollow(subRoot, threadMarkerFile)
	if err != nil {
		return fmt.Errorf("%w: %s cannot be opened safely: %v", ErrWorkdirConflict, threadMarkerFile, err)
	}
	defer func() { _ = rf.Close() }()

	fi, err := rf.Stat()
	if err != nil || !fi.Mode().IsRegular() || !IsSingleLink(fi) {
		return fmt.Errorf("%w: %s is not a single regular file", ErrWorkdirConflict, threadMarkerFile)
	}
	raw, err := io.ReadAll(io.LimitReader(rf, maxMarkerBytes+1))
	if err != nil {
		return fmt.Errorf("%w: read %s: %v", ErrWorkdirConflict, threadMarkerFile, err)
	}
	if len(raw) > maxMarkerBytes || strings.TrimSpace(string(raw)) != threadID {
		return fmt.Errorf("%w: work directory %s belongs to another thread", ErrWorkdirConflict, sub)
	}
	return nil
}
