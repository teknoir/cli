//go:build unix

package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	loginEnvCacheTTL   = 60 * time.Second
	loginEnvTimeout    = 5 * time.Second
	maxExecTimeoutSec  = 3600
	defaultExecTimeout = 120 * time.Second
	execWaitDelay      = 2 * time.Second
)

type loginEnvCache struct {
	mu        sync.Mutex
	fetchedAt time.Time
	env       map[string]string
}

func (c *loginEnvCache) get(ctx context.Context, now func() time.Time) map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.env != nil && now().Sub(c.fetchedAt) < loginEnvCacheTTL {
		return copyStringMap(c.env)
	}
	base := envSliceToMap(os.Environ())
	lctx, cancel := context.WithTimeout(ctx, loginEnvTimeout)
	defer cancel()
	cmd := exec.CommandContext(lctx, "bash", "-lc", "env -0")
	cmd.Stdin = nil
	out, err := cmd.Output()
	if err == nil && len(out) > 0 {
		if parsed := parseNullEnv(out); len(parsed) > 0 {
			// Never let a user's ~/.bashrc TNCTL_PROFILE=me hijack a Coder or run_desktop exec.
			delete(parsed, "TNCTL_PROFILE")
			c.env = parsed
			c.fetchedAt = now()
			return copyStringMap(parsed)
		}
	}
	// Do not cache failed fetches so the next call retries cleanly.
	delete(base, "TNCTL_PROFILE")
	return base
}

func parseNullEnv(b []byte) map[string]string {
	m := make(map[string]string)
	for _, entry := range bytes.Split(b, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		k, v, ok := strings.Cut(string(entry), "=")
		if !ok || k == "" {
			continue
		}
		m[k] = v
	}
	return m
}

func envSliceToMap(slice []string) map[string]string {
	m := make(map[string]string, len(slice))
	for _, kv := range slice {
		k, v, ok := strings.Cut(kv, "=")
		if ok && k != "" {
			m[k] = v
		}
	}
	return m
}

func copyStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func mapToEnvSlice(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

// lookPathInEnv resolves an unqualified executable name against pathEnv (the merged login+task PATH)
// so tools installed in Homebrew or ~/.local/bin are found even when the desk agent's own PATH is minimal.
func lookPathInEnv(name, pathEnv string) string {
	if strings.ContainsRune(name, '/') || pathEnv == "" {
		return name
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		cand := filepath.Join(dir, name)
		fi, err := os.Stat(cand)
		if err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return cand
		}
	}
	return name
}

// utf8StreamWriter buffers incomplete trailing UTF-8 bytes (1..3 bytes) across Write boundaries
// so multi-byte characters are never split into U+FFFD between NDJSON chunks.
type utf8StreamWriter struct {
	mu      sync.Mutex
	pending []byte
	emit    func(string)
}

func (w *utf8StreamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	data := p
	if len(w.pending) > 0 {
		data = append(w.pending, p...)
		w.pending = nil
	}
	cut := len(data)
	// Walk back at most 3 bytes to check if the tail is an incomplete multi-byte UTF-8 sequence.
	for back := 1; back <= 3 && back <= len(data); back++ {
		tail := data[len(data)-back:]
		if utf8.RuneStart(tail[0]) {
			if !utf8.FullRune(tail) {
				cut = len(data) - back
			}
			break
		}
	}
	var out string
	if cut > 0 {
		out = string(data[:cut])
	}
	if cut < len(data) {
		w.pending = append([]byte(nil), data[cut:]...)
	}
	w.mu.Unlock()
	if out != "" {
		w.emit(out)
	}
	return len(p), nil
}

func (w *utf8StreamWriter) Flush() {
	w.mu.Lock()
	rem := w.pending
	w.pending = nil
	w.mu.Unlock()
	if len(rem) > 0 {
		w.emit(string(rem))
	}
}

