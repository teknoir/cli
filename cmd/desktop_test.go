package cmd

import (
	"context"
	"encoding/json"
	"image"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teknoir/cli/pkg/desktop"
)

type stubDeskBackend struct {
	mu        sync.Mutex
	cursorX   int
	cursorY   int
	clipboard string
	calls     []string
}

func (s *stubDeskBackend) Close() error { return nil }
func (s *stubDeskBackend) Info(_ context.Context) (desktop.Info, error) {
	return desktop.Info{Width: 1280, Height: 800, Depth: 24, Scale: 1.0, ScaledWidth: 1280, ScaledHeight: 800, Workspaces: 2, Composite: true, XI2: true, Display: ":1"}, nil
}
func (s *stubDeskBackend) Screenshot(_ context.Context) (image.Image, error) {
	return image.NewRGBA(image.Rect(0, 0, 1280, 800)), nil
}
func (s *stubDeskBackend) PeekWindow(_ context.Context, id uint32) (image.Image, desktop.Window, string, error) {
	return image.NewRGBA(image.Rect(0, 0, 320, 200)), desktop.Window{ID: id, Title: "Terminal"}, "composite", nil
}
func (s *stubDeskBackend) Windows(_ context.Context) ([]desktop.Window, error) {
	return []desktop.Window{
		{
			ID:        0x42,
			Title:     "Editor",
			Class:     "Code",
			Workspace: 0,
			Frame:     desktop.Rect{X: 100, Y: 50, W: 800, H: 600},
			Client:    desktop.Rect{X: 104, Y: 74, W: 792, H: 572},
			Focused:   true,
			Mapped:    true,
		},
	}, nil
}
func (s *stubDeskBackend) WindowAction(_ context.Context, req desktop.WindowActionRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "window:"+req.Action)
	return nil
}
func (s *stubDeskBackend) CursorPosition(_ context.Context) (int, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cursorX, s.cursorY, nil
}
func (s *stubDeskBackend) MouseMove(_ context.Context, x, y int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cursorX, s.cursorY = x, y
	return nil
}
func (s *stubDeskBackend) MouseButton(_ context.Context, _ byte, _ bool) error { return nil }
func (s *stubDeskBackend) KeyCombo(_ context.Context, combo string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "key:"+combo)
	return nil
}
func (s *stubDeskBackend) HoldKey(_ context.Context, _ string, _ time.Duration) error { return nil }
func (s *stubDeskBackend) TypeText(_ context.Context, text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "type:"+text)
	return nil
}
func (s *stubDeskBackend) ReleaseAll(_ context.Context) error { return nil }
func (s *stubDeskBackend) ReadClipboard(_ context.Context) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clipboard, false, nil
}
func (s *stubDeskBackend) WriteClipboard(_ context.Context, text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clipboard = text
	return nil
}
func (s *stubDeskBackend) OpenURL(_ context.Context, u string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "url:"+u)
	return nil
}
func (s *stubDeskBackend) OpenApp(_ context.Context, app string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "app:"+app)
	return nil
}
func (s *stubDeskBackend) HumanEvents() <-chan time.Time { return nil }

func TestDesktopCLICommandsViaSocketAndGuards(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "desk.sock")
	privacy := filepath.Join(dir, "privacy")
	sb := &stubDeskBackend{}

	srv, err := desktop.NewServer(desktop.ServerConfig{
		Backend:     sb,
		StatusFile:  filepath.Join(dir, "agent.json"),
		PrivacyFile: privacy,
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := desktop.ListenUnix(sock)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	t.Setenv("DESKTOP_DESK_SOCKET", sock)
	t.Setenv("DESKTOP_PRIVACY_FILE", privacy)

	// 1. windows --json
	out, _, err := runRealRoot(t, "desktop", "windows", "--socket", sock, "--json")
	if err != nil {
		t.Fatalf("desktop windows --json: %v", err)
	}
	var wins []desktop.Window
	if err := json.Unmarshal([]byte(out), &wins); err != nil || len(wins) != 1 || wins[0].ID != 0x42 {
		t.Fatalf("unexpected windows JSON: %q err=%v", out, err)
	}

	// 2. screenshot -o <file>
	shotPath := filepath.Join(dir, "shot.png")
	out, _, err = runRealRoot(t, "desktop", "screenshot", "--socket", sock, "-o", shotPath)
	if err != nil || !strings.Contains(out, shotPath) {
		t.Fatalf("desktop screenshot: out=%q err=%v", out, err)
	}
	if fi, err := os.Stat(shotPath); err != nil || fi.Size() == 0 {
		t.Fatalf("screenshot file missing or empty: %v", err)
	}

	// 3. click --window 0x42 10 20 offsets by Client(104, 74) -> (114, 94).
	if _, _, err := runRealRoot(t, "desktop", "click", "--socket", sock, "--window", "0x42", "10", "20"); err != nil {
		t.Fatalf("desktop click --window: %v", err)
	}
	sb.mu.Lock()
	cx, cy := sb.cursorX, sb.cursorY
	sb.mu.Unlock()
	if cx != 114 || cy != 94 {
		t.Fatalf("window-relative click landed at (%d, %d), want (114, 94)", cx, cy)
	}

	// 4. clipboard set + get
	if _, _, err := runRealRoot(t, "desktop", "clipboard", "set", "--socket", sock, "hello clip"); err != nil {
		t.Fatalf("clipboard set: %v", err)
	}
	out, _, err = runRealRoot(t, "desktop", "clipboard", "get", "--socket", sock)
	if err != nil || out != "hello clip" {
		t.Fatalf("clipboard get = %q err=%v", out, err)
	}

	// 5. privacy on / status / off
	if _, _, err := runRealRoot(t, "desktop", "privacy", "on", "--privacy-file", privacy); err != nil {
		t.Fatalf("privacy on: %v", err)
	}
	out, _, err = runRealRoot(t, "desktop", "privacy", "status", "--privacy-file", privacy)
	if err != nil || strings.TrimSpace(out) != "on" {
		t.Fatalf("privacy status = %q err=%v", out, err)
	}
	if _, _, err := runRealRoot(t, "desktop", "privacy", "off", "--privacy-file", privacy); err != nil {
		t.Fatalf("privacy off: %v", err)
	}

	// 6. Inside a council turn, desktop serve and desktop privacy on/off are refused.
	t.Setenv(envBotTurn, "trn_1")
	t.Setenv(envBotClaim, "clm_1")
	if _, _, err := runRealRoot(t, "desktop", "serve"); err == nil || exitCodeOf(err) != codeUsage {
		t.Fatalf("desktop serve inside turn: got %v (code %d), want codeUsage", err, exitCodeOf(err))
	}
	if _, _, err := runRealRoot(t, "desktop", "privacy", "off", "--privacy-file", privacy); err == nil || exitCodeOf(err) != codeUsage {
		t.Fatalf("desktop privacy off inside turn: got %v (code %d), want codeUsage", err, exitCodeOf(err))
	}
	// Read-only privacy status is still permitted.
	if _, _, err := runRealRoot(t, "desktop", "privacy", "status", "--privacy-file", privacy); err != nil {
		t.Fatalf("desktop privacy status inside turn: %v", err)
	}
}
