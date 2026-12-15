// Package relay implements the council container's loopback HTTP relay (127.0.0.1:8091).
//
// It gives the desktop container (the person's terminals and the Coder) scoped access to the
// platform bot API and host agent without ever exposing the raw bot key or per-turn claim IDs.
// Only paths in the explicit allowlist are forwarded; everything else returns 404.
package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/teknoir/cli/pkg/council/internal/botapi"
	"github.com/teknoir/cli/pkg/hostagent"
	"golang.org/x/net/netutil"
)

const (
	// MaxModelBodyBytes caps POST /v1/model/v1/... request bodies (matches Backstage 20 MiB cap).
	MaxModelBodyBytes = 20 << 20
	// MaxFleetBodyBytes caps /v1/fleet/** request bodies.
	MaxFleetBodyBytes = 8 << 20
	// MaxControlBodyBytes caps /v1/host/run, /v1/council/device/check, and approval result bodies.
	MaxControlBodyBytes = 256 << 10
	// MaxIntentLen caps the forwarded x-teknoir-intent header length.
	MaxIntentLen = 1000
	// MaxConcurrentConns bounds simultaneous loopback connections so a desktop process
	// cannot exhaust the council process's file descriptors or goroutines.
	MaxConcurrentConns = 64
	// BodyReadTimeout bounds how long a caller may take to send a request body.
	BodyReadTimeout = 30 * time.Second
)

var approvalIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// ErrNonLoopback is returned when a relay listen address is not a loopback address.
var ErrNonLoopback = errors.New("relay: listen address must be loopback (127.0.0.1, ::1, or localhost)")

// Config configures a loopback relay server.
type Config struct {
	// APIBase is the platform bot API base ($TEKNOIRBOT_API): https, or loopback http in tests.
	APIBase string
	// KeyFile is the path to the bot key ($TNCTL_BOT_KEY_FILE), read on every request.
	KeyFile string
	// HostAgentURL is the bot VM host agent base URL; empty uses $TEKNOIR_HOST_AGENT or DefaultURL.
	HostAgentURL string
	// Tokens holds live task tokens. If nil, a default TokenStore is created.
	Tokens *TokenStore
	// DesktopRateLimit caps unauthenticated (desktop) requests per minute; 0 uses DefaultDesktopRateLimit (60).
	DesktopRateLimit int
	// HTTPClient sends non-streaming upstream requests; nil uses a client that never follows redirects.
	HTTPClient *http.Client
	// StreamClient sends streaming model requests (no overall timeout); nil uses a redirect-blocking client.
	StreamClient *http.Client
	// Now overrides the clock for tests.
	Now func() time.Time
	// Logf logs one sanitized summary line per request (method, route class, member, status). Never bodies or tokens.
	Logf func(format string, args ...any)
}

// Server serves the loopback relay over HTTP/1.1.
type Server struct {
	apiBase      string
	keyFile      string
	hostAgentURL string
	tokens       *TokenStore
	desktopRate  *rateWindow
	client       *http.Client
	streamClient *http.Client
	now          func() time.Time
	logf         func(format string, args ...any)
	httpServer   *http.Server
}

// New validates cfg and builds a relay Server.
func New(cfg Config) (*Server, error) {
	apiBase := botapi.TrimBase(cfg.APIBase)
	if apiBase == "" || !botapi.Allowed(apiBase) {
		return nil, fmt.Errorf("relay: %w", botapi.ErrInsecure)
	}
	keyFile := strings.TrimSpace(cfg.KeyFile)
	if keyFile == "" {
		return nil, errors.New("relay: KeyFile is required")
	}
	hostURL := strings.TrimRight(strings.TrimSpace(cfg.HostAgentURL), "/")
	if hostURL == "" {
		hostURL = (hostagent.Client{}).Base()
	}
	tokens := cfg.Tokens
	if tokens == nil {
		tokens = NewTokenStore(MaxLiveTokens, cfg.Now)
	}
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{
			Timeout:       60 * time.Second,
			CheckRedirect: hostagent.NoRedirect,
		}
	} else {
		cp := *hc
		cp.CheckRedirect = hostagent.NoRedirect
		hc = &cp
	}
	sc := cfg.StreamClient
	if sc == nil {
		sc = &http.Client{
			// No overall timeout: streaming model responses and host runs can span several minutes;
			// request context cancellation ends them cleanly.
			CheckRedirect: hostagent.NoRedirect,
		}
	} else {
		cp := *sc
		cp.CheckRedirect = hostagent.NoRedirect
		sc = &cp
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	s := &Server{
		apiBase:      apiBase,
		keyFile:      keyFile,
		hostAgentURL: hostURL,
		tokens:       tokens,
		desktopRate:  newRateWindow(cfg.DesktopRateLimit, time.Minute, nowFn),
		client:       hc,
		streamClient: sc,
		now:          nowFn,
		logf:         logf,
	}
	s.httpServer = &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return s, nil
}

