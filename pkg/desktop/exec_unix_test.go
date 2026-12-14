//go:build unix

package desktop

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestOpenURLRejectsFileScheme(t *testing.T) {
	b := &X11Backend{}
	for _, bad := range []string{"file:///etc/passwd", "file:///tmp/evil.desktop", "javascript:alert(1)", "-flag"} {
		if err := b.OpenURL(context.Background(), bad); err == nil {
			t.Fatalf("OpenURL(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestExecSetsidTimeoutCancelKillsGroupShutdownAndUTF8(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "desk.sock")
	fb := newFakeBackend(1280, 800)
	srv, err := NewServer(ServerConfig{Backend: fb})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := ListenUnix(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Shutdown(context.Background()) }()

	c := NewClient(sockPath)
	ctx := context.Background()

	// 1. Grandchild calling setsid while holding stdout must NOT block Wait past timeout + WaitDelay.
	start := time.Now()
	exitCode, err := c.Exec(ctx, ExecRequest{
		Argv:       []string{"/bin/sh", "-c", "setsid /bin/sh -c 'sleep 12' >/dev/null 2>&1 & setsid /bin/sh -c 'sleep 12' & wait"},
		TimeoutSec: 1,
	}, nil)
	elapsed := time.Since(start)
	if elapsed > 6*time.Second {
		t.Fatalf("setsid timeout took %v (expected <= 6s, hung on orphan stdout)", elapsed)
	}
	if exitCode == 0 && err == nil {
		t.Fatalf("expected non-zero exit or error on setsid timeout, got exit=%d err=%v", exitCode, err)
	}

	// 1b. A process killed by SIGTERM at the exec deadline must report exitCode 124 (not -1).
	toExit, _ := c.Exec(ctx, ExecRequest{
		Argv:       []string{"/bin/sleep", "30"},
		TimeoutSec: 1,
	}, nil)
	if toExit != 124 {
		t.Fatalf("SIGTERM timeout exitCode = %d, want 124", toExit)
	}

	// 2. Cancel mid-exec verifies the server actually killed the process group (child PID gone).
	pidFile := filepath.Join(dir, "child.pid")
	execCtx, execCancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		_, _ = c.Exec(execCtx, ExecRequest{
			Argv: []string{"/bin/sh", "-c", "sleep 30 & echo $! > " + pidFile + "; wait"},
		}, nil)
	}()
	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if b, rerr := os.ReadFile(pidFile); rerr == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 0 {
				childPID = p
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if childPID == 0 {
		execCancel()
		t.Fatal("child pid file was never written")
	}
	execCancel()
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled exec did not return")
	}
	// Verify child process is actually dead on the server side.
	killDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(killDeadline) {
		if err := syscall.Kill(childPID, 0); err != nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err := syscall.Kill(childPID, 0); err == nil {
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		t.Fatalf("child pid %d survived exec cancel", childPID)
	}

	// 3. lookPathInEnv resolves an executable from merged task PATH (e.g. Homebrew / ~/.local/bin).
	binDir := filepath.Join(dir, "custom-bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	toolPath := filepath.Join(binDir, "my-brew-tool")
	if err := os.WriteFile(toolPath, []byte("#!/bin/sh\necho from-custom-path\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	ec, err := c.Exec(ctx, ExecRequest{
		Argv: []string{"my-brew-tool"},
		Env:  map[string]string{"PATH": binDir + ":/usr/bin:/bin"},
	}, func(ch ExecChunk) { out.WriteString(ch.Out) })
	if err != nil || ec != 0 || strings.TrimSpace(out.String()) != "from-custom-path" {
		t.Fatalf("custom PATH exec got ec=%d err=%v out=%q", ec, err, out.String())
	}

	// 4. UTF-8 stream writer never splits multi-byte runes across write boundaries.
	var combined strings.Builder
	sw := &utf8StreamWriter{emit: func(s string) { combined.WriteString(s) }}
	raw := []byte("hello €🔥✓ world")
	for i := range raw {
		if _, err := sw.Write(raw[i : i+1]); err != nil {
			t.Fatal(err)
		}
	}
	sw.Flush()
	if combined.String() != string(raw) {
		t.Fatalf("utf8StreamWriter corrupted bytes: got %q, want %q", combined.String(), string(raw))
	}

	// 5. Server.Shutdown kills active exec process group.
	shutPIDFile := filepath.Join(dir, "shut.pid")
	shutDone := make(chan struct{})
	go func() {
		defer close(shutDone)
		_, _ = c.Exec(ctx, ExecRequest{
			Argv: []string{"/bin/sh", "-c", "sleep 30 & echo $! > " + shutPIDFile + "; wait"},
		}, nil)
	}()
	var shutPID int
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if b, rerr := os.ReadFile(shutPIDFile); rerr == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 0 {
				shutPID = p
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if shutPID == 0 {
		t.Fatal("shutdown child pid file never written")
	}
	shutCtx, shutCancel := context.WithTimeout(ctx, 5*time.Second)
	defer shutCancel()
	_ = srv.Shutdown(shutCtx)
	dead := false
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(shutPID, 0); err != nil {
			dead = true
			break
		}
		if stat, rerr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", shutPID)); rerr == nil && strings.Contains(string(stat), ") Z ") {
			dead = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !dead {
		_ = syscall.Kill(shutPID, syscall.SIGKILL)
		t.Fatalf("child pid %d survived Server.Shutdown", shutPID)
	}
}
