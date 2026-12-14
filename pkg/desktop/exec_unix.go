//go:build unix

package desktop

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	loginEnvCacheTTL   = 60 * time.Second
	loginEnvTimeout    = 5 * time.Second
	maxExecTimeoutSec  = 3600
	defaultExecTimeout = 120 * time.Second
	execReadBufSize    = 8192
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
		parsed := parseNullEnv(out)
		if len(parsed) > 0 {
			base = parsed
		}
	}
	// Never let a user's ~/.bashrc TNCTL_PROFILE=me hijack a Coder or run_desktop exec.
	delete(base, "TNCTL_PROFILE")
	c.env = base
	c.fetchedAt = now()
	return copyStringMap(base)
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

// handleExec implements POST /v1/exec: streams NDJSON {out|err|exit} chunks, runs the child
// in its own process group, and kills the entire group on timeout or client disconnect.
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
	timeout := defaultExecTimeout
	if req.TimeoutSec > 0 {
		secs := min(req.TimeoutSec, maxExecTimeoutSec)
		timeout = time.Duration(secs) * time.Second
	}

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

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
		if xdgData := strings.TrimSpace(envMap["XDG_DATA_HOME"]); xdgData != "" {
			_ = os.Remove(filepath.Join(xdgData, "opencode", "auth.json"))
		}
	}

	cmd := exec.Command(req.Argv[0], req.Argv[1:]...)
	cmd.Env = mapToEnvSlice(envMap)
	if dir := strings.TrimSpace(req.Dir); dir != "" {
		cmd.Dir = dir
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("stdout pipe: %v", err))
		return
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("stderr pipe: %v", err))
		return
	}
	if err := cmd.Start(); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("start %s: %v", req.Argv[0], err))
		return
	}

	pgid := cmd.Process.Pid
	doneWait := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = syscall.Kill(-pgid, syscall.SIGTERM)
			t := time.NewTimer(2 * time.Second)
			defer t.Stop()
			select {
			case <-doneWait:
			case <-t.C:
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
		case <-doneWait:
		}
	}()

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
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

	streamPipe := func(rc io.ReadCloser, isErr bool) {
		br := bufio.NewReaderSize(rc, execReadBufSize)
		buf := make([]byte, execReadBufSize)
		for {
			n, rerr := br.Read(buf)
			if n > 0 {
				text := string(buf[:n])
				if isErr {
					sendChunk(ExecChunk{Err: text})
				} else {
					sendChunk(ExecChunk{Out: text})
				}
			}
			if rerr != nil {
				return
			}
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); streamPipe(stdoutPipe, false) }()
	go func() { defer wg.Done(); streamPipe(stderrPipe, true) }()
	wg.Wait()

	waitErr := cmd.Wait()
	close(doneWait)

	exitCode := 0
	var errMsg string
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = 1
			errMsg = waitErr.Error()
		}
		if ctx.Err() != nil && errMsg == "" {
			errMsg = ctx.Err().Error()
		}
	}
	sendChunk(ExecChunk{Exit: &exitCode, Error: errMsg})
}