// Tokens returns the server's TokenStore for issuing and revoking task tokens.
func (s *Server) Tokens() *TokenStore { return s.tokens }

// ListenLoopback validates that addr targets a loopback host, binds a TCP listener,
// and verifies that the actually bound address is loopback (guarding against a custom
// /etc/hosts entry for localhost).
func ListenLoopback(addr string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return nil, fmt.Errorf("%w (%q): %v", ErrNonLoopback, addr, err)
	}
	if !isLoopbackHost(host) {
		return nil, fmt.Errorf("%w: got host %q", ErrNonLoopback, host)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	if ta, ok := ln.Addr().(*net.TCPAddr); !ok || ta.IP == nil || !ta.IP.IsLoopback() {
		_ = ln.Close()
		return nil, fmt.Errorf("%w: bound non-loopback address %s", ErrNonLoopback, ln.Addr())
	}
	return ln, nil
}

func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Serve serves requests on ln (bounded to MaxConcurrentConns) until Shutdown or Close is called.
func (s *Server) Serve(ln net.Listener) error {
	err := s.httpServer.Serve(netutil.LimitListener(ln, MaxConcurrentConns))
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown revokes all task tokens and gracefully stops the HTTP server.
func (s *Server) Shutdown(ctx context.Context) error {
	s.tokens.RevokeAll()
	return s.httpServer.Shutdown(ctx)
}

// ServeHTTP enforces the Host allowlist, route allowlist, task token rules, header hygiene, and rate limit.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !isAllowedLoopbackHost(r.Host) {
		s.writeJSONError(w, http.StatusForbidden, "invalid_host", "Host header is not allowed for the desktop relay.")
		s.logf("relay: %s invalid_host member=- status=%d", r.Method, http.StatusForbidden)
		return
	}
	routeClass, upstreamPath, needToken, ok := matchRoute(r.Method, r.URL, r.RequestURI)
	if !ok {
		s.writeJSONError(w, http.StatusNotFound, "not_found", "Not available through the desktop relay.")
		s.logf("relay: %s denied member=- status=%d", r.Method, http.StatusNotFound)
		return
	}

	grant, revoked, hasToken, badToken := s.authenticate(r)
	if badToken || (needToken && !hasToken) {
		s.writeJSONError(w, http.StatusUnauthorized, "unauthorized", "A valid council task token is required.")
		s.logf("relay: %s %s member=- status=%d", r.Method, routeClass, http.StatusUnauthorized)
		return
	}

	member := "desktop"
	if hasToken {
		member = grant.Member
	} else {
		// Unauthenticated (user terminal) requests share a 60/min bucket so runaway scripts
		// cannot exhaust the hub's 120/min bot limit.
		if allowed, retryAfter := s.desktopRate.Allow(); !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())))
			s.writeJSONError(w, http.StatusTooManyRequests, "rate_limited", "Too many requests through the desktop relay; try again shortly.")
			s.logf("relay: %s %s member=%s status=%d", r.Method, routeClass, member, http.StatusTooManyRequests)
			return
		}
	}

	var status int
	switch routeClass {
	case "model":
		status = s.proxyModel(w, r, upstreamPath, grant, revoked)
	case "host_run":
		status = s.proxyHostRun(w, r, grant, revoked)
	case "device_check":
		status = s.proxyDeviceCheck(w, r, grant, revoked)
	default:
		status = s.proxyBotAPI(w, r, routeClass, upstreamPath, grant, hasToken, revoked)
	}
	s.logf("relay: %s %s member=%s status=%d", r.Method, routeClass, member, status)
}

