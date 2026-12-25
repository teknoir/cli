package coder

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The session file's shape and version.
const (
	sessionVersion = 1
	// sessionFileMode and sessionDirMode are what the state file and its directories get.
	sessionFileMode = 0o600
	sessionDirMode  = 0o700
)

// sessionFile is <Home>/.local/state/teknoirbot/sessions.json.
type sessionFile struct {
	Version int                     `json:"version"`
	Threads map[string]sessionEntry `json:"threads"`
}

// sessionEntry is the OpenCode session of one council thread, with the effort and the model it was
// started with: OpenCode refuses a session resumed at a different effort. An entry without an
// effort is one written before the field existed, and its effort is unknown; an entry without a
// model ran on LegacyModel.
type sessionEntry struct {
	Session string `json:"session"`
	Effort  string `json:"effort,omitempty"`
	Model   string `json:"model,omitempty"`
	Updated int64  `json:"updated"`
}

// sessionStore is the thread to session map of one Home. A missing, unreadable, corrupt or
// unknown-version file is an empty map: it never fails a task.
type sessionStore struct {
	home    string
	path    string
	mu      sync.Mutex
	threads map[string]sessionEntry
}

// checkSessionDirs refuses symlinks or non-directories along every managed component from home
// through <home>/.local/state/teknoirbot, so a symlink planted in a shared parent directory
// cannot redirect reads or writes of sessions.json.
func checkSessionDirs(home string) error {
	for _, dir := range []string{
		home,
		filepath.Join(home, ".local"),
		filepath.Join(home, ".local", "state"),
		filepath.Join(home, ".local", "state", "teknoirbot"),
	} {
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return errors.New("council coder: the state dir is not a directory")
		}
	}
	return nil
}

// loadSessions reads the thread to session map of a Home.
func loadSessions(home string) *sessionStore {
	s := &sessionStore{
		home:    home,
		path:    filepath.Join(home, ".local", "state", "teknoirbot", "sessions.json"),
		threads: map[string]sessionEntry{},
	}
	if err := checkSessionDirs(home); err != nil {
		return s
	}
	info, err := os.Lstat(s.path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return s
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return s
	}
	var f sessionFile
	if err := json.Unmarshal(data, &f); err != nil || f.Version != sessionVersion {
		return s
	}
	for thread, entry := range f.Threads {
		if !threadPattern.MatchString(thread) || !sessionPattern.MatchString(entry.Session) {
			continue
		}
		s.threads[thread] = entry
	}
	return s
}

// get is the thread's session and its effort; both are "" when there is no session.
func (s *sessionStore) get(thread string) (session, effort string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.threads[thread]
	return entry.Session, entry.Effort
}

// model is the model the thread's session was started with; "" when there is none or it is unknown.
func (s *sessionStore) model(thread string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.threads[thread].Model
}

// store records the session of a thread and the effort and model it runs at, and writes the file.
func (s *sessionStore) store(thread, session, effort, model string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !sessionPattern.MatchString(session) {
		return nil
	}
	s.threads[thread] = sessionEntry{Session: session, Effort: effort, Model: model, Updated: time.Now().UnixMilli()}
	return s.save()
}

// save writes the map, dropping the least recently updated threads beyond MaxSessions.
//
// Any symlink or non-directory along <home>/.local/state/teknoirbot (or at sessions.json itself)
// is refused so a link planted in a shared parent cannot redirect writes.
func (s *sessionStore) save() error {
	if err := checkSessionDirs(s.home); err != nil {
		return err
	}
	if info, err := os.Lstat(s.path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errors.New("council coder: the session file is not a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.trim()
	data, err := json.Marshal(sessionFile{Version: sessionVersion, Threads: s.threads})
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, sessionDirMode); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".sessions-*.json")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		// After a successful rename the file is gone; the removal is a no-op then.
		_ = os.Remove(tmp)
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, sessionFileMode); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// trim keeps the MaxSessions most recently updated threads.
func (s *sessionStore) trim() {
	for len(s.threads) > MaxSessions {
		oldest, found := "", false
		for thread, entry := range s.threads {
			if !found || entry.Updated < s.threads[oldest].Updated {
				oldest, found = thread, true
			}
		}
		delete(s.threads, oldest)
	}
}
