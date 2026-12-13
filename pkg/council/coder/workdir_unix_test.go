//go:build unix

package coder

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestOpenThreadDirRejectsFIFOMarkerWithoutBlocking(t *testing.T) {
	root := t.TempDir()
	thr := "thr_FIFO1234AAAAAAAAAAAAAA"
	dir, err := ThreadDir(root, thr)
	if err != nil {
		t.Fatalf("seed ThreadDir: %v", err)
	}
	marker := filepath.Join(dir, ".thread")
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(marker, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, r, err := OpenThreadDir(root, thr)
		if r != nil {
			_ = r.Close()
		}
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, ErrWorkdirConflict) {
			t.Fatalf("FIFO marker err = %v, want ErrWorkdirConflict", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OpenThreadDir blocked on FIFO .thread marker")
	}
}

func TestEnsureGitExcludesSafety(t *testing.T) {
	t.Run("appends atomically and is idempotent", func(t *testing.T) {
		root := t.TempDir()
		thr := "thr_EXCL0001AAAAAAAAAAAAAA"
		dir, threadRoot, err := OpenThreadDir(root, thr)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = threadRoot.Close() }()
		infoDir := filepath.Join(dir, ".git", "info")
		if err := os.MkdirAll(infoDir, 0o700); err != nil {
			t.Fatal(err)
		}
		excl := filepath.Join(infoDir, "exclude")
		if err := os.WriteFile(excl, []byte("# existing\n*.log"), 0o600); err != nil {
			t.Fatal(err)
		}

		ensureGitExcludes(threadRoot)
		first, err := os.ReadFile(excl)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"# existing", "*.log", ".thread", "inbox/", "outbox/"} {
			if !strings.Contains(string(first), want) {
				t.Errorf("exclude missing %q:\n%s", want, first)
			}
		}
		// Second call is a no-op.
		ensureGitExcludes(threadRoot)
		second, err := os.ReadFile(excl)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(first, second) {
			t.Fatalf("second ensureGitExcludes mutated exclude:\n%s", second)
		}
	})

	t.Run("refuses symlink, hardlink, FIFO, and oversized exclude", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "victim")
		if err := os.WriteFile(outside, []byte("untouched\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name  string
			setup func(t *testing.T, excl string)
			check func(t *testing.T, excl string)
		}{
			{
				name: "symlink",
				setup: func(t *testing.T, excl string) {
					if err := os.Symlink(outside, excl); err != nil {
						t.Fatal(err)
					}
				},
				check: func(t *testing.T, _ string) {
					got, err := os.ReadFile(outside)
					if err != nil || string(got) != "untouched\n" {
						t.Fatalf("symlink target modified: %q err=%v", got, err)
					}
				},
			},
			{
				name: "hardlink",
				setup: func(t *testing.T, excl string) {
					if err := os.Link(outside, excl); err != nil {
						t.Fatal(err)
					}
				},
				check: func(t *testing.T, _ string) {
					got, err := os.ReadFile(outside)
					if err != nil || string(got) != "untouched\n" {
						t.Fatalf("hardlink target modified: %q err=%v", got, err)
					}
				},
			},
			{
				name: "fifo",
				setup: func(t *testing.T, excl string) {
					if err := syscall.Mkfifo(excl, 0o600); err != nil {
						t.Fatal(err)
					}
				},
				check: func(t *testing.T, excl string) {
					st, err := os.Lstat(excl)
					if err != nil || st.Mode()&os.ModeNamedPipe == 0 {
						t.Fatalf("FIFO was replaced or lost: st=%v err=%v", st, err)
					}
				},
			},
			{
				name: "oversized",
				setup: func(t *testing.T, excl string) {
					big := bytes.Repeat([]byte("a"), maxExcludeBytes+128)
					if err := os.WriteFile(excl, big, 0o600); err != nil {
						t.Fatal(err)
					}
				},
				check: func(t *testing.T, excl string) {
					st, err := os.Stat(excl)
					if err != nil || st.Size() != maxExcludeBytes+128 {
						t.Fatalf("oversized exclude truncated or modified: size=%d err=%v", st.Size(), err)
					}
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				thr := "thr_EXCL0002AAAAAAAAAAAAAA"
				dir, threadRoot, err := OpenThreadDir(root, thr)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = threadRoot.Close() }()
				infoDir := filepath.Join(dir, ".git", "info")
				if err := os.MkdirAll(infoDir, 0o700); err != nil {
					t.Fatal(err)
				}
				excl := filepath.Join(infoDir, "exclude")
				tc.setup(t, excl)

				done := make(chan struct{})
				go func() {
					ensureGitExcludes(threadRoot)
					close(done)
				}()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Fatalf("ensureGitExcludes blocked on %s", tc.name)
				}
				tc.check(t, excl)
			})
		}
	})
}