// handleExec implements POST /v1/exec: streams NDJSON {out|err|exit} chunks, runs the child
// in its own process group, kills the entire group on timeout/disconnect/shutdown, and uses
// cmd.WaitDelay so a grandchild calling setsid while holding stdout/stderr never blocks Wait.
func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req ExecRequest
	if err := decodeJSONBody(r.Body, 1<<20, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Argv) == 0 || strings.TrimSpace(req.Argv[0]) == "" {
		writeJSONError(w, http.StatusBadRequest, "argv[0] is required")
		return
	}
	if req.RespectPrivacy && s.isPrivacyPaused() {
		writeJSONError(w, http.StatusForbidden, ErrPrivacyPaused)
		return
	}
	timeout := defaultExecTimeout
	if req.TimeoutSec > 0 {
		secs := min(req.TimeoutSec, maxExecTimeoutSec)
		timeout = time.Duration(secs) * time.Second
	}

	s.execMu.Lock()
	if s.execClosed {
		s.execMu.Unlock()
		writeJSONError(w, http.StatusServiceUnavailable, "desk agent is shutting down")
		return
	}
	s.execWG.Add(1)
	s.execMu.Unlock()
	defer s.execWG.Done()

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	stopServerWatch := context.AfterFunc(s.execCtx, cancel)
	defer stopServerWatch()

	var envMap map[string]string
	if req.LoginEnv {
		envMap = s.loginEnv.get(ctx, s.now)
	} else {
		envMap = envSliceToMap(os.Environ())
		delete(envMap, "TNCTL_PROFILE")
	}
	if s.display != "" && envMap["DISPLAY"] == "" {
		envMap["DISPLAY"] = s.display
	}
	if s.xauth != "" && envMap["XAUTHORITY"] == "" {
		envMap["XAUTHORITY"] = s.xauth
	}
	for k, v := range req.Env {
		if v == "" {
			delete(envMap, k)
		} else {
			envMap[k] = v
		}
	}

	// Spike S3 mitigation: OpenCode's XDG_DATA_HOME/opencode/auth.json overrides apiKey from
	// OPENCODE_CONFIG. Unlink it before spawning OpenCode so a stale/poisoned file cannot hijack it.
	if req.CleanOpenCodeAuth || filepath.Base(req.Argv[0]) == "opencode" {
		xdgData := strings.TrimSpace(envMap["XDG_DATA_HOME"])
		if xdgData == "" {
			home := strings.TrimSpace(envMap["HOME"])
			if home == "" {
				home, _ = os.UserHomeDir()
			}
			if home != "" {
				xdgData = filepath.Join(home, ".local", "share")
			}
		}
		if xdgData != "" {
			authPath := filepath.Join(xdgData, "opencode", "auth.json")
			if err := os.Remove(authPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("remove opencode auth.json: %v", err))
				return
			}
		}
	}

	bin := lookPathInEnv(req.Argv[0], envMap["PATH"])
	cmd := exec.Command(bin, req.Argv[1:]...)
	cmd.Env = mapToEnvSlice(envMap)
	if dir := strings.TrimSpace(req.Dir); dir != "" {
		cmd.Dir = dir
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = execWaitDelay

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	flusher, _ := w.(http.Flusher)

	var writeMu sync.Mutex
	sendChunk := func(ch ExecChunk) {
		writeMu.Lock()
		defer writeMu.Unlock()
		b, err := json.Marshal(ch)
		if err != nil {
			return
		}
		_, _ = w.Write(append(b, '\n'))
		if flusher != nil {
			flusher.Flush()
		}
	}

	outW := &utf8StreamWriter{emit: func(s string) { sendChunk(ExecChunk{Out: s}) }}
	errW := &utf8StreamWriter{emit: func(s string) { sendChunk(ExecChunk{Err: s}) }}
	cmd.Stdout = outW
	cmd.Stderr = errW

	// Hold writeMu across cmd.Start + WriteHeader/Flush so os/exec's background pipe-copy
	// goroutines cannot race with WriteHeader/Flush before the 200 header is committed.
	writeMu.Lock()
	if err := cmd.Start(); err != nil {
		writeMu.Unlock()
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("start %s: %v", req.Argv[0], err))
		return
	}
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}
	writeMu.Unlock()

	pgid := cmd.Process.Pid
	doneWait := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = syscall.Kill(-pgid, syscall.SIGTERM)
			t := time.NewTimer(execWaitDelay)
			defer t.Stop()
			select {
			case <-doneWait:
			case <-t.C:
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
		case <-doneWait:
		}
	}()

	waitErr := cmd.Wait()
	close(doneWait)
	outW.Flush()
	errW.Flush()

	exitCode := 0
	var errMsg string
	if waitErr != nil {
		var ee *exec.ExitError
		switch {
		case errors.As(waitErr, &ee):
			exitCode = ee.ExitCode()
		case errors.Is(waitErr, exec.ErrWaitDelay):
			// Process exited (or was killed), but a detached grandchild kept stdout/stderr open.
			if ctx.Err() != nil {
				exitCode = 124
				errMsg = ctx.Err().Error()
			} else if cmd.ProcessState != nil {
				exitCode = cmd.ProcessState.ExitCode()
			}
		default:
			exitCode = 1
			errMsg = waitErr.Error()
		}
	}
	if ctx.Err() != nil {
		if errMsg == "" {
			errMsg = ctx.Err().Error()
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || exitCode == 0 {
			exitCode = 124
		}
	}
	sendChunk(ExecChunk{Exit: &exitCode, Error: errMsg})
}
