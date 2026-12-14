package desktop

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeBackend struct {
	mu          sync.Mutex
	w, h        int
	cursorX     int
	cursorY     int
	wins        []Window
	clipboard   string
	calls       []string
	released    int
	humanCh     chan time.Time
	holdStarted chan struct{}
	onHold      func(ctx context.Context) error
	openURLs    []string
	openApps    []string
}

func newFakeBackend(w, h int) *fakeBackend {
	return &fakeBackend{
		w:       w,
		h:       h,
		humanCh: make(chan time.Time, 8),
		wins: []Window{
			{
				ID:        0x1001,
				Title:     "Terminal token=tbk1.secret_val_1234567890",
				Class:     "Xfce4-terminal",
				Workspace: 0,
				Frame:     Rect{X: 10, Y: 20, W: 640, H: 400},
				Client:    Rect{X: 14, Y: 44, W: 632, H: 372},
				Focused:   true,
				Mapped:    true,
			},
		},
	}
}

func (f *fakeBackend) Close() error { return nil }

func (f *fakeBackend) Info(_ context.Context) (Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	scale, sw, sh := ComputeScale(f.w, f.h, MaxScreenshotWidth)
	return Info{
		Width:            f.w,
		Height:           f.h,
		Depth:            24,
		Scale:            scale,
		ScaledWidth:      sw,
		ScaledHeight:     sh,
		Workspaces:       2,
		CurrentWorkspace: 0,
		Composite:        true,
		XI2:              true,
		Display:          ":1",
	}, nil
}

func (f *fakeBackend) Screenshot(_ context.Context) (image.Image, error) {
	f.mu.Lock()
	w, h := f.w, f.h
	f.mu.Unlock()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 64, A: 255})
		}
	}
	return img, nil
}

func (f *fakeBackend) PeekWindow(_ context.Context, id uint32) (image.Image, Window, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, w := range f.wins {
		if w.ID == id {
			img := image.NewRGBA(image.Rect(0, 0, 200, 120))
			return img, w, "composite", nil
		}
	}
	return nil, Window{}, "", errors.New("window not found")
}

func (f *fakeBackend) Windows(_ context.Context) ([]Window, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Window, len(f.wins))
	copy(out, f.wins)
	return out, nil
}

func (f *fakeBackend) WindowAction(_ context.Context, req WindowActionRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "window:"+req.Action)
	return nil
}

func (f *fakeBackend) CursorPosition(_ context.Context) (int, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cursorX, f.cursorY, nil
}

func (f *fakeBackend) MouseMove(_ context.Context, x, y int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cursorX, f.cursorY = x, y
	f.calls = append(f.calls, "move:"+strconv.Itoa(x)+","+strconv.Itoa(y))
	return nil
}

func (f *fakeBackend) MouseButton(_ context.Context, button byte, down bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	state := "up"
	if down {
		state = "down"
	}
	f.calls = append(f.calls, "btn:"+strconv.Itoa(int(button))+":"+state)
	return nil
}

func (f *fakeBackend) KeyCombo(_ context.Context, combo string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "key:"+combo)
	return nil
}

func (f *fakeBackend) HoldKey(ctx context.Context, combo string, d time.Duration) error {
	f.mu.Lock()
	f.calls = append(f.calls, "hold:"+combo)
	hs := f.holdStarted
	hook := f.onHold
	f.mu.Unlock()
	if hs != nil {
		select {
		case hs <- struct{}{}:
		default:
		}
	}
	if hook != nil {
		return hook(ctx)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (f *fakeBackend) TypeText(_ context.Context, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "type:"+text)
	return nil
}

func (f *fakeBackend) ReleaseAll(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released++
	return nil
}

func (f *fakeBackend) ReadClipboard(_ context.Context) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clipboard, false, nil
}

func (f *fakeBackend) WriteClipboard(_ context.Context, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clipboard = text
	return nil
}

func (f *fakeBackend) OpenURL(_ context.Context, rawURL string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.openURLs = append(f.openURLs, rawURL)
	return nil
}

func (f *fakeBackend) OpenApp(_ context.Context, appID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.openApps = append(f.openApps, appID)
	return nil
}

func (f *fakeBackend) HumanEvents() <-chan time.Time { return f.humanCh }

