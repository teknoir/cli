package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/teknoir/cli/pkg/api"
	"github.com/teknoir/cli/pkg/council/internal/botapi"
	"github.com/teknoir/cli/pkg/hostagent"
	"golang.org/x/net/netutil"
)

const (
	// MaxMQTTConcurrentConns caps simultaneous TCP connections to the read-only apps MQTT relay so
	// a misbehaving app pod cannot exhaust the council process's file descriptors.
	MaxMQTTConcurrentConns = 16
	// DefaultMQTTRateLimit caps stream open attempts per minute through the apps MQTT relay so a
	// crash-looping app pod cannot exhaust the bot's 120/min hub budget and stall chat turns.
	DefaultMQTTRateLimit = 30
	// DefaultMQTTMaxStreams caps concurrent live MQTT streams opened from namespace apps at 3 so
	// at least 1 of the platform's 4 per-bot stream slots remains reserved for the council and user.
	DefaultMQTTMaxStreams = 3
	// mqttDefaultStreamPath is the short teamspace-implied stream route served alongside
	// /v1/fleet/<namespace>/mqtt/stream.
	mqttDefaultStreamPath = "/v1/mqtt/stream"
	// mqttStreamLimitRetryAfterSec is the Retry-After value returned when all apps stream slots are busy.
	mqttStreamLimitRetryAfterSec = 15
)

var dnsLabelPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// MQTTConfig configures the read-only MQTT stream relay exposed to pods in namespace apps.
type MQTTConfig struct {
	// APIBase is the platform bot API base ($TEKNOIRBOT_API): https, or loopback http in tests.
	APIBase string
	// KeyFile is the path to the bot key ($TNCTL_BOT_KEY_FILE), read on every request.
	KeyFile string
	// Namespace is the bot's own teamspace (DNS label). Both /v1/mqtt/stream (teamspace implied)
	// and /v1/fleet/<Namespace>/mqtt/stream are served and forwarded to this teamspace.
	Namespace string
	// RateLimit caps stream open attempts per minute; 0 uses DefaultMQTTRateLimit (30).
	RateLimit int
	// MaxStreams caps simultaneous active upstream streams; 0 uses DefaultMQTTMaxStreams (3).
	MaxStreams int
	// StreamClient sends upstream SSE requests (no overall timeout); nil uses a redirect-blocking client.
	StreamClient *http.Client
	// Now overrides the clock for tests.
	Now func() time.Time
	// Logf logs one sanitized summary line per request. Never bodies or keys.
	Logf func(format string, args ...any)
}

// MQTTServer is a dedicated, strictly read-only SSE relay for apps pods in the bot's inner k3s.
// It uses a completely separate http.Handler from the desktop loopback relay and serves ONLY
// GET /v1/mqtt/stream?topic=... and GET /v1/fleet/<namespace>/mqtt/stream?topic=... so apps can
// read live MQTT telemetry without ever holding or copying the bot key.
type MQTTServer struct {
	apiBase      string
	keyFile      string
	namespace    string
	allowedPath  string
	upstreamPath string
	rateLimit    int
	maxStreams   int
	rate         *rateWindow
	streamSlots  chan struct{}
	streamClient *http.Client
	logf         func(format string, args ...any)
	baseCtx      context.Context
	cancelBase   context.CancelFunc
	httpServer   *http.Server
}

