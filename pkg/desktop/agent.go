package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ServerConfig configures the desk-agent HTTP/1.1-over-UDS server.
type ServerConfig struct {
	Backend     Backend
	Display     string
	XAuth       string
	StatusFile  string // default DefaultStatusFile; empty disables status file writes
	PrivacyFile string // default DefaultPrivacyFile
	DisableExec bool   // omit /v1/exec (used by ephemeral direct-mode CLI servers)
	Redact      func(string) string
	Now         func() time.Time
	Logf        func(format string, args ...any)
}

// Server serves the desk-agent HTTP/1.1 API over a Unix domain socket.
type Server struct {
	backend     Backend
	display     string
	xauth       string
	statusFile  string
	privacyFile string
	redact      func(string) string
	now         func() time.Time
	logf        func(format string, args ...any)

	loginEnv loginEnvCache

	// actionMu serializes X11 pointer/keyboard/window/peek operations so concurrent requests never interleave.
	actionMu sync.Mutex
	// statusMu serializes agent.json atomic writes so a slower tick can never overwrite a newer state.
	statusMu sync.Mutex

	stateMu        sync.Mutex
	lastHumanInput time.Time
	acting         bool
	label          string
	since          time.Time
	lastStatusJSON string
	activeCancel   context.CancelFunc

	execMu     sync.Mutex
	execClosed bool
	execCtx    context.Context
	execCancel context.CancelFunc
	execWG     sync.WaitGroup

	stopCh     chan struct{}
	stopOnce   sync.Once
	httpServer *http.Server
}

// NewServer constructs a desk-agent Server backed by cfg.Backend.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Backend == nil {
		return nil, errors.New("desktop: Backend is required")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	redactFn := cfg.Redact
	if redactFn == nil {
		redactFn = func(s string) string { return s }
	}
	privacyFile := strings.TrimSpace(cfg.PrivacyFile)
	if privacyFile == "" {
		privacyFile = DefaultPrivacyFile
	}

	execCtx, execCancel := context.WithCancel(context.Background())
	s := &Server{
		backend:     cfg.Backend,
		display:     cfg.Display,
		xauth:       cfg.XAuth,
		statusFile:  strings.TrimSpace(cfg.StatusFile),
		privacyFile: privacyFile,
		redact:      redactFn,
		now:         now,
		logf:        logf,
		execCtx:     execCtx,
		execCancel:  execCancel,
		stopCh:      make(chan struct{}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/info", s.handleInfo)
	mux.HandleFunc("/v1/computer", s.handleComputer)
	mux.HandleFunc("/v1/windows", s.handleWindows)
	mux.HandleFunc("/v1/window", s.handleWindow)
	mux.HandleFunc("/v1/open", s.handleOpen)
	mux.HandleFunc("/v1/clipboard", s.handleClipboard)
	mux.HandleFunc("/v1/peek", s.handlePeek)
	if !cfg.DisableExec {
		mux.HandleFunc("/v1/exec", s.handleExec)
	}
	mux.HandleFunc("/v1/activity", s.handleActivity)

	s.httpServer = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
	}

	s.syncStatusFile()
	go s.watchHumanEvents()
	go s.watchPrivacyLoop()
	return s, nil
}

// ListenUnix creates the parent directory if needed, removes a stale socket file,
// listens on sockPath, and sets its permissions to 0660.
func ListenUnix(sockPath string) (net.Listener, error) {
	p := strings.TrimSpace(sockPath)
	if p == "" {
		p = DefaultSocketPath
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o770); err != nil {
		return nil, fmt.Errorf("mkdir socket dir: %w", err)
	}
	if fi, err := os.Lstat(p); err == nil {
		if fi.Mode()&os.ModeSocket != 0 || fi.Mode().IsRegular() {
			_ = os.Remove(p)
		}
	}
	ln, err := net.Listen("unix", p)
	if err != nil {
		return nil, fmt.Errorf("listen unix %s: %w", p, err)
	}
	if err := os.Chmod(p, 0o660); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("chmod socket %s: %w", p, err)
	}
	return ln, nil
}