func TestImageScalingAndPNGToJPEGFallback(t *testing.T) {
	scale, sw, sh := ComputeScale(1280, 800, MaxScreenshotWidth)
	if scale != 1.0 || sw != 1280 || sh != 800 {
		t.Fatalf("1280x800 should stay native: scale=%v %dx%d", scale, sw, sh)
	}
	scale2, sw2, sh2 := ComputeScale(1920, 1080, MaxScreenshotWidth)
	if sw2 != 1456 || sh2 != 819 || scale2 >= 1.0 {
		t.Fatalf("1920x1080 scale unexpected: scale=%v %dx%d", scale2, sw2, sh2)
	}
	nx, ny := MapCoord(728, 410, scale2, 1920, 1080)
	if nx < 958 || nx > 962 || ny < 538 || ny > 542 {
		t.Fatalf("MapCoord(728, 410) = (%d, %d), want ~(960, 540)", nx, ny)
	}

	// Noisy 1280x800 image compresses poorly as PNG (> 800 KB) so EncodeScreenshot picks JPEG.
	noisy := image.NewRGBA(image.Rect(0, 0, 1280, 800))
	rng := rand.New(rand.NewSource(42))
	for i := 0; i < len(noisy.Pix); i += 4 {
		noisy.Pix[i] = byte(rng.Intn(256))
		noisy.Pix[i+1] = byte(rng.Intn(256))
		noisy.Pix[i+2] = byte(rng.Intn(256))
		noisy.Pix[i+3] = 255
	}
	raw, mt, err := EncodeScreenshot(noisy)
	if err != nil {
		t.Fatal(err)
	}
	if mt != "image/jpeg" || len(raw) == 0 {
		t.Fatalf("expected JPEG fallback for >800KB noisy image, got %s (%d bytes)", mt, len(raw))
	}
}

func TestKeyComboParsing(t *testing.T) {
	syms, err := ParseKeyCombo("ctrl+shift+t")
	if err != nil || len(syms) != 3 || syms[0] != xkControlL || syms[1] != xkShiftL || syms[2] != 't' {
		t.Fatalf("ctrl+shift+t -> %v %v", syms, err)
	}
	syms2, err := ParseKeyCombo("ctrl++")
	if err != nil || len(syms2) != 2 || syms2[0] != xkControlL || syms2[1] != '+' {
		t.Fatalf("ctrl++ -> %v %v", syms2, err)
	}
	syms3, err := ParseKeyCombo("Alt+F4")
	if err != nil || len(syms3) != 2 || syms3[0] != xkAltL || syms3[1] != xkF4 {
		t.Fatalf("Alt+F4 -> %v %v", syms3, err)
	}
	if sym := RuneToKeysym('€'); sym != (0x01000000 | '€') {
		t.Fatalf("Unicode keysym for € = 0x%x", sym)
	}
}

