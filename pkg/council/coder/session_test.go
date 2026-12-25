package coder

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSessionStoreRoundTripAndSymlinkRefusal(t *testing.T) {
	t.Run("fresh council home round-trips", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), ".council")
		s := loadSessions(home)
		if got, _ := s.get(testThread); got != "" {
			t.Fatalf("initial session = %q, want empty", got)
		}
		if err := s.store(testThread, sesA, "high", ""); err != nil {
			t.Fatalf("store: %v", err)
		}
		got, eff := loadSessions(home).get(testThread)
		if got != sesA || eff != "high" {
			t.Fatalf("reload = (%q, %q), want (%q, %q)", got, eff, sesA, "high")
		}
	})

	t.Run("symlinked home directory refused on load and save", func(t *testing.T) {
		base := t.TempDir()
		target := filepath.Join(base, "real")
		seed := loadSessions(target)
		if err := seed.store(testThread, sesA, "medium", ""); err != nil {
			t.Fatalf("seed store: %v", err)
		}
		link := filepath.Join(base, ".council")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		s := loadSessions(link)
		if got, _ := s.get(testThread); got != "" {
			t.Fatalf("loaded session %q through symlinked home", got)
		}
		if err := s.store(testThread, sesB, "high", ""); err == nil {
			t.Fatal("save succeeded through symlinked home")
		}
		// Original target stays untouched.
		if got, _ := loadSessions(target).get(testThread); got != sesA {
			t.Fatalf("target session changed to %q, want %q", got, sesA)
		}
	})

	t.Run("symlinked intermediate state dir refused", func(t *testing.T) {
		base := t.TempDir()
		home := filepath.Join(base, ".council")
		target := filepath.Join(base, "outside")
		if err := os.MkdirAll(filepath.Join(target, "state", "teknoirbot"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(home, ".local")); err != nil {
			t.Fatal(err)
		}
		if err := loadSessions(home).store(testThread, sesA, "medium", ""); err == nil {
			t.Fatal("save succeeded through symlinked .local")
		}
	})

	t.Run("symlinked sessions.json refused on load and save", func(t *testing.T) {
		base := t.TempDir()
		home := filepath.Join(base, ".council")
		outside := filepath.Join(base, "victim.json")
		if err := os.WriteFile(outside, []byte(`{"version":1,"threads":{"`+testThread+`":{"session":"`+sesA+`","effort":"medium","updated":1}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		stateDir := filepath.Join(home, ".local", "state", "teknoirbot")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(stateDir, "sessions.json")); err != nil {
			t.Fatal(err)
		}
		s := loadSessions(home)
		if got, _ := s.get(testThread); got != "" {
			t.Fatalf("loaded session %q through symlinked sessions.json", got)
		}
		if err := s.store(testThread, sesB, "high", ""); err == nil {
			t.Fatal("save succeeded over symlinked sessions.json")
		}
	})
}
