//go:build unix

package desktop

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestX11BackendWithXvfb exercises real X11 capture, XTEST mouse movement, cursor query,
// key combo, and ReleaseAll against an isolated Xvfb display when Xvfb is installed.
func TestX11BackendWithXvfb(t *testing.T) {
	xvfbBin, err := exec.LookPath("Xvfb")
	if err != nil {
		t.Skip("Xvfb not installed; skipping live X11 integration test")
	}
	dispNum := 90 + (os.Getpid() % 9)
	display := fmt.Sprintf(":%d", dispNum)
	sockPath := filepath.Join("/tmp/.X11-unix", fmt.Sprintf("X%d", dispNum))
	if _, err := os.Stat(sockPath); err == nil {
		dispNum = 80 + (os.Getpid() % 9)
		display = fmt.Sprintf(":%d", dispNum)
		sockPath = filepath.Join("/tmp/.X11-unix", fmt.Sprintf("X%d", dispNum))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	xvfb := exec.CommandContext(ctx, xvfbBin, display, "-screen", "0", "640x480x24", "-nolisten", "tcp")
	if err := xvfb.Start(); err != nil {
		t.Fatalf("start Xvfb %s: %v", display, err)
	}
	t.Cleanup(func() {
		cancel()
		_ = xvfb.Wait()
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sockPath); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := os.Stat(sockPath); err != nil {
		t.Fatalf("Xvfb socket %s did not appear", sockPath)
	}

	b, err := NewX11Backend(X11Config{Display: display, Version: "test"})
	if err != nil {
		t.Fatalf("NewX11Backend(%s): %v", display, err)
	}
	defer func() { _ = b.Close() }()

	info, err := b.Info(ctx)
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.Width != 640 || info.Height != 480 {
		t.Fatalf("Info geometry = %dx%d, want 640x480", info.Width, info.Height)
	}

	img, err := b.Screenshot(ctx)
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if img.Bounds().Dx() != 640 || img.Bounds().Dy() != 480 {
		t.Fatalf("Screenshot bounds = %v, want 640x480", img.Bounds())
	}

	if err := b.MouseMove(ctx, 123, 234); err != nil {
		t.Fatalf("MouseMove: %v", err)
	}
	cx, cy, err := b.CursorPosition(ctx)
	if err != nil {
		t.Fatalf("CursorPosition: %v", err)
	}
	if cx != 123 || cy != 234 {
		t.Fatalf("CursorPosition = (%d, %d), want (123, 234)", cx, cy)
	}

	if err := b.TypeText(ctx, "hi"); err != nil {
		t.Fatalf("TypeText: %v", err)
	}
	if err := b.KeyCombo(ctx, "Return"); err != nil {
		t.Fatalf("KeyCombo: %v", err)
	}
	if err := b.ReleaseAll(ctx); err != nil {
		t.Fatalf("ReleaseAll: %v", err)
	}
}
