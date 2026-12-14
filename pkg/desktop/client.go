package desktop

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// Client calls a running desk agent over its Unix domain socket (or an HTTP test server).
type Client struct {
	SocketPath string
	BaseURL    string
	HTTPClient *http.Client
}

// NewClient returns a desk-agent Client wired to sockPath over HTTP/1.1 on a UDS.
func NewClient(sockPath string) *Client {
	p := strings.TrimSpace(sockPath)
	if p == "" {
		p = DefaultSocketPath
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", p)
		},
	}
	return &Client{
		SocketPath: p,
		BaseURL:    "http://desk.local",
		HTTPClient: &http.Client{Transport: tr},
	}
}

// SocketExists reports whether sockPath exists as a Unix domain socket.
func SocketExists(sockPath string) bool {
	p := strings.TrimSpace(sockPath)
	if p == "" {
		p = DefaultSocketPath
	}
	fi, err := os.Stat(p)
	return err == nil && fi.Mode()&os.ModeSocket != 0
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return NewClient(c.SocketPath).HTTPClient
}

func (c *Client) baseURL() string {
	if strings.TrimSpace(c.BaseURL) != "" {
		return strings.TrimRight(c.BaseURL, "/")
	}
	return "http://desk.local"
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody, respBody any) error {
	var body io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL()+path, body)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			return errors.New(e.Error)
		}
		return fmt.Errorf("desk agent %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	if respBody != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, respBody); err != nil {
			return fmt.Errorf("decode %s: %w", path, err)
		}
	}
	return nil
}

// Info calls GET /v1/info.
func (c *Client) Info(ctx context.Context) (Info, error) {
	var out Info
	err := c.doJSON(ctx, http.MethodGet, "/v1/info", nil, &out)
	return out, err
}

// Activity calls GET /v1/activity.
func (c *Client) Activity(ctx context.Context) (Activity, error) {
	var out Activity
	err := c.doJSON(ctx, http.MethodGet, "/v1/activity", nil, &out)
	return out, err
}

// Windows calls GET /v1/windows.
func (c *Client) Windows(ctx context.Context) ([]Window, error) {
	var out struct {
		Windows []Window `json:"windows"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v1/windows", nil, &out); err != nil {
		return nil, err
	}
	return out.Windows, nil
}

// WindowAction calls POST /v1/window.
func (c *Client) WindowAction(ctx context.Context, req WindowActionRequest) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/window", req, nil)
}

// Open calls POST /v1/open.
func (c *Client) Open(ctx context.Context, req OpenRequest) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/open", req, nil)
}

// ReadClipboard calls GET /v1/clipboard.
func (c *Client) ReadClipboard(ctx context.Context) (ClipboardPayload, error) {
	var out ClipboardPayload
	err := c.doJSON(ctx, http.MethodGet, "/v1/clipboard", nil, &out)
	return out, err
}

// WriteClipboard calls POST /v1/clipboard.
func (c *Client) WriteClipboard(ctx context.Context, text string) error {
	return c.SetClipboard(ctx, ClipboardPayload{Text: text})
}

// SetClipboard calls POST /v1/clipboard with full payload options (e.g. SkipYield).
func (c *Client) SetClipboard(ctx context.Context, payload ClipboardPayload) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/clipboard", payload, nil)
}

// Peek calls POST /v1/peek.
func (c *Client) Peek(ctx context.Context, req PeekRequest) (PeekResponse, error) {
	var out PeekResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/peek", req, &out)
	return out, err
}

// Computer calls POST /v1/computer.
func (c *Client) Computer(ctx context.Context, req ComputerRequest) (ComputerResponse, error) {
	var out ComputerResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/computer", req, &out)
	return out, err
}

// Exec calls POST /v1/exec and streams every NDJSON chunk to onChunk until exit.
// Closing ctx cancels the HTTP request and kills the remote process group.
func (c *Client) Exec(ctx context.Context, req ExecRequest, onChunk func(ExecChunk)) (exitCode int, err error) {
	b, err := json.Marshal(req)
	if err != nil {
		return 1, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL()+"/v1/exec", bytes.NewReader(b))
	if err != nil {
		return 1, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/x-ndjson")

	hc := c.httpClient()
	// Copy client without a short overall Timeout so long-running Coder tasks stream cleanly.
	streamClient := *hc
	streamClient.Timeout = 0
	resp, err := streamClient.Do(httpReq)
	if err != nil {
		return 1, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			return 1, errors.New(e.Error)
		}
		return 1, fmt.Errorf("desk agent exec: HTTP %d", resp.StatusCode)
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	gotExit := false
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var ch ExecChunk
		if err := json.Unmarshal(line, &ch); err != nil {
			continue
		}
		if onChunk != nil {
			onChunk(ch)
		}
		if ch.Exit != nil {
			exitCode = *ch.Exit
			gotExit = true
			if ch.Error != "" && err == nil {
				err = errors.New(ch.Error)
			}
		}
	}
	if serr := sc.Err(); serr != nil {
		return 1, serr
	}
	if !gotExit {
		if ctx.Err() != nil {
			return 1, ctx.Err()
		}
		return 1, errors.New("desk agent exec stream ended before exit status")
	}
	return exitCode, err
}

// WaitReady polls GET /v1/info until it succeeds or timeout elapses.
func (c *Client) WaitReady(ctx context.Context, timeout time.Duration) (Info, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		info, err := c.Info(ctx)
		if err == nil {
			return info, nil
		}
		lastErr = err
		if time.Now().After(deadline) || ctx.Err() != nil {
			return Info{}, lastErr
		}
		select {
		case <-ctx.Done():
			return Info{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