// authenticate extracts an optional task token from X-Api-Key or Authorization: Bearer.
// If a credential header is present but invalid/expired, badToken=true (never silently downgraded).
func (s *Server) authenticate(r *http.Request) (grant TaskGrant, revoked <-chan struct{}, hasToken bool, badToken bool) {
	if len(r.Header.Values("X-Api-Key")) > 1 || len(r.Header.Values("Authorization")) > 1 {
		return TaskGrant{}, nil, false, true
	}
	apiKey := strings.TrimSpace(r.Header.Get("X-Api-Key"))
	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))

	var presented string
	switch {
	case apiKey != "" && authHdr != "":
		// If both headers are sent, they must agree (no smuggling two credentials).
		bearer, ok := parseBearer(authHdr)
		if !ok || bearer != apiKey {
			return TaskGrant{}, nil, false, true
		}
		presented = apiKey
	case apiKey != "":
		presented = apiKey
	case authHdr != "":
		bearer, ok := parseBearer(authHdr)
		if !ok {
			return TaskGrant{}, nil, false, true
		}
		presented = bearer
	default:
		return TaskGrant{}, nil, false, false
	}

	g, rev, ok := s.validateWithCancel(presented)
	if !ok {
		return TaskGrant{}, nil, false, true
	}
	return g, rev, true, false
}

