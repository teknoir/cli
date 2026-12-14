package desktop

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// BrowserTab represents one Chromium page target from CDP GET /json/list.
type BrowserTab struct {
	ID                   string `json:"id"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	Type                 string `json:"type"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl,omitempty"`
}

// CDPClient talks to Chromium's loopback DevTools port discovered from DevToolsActivePort.
type CDPClient struct {
	Port       int
	HTTPClient *http.Client
}

// DiscoverCDP reads <profileDir>/DevToolsActivePort (default ~/.config/chromium-desktop/DevToolsActivePort)
// and returns a loopback CDPClient.
func DiscoverCDP(profileDir string) (*CDPClient, error) {
	dir := strings.TrimSpace(profileDir)
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("locate home directory: %w", err)
		}
		dir = filepath.Join(home, ".config", "chromium-desktop")
	}
	portFile := filepath.Join(dir, "DevToolsActivePort")
	raw, err := os.ReadFile(portFile)
	if err != nil {
		return nil, fmt.Errorf("chromium CDP is not active (%s: %w)", portFile, err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 0 {
		return nil, fmt.Errorf("empty DevToolsActivePort file %s", portFile)
	}
	port, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid CDP port %q in %s", lines[0], portFile)
	}
	return &CDPClient{
		Port:       port,
		HTTPClient: &http.Client{Timeout: 10 * time.Second},
	}, nil
}

func (c *CDPClient) baseURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d", c.Port)
}

func (c *CDPClient) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 10 * time.Second}
}

// Tabs lists open page tabs via GET http://127.0.0.1:<port>/json/list.
func (c *CDPClient) Tabs(ctx context.Context) ([]BrowserTab, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL()+"/json/list", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("cdp list tabs: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cdp list tabs: HTTP %d", resp.StatusCode)
	}
	var all []BrowserTab
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&all); err != nil {
		return nil, err
	}
	out := make([]BrowserTab, 0, len(all))
	for _, t := range all {
		if t.Type == "" || t.Type == "page" {
			out = append(out, t)
		}
	}
	return out, nil
}

// OpenTab opens a new Chromium tab at targetURL via PUT /json/new?<url>.
func (c *CDPClient) OpenTab(ctx context.Context, targetURL string) (BrowserTab, error) {
	uStr := strings.TrimSpace(targetURL)
	if uStr == "" {
		return BrowserTab{}, errors.New("url is required")
	}
	parsed, err := url.Parse(uStr)
	if err != nil {
		return BrowserTab{}, fmt.Errorf("invalid url: %w", err)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https", "about":
	default:
		return BrowserTab{}, fmt.Errorf("unsupported browser URL scheme %q", parsed.Scheme)
	}
	endpoint := c.baseURL() + "/json/new?" + strings.ReplaceAll(url.QueryEscape(uStr), "+", "%20")
	// Chromium M111+ prefers PUT /json/new; fall back to GET for older endpoints.
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, nil)
	if err != nil {
		return BrowserTab{}, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return BrowserTab{}, fmt.Errorf("cdp open tab: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusMethodNotAllowed {
		_ = resp.Body.Close()
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return BrowserTab{}, err
		}
		resp, err = c.httpClient().Do(req)
		if err != nil {
			return BrowserTab{}, fmt.Errorf("cdp open tab: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()
	}
	if resp.StatusCode >= 400 {
		return BrowserTab{}, fmt.Errorf("cdp open tab: HTTP %d", resp.StatusCode)
	}
	var tab BrowserTab
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tab); err != nil {
		return BrowserTab{}, err
	}
	return tab, nil
}

// Eval evaluates a JavaScript expression in the specified tab (or the first open page tab when tabID is empty).
func (c *CDPClient) Eval(ctx context.Context, tabID, expression string) (any, error) {
	tab, err := c.resolveTab(ctx, tabID)
	if err != nil {
		return nil, err
	}
	if tab.WebSocketDebuggerURL == "" {
		return nil, fmt.Errorf("tab %s has no WebSocket debugger URL", tab.ID)
	}
	res, err := cdpEvalOverWS(ctx, tab.WebSocketDebuggerURL, expression)
	if err != nil {
		return nil, err
	}
	return res, nil
}

// PageText returns document.body.innerText for the specified tab (or first page tab).
func (c *CDPClient) PageText(ctx context.Context, tabID string) (string, error) {
	v, err := c.Eval(ctx, tabID, `(document.body ? document.body.innerText : "")`)
	if err != nil {
		return "", err
	}
	if s, ok := v.(string); ok {
		return s, nil
	}
	b, _ := json.Marshal(v)
	return string(b), nil
}

func (c *CDPClient) resolveTab(ctx context.Context, tabID string) (BrowserTab, error) {
	tabs, err := c.Tabs(ctx)
	if err != nil {
		return BrowserTab{}, err
	}
	if len(tabs) == 0 {
		return BrowserTab{}, errors.New("no open Chromium tabs found")
	}
	id := strings.TrimSpace(tabID)
	if id == "" {
		return tabs[0], nil
	}
	for _, t := range tabs {
		if t.ID == id || strings.HasPrefix(t.ID, id) {
			return t, nil
		}
	}
	return BrowserTab{}, fmt.Errorf("tab %q not found", id)
}