// Serve serves HTTP requests on ln until Shutdown is called.
func (s *Server) Serve(ln net.Listener) error {
	err := s.httpServer.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Handler returns the Server's http.Handler (useful for httptest in unit tests).
func (s *Server) Handler() http.Handler { return s.httpServer.Handler }

// Shutdown stops background loops, cancels active exec process groups, releases any held
// X11 inputs, resets agent.json to idle, and gracefully shuts down the HTTP server.
func (s *Server) Shutdown(ctx context.Context) error {
	s.stopOnce.Do(func() {
		close(s.stopCh)
		s.execMu.Lock()
		s.execClosed = true
		s.execMu.Unlock()
		s.execCancel()
	})
	_ = s.backend.ReleaseAll(context.Background())
	s.setActing(false, "")
	err := s.httpServer.Shutdown(ctx)
	done := make(chan struct{})
	go func() {
		s.execWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	return err
}

// RecordHumanInput records a human X11 input event timestamp (exported for tests).
// If an acting desktop batch is currently in flight, it is cancelled immediately so
// held keys/buttons are released and remaining actions abort.
func (s *Server) RecordHumanInput(ts time.Time) {
	s.stateMu.Lock()
	if ts.After(s.lastHumanInput) {
		s.lastHumanInput = ts
	}
	cancel := s.activeCancel
	s.stateMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Server) watchHumanEvents() {
	ch := s.backend.HumanEvents()
	if ch == nil {
		return
	}
	for {
		select {
		case <-s.stopCh:
			return
		case ts, ok := <-ch:
			if !ok {
				return
			}
			s.RecordHumanInput(ts)
		}
	}
}

func (s *Server) watchPrivacyLoop() {
	if s.statusFile == "" {
		return
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-t.C:
			s.syncStatusFile()
		}
	}
}

func (s *Server) isPrivacyPaused() bool {
	if s.privacyFile == "" {
		return false
	}
	_, err := os.Stat(s.privacyFile)
	return err == nil
}

func (s *Server) yieldStatus() (active bool, remaining time.Duration, last time.Time) {
	s.stateMu.Lock()
	last = s.lastHumanInput
	s.stateMu.Unlock()
	if last.IsZero() {
		return false, 0, time.Time{}
	}
	elapsed := s.now().Sub(last)
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed < YieldCooldown {
		return true, YieldCooldown - elapsed, last
	}
	return false, 0, last
}

func (s *Server) setActing(acting bool, label string) {
	s.stateMu.Lock()
	s.acting = acting
	s.label = label
	if acting {
		s.since = s.now()
	} else {
		s.since = time.Time{}
	}
	s.stateMu.Unlock()
	s.syncStatusFile()
}

func (s *Server) syncStatusFile() {
	if s.statusFile == "" {
		return
	}
	s.statusMu.Lock()
	defer s.statusMu.Unlock()

	paused := s.isPrivacyPaused()
	s.stateMu.Lock()
	st := AgentStatus{
		Acting: s.acting,
		Label:  s.label,
		Paused: paused,
	}
	if s.acting && !s.since.IsZero() {
		st.Since = s.since.UTC().Format(time.RFC3339)
	}
	s.stateMu.Unlock()

	b, err := json.Marshal(st)
	if err != nil {
		return
	}
	payload := string(b) + "\n"
	if payload == s.lastStatusJSON {
		return
	}
	if err := writeFileAtomic(s.statusFile, []byte(payload), 0o644); err != nil {
		s.logf("desktop: failed writing status file %s: %v", s.statusFile, err)
		return
	}
	s.lastStatusJSON = payload
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".agent-status-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// --- HTTP Handlers ---

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	info, err := s.backend.Info(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	yieldActive, rem, last := s.yieldStatus()
	paused := s.isPrivacyPaused()
	s.stateMu.Lock()
	act := Activity{
		Acting:              s.acting,
		Label:               s.label,
		Paused:              paused,
		YieldActive:         yieldActive,
		CooldownRemainingMs: rem.Milliseconds(),
	}
	if !last.IsZero() {
		act.LastHumanInput = last.UTC().Format(time.RFC3339Nano)
	}
	if s.acting && !s.since.IsZero() {
		act.Since = s.since.UTC().Format(time.RFC3339)
	}
	s.stateMu.Unlock()
	writeJSON(w, http.StatusOK, act)
}

func (s *Server) handleWindows(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	wins, err := s.backend.Windows(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range wins {
		wins[i].Title = s.redact(wins[i].Title)
	}
	writeJSON(w, http.StatusOK, map[string]any{"windows": wins})
}

func (s *Server) handleWindow(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req WindowActionRequest
	if err := decodeJSONBody(r.Body, 64<<10, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.isPrivacyPaused() {
		writeJSONError(w, http.StatusForbidden, ErrPrivacyPaused)
		return
	}
	if !req.SkipYield {
		if active, _, _ := s.yieldStatus(); active {
			writeJSONError(w, http.StatusConflict, ErrYieldCooldown)
			return
		}
	}
	s.actionMu.Lock()
	defer s.actionMu.Unlock()
	s.setActing(true, "managing window")
	defer s.setActing(false, "")
	if err := s.backend.WindowAction(r.Context(), req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req OpenRequest
	if err := decodeJSONBody(r.Body, 64<<10, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.isPrivacyPaused() {
		writeJSONError(w, http.StatusForbidden, ErrPrivacyPaused)
		return
	}
	if !req.SkipYield {
		if active, _, _ := s.yieldStatus(); active {
			writeJSONError(w, http.StatusConflict, ErrYieldCooldown)
			return
		}
	}
	s.actionMu.Lock()
	defer s.actionMu.Unlock()
	s.setActing(true, "opening application")
	defer s.setActing(false, "")

	var err error
	switch {
	case strings.TrimSpace(req.URL) != "":
		err = s.backend.OpenURL(r.Context(), req.URL)
	case strings.TrimSpace(req.App) != "":
		err = s.backend.OpenApp(r.Context(), req.App)
	default:
		writeJSONError(w, http.StatusBadRequest, "url or app is required")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleClipboard(w http.ResponseWriter, r *http.Request) {
	if s.isPrivacyPaused() {
		writeJSONError(w, http.StatusForbidden, ErrPrivacyPaused)
		return
	}
	switch r.Method {
	case http.MethodGet:
		text, truncated, err := s.backend.ReadClipboard(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, ClipboardPayload{
			Text:      s.redact(text),
			Truncated: truncated,
		})
	case http.MethodPost:
		var req ClipboardPayload
		if err := decodeJSONBody(r.Body, MaxClipboardBytes+4096, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !req.SkipYield {
			if active, _, _ := s.yieldStatus(); active {
				writeJSONError(w, http.StatusConflict, ErrYieldCooldown)
				return
			}
		}
		if len(req.Text) > MaxClipboardBytes {
			writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("clipboard text exceeds %d bytes", MaxClipboardBytes))
			return
		}
		if err := s.backend.WriteClipboard(r.Context(), req.Text); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handlePeek(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.isPrivacyPaused() {
		writeJSONError(w, http.StatusForbidden, ErrPrivacyPaused)
		return
	}
	var req PeekRequest
	if err := decodeJSONBody(r.Body, 64<<10, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.ID == 0 {
		writeJSONError(w, http.StatusBadRequest, "window id is required")
		return
	}
	s.actionMu.Lock()
	img, win, method, err := s.backend.PeekWindow(r.Context(), req.ID)
	s.actionMu.Unlock()
	if err != nil {
		s.logf("desktop: peek 0x%x failed: %v", req.ID, err)
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	maxW := req.MaxWidth
	if maxW <= 0 {
		maxW = MaxScreenshotWidth
	}
	scaled, _ := ScaleImage(img, maxW)
	b64, mt, iw, ih, err := EncodeScreenshotBase64(scaled)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	win.Title = s.redact(win.Title)
	writeJSON(w, http.StatusOK, PeekResponse{
		Window:      win,
		ImageBase64: b64,
		MediaType:   mt,
		Width:       iw,
		Height:      ih,
		Method:      method,
	})
}

func (s *Server) handleComputer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req ComputerRequest
	if err := decodeJSONBody(r.Body, 2<<20, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Actions) == 0 {
		writeJSONError(w, http.StatusBadRequest, "actions must not be empty")
		return
	}
	// Fail-closed: callers must explicitly pass allowAct=true to execute mutating actions.
	allowAct := false
	if req.AllowAct != nil {
		allowAct = *req.AllowAct
	}

	s.actionMu.Lock()
	defer s.actionMu.Unlock()

	info, err := s.backend.Info(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	explicitScale := req.Scale > 0 && req.Scale <= 1.0
	scale := req.Scale
	if !explicitScale {
		scale = info.Scale
		if scale <= 0 {
			scale = 1.0
		}
	}

	hasAct := false
	for _, act := range req.Actions {
		if !IsLookAction(act.Name) {
			hasAct = true
			break
		}
	}
	batchCtx := r.Context()
	var batchCancel context.CancelFunc
	if hasAct {
		label := strings.TrimSpace(req.Label)
		if label == "" {
			label = summarizeBatchLabel(req.Actions)
		}
		batchCtx, batchCancel = context.WithCancel(r.Context())
		if !req.SkipYield {
			s.stateMu.Lock()
			s.activeCancel = batchCancel
			s.stateMu.Unlock()
		}
		s.setActing(true, label)
		defer func() {
			if !req.SkipYield {
				s.stateMu.Lock()
				s.activeCancel = nil
				s.stateMu.Unlock()
			}
			batchCancel()
			_ = s.backend.ReleaseAll(context.Background())
			s.setActing(false, "")
		}()
	}

	results := make([]ComputerResult, len(req.Actions))
	failed := false
	yielded := false
	batchStart := s.now()

	for i, act := range req.Actions {
		if failed {
			results[i] = ComputerResult{
				Name:  act.Name,
				OK:    false,
				Error: ErrEarlierFailed,
			}
			continue
		}
		if r.Context().Err() != nil {
			_ = s.backend.ReleaseAll(context.Background())
			results[i] = ComputerResult{
				Name:  act.Name,
				OK:    false,
				Error: "Not executed: request cancelled.",
			}
			failed = true
			continue
		}
		if !IsKnownComputerAction(act.Name) {
			results[i] = ComputerResult{
				Name:  act.Name,
				OK:    false,
				Error: fmt.Sprintf("unknown computer action %q", act.Name),
			}
			failed = true
			continue
		}

		isLook := IsLookAction(act.Name)
		if !isLook && !allowAct {
			results[i] = ComputerResult{
				Name:  act.Name,
				OK:    false,
				Error: ErrActDisallowed,
			}
			failed = true
			continue
		}

		// Privacy pause blocks screenshot, zoom, and all act members (design §8.5).
		if s.isPrivacyPaused() && (act.Name == "screenshot" || act.Name == "zoom" || !isLook) {
			results[i] = ComputerResult{
				Name:  act.Name,
				OK:    false,
				Error: ErrPrivacyPaused,
			}
			failed = true
			continue
		}

		// Yield check BEFORE each acting member (§8.2 & §8.5), unless interactive CLI requested skipYield.
		if !isLook && !req.SkipYield {
			if yActive, _, lastHuman := s.yieldStatus(); yActive {
				_ = s.backend.ReleaseAll(context.Background())
				yielded = true
				failed = true
				msg := ErrYieldCooldown
				if !lastHuman.Before(batchStart) {
					// Human input arrived during this batch: exact toolset abort text.
					msg = ErrYieldAbort
				}
				results[i] = ComputerResult{
					Name:  act.Name,
					OK:    false,
					Error: msg,
				}
				continue
			}
		}

		res := s.execComputerAction(batchCtx, act, info, scale, explicitScale, req.MaxWidth)
		// If human input arrived mid-action (cancelling batchCtx while r.Context() is still live)
		// on ANY member of an acting batch (including wait), report the exact §8.5 abort text.
		if hasAct && !req.SkipYield && r.Context().Err() == nil && batchCtx.Err() != nil {
			_ = s.backend.ReleaseAll(context.Background())
			yielded = true
			failed = true
			results[i] = ComputerResult{
				Name:  act.Name,
				OK:    false,
				Error: ErrYieldAbort,
			}
			continue
		}
		results[i] = res
		if !res.OK {
			failed = true
			if !isLook {
				_ = s.backend.ReleaseAll(context.Background())
			}
		}
	}

	writeJSON(w, http.StatusOK, ComputerResponse{
		Results: results,
		Scale:   scale,
		Yielded: yielded,
	})
}

type computerInput struct {
	Coordinate      []int   `json:"coordinate,omitempty"`
	StartCoordinate []int   `json:"start_coordinate,omitempty"`
	EndCoordinate   []int   `json:"end_coordinate,omitempty"`
	Region          []int   `json:"region,omitempty"`
	Text            string  `json:"text,omitempty"`
	Key             string  `json:"key,omitempty"`
	Modifiers       string  `json:"modifiers,omitempty"`
	Duration        float64 `json:"duration,omitempty"`
	ScrollDirection string  `json:"scroll_direction,omitempty"`
	Direction       string  `json:"direction,omitempty"`
	ScrollAmount    int     `json:"scroll_amount,omitempty"`
	Amount          int     `json:"amount,omitempty"`
}

func (s *Server) execComputerAction(ctx context.Context, act ComputerAction, info Info, scale float64, explicitScale bool, maxWidth int) ComputerResult {
	var in computerInput
	if len(act.Input) > 0 && string(act.Input) != "null" {
		if err := json.Unmarshal(act.Input, &in); err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: fmt.Sprintf("invalid input: %v", err)}
		}
	}

	mapPt := func(coord []int) (int, int, error) {
		if len(coord) != 2 {
			return 0, 0, errors.New("coordinate must be [x, y]")
		}
		nx, ny := MapCoord(coord[0], coord[1], scale, info.Width, info.Height)
		return nx, ny, nil
	}

	clickBtn := func(btn byte, count int) ComputerResult {
		if len(in.Coordinate) == 2 {
			nx, ny, err := mapPt(in.Coordinate)
			if err != nil {
				return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
			}
			if err := s.backend.MouseMove(ctx, nx, ny); err != nil {
				return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
			}
		}
		mods := strings.TrimSpace(in.Modifiers)
		if mods == "" {
			mods = strings.TrimSpace(in.Text)
		}
		// Optional modifier click (e.g. Shift+click).
		if mods != "" {
			return s.clickWithModifiers(ctx, act.Name, btn, count, mods)
		}
		for i := 0; i < count; i++ {
			if err := s.backend.MouseButton(ctx, btn, true); err != nil {
				return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
			}
			if err := s.backend.MouseButton(ctx, btn, false); err != nil {
				return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
			}
			if i+1 < count {
				time.Sleep(40 * time.Millisecond)
			}
		}
		return ComputerResult{Name: act.Name, OK: true, Text: "clicked"}
	}

	switch act.Name {
	case "screenshot":
		img, err := s.backend.Screenshot(ctx)
		if err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
		}
		var scaled image.Image
		var actualScale float64
		switch {
		case maxWidth > 0:
			scaled, actualScale = ScaleImage(img, maxWidth)
		case explicitScale:
			scaled, actualScale = ScaleImageToFactor(img, scale)
		default:
			scaled, actualScale = ScaleImage(img, MaxScreenshotWidth)
		}
		b64, mt, w, h, err := EncodeScreenshotBase64(scaled)
		if err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
		}
		return ComputerResult{
			Name:        act.Name,
			OK:          true,
			Text:        fmt.Sprintf("screenshot %dx%d", w, h),
			ImageBase64: b64,
			MediaType:   mt,
			Width:       w,
			Height:      h,
			Scale:       actualScale,
		}

	case "zoom":
		if len(in.Region) != 4 {
			return ComputerResult{Name: act.Name, OK: false, Error: "zoom requires region [x0, y0, x1, y1]"}
		}
		img, err := s.backend.Screenshot(ctx)
		if err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
		}
		x0, y0 := MapCropCoord(in.Region[0], in.Region[1], scale, info.Width, info.Height)
		x1, y1 := MapCropCoord(in.Region[2], in.Region[3], scale, info.Width, info.Height)
		crop, err := CropImage(img, x0, y0, x1, y1)
		if err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
		}
		zoomMaxW := MaxScreenshotWidth
		if maxWidth > 0 {
			zoomMaxW = maxWidth
		}
		scaled, _ := ScaleImage(crop, zoomMaxW)
		b64, mt, w, h, err := EncodeScreenshotBase64(scaled)
		if err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
		}
		return ComputerResult{
			Name:        act.Name,
			OK:          true,
			Text:        fmt.Sprintf("zoom %dx%d", w, h),
			ImageBase64: b64,
			MediaType:   mt,
			Width:       w,
			Height:      h,
		}

	case "cursor_position":
		x, y, err := s.backend.CursorPosition(ctx)
		if err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
		}
		sx := int(float64(x)*scale + 0.5)
		sy := int(float64(y)*scale + 0.5)
		pt := [2]int{sx, sy}
		return ComputerResult{
			Name:   act.Name,
			OK:     true,
			Text:   fmt.Sprintf("cursor at (%d, %d)", sx, sy),
			Cursor: &pt,
		}

	case "wait":
		dur := time.Duration(in.Duration * float64(time.Second))
		if dur <= 0 {
			dur = time.Second
		}
		if dur > MaxWaitDuration {
			dur = MaxWaitDuration
		}
		t := time.NewTimer(dur)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ComputerResult{Name: act.Name, OK: false, Error: "wait cancelled"}
		case <-t.C:
			return ComputerResult{Name: act.Name, OK: true, Text: fmt.Sprintf("waited %s", dur.Round(time.Millisecond))}
		}

	case "mouse_move":
		nx, ny, err := mapPt(in.Coordinate)
		if err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
		}
		if err := s.backend.MouseMove(ctx, nx, ny); err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
		}
		return ComputerResult{Name: act.Name, OK: true, Text: "moved pointer"}

	case "left_click":
		return clickBtn(1, 1)
	case "middle_click":
		return clickBtn(2, 1)
	case "right_click":
		return clickBtn(3, 1)
	case "double_click":
		return clickBtn(1, 2)
	case "triple_click":
		return clickBtn(1, 3)

	case "left_mouse_down":
		if len(in.Coordinate) == 2 {
			nx, ny, err := mapPt(in.Coordinate)
			if err != nil {
				return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
			}
			if err := s.backend.MouseMove(ctx, nx, ny); err != nil {
				return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
			}
		}
		if err := s.backend.MouseButton(ctx, 1, true); err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
		}
		return ComputerResult{Name: act.Name, OK: true, Text: "left mouse down"}

	case "left_mouse_up":
		if len(in.Coordinate) == 2 {
			nx, ny, err := mapPt(in.Coordinate)
			if err != nil {
				return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
			}
			if err := s.backend.MouseMove(ctx, nx, ny); err != nil {
				return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
			}
		}
		if err := s.backend.MouseButton(ctx, 1, false); err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
		}
		return ComputerResult{Name: act.Name, OK: true, Text: "left mouse up"}

	case "left_click_drag":
		endCoord := in.Coordinate
		if len(endCoord) != 2 {
			endCoord = in.EndCoordinate
		}
		ex, ey, err := mapPt(endCoord)
		if err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: "left_click_drag requires target coordinate [x, y]"}
		}
		if len(in.StartCoordinate) == 2 {
			sx, sy, err := mapPt(in.StartCoordinate)
			if err != nil {
				return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
			}
			if err := s.backend.MouseMove(ctx, sx, sy); err != nil {
				return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
			}
		}
		if err := s.backend.MouseButton(ctx, 1, true); err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
		}
		time.Sleep(25 * time.Millisecond)
		if err := s.backend.MouseMove(ctx, ex, ey); err != nil {
			_ = s.backend.MouseButton(ctx, 1, false)
			return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
		}
		time.Sleep(25 * time.Millisecond)
		if err := s.backend.MouseButton(ctx, 1, false); err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
		}
		return ComputerResult{Name: act.Name, OK: true, Text: "dragged"}

	case "scroll":
		if len(in.Coordinate) == 2 {
			nx, ny, err := mapPt(in.Coordinate)
			if err != nil {
				return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
			}
			if err := s.backend.MouseMove(ctx, nx, ny); err != nil {
				return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
			}
		}
		dir := strings.ToLower(strings.TrimSpace(in.ScrollDirection))
		if dir == "" {
			dir = strings.ToLower(strings.TrimSpace(in.Direction))
		}
		var btn byte
		switch dir {
		case "up":
			btn = 4
		case "down":
			btn = 5
		case "left":
			btn = 6
		case "right":
			btn = 7
		default:
			return ComputerResult{Name: act.Name, OK: false, Error: fmt.Sprintf("invalid scroll_direction %q (up|down|left|right)", dir)}
		}
		amount := in.ScrollAmount
		if amount == 0 {
			amount = in.Amount
		}
		if amount <= 0 {
			amount = 3
		}
		if amount > 50 {
			amount = 50
		}
		for i := 0; i < amount; i++ {
			if err := s.backend.MouseButton(ctx, btn, true); err != nil {
				return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
			}
			if err := s.backend.MouseButton(ctx, btn, false); err != nil {
				return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
			}
		}
		return ComputerResult{Name: act.Name, OK: true, Text: fmt.Sprintf("scrolled %s %d", dir, amount)}

	case "type":
		if err := s.backend.TypeText(ctx, in.Text); err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
		}
		return ComputerResult{Name: act.Name, OK: true, Text: "typed text"}

	case "key":
		combo := strings.TrimSpace(in.Text)
		if combo == "" {
			combo = strings.TrimSpace(in.Key)
		}
		if err := s.backend.KeyCombo(ctx, combo); err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
		}
		return ComputerResult{Name: act.Name, OK: true, Text: "pressed key"}

	case "hold_key":
		combo := strings.TrimSpace(in.Text)
		if combo == "" {
			combo = strings.TrimSpace(in.Key)
		}
		dur := time.Duration(in.Duration * float64(time.Second))
		if dur <= 0 {
			dur = 500 * time.Millisecond
		}
		if dur > MaxWaitDuration {
			dur = MaxWaitDuration
		}
		if err := s.backend.HoldKey(ctx, combo, dur); err != nil {
			return ComputerResult{Name: act.Name, OK: false, Error: err.Error()}
		}
		return ComputerResult{Name: act.Name, OK: true, Text: "held key"}
	}

	return ComputerResult{Name: act.Name, OK: false, Error: fmt.Sprintf("unhandled computer action %q", act.Name)}
}