// bindTokenContext returns a child context bound to both grant.Deadline (relative to the server's
// clock) and token revocation.
func (s *Server) bindTokenContext(parent context.Context, deadline time.Time, revoked <-chan struct{}) (context.Context, context.CancelFunc) {
	ttl := deadline.Sub(s.now())
	if ttl < 0 {
		ttl = 0
	}
	ctx, cancel := context.WithTimeout(parent, ttl)
	if revoked == nil {
		return ctx, cancel
	}
	go func() {
		select {
		case <-revoked:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

func parseBearer(v string) (string, bool) {
	if len(v) < len("Bearer ")+1 || !strings.EqualFold(v[:len("Bearer ")], "Bearer ") {
		return "", false
	}
	tok := strings.TrimSpace(v[len("Bearer "):])
	return tok, tok != ""
}

// matchRoute validates the raw path against traversal/smuggling and maps it to an allowlisted upstream route.
func matchRoute(method string, u *url.URL, requestURI string) (routeClass, upstreamPath string, needToken, ok bool) {
	if u == nil {
		return "", "", false, false
	}
	raw := u.EscapedPath()
	if hasUnsafePath(raw) || hasUnsafePath(u.Path) {
		return "", "", false, false
	}
	if u.RawPath != "" && hasUnsafePath(u.RawPath) {
		return "", "", false, false
	}
	if requestURI != "" {
		uriPath, _, _ := strings.Cut(requestURI, "?")
		if strings.HasPrefix(uriPath, "/") && hasUnsafePath(uriPath) {
			return "", "", false, false
		}
	}

	switch {
	case raw == "/v1/whoami":
		if method != http.MethodGet {
			return "", "", false, false
		}
		return "whoami", "/whoami", false, true

	case strings.HasPrefix(raw, "/v1/fleet/"):
		rest := strings.TrimPrefix(raw, "/v1/fleet/")
		if rest == "" || !allowedFleetMethod(method) {
			return "", "", false, false
		}
		return "fleet", "/fleet/" + rest, false, true

	case strings.HasPrefix(raw, "/v1/council/approvals/"):
		rest := strings.TrimPrefix(raw, "/v1/council/approvals/")
		if method == http.MethodGet && approvalIDPattern.MatchString(rest) {
			return "approval", "/council/approvals/" + rest, false, true
		}
		if method == http.MethodPost && strings.HasSuffix(rest, "/result") {
			id := strings.TrimSuffix(rest, "/result")
			if approvalIDPattern.MatchString(id) {
				return "approval_result", "/council/approvals/" + id + "/result", true, true
			}
		}
		return "", "", false, false

	case raw == "/v1/model/v1/messages":
		if method != http.MethodPost {
			return "", "", false, false
		}
		return "model", "/model/v1/messages", true, true

	case raw == "/v1/model/v1/messages/count_tokens":
		if method != http.MethodPost {
			return "", "", false, false
		}
		return "model", "/model/v1/messages/count_tokens", true, true

	case raw == "/v1/host/run":
		if method != http.MethodPost {
			return "", "", false, false
		}
		return "host_run", "/v1/run", true, true

	case raw == "/v1/council/device/check":
		if method != http.MethodPost {
			return "", "", false, false
		}
		return "device_check", "/council/device/check", true, true
	}

	return "", "", false, false
}

func allowedFleetMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// hasUnsafePath rejects path traversal, encoded slashes/dots, backslashes, double slashes, and control bytes.
func hasUnsafePath(p string) bool {
	if p == "" || p[0] != '/' {
		return true
	}
	lower := strings.ToLower(p)
	if strings.Contains(lower, "%2e") ||
		strings.Contains(lower, "%2f") ||
		strings.Contains(lower, "%5c") ||
		strings.Contains(lower, "%00") ||
		strings.Contains(p, "\\") ||
		strings.Contains(p, "//") {
		return true
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	for _, seg := range strings.Split(p[1:], "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func (s *Server) proxyBotAPI(w http.ResponseWriter, r *http.Request, routeClass, upstreamPath string, grant TaskGrant, hasToken bool, revoked <-chan struct{}) int {
	key, err := botapi.Key(s.keyFile)
	if err != nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "bot_key_unavailable", "The council bot key is unavailable.")
		return http.StatusServiceUnavailable
	}

	var body io.Reader
	if r.Body != nil && r.Method != http.MethodGet && r.Method != http.MethodHead {
		maxBytes := int64(MaxFleetBodyBytes)
		if routeClass == "approval_result" {
			maxBytes = MaxControlBodyBytes
		}
		data, status, ok := s.readLimited(w, r.Body, maxBytes)
		if !ok {
			return status
		}
		if len(data) > 0 {
			body = bytes.NewReader(data)
		}
	}

	target := s.apiBase + upstreamPath
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	ctx := r.Context()
	var cancel context.CancelFunc
	if hasToken {
		ctx, cancel = s.bindTokenContext(ctx, grant.Deadline, revoked)
		defer cancel()
	}
	upReq, err := http.NewRequestWithContext(ctx, r.Method, target, body)
	if err != nil {
		s.writeJSONError(w, http.StatusBadGateway, "upstream_error", "Failed to build upstream request.")
		return http.StatusBadGateway
	}

	// Explicit outbound header allowlist: never copy Authorization, X-Api-Key, Cookie,
	// identity headers, or spoofed x-teknoir-turn/claim/member/role headers.
	upReq.Header.Set("Authorization", "Bearer "+key)
	copyAllowedHeader(upReq.Header, r.Header, "Content-Type")
	copyAllowedHeader(upReq.Header, r.Header, "Accept")
	copyAllowedHeader(upReq.Header, r.Header, "User-Agent")
	if routeClass == "fleet" {
		copyAllowedHeader(upReq.Header, r.Header, "X-Teknoir-Device-Grant")
	}
	if intent := sanitizeIntent(r.Header.Get("X-Teknoir-Intent")); intent != "" {
		upReq.Header.Set("X-Teknoir-Intent", intent)
	}
	if hasToken {
		upReq.Header.Set("X-Teknoir-Member", grant.Member)
		upReq.Header.Set("X-Teknoir-Turn", grant.Turn)
		upReq.Header.Set("X-Teknoir-Claim", grant.Claim)
	} else {
		upReq.Header.Set("X-Teknoir-Member", "desktop")
	}

	wantStream := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream")
	hc := s.client
	if wantStream {
		hc = s.streamClient
	}
	resp, err := hc.Do(upReq)
	if err != nil {
		s.writeJSONError(w, http.StatusBadGateway, "upstream_unreachable", "Could not reach the platform API.")
		return http.StatusBadGateway
	}
	defer func() { _ = resp.Body.Close() }()
	isSSE := wantStream || strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
	return writeUpstreamResponse(w, resp, isSSE)
}

func (s *Server) proxyModel(w http.ResponseWriter, r *http.Request, upstreamPath string, grant TaskGrant, revoked <-chan struct{}) int {
	key, err := botapi.Key(s.keyFile)
	if err != nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "bot_key_unavailable", "The council bot key is unavailable.")
		return http.StatusServiceUnavailable
	}
	data, status, ok := s.readLimited(w, r.Body, MaxModelBodyBytes)
	if !ok {
		return status
	}

	// Bind request lifetime to caller context, task token deadline, and immediate revocation.
	ctx, cancel := s.bindTokenContext(r.Context(), grant.Deadline, revoked)
	defer cancel()

	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, s.apiBase+upstreamPath, bytes.NewReader(data))
	if err != nil {
		s.writeJSONError(w, http.StatusBadGateway, "upstream_error", "Failed to build model request.")
		return http.StatusBadGateway
	}

	// Model proxy uses X-Api-Key with the bot key and labels metering with the token's turn and role.
	upReq.Header.Set("X-Api-Key", key)
	copyAllowedHeader(upReq.Header, r.Header, "Content-Type")
	if upReq.Header.Get("Content-Type") == "" {
		upReq.Header.Set("Content-Type", "application/json")
	}
	copyAllowedHeader(upReq.Header, r.Header, "Accept")
	copyAllowedHeader(upReq.Header, r.Header, "Anthropic-Version")
	copyAllowedHeader(upReq.Header, r.Header, "Anthropic-Beta")
	copyAllowedHeader(upReq.Header, r.Header, "User-Agent")
	upReq.Header.Set("X-Teknoir-Turn", grant.Turn)
	upReq.Header.Set("X-Teknoir-Role", grant.Member)
	upReq.Header.Set("X-Teknoir-Member", grant.Member)

	resp, err := s.streamClient.Do(upReq)
	if err != nil {
		s.writeJSONError(w, http.StatusBadGateway, "upstream_unreachable", "Could not reach the model proxy.")
		return http.StatusBadGateway
	}
	defer func() { _ = resp.Body.Close() }()
	return writeUpstreamResponse(w, resp, true)
}

