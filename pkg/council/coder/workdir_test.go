package coder

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestThreadDirCreatesAndVerifiesMarker(t *testing.T) {
	root := t.TempDir()
	thrA := "thr_12345678AAAAAAAAAAAAAA"
	thrB := "thr_12345678BBBBBBBBBBBBBB" // collides on first 8 chars

	dir, err := ThreadDir(root, thrA)
	if err != nil {
		t.Fatalf("ThreadDir first call: %v", err)
	}
	wantDir := filepath.Join(root, "chat-12345678")
	if dir != wantDir {
		t.Fatalf("dir = %q, want %q", dir, wantDir)
	}
	got, err := os.ReadFile(filepath.Join(dir, ".thread"))
	if err != nil {
		t.Fatalf("read .thread: %v", err)
	}
	if string(got) != thrA+"\n" {
		t.Fatalf(".thread = %q, want %q", string(got), thrA+"\n")
	}

	// Calling again for the same thread succeeds.
	if again, err := ThreadDir(root, thrA); err != nil || again != wantDir {
		t.Fatalf("ThreadDir repeat: dir=%q err=%v", again, err)
	}

	// Colliding 8-char prefix with a different full thread id fails closed with ErrWorkdirConflict.
	if _, err := ThreadDir(root, thrB); !errors.Is(err, ErrWorkdirConflict) {
		t.Fatalf("colliding thread err = %v, want ErrWorkdirConflict", err)
	}
}

func TestThreadDirAdoptsLegacyDirAndRejectsSymlinks(t *testing.T) {
	root := t.TempDir()
	thr := "thr_ABCDEFGH11111111111111"
	legacy := filepath.Join(root, "chat-ABCDEFGH")
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	// Existing chat-<8> without .thread gets marked and reused without orphaning sessions.
	dir, err := ThreadDir(root, thr)
	if err != nil || dir != legacy {
		t.Fatalf("legacy ThreadDir = %q, %v", dir, err)
	}

	// Symlinked .thread fails closed with ErrWorkdirConflict.
	if err := os.Remove(filepath.Join(dir, ".thread")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside")
	if err := os.WriteFile(outside, []byte(thr+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, ".thread")); err != nil {
		t.Fatal(err)
	}
	if _, err := ThreadDir(root, thr); !errors.Is(err, ErrWorkdirConflict) {
		t.Fatalf("symlinked .thread err = %v, want ErrWorkdirConflict", err)
	}

	// Hardlinked .thread fails closed with ErrWorkdirConflict.
	if err := os.Remove(filepath.Join(dir, ".thread")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, filepath.Join(dir, ".thread")); err != nil {
		t.Fatal(err)
	}
	if _, err := ThreadDir(root, thr); !errors.Is(err, ErrWorkdirConflict) {
		t.Fatalf("hardlinked .thread err = %v, want ErrWorkdirConflict", err)
	}

	// Symlinked chat-<8> directory is refused.
	thrLink := "thr_ZZZZZZZZ11111111111111"
	if err := os.Symlink(legacy, filepath.Join(root, "chat-ZZZZZZZZ")); err != nil {
		t.Fatal(err)
	}
	if _, err := ThreadDir(root, thrLink); err == nil {
		t.Fatal("symlinked work dir was accepted")
	}
}