func (s *Server) clickWithModifiers(ctx context.Context, name string, btn byte, count int, mods string) ComputerResult {
	// Press modifiers via HoldKey concurrently? Better: click normally if unknown, or wrap cleanly.
	if _, err := ParseKeyCombo(mods); err != nil {
		return ComputerResult{Name: name, OK: false, Error: err.Error()}
	}
	var clickErr error
	holdCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- s.backend.HoldKey(holdCtx, mods, 5*time.Second)
	}()
	time.Sleep(30 * time.Millisecond)
	for i := 0; i < count; i++ {
		if err := s.backend.MouseButton(ctx, btn, true); err != nil {
			clickErr = err
			break
		}
		if err := s.backend.MouseButton(ctx, btn, false); err != nil {
			clickErr = err
			break
		}
	}
	cancel()
	<-done
	if clickErr != nil {
		return ComputerResult{Name: name, OK: false, Error: clickErr.Error()}
	}
	return ComputerResult{Name: name, OK: true, Text: "clicked"}
}

func summarizeBatchLabel(actions []ComputerAction) string {
	for _, a := range actions {
		switch a.Name {
		case "left_click", "right_click", "middle_click", "double_click", "triple_click":
			return "clicking"
		case "type":
			return "typing"
		case "key", "hold_key":
			return "pressing keys"
		case "scroll":
			return "scrolling"
		case "left_click_drag":
			return "dragging"
		case "mouse_move":
			return "moving pointer"
		}
	}
	return "working"
}

func decodeJSONBody(body io.ReadCloser, maxBytes int64, dst any) error {
	if body == nil {
		return errors.New("request body is empty")
	}
	data, err := io.ReadAll(io.LimitReader(body, maxBytes+1))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return fmt.Errorf("request body exceeds %d bytes", maxBytes)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