func (s *Server) proxyHostRun(w http.ResponseWriter, r *http.Request, grant TaskGrant, revoked <-chan struct{}) int {
	key, err := botapi.Key(s.keyFile)
	if err != nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "bot_key_unavailable", "The council bot key is unavailable.")
		return http.StatusServiceUnavailable
	}
	data, status, ok := s.readLimited(w, r.Body, MaxControlBodyBytes)
	if !ok {
		return status
	}

	var req hostagent.RunRequest
	if err := json.Unmarshal(data, &req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "bad_request", "Invalid host run request body.")
		return http.StatusBadRequest
	}
	// Always bind turn, claim, and member from the task token; ignore whatever the caller supplied.
	req.Turn = grant.Turn
	req.Claim = grant.Claim
	req.Member = grant.Member

	encoded, err := json.Marshal(req)
	if err != nil {
		s.writeJSONError(w, http.StatusInternalServerError, "encode_error", "Failed to encode host run request.")
		return http.StatusInternalServerError
	}

	ctx, cancel := s.bindTokenContext(r.Context(), grant.Deadline, revoked)
	defer cancel()
	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, s.hostAgentURL+"/v1/run", bytes.NewReader(encoded))
	if err != nil {
		s.writeJSONError(w, http.StatusBadGateway, "upstream_error", "Failed to build host run request.")
		return http.StatusBadGateway
	}
	upReq.Header.Set("Authorization", "Bearer "+key)
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("Accept", "application/json")

	resp, err := s.streamClient.Do(upReq)
	if err != nil {
		s.writeJSONError(w, http.StatusBadGateway, "host_agent_unreachable", hostagent.MsgNotReady)
		return http.StatusBadGateway
	}
	defer func() { _ = resp.Body.Close() }()
	return writeUpstreamResponse(w, resp, false)
}