// NewMQTT validates cfg and constructs a read-only MQTT stream relay server.
func NewMQTT(cfg MQTTConfig) (*MQTTServer, error) {
	apiBase := botapi.TrimBase(cfg.APIBase)
	if apiBase == "" || !botapi.Allowed(apiBase) {
		return nil, fmt.Errorf("mqtt relay: %w", botapi.ErrInsecure)
	}
	keyFile := strings.TrimSpace(cfg.KeyFile)
	if keyFile == "" {
		return nil, errors.New("mqtt relay: KeyFile is required")
	}
	ns := strings.TrimSpace(cfg.Namespace)
	if !dnsLabelPattern.MatchString(ns) {
		return nil, fmt.Errorf("mqtt relay: invalid namespace %q", ns)
	}
	rateLimit := cfg.RateLimit
	if rateLimit <= 0 {
		rateLimit = DefaultMQTTRateLimit
	}
	maxStreams := cfg.MaxStreams
	if maxStreams <= 0 {
		maxStreams = DefaultMQTTMaxStreams
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	sc := cfg.StreamClient
	if sc == nil {
		sc = &http.Client{
			CheckRedirect: hostagent.NoRedirect,
		}
	} else {
		cp := *sc
		cp.CheckRedirect = hostagent.NoRedirect
		sc = &cp
	}
	baseCtx, cancelBase := context.WithCancel(context.Background())
	s := &MQTTServer{
		apiBase:      apiBase,
		keyFile:      keyFile,
		namespace:    ns,
		allowedPath:  "/v1/fleet/" + ns + "/mqtt/stream",
		upstreamPath: "/fleet/" + ns + "/mqtt/stream",
		rateLimit:    rateLimit,
		maxStreams:   maxStreams,
		rate:         newRateWindow(rateLimit, time.Minute, nowFn),
		streamSlots:  make(chan struct{}, maxStreams),
		streamClient: sc,
		logf:         logf,
		baseCtx:      baseCtx,
		cancelBase:   cancelBase,
	}
	s.httpServer = &http.Server{
		Handler:           s,
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return s, nil
}

// Serve serves read-only MQTT stream requests on ln until Shutdown or Close is called.
func (s *MQTTServer) Serve(ln net.Listener) error {
	err := s.httpServer.Serve(netutil.LimitListener(ln, MaxMQTTConcurrentConns))
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown cancels active upstream SSE streams and gracefully closes the listener.
// If Shutdown hits ctx's deadline, Close forces remaining connections shut.
func (s *MQTTServer) Shutdown(ctx context.Context) error {
	s.cancelBase()
	err := s.httpServer.Shutdown(ctx)
	if err != nil {
		_ = s.httpServer.Close()
	}
	return err
}

// ServeHTTP enforces the Host allowlist, read-only MQTT stream routes, topic validation,
// open-rate limit, concurrent stream cap, caller header stripping, and upstream SSE proxying.
func (s *MQTTServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !isAllowedMQTTRelayHost(r.Host) {
		writeMQTTJSONError(w, http.StatusForbidden, "invalid_host", "Host header is not allowed for the MQTT stream relay.")
		s.logf("mqtt-relay: %s invalid_host status=%d", r.Method, http.StatusForbidden)
		return
	}
	if !s.matchRoute(r) {
		writeMQTTJSONError(w, http.StatusNotFound, "not_found", "Not available through the MQTT stream relay.")
		s.logf("mqtt-relay: %s denied status=%d", r.Method, http.StatusNotFound)
		return
	}

	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeMQTTJSONError(w, http.StatusBadRequest, "bad_request", "Invalid query string.")
		s.logf("mqtt-relay: GET bad_query status=%d", http.StatusBadRequest)
		return
	}
	for k := range q {
		if k != "topic" {
			writeMQTTJSONError(w, http.StatusBadRequest, "bad_request", "Only the topic query parameter is allowed.")
			s.logf("mqtt-relay: GET unexpected_param status=%d", http.StatusBadRequest)
			return
		}
	}
	topics := q["topic"]
	if err := api.ValidateStreamTopics(topics); err != nil {
		writeMQTTJSONError(w, http.StatusBadRequest, "invalid_topic", err.Error())
		s.logf("mqtt-relay: GET invalid_topic status=%d", http.StatusBadRequest)
		return
	}

	// Check concurrent stream capacity before consuming a rate-window token so a 4th looping app
	// that ignores Retry-After cannot starve reconnects of the 3 live streams.
	select {
	case s.streamSlots <- struct{}{}:
		defer func() { <-s.streamSlots }()
	default:
		w.Header().Set("Retry-After", strconv.Itoa(mqttStreamLimitRetryAfterSec))
		writeMQTTJSONError(w, http.StatusTooManyRequests, "stream_limit",
			fmt.Sprintf("Too many concurrent MQTT streams from apps (limit %d; 1 slot is reserved for the bot council and user). Stop an unused stream or wait and retry.", s.maxStreams))
		s.logf("mqtt-relay: GET stream_limit status=%d", http.StatusTooManyRequests)
		return
	}

	if allowed, retryAfter := s.rate.Allow(); !allowed {
		sec := int(math.Ceil(retryAfter.Seconds()))
		if sec < 1 {
			sec = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(sec))
		writeMQTTJSONError(w, http.StatusTooManyRequests, "rate_limited",
			fmt.Sprintf("Too many MQTT stream opens through the apps relay (limit %d/min); wait and retry.", s.rateLimit))
		s.logf("mqtt-relay: GET rate_limited status=%d", http.StatusTooManyRequests)
		return
	}

	key, err := botapi.Key(s.keyFile)
	if err != nil {
		writeMQTTJSONError(w, http.StatusServiceUnavailable, "bot_key_unavailable", "The council bot key is unavailable.")
		s.logf("mqtt-relay: GET key_unavailable status=%d", http.StatusServiceUnavailable)
		return
	}

	encoded := url.Values{}
	for _, topic := range topics {
		encoded.Add("topic", topic)
	}
	target := s.apiBase + s.upstreamPath + "?" + encoded.Encode()
	reqCtx, cancelReq := context.WithCancel(r.Context())
	defer cancelReq()
	stopCancel := context.AfterFunc(s.baseCtx, cancelReq)
	defer stopCancel()
	upReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		writeMQTTJSONError(w, http.StatusBadGateway, "upstream_error", "Failed to build upstream request.")
		s.logf("mqtt-relay: GET build_error status=%d", http.StatusBadGateway)
		return
	}
	// Strip all caller headers; forward only strict SSE headers and the bot key.
	upReq.Header.Set("Authorization", "Bearer "+key)
	upReq.Header.Set("Accept", "text/event-stream")
	upReq.Header.Set("X-Teknoir-Member", "apps-mqtt-relay")
	copyAllowedHeader(upReq.Header, r.Header, "User-Agent")

	resp, err := s.streamClient.Do(upReq)
	if err != nil {
		writeMQTTJSONError(w, http.StatusBadGateway, "upstream_unreachable", "Could not reach the platform MQTT stream.")
		s.logf("mqtt-relay: GET upstream_unreachable status=%d", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	status := writeUpstreamResponse(w, resp, true)
	s.logf("mqtt-relay: GET stream topics=%d status=%d", len(topics), status)
}

func (s *MQTTServer) matchRoute(r *http.Request) bool {
	if r.Method != http.MethodGet || r.URL == nil {
		return false
	}
	raw := r.URL.EscapedPath()
	if hasUnsafePath(raw) || hasUnsafePath(r.URL.Path) {
		return false
	}
	if r.URL.RawPath != "" && hasUnsafePath(r.URL.RawPath) {
		return false
	}
	if r.RequestURI != "" {
		uriPath, _, _ := strings.Cut(r.RequestURI, "?")
		if strings.HasPrefix(uriPath, "/") && hasUnsafePath(uriPath) {
			return false
		}
	}
	return raw == mqttDefaultStreamPath || raw == s.allowedPath
}

func writeMQTTJSONError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"code":    code,
		"message": message,
	})
}