// cdpEvalOverWS runs a single Runtime.evaluate RPC over a loopback RFC 6455 WebSocket
// without adding an external WebSocket dependency. Never sends an Origin header.
func cdpEvalOverWS(ctx context.Context, wsURL, expression string) (any, error) {
	u, err := url.Parse(wsURL)
	if err != nil {
		return nil, fmt.Errorf("invalid ws url: %w", err)
	}
	if u.Scheme != "ws" {
		return nil, fmt.Errorf("unsupported ws scheme %q", u.Scheme)
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		if !strings.EqualFold(host, "localhost") {
			return nil, fmt.Errorf("refusing non-loopback CDP websocket host %q", host)
		}
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return nil, fmt.Errorf("cdp ws dial: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	}

	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	secKey := base64.StdEncoding.EncodeToString(nonce[:])
	reqPath := u.RequestURI()
	if reqPath == "" {
		reqPath = "/"
	}
	handshake := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		reqPath, u.Host, secKey,
	)
	if _, err := io.WriteString(conn, handshake); err != nil {
		return nil, fmt.Errorf("cdp ws handshake write: %w", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		return nil, fmt.Errorf("cdp ws handshake read: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, fmt.Errorf("cdp ws handshake failed: HTTP %d", resp.StatusCode)
	}
	wantAccept := wsAcceptKey(secKey)
	if got := strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")); got != wantAccept {
		return nil, errors.New("cdp ws invalid Sec-WebSocket-Accept")
	}

	payload, err := json.Marshal(map[string]any{
		"id":     1,
		"method": "Runtime.evaluate",
		"params": map[string]any{
			"expression":    expression,
			"returnByValue": true,
			"awaitPromise":  true,
		},
	})
	if err != nil {
		return nil, err
	}
	if err := wsWriteText(conn, payload); err != nil {
		return nil, fmt.Errorf("cdp ws send: %w", err)
	}

	for {
		op, msg, err := wsReadMessage(br, conn)
		if err != nil {
			return nil, fmt.Errorf("cdp ws read: %w", err)
		}
		if op == 8 { // Close
			return nil, errors.New("cdp websocket closed before reply")
		}
		if op != 1 {
			continue
		}
		var reply struct {
			ID     int `json:"id"`
			Result struct {
				Result struct {
					Type        string `json:"type"`
					Value       any    `json:"value"`
					Description string `json:"description"`
				} `json:"result"`
				ExceptionDetails *struct {
					Text      string `json:"text"`
					Exception *struct {
						Description string `json:"description"`
					} `json:"exception"`
				} `json:"exceptionDetails"`
			} `json:"result"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(msg, &reply); err != nil || reply.ID != 1 {
			continue
		}
		if reply.Error != nil {
			return nil, errors.New(reply.Error.Message)
		}
		if reply.Result.ExceptionDetails != nil {
			if reply.Result.ExceptionDetails.Exception != nil && reply.Result.ExceptionDetails.Exception.Description != "" {
				return nil, errors.New(reply.Result.ExceptionDetails.Exception.Description)
			}
			return nil, errors.New(reply.Result.ExceptionDetails.Text)
		}
		if reply.Result.Result.Value != nil || reply.Result.Result.Type == "undefined" {
			return reply.Result.Result.Value, nil
		}
		return reply.Result.Result.Description, nil
	}
}

func wsAcceptKey(secKey string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, secKey+"258EAFA5-E914-47DA-95CA-C5AB0DC85B11")
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func wsWriteText(w io.Writer, data []byte) error {
	return wsWriteFrame(w, 1, data)
}

func wsWriteControl(w io.Writer, opcode byte, data []byte) error {
	if len(data) > 125 {
		data = data[:125]
	}
	return wsWriteFrame(w, opcode, data)
}

func wsWriteFrame(w io.Writer, opcode byte, data []byte) error {
	var maskKey [4]byte
	if _, err := rand.Read(maskKey[:]); err != nil {
		return err
	}
	var hdr []byte
	hdr = append(hdr, 0x80|(opcode&0x0f))
	n := len(data)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 65535:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(n))
		hdr = append(hdr, 0x80|127)
		hdr = append(hdr, b[:]...)
	}
	hdr = append(hdr, maskKey[:]...)
	masked := make([]byte, n)
	for i := 0; i < n; i++ {
		masked[i] = data[i] ^ maskKey[i%4]
	}
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	_, err := w.Write(masked)
	return err
}

func wsReadMessage(r *bufio.Reader, w io.Writer) (byte, []byte, error) {
	const maxFrame = 8 << 20
	var out []byte
	var firstOp byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return 0, nil, err
		}
		fin := (h[0] & 0x80) != 0
		op := h[0] & 0x0f
		masked := (h[1] & 0x80) != 0
		length := uint64(h[1] & 0x7f)
		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(r, ext[:]); err != nil {
				return 0, nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(r, ext[:]); err != nil {
				return 0, nil, err
			}
			length = binary.BigEndian.Uint64(ext[:])
		}
		if length > maxFrame || uint64(len(out))+length > maxFrame {
			return 0, nil, errors.New("cdp websocket frame exceeds limit")
		}
		var maskKey [4]byte
		if masked {
			if _, err := io.ReadFull(r, maskKey[:]); err != nil {
				return 0, nil, err
			}
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i%4]
			}
		}
		// RFC 6455 §5.4: control frames may arrive mid-fragmented message without disrupting it.
		if op == 9 { // Ping -> reply Pong and continue assembling.
			if w != nil {
				_ = wsWriteControl(w, 10, payload)
			}
			continue
		}
		if op == 10 { // Pong -> ignore and continue assembling.
			continue
		}
		if op >= 8 {
			return op, payload, nil
		}
		if op != 0 {
			firstOp = op
		}
		out = append(out, payload...)
		if fin {
			return firstOp, out, nil
		}
	}
}