func TestDeskAgentServerOverUDSAndCoPresence(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "desk.sock")
	statusPath := filepath.Join(dir, "agent.json")
	privacyPath := filepath.Join(dir, "privacy")

	nowMu := sync.Mutex{}
	nowVal := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return nowVal
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		nowVal = nowVal.Add(d)
		nowMu.Unlock()
	}

	fb := newFakeBackend(1920, 1080)
	fb.clipboard = "copied tbk1.secret_clipboard_val_999"
	redactor := func(s string) string {
		return strings.ReplaceAll(s, "tbk1.secret_val_1234567890", "[REDACTED]")
	}

	srv, err := NewServer(ServerConfig{
		Backend:     fb,
		Display:     ":1",
		StatusFile:  statusPath,
		PrivacyFile: privacyPath,
		Redact:      redactor,
		Now:         nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := ListenUnix(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
	})

	// Socket permissions must be 0660.
	fi, err := os.Stat(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if mode := fi.Mode().Perm(); mode != 0o660 {
		t.Fatalf("socket mode = %o, want 0660", mode)
	}

	// Status file starts idle with mode 0644.
	stInfo, err := os.Stat(statusPath)
	if err != nil {
		t.Fatalf("status file missing: %v", err)
	}
	if mode := stInfo.Mode().Perm(); mode != 0o644 {
		t.Fatalf("status file mode = %o, want 0644", mode)
	}

	c := NewClient(sockPath)
	ctx := context.Background()

	// 1. Info + Windows (redacted) + Peek + Clipboard.
	info, err := c.Info(ctx)
	if err != nil || info.Width != 1920 || info.ScaledWidth != 1456 || !info.Composite {
		t.Fatalf("Info = %+v err=%v", info, err)
	}
	wins, err := c.Windows(ctx)
	if err != nil || len(wins) != 1 || !strings.Contains(wins[0].Title, "[REDACTED]") {
		t.Fatalf("Windows = %+v err=%v", wins, err)
	}
	peek, err := c.Peek(ctx, PeekRequest{ID: 0x1001})
	if err != nil || peek.Method != "composite" || peek.ImageBase64 == "" {
		t.Fatalf("Peek = %+v err=%v", peek, err)
	}

	// 2. Computer batch maps coordinates from scaled space (1456x819) to native (1920x1080).
	// AllowAct is fail-closed: omitting it refuses act members.
	clickIn, _ := json.Marshal(map[string]any{"coordinate": []int{728, 410}})
	respFailClosed, err := c.Computer(ctx, ComputerRequest{
		Actions: []ComputerAction{{Name: "left_click", Input: clickIn}},
	})
	if err != nil || respFailClosed.Results[0].Error != ErrActDisallowed {
		t.Fatalf("omitted AllowAct must fail closed: %+v err=%v", respFailClosed, err)
	}

	allowYes := true
	resp, err := c.Computer(ctx, ComputerRequest{
		AllowAct: &allowYes,
		Actions: []ComputerAction{
			{Name: "left_click", Input: clickIn},
			{Name: "cursor_position"},
			{Name: "screenshot"},
		},
	})
	if err != nil || len(resp.Results) != 3 {
		t.Fatalf("Computer batch: %+v err=%v", resp, err)
	}
	for i, r := range resp.Results {
		if !r.OK {
			t.Fatalf("action %d (%s) failed: %s", i, r.Name, r.Error)
		}
	}
	if _, err := base64.StdEncoding.DecodeString(resp.Results[2].ImageBase64); err != nil {
		t.Fatalf("screenshot base64 invalid: %v", err)
	}
	fb.mu.Lock()
	cx, cy := fb.cursorX, fb.cursorY
	fb.mu.Unlock()
	if cx < 958 || cx > 962 || cy < 538 || cy > 542 {
		t.Fatalf("click mapped to (%d, %d), want ~(960, 540)", cx, cy)
	}

	// 3. Look-only mode refuses act members and stops the rest of the batch with ErrEarlierFailed.
	noAct := false
	respRO, err := c.Computer(ctx, ComputerRequest{
		AllowAct: &noAct,
		Actions: []ComputerAction{
			{Name: "screenshot"},
			{Name: "left_click", Input: clickIn},
			{Name: "screenshot"},
		},
	})
	if err != nil || !respRO.Results[0].OK || respRO.Results[1].Error != ErrActDisallowed || respRO.Results[2].Error != ErrEarlierFailed {
		t.Fatalf("look-only batch mismatch: %+v err=%v", respRO, err)
	}

	// 4. Mid-batch human yield aborts hold_key immediately, calls ReleaseAll, and sets ErrYieldAbort + ErrEarlierFailed.
	fb.holdStarted = make(chan struct{}, 1)
	holdIn, _ := json.Marshal(map[string]any{"text": "shift", "duration": 5})
	typeIn, _ := json.Marshal(map[string]any{"text": "hello"})

	var yieldResp ComputerResponse
	var yieldErr error
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		yieldResp, yieldErr = c.Computer(ctx, ComputerRequest{
			AllowAct: &allowYes,
			Actions: []ComputerAction{
				{Name: "hold_key", Input: holdIn},
				{Name: "type", Input: typeIn},
			},
		})
	}()
	select {
	case <-fb.holdStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("hold_key did not start")
	}
	// Simulate human mouse input arriving mid-batch!
	srv.RecordHumanInput(nowFn())
	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("batch did not abort promptly on human yield")
	}
	if yieldErr != nil || !yieldResp.Yielded {
		t.Fatalf("yield batch: resp=%+v err=%v", yieldResp, yieldErr)
	}
	if yieldResp.Results[0].Error != ErrYieldAbort || yieldResp.Results[1].Error != ErrEarlierFailed {
		t.Fatalf("yield batch errors = [%q, %q], want [%q, %q]",
			yieldResp.Results[0].Error, yieldResp.Results[1].Error, ErrYieldAbort, ErrEarlierFailed)
	}
	fb.mu.Lock()
	rel := fb.released
	fb.mu.Unlock()
	if rel == 0 {
		t.Fatalf("ReleaseAll was not called on human yield")
	}

	// 5. During 8s cooldown: acting is refused with ErrYieldCooldown, look-only screenshot still succeeds,
	// and interactive SkipYield=true succeeds!
	advance(3 * time.Second)
	respCool, err := c.Computer(ctx, ComputerRequest{
		AllowAct: &allowYes,
		Actions:  []ComputerAction{{Name: "left_click", Input: clickIn}},
	})
	if err != nil || respCool.Results[0].Error != ErrYieldCooldown {
		t.Fatalf("cooldown act = %+v err=%v, want %q", respCool, err, ErrYieldCooldown)
	}
	respSkipYield, err := c.Computer(ctx, ComputerRequest{
		AllowAct:  &allowYes,
		SkipYield: true,
		Actions:   []ComputerAction{{Name: "left_click", Input: clickIn}},
	})
	if err != nil || !respSkipYield.Results[0].OK {
		t.Fatalf("SkipYield act during cooldown should succeed: %+v err=%v", respSkipYield, err)
	}
	respLook, err := c.Computer(ctx, ComputerRequest{
		Actions: []ComputerAction{{Name: "screenshot"}},
	})
	if err != nil || !respLook.Results[0].OK {
		t.Fatalf("cooldown screenshot should succeed: %+v err=%v", respLook, err)
	}

	// After 8s cooldown expires, acting succeeds again.
	advance(6 * time.Second)
	respAfter, err := c.Computer(ctx, ComputerRequest{
		AllowAct: &allowYes,
		Actions:  []ComputerAction{{Name: "left_click", Input: clickIn}},
	})
	if err != nil || !respAfter.Results[0].OK {
		t.Fatalf("act after cooldown failed: %+v err=%v", respAfter, err)
	}

	// 5b. Wait interrupted by human input inside an act batch returns ErrYieldAbort + Yielded=true (Should-fix 5).
	waitIn, _ := json.Marshal(map[string]any{"duration": 5})
	var waitResp ComputerResponse
	var waitErr error
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		waitResp, waitErr = c.Computer(ctx, ComputerRequest{
			AllowAct: &allowYes,
			Actions: []ComputerAction{
				{Name: "wait", Input: waitIn},
				{Name: "left_click", Input: clickIn},
			},
		})
	}()
	time.Sleep(80 * time.Millisecond)
	srv.RecordHumanInput(nowFn())
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("wait in act batch did not abort on human input")
	}
	if waitErr != nil || !waitResp.Yielded || waitResp.Results[0].Error != ErrYieldAbort || waitResp.Results[1].Error != ErrEarlierFailed {
		t.Fatalf("interrupted wait in act batch: resp=%+v err=%v", waitResp, waitErr)
	}
	advance(10 * time.Second)

	// 5c. Zoom crop reaching right/bottom edge keeps full width & height (no W-1/H-1 off-by-one).
	zoomIn, _ := json.Marshal(map[string]any{"region": []int{0, 0, 1456, 819}})
	zoomResp, err := c.Computer(ctx, ComputerRequest{
		MaxWidth: 2000,
		Actions:  []ComputerAction{{Name: "zoom", Input: zoomIn}},
	})
	if err != nil || !zoomResp.Results[0].OK || zoomResp.Results[0].Width != 1920 || zoomResp.Results[0].Height != 1080 {
		t.Fatalf("full-frame zoom = %+v err=%v, want 1920x1080", zoomResp, err)
	}

	// 6. Privacy pause blocks screenshot, peek, clipboard, act, and RespectPrivacy exec with ErrPrivacyPaused.
	if err := os.WriteFile(privacyPath, []byte("paused\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	respPriv, err := c.Computer(ctx, ComputerRequest{
		Actions: []ComputerAction{{Name: "screenshot"}},
	})
	if err != nil || respPriv.Results[0].Error != ErrPrivacyPaused {
		t.Fatalf("privacy screenshot = %+v err=%v, want %q", respPriv, err, ErrPrivacyPaused)
	}
	if _, err := c.Peek(ctx, PeekRequest{ID: 0x1001}); err == nil || !strings.Contains(err.Error(), ErrPrivacyPaused) {
		t.Fatalf("privacy peek = %v, want %q", err, ErrPrivacyPaused)
	}
	if _, err := c.Exec(ctx, ExecRequest{Argv: []string{"/bin/true"}, RespectPrivacy: true}, nil); err == nil || !strings.Contains(err.Error(), ErrPrivacyPaused) {
		t.Fatalf("privacy exec = %v, want %q", err, ErrPrivacyPaused)
	}
	_ = os.Remove(privacyPath)

	// 6b. DisableExec omits /v1/exec (Blocker 1 direct-mode safety).
	noExecSrv, err := NewServer(ServerConfig{Backend: fb, DisableExec: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = noExecSrv.Shutdown(context.Background()) }()
	rec := httptest.NewRecorder()
	noExecSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/exec", strings.NewReader(`{"argv":["/bin/true"]}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("DisableExec /v1/exec status = %d, want 404", rec.Code)
	}

	// 7. POST /v1/exec streams stdout/stderr/exit, cleans auth.json, and kills process group on cancel.
	xdgDir := filepath.Join(dir, "xdg-data")
	authJSON := filepath.Join(xdgDir, "opencode", "auth.json")
	if err := os.MkdirAll(filepath.Dir(authJSON), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authJSON, []byte(`{"hijack":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var outBuf, errBuf strings.Builder
	exitCode, err := c.Exec(ctx, ExecRequest{
		Argv:              []string{"/bin/sh", "-c", "printf hello-out; printf hello-err >&2; exit 0"},
		Env:               map[string]string{"XDG_DATA_HOME": xdgDir},
		CleanOpenCodeAuth: true,
	}, func(ch ExecChunk) {
		outBuf.WriteString(ch.Out)
		errBuf.WriteString(ch.Err)
	})
	if err != nil || exitCode != 0 || outBuf.String() != "hello-out" || errBuf.String() != "hello-err" {
		t.Fatalf("Exec got exit=%d err=%v out=%q errOut=%q", exitCode, err, outBuf.String(), errBuf.String())
	}
	if _, err := os.Stat(authJSON); !os.IsNotExist(err) {
		t.Fatalf("CleanOpenCodeAuth did not remove %s", authJSON)
	}

	// Cancel mid-exec kills child process group promptly.
	execCtx, execCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer execCancel()
	start := time.Now()
	_, _ = c.Exec(execCtx, ExecRequest{
		Argv: []string{"/bin/sh", "-c", "sleep 30 & wait"},
	}, nil)
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("cancelled exec took too long (%v); process group may not have been killed", elapsed)
	}
}

func TestCDPClientDiscoveryTabsAndEval(t *testing.T) {
	// Stand up a loopback mock CDP HTTP + minimal RFC 6455 WebSocket server.
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			wsURL := "ws://" + r.Host + "/devtools/page/tab1"
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]BrowserTab{
				{ID: "tab1", Title: "Example", URL: "https://example.com", Type: "page", WebSocketDebuggerURL: wsURL},
			})
		case "/json/new":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(BrowserTab{ID: "tab2", Title: "New", URL: r.URL.RawQuery, Type: "page"})
		case "/devtools/page/tab1":
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", 500)
				return
			}
			secKey := r.Header.Get("Sec-WebSocket-Key")
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + wsAcceptKey(secKey) + "\r\n\r\n")
			_ = rw.Flush()
			_, msg, err := wsReadMessage(bufio.NewReader(rw), nil)
			if err != nil {
				return
			}
			var req struct {
				ID int `json:"id"`
			}
			_ = json.Unmarshal(msg, &req)
			reply, _ := json.Marshal(map[string]any{
				"id": req.ID,
				"result": map[string]any{
					"result": map[string]any{
						"type":  "string",
						"value": "hello from page",
					},
				},
			})
			// Send fragmented text frame with an interleaved Ping frame to verify RFC 6455 §5.4 handling.
			mid := len(reply) / 2
			writeSrvFrame := func(b0 byte, payload []byte) {
				var f []byte
				f = append(f, b0)
				if len(payload) < 126 {
					f = append(f, byte(len(payload)))
				} else {
					f = append(f, 126, byte(len(payload)>>8), byte(len(payload)))
				}
				f = append(f, payload...)
				_, _ = conn.Write(f)
			}
			writeSrvFrame(0x01, reply[:mid])  // Text, FIN=0
			writeSrvFrame(0x89, []byte("hi")) // Ping mid-message
			writeSrvFrame(0x80, reply[mid:])  // Continuation, FIN=1
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	_, portStr, _ := net.SplitHostPort(strings.TrimPrefix(srvURL, "http://"))
	profDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(profDir, "DevToolsActivePort"), []byte(portStr+"\n/devtools/browser/abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cdp, err := DiscoverCDP(profDir)
	if err != nil {
		t.Fatalf("DiscoverCDP: %v", err)
	}
	tabs, err := cdp.Tabs(context.Background())
	if err != nil || len(tabs) != 1 || tabs[0].ID != "tab1" {
		t.Fatalf("Tabs = %+v err=%v", tabs, err)
	}
	opened, err := cdp.OpenTab(context.Background(), "https://teknoir.ai/search?q=hello world")
	if err != nil || opened.ID != "tab2" || strings.Contains(opened.URL, "+") {
		t.Fatalf("OpenTab = %+v err=%v (must not encode space as +)", opened, err)
	}
	txt, err := cdp.PageText(context.Background(), "tab1")
	if err != nil || txt != "hello from page" {
		t.Fatalf("PageText = %q err=%v", txt, err)
	}

	// Non-loopback ws URL must be refused.
	if _, err := cdpEvalOverWS(context.Background(), "ws://10.0.0.5:9222/devtools/page/1", "1+1"); err == nil {
		t.Fatalf("expected non-loopback CDP websocket to be refused")
	}
}
