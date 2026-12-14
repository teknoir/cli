package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/teknoir/cli/pkg/config"
)

// RequestTimeout bounds one API request (connect, send, receive).
const RequestTimeout = 30 * time.Second

// maxBody caps what is read from one response.
const maxBody = 64 << 20

// Version is this tnctl's version; the command package sets it at start. It goes into the User-Agent
// of every request, so the platform's logs show which tnctl made a call.
var Version = "dev"

// UserAgent is the User-Agent header of every API request: tnctl/<version> (<os>/<arch>).
func UserAgent() string {
	return fmt.Sprintf("tnctl/%s (%s/%s)", Version, runtime.GOOS, runtime.GOARCH)
}

// httpClient is shared by all API calls. It never follows redirects: behind the
// platform gateway a missing or rejected bearer token is a 302 to /oauth2/start,
// and following it would end in the HTML login page of Keycloak.
var httpClient = &http.Client{
	Timeout: RequestTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// Error is a failed API request: the HTTP status and the server's message.
type Error struct {
	Method string
	URL    string // without query string
	Status int
	// Kind is "auth" when the platform asked for a login (302 to /oauth2/start).
	Kind string
	// Code is the server's error code or error name when it sent one.
	Code    string
	Message string
	// Detail is the server's own message of a 401 (why it refused the login), which Message
	// replaces with the advice to log in. Empty when the server sent none.
	Detail string
	// RetryAfter is the Retry-After header of a 429 or a 503, in seconds (0: none).
	RetryAfter int
	// Body is the response body of the failed request (at most the size the client reads), for
	// callers that know a richer error shape, such as a 422 that carries a validation result.
	Body []byte
}

// KindAuth marks an Error that needs a login (Error.Kind): no login, an expired or rejected token,
// or a gateway redirect to the login page.
const KindAuth = "auth"

// KindForbidden marks a 403: the login is fine, but this account may not do this here. Logging in
// again does not help.
const KindForbidden = "forbidden"

// Messages of the auth errors.
const (
	msgNotLoggedIn = "not logged in or token expired: run tnctl login"
	msgForbidden   = "not allowed for this account or teamspace"
)

func (e *Error) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("%s %s: HTTP %d %s", e.Method, e.URL, e.Status, http.StatusText(e.Status))
	}
	if e.Kind == KindAuth {
		return e.Message
	}
	return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status)
}

// IsAuth reports whether the caller must log in or is not allowed to do this.
func (e *Error) IsAuth() bool {
	return e.Kind == KindAuth || e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden
}

// debugf writes a debug line to stderr: data goes to stdout, nothing else does.
func debugf(format string, args ...any) {
	if config.Debug {
		fmt.Fprintf(os.Stderr, "DEBUG: "+format+"\n", args...)
	}
}

// Request performs an authenticated API request and handles non-JSON responses gracefully.
func Request(ctx context.Context, method, url, token string, result any) error {
	return RequestWithBody(ctx, method, url, token, nil, result)
}

// RequestWithBody performs an authenticated API request with an optional JSON body.
// Any 2xx is success. result may be nil; an empty body leaves it untouched.
func RequestWithBody(ctx context.Context, method, url, token string, body any, result any) error {
	raw, err := doRaw(ctx, method, url, token, body)
	if err != nil {
		return err
	}
	if result == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, result); err != nil {
		return fmt.Errorf("failed to decode JSON response: %w", err)
	}
	return nil
}

// doRaw performs the request and returns the raw response body of a 2xx.
func doRaw(ctx context.Context, method, rawURL, token string, body any) (json.RawMessage, error) {
	return doRawHeaders(ctx, method, rawURL, token, nil, body)
}

// doRawHeaders is doRaw with headers of the caller's own (a bot's turn, claim, member and intent).
// The caller's headers are set after the fixed ones and never replace the bearer token.
func doRawHeaders(ctx context.Context, method, rawURL, token string, header http.Header, body any) (json.RawMessage, error) {
	debugf("Request: %s %s", method, rawURL)

	var bodyReader io.Reader
	if body != nil {
		jsonBody, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(jsonBody)
		if isSecretRequest(method, rawURL) {
			debugf("Request Body: <%d bytes, not shown: it may hold Secret values>", len(jsonBody))
		} else {
			debugf("Request Body: %s", string(jsonBody))
		}
	}

	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return nil, err
	}

	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent())
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Set(k, v)
		}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// The gateway answers a refused request (no or bad token, but also a 401/403 from the backend) with a 302 to
	// /oauth2/start and a body that does not match its Content-Length, so a redirect is decided before reading it.
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		debugf("Response Status: %s (Location %s)", resp.Status, resp.Header.Get("Location"))
		return nil, errorFromResponse(method, rawURL, resp, nil)
	}

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}
	debugf("Response Status: %s", resp.Status)
	if isSecretRoute(rawURL) && resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		debugf("Response Body: <%d bytes, not shown: it may hold a secret>", len(respBody))
	} else {
		debugf("Response Body: %s", string(respBody))
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, errorFromResponse(method, rawURL, resp, respBody)
	}

	contentType := resp.Header.Get("Content-Type")
	trimmed := strings.TrimSpace(string(respBody))
	if strings.Contains(contentType, "text/html") || strings.HasPrefix(trimmed, "<") {
		return nil, fmt.Errorf("received HTML instead of JSON. This usually means you are being redirected to a login page. Please refer to KEYCLOAK.md for infrastructure configuration")
	}
	return json.RawMessage(respBody), nil
}

