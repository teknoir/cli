package coder

import (
	"crypto/rand"
	"encoding/hex"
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

// OpenThreadDir returns the thread's verified work directory (`<workRoot>/chat-<8>`) and an open
// os.Root pinned to that directory so callers never reopen it by path. It creates the directory if
// absent and writes or verifies a `.thread` marker containing the full thread id without following
// symlinks or blocking on FIFOs. A mismatch or tampered marker fails closed with ErrWorkdirConflict.
// The caller must close the returned *os.Root on success.
func OpenThreadDir(workRoot, threadID string) (string, *os.Root, error) {
	if strings.TrimSpace(workRoot) == "" {
		return "", nil, errors.New("work root is empty")
	}
	if !threadDirIDPattern.MatchString(threadID) {
		return "", nil, errors.New("the turn has no valid thread id")
	}
	sub := "chat-" + threadID[len("thr_"):len("thr_")+8]

	if err := os.MkdirAll(workRoot, 0o700); err != nil {
		return "", nil, fmt.Errorf("make the work root: %w", err)
	}
	root, err := os.OpenRoot(workRoot)
	if err != nil {
		return "", nil, fmt.Errorf("open the work root: %w", err)
	}
	defer func() { _ = root.Close() }()

	if err := root.Mkdir(sub, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", nil, fmt.Errorf("make the work directory: %w", err)
	}
	info, err := root.Lstat(sub)
	if err != nil {
		return "", nil, fmt.Errorf("inspect the work directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", nil, errors.New("the work directory is not a directory")
	}

	subRoot, err := root.OpenRoot(sub)
	if err != nil {
		return "", nil, fmt.Errorf("open the work directory: %w", err)
	}

	if err := ensureThreadMarker(subRoot, sub, threadID); err != nil {
		_ = subRoot.Close()
		return "", nil, err
	}
	return filepath.Join(workRoot, sub), subRoot, nil
}

// ThreadDir returns the thread's verified work directory path (`<workRoot>/chat-<8>`), closing the
// underlying os.Root after verifying the `.thread` marker. Callers that perform follow-up file I/O
// inside the directory should prefer OpenThreadDir and reuse the returned *os.Root directly.
func ThreadDir(workRoot, threadID string) (string, error) {
	dir, subRoot, err := OpenThreadDir(workRoot, threadID)
	if err != nil {
		return "", err
	}
	_ = subRoot.Close()
	return dir, nil
}

// WriteFileAtomicRoot writes data to a fresh temporary file inside root (O_CREATE|O_EXCL|O_WRONLY)
// and atomically renames it to name, so a swapped hardlink or FIFO cannot redirect or block writes.
func WriteFileAtomicRoot(root *os.Root, name string, data []byte) error {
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