func (s *Server) proxyDeviceCheck(w http.ResponseWriter, r *http.Request, grant TaskGrant, revoked <-chan struct{}) int {
	key, err := botapi.Key(s.keyFile)
	if err != nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "bot_key_unavailable", "The council bot key is unavailable.")
		return http.StatusServiceUnavailable
	}
	data, status, ok := s.readLimited(w, r.Body, MaxControlBodyBytes)
	if !ok {
		return status
	}

	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil || payload == nil {
		s.writeJSONError(w, http.StatusBadRequest, "bad_request", "Invalid device check request body.")
		return http.StatusBadRequest
	}
	// Overwrite turn, claim, and member from the task token so callers cannot forge another turn.
	payload["turn"] = grant.Turn
	payload["claim"] = grant.Claim
	payload["member"] = grant.Member

	encoded, err := json.Marshal(payload)
	if err != nil {
		s.writeJSONError(w, http.StatusInternalServerError, "encode_error", "Failed to encode device check request.")
		return http.StatusInternalServerError
	}

	ctx, cancel := s.bindTokenContext(r.Context(), grant.Deadline, revoked)
	defer cancel()
	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, s.apiBase+"/council/device/check", bytes.NewReader(encoded))
	if err != nil {
		s.writeJSONError(w, http.StatusBadGateway, "upstream_error", "Failed to build device check request.")
		return http.StatusBadGateway
	}
	upReq.Header.Set("Authorization", "Bearer "+key)
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("Accept", "application/json")
	upReq.Header.Set("X-Teknoir-Turn", grant.Turn)
	upReq.Header.Set("X-Teknoir-Claim", grant.Claim)
	upReq.Header.Set("X-Teknoir-Member", grant.Member)
	if intent := sanitizeIntent(r.Header.Get("X-Teknoir-Intent")); intent != "" {
		upReq.Header.Set("X-Teknoir-Intent", intent)
	}

	wantStream := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream")
	hc := s.client
	if wantStream {
		hc = s.streamClient
	}
	resp, err := hc.Do(upReq)
	if err != nil {
		s.writeJSONError(w, http.StatusBadGateway, "upstream_unreachable", "Could not reach the platform API.")
		return http.StatusBadGateway
	}
	defer func() { _ = resp.Body.Close() }()
	isSSE := wantStream || strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
	return writeUpstreamResponse(w, resp, isSSE)
}

func (s *Server) readLimited(w http.ResponseWriter, body io.ReadCloser, maxBytes int64) ([]byte, int, bool) {
	if body == nil {
		return nil, 0, true
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(BodyReadTimeout))
	defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
	lr := io.LimitReader(body, maxBytes+1)
	data, err := io.ReadAll(lr)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			s.writeJSONError(w, http.StatusRequestTimeout, "read_timeout", "Timed out reading request body.")
			return nil, http.StatusRequestTimeout, false
		}
		s.writeJSONError(w, http.StatusBadRequest, "read_error", "Failed to read request body.")
		return nil, http.StatusBadRequest, false
	}
	if int64(len(data)) > maxBytes {
		s.writeJSONError(w, http.StatusRequestEntityTooLarge, "body_too_large", "Request body exceeds relay limit.")
		return nil, http.StatusRequestEntityTooLarge, false
	}
	return data, 0, true
}

func writeUpstreamResponse(w http.ResponseWriter, resp *http.Response, stream bool) int {
	// Only copy safe response headers (never Set-Cookie or hop-by-hop headers).
	for _, h := range []string{"Content-Type", "Cache-Control", "Retry-After", "X-Request-Id", "Request-Id"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if !stream {
		_, _ = io.Copy(w, resp.Body)
		return resp.StatusCode
	}
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			break
		}
	}
	return resp.StatusCode
}

func copyAllowedHeader(dst, src http.Header, name string) {
	if v := strings.TrimSpace(src.Get(name)); v != "" {
		dst.Set(name, v)
	}
}

func sanitizeIntent(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(v), MaxIntentLen))
	count := 0
	for _, r := range v {
		if count >= MaxIntentLen {
			break
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}

func (s *Server) writeJSONError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"code":    code,
		"message": message,
	})
}