// isSecretRoute reports whether the answer of this URL holds secrets (device logins, a device grant
// or a hub ticket), which debug output must not show.
func isSecretRoute(rawURL string) bool {
	u := stripQuery(rawURL)
	return strings.HasSuffix(u, "/credentials") ||
		strings.HasSuffix(u, "/council/device/check") ||
		strings.HasSuffix(u, "/devices/login") ||
		strings.HasSuffix(u, "/tunnel-ticket")
}

// isSecretRequest reports whether the body sent to this URL may hold secret values: the manifest
// of a local item (a Secret's data or stringData), or the SSH user auth payload the platform is
// asked to sign. Debug output must not show either.
func isSecretRequest(method, rawURL string) bool {
	if method == http.MethodGet {
		return false
	}
	u := stripQuery(rawURL)
	return strings.HasSuffix(u, "/local") || strings.HasSuffix(u, "/ssh-sign")
}

// errorFromResponse builds the Error of a non-2xx response.
func errorFromResponse(method, rawURL string, resp *http.Response, body []byte) *Error {
	e := &Error{Method: method, URL: stripQuery(rawURL), Status: resp.StatusCode, Body: body}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := resp.Header.Get("Location")
		if strings.Contains(loc, "/oauth2/") {
			e.Kind = KindAuth
			e.Message = "the platform refused the request: not logged in, the token was rejected, or your account may not do this here (the gateway answers all of these with a login redirect): run tnctl login, and if that does not help, ask a teamspace owner for access"
			return e
		}
		e.Message = "unexpected redirect from the platform (HTTP " + fmt.Sprint(resp.StatusCode) + ")"
		return e
	}
	e.Code, e.Message = parseErrorBody(body)
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		// A bearer request the platform could not authenticate: the token is missing, expired or
		// rejected. The challenge (WWW-Authenticate) and the JSON message say why.
		ch := parseChallenge(resp.Header.Values("WWW-Authenticate"))
		// The answer's own message, kept before it is replaced by the advice to log in.
		e.Detail = e.Message
		detail := e.Message
		if detail == "" {
			detail = cleanMessage(ch["error_description"])
		}
		if detail == "" {
			detail = cleanMessage(ch["error"])
		}
		if e.Code == "" {
			e.Code = ch["error"]
		}
		e.Kind = KindAuth
		e.Message = msgNotLoggedIn
		if detail != "" {
			e.Message += " (" + detail + ")"
		}
	case http.StatusForbidden:
		e.Kind = KindForbidden
		if e.Message == "" {
			e.Message = msgForbidden
		} else {
			e.Message = msgForbidden + ": " + e.Message
		}
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		e.RetryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	}
	return e
}

// parseChallenge reads the parameters of a WWW-Authenticate header (`Bearer realm="x", error="invalid_token"`)
// into a map; only the first challenge that has parameters counts. Keys are lower case.
func parseChallenge(values []string) map[string]string {
	out := map[string]string{}
	for _, v := range values {
		_, rest, _ := strings.Cut(strings.TrimSpace(v), " ")
		for rest = strings.TrimSpace(rest); rest != ""; {
			key, after, ok := strings.Cut(rest, "=")
			if !ok {
				break
			}
			key = strings.ToLower(strings.Trim(strings.TrimSpace(key), ","))
			after = strings.TrimSpace(after)
			var val string
			if strings.HasPrefix(after, `"`) {
				var b strings.Builder
				i := 1
				for ; i < len(after) && after[i] != '"'; i++ {
					if after[i] == '\\' && i+1 < len(after) {
						i++
					}
					b.WriteByte(after[i])
				}
				val = b.String()
				rest = strings.TrimLeft(after[min(i+1, len(after)):], ", ")
			} else {
				val, rest, _ = strings.Cut(after, ",")
				val, rest = strings.TrimSpace(val), strings.TrimSpace(rest)
			}
			if _, dup := out[key]; !dup && key != "" {
				out[key] = val
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return out
}

// parseRetryAfter reads a Retry-After header: seconds, or an HTTP date.
func parseRetryAfter(h string, now time.Time) int {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0
	}
	if n, err := strconv.Atoi(h); err == nil {
		return max(n, 0)
	}
	if t, err := http.ParseTime(h); err == nil {
		return max(int(t.Sub(now).Seconds()+0.5), 0)
	}
	return 0
}

func stripQuery(u string) string {
	if p, err := url.Parse(u); err == nil {
		p.RawQuery, p.Fragment = "", ""
		return p.String()
	}
	return u
}

// parseErrorBody extracts (code, message) from the error shapes of the Backstage
// backend: {"error":{"name","message"}}, or the fleet access shape {"code","message"}. The message
// keeps no control characters but newline and tab: tnctl prints it on a terminal.
func parseErrorBody(body []byte) (code, message string) {
	code, message = parseErrorBodyRaw(body)
	return code, cleanMessage(message)
}

// cleanMessage drops every control character but newline and tab (ESC, BEL, NUL, C1 such as
// U+009B) from text the platform sent: tnctl prints it on a terminal.
func cleanMessage(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}

func parseErrorBodyRaw(body []byte) (code, message string) {
	var v struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Error   *struct {
			Name    string `json:"name"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &v); err == nil {
		code, message = v.Code, v.Message
		if v.Error != nil {
			if message == "" {
				message = v.Error.Message
			}
			if code == "" {
				code = v.Error.Name
			}
		}
		if message != "" {
			return code, message
		}
	}
	text := strings.TrimSpace(string(body))
	if strings.HasPrefix(text, "<") {
		return code, ""
	}
	if len(text) > 300 {
		text = text[:300] + "..."
	}
	return code, text
}
