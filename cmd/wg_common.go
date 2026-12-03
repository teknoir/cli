package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"

	cliapi "github.com/teknoir/cli/pkg/api"
	"github.com/teknoir/cli/pkg/auth"
	"github.com/teknoir/wg-tunnel/pkg/api"
	"github.com/teknoir/wg-tunnel/pkg/knownhosts"
	"github.com/teknoir/wg-tunnel/pkg/wgclient"
)

// The hub reasons of a bot client session (contracts 4.2 and 5.3). The wg-tunnel version tnctl
// pins does not know them, so they are declared here.
const (
	reasonBotClientsOff = "bot_clients_off" // 404: BOT_CLIENTS is off on the hub
	reasonTicketInvalid = "ticket_invalid"  // 401: unknown, expired, used, or bound to something else
	reasonBotAccess     = "bot_access"      // 403: the bot may not tunnel to the device
)

const (
	envWGTurnServer = "TNCTL_WG_TURN_SERVER"
	envWGHub        = "TNCTL_WG_HUB"
)

// nameRE is a DNS-style name (namespace, device).
var nameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

// resolveWGOption returns the first non-empty of: the flag value, the
// environment variable, the default.
func resolveWGOption(flagValue, envName, def string) string {
	if flagValue != "" {
		return flagValue
	}
	if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
		return v
	}
	return def
}

// defaultHubURL is where the hub serves the session API: the user listener for a person, and the
// bot listener (wg-device.<domain>:8084) for a TeknoirBot (contract 5.1).
func defaultHubURL(domain string) string {
	if on, _, _, _ := botEnabled(); on {
		if d := botDomain(); d != "" {
			domain = d
		}
		return "https://" + api.DeviceHostPrefix + "." + domain + ":" + strconv.Itoa(api.DevicePort)
	}
	return "https://" + api.UserHostPrefix + "." + domain
}

// validateHubURL requires https (the bearer token travels in the request)
// except for a loopback host, which is for local tests.
func validateHubURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("the hub URL is not a valid URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("the hub URL must not contain credentials, a query or a fragment")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
		return errors.New("the hub URL must use https (plain http is only allowed for localhost)")
	}
	return errors.New("the hub URL must use https")
}

// validateWGTarget checks the (namespace, device, port) triple.
func validateWGTarget(namespace, device string, port int) error {
	switch {
	case !nameRE.MatchString(namespace):
		return errors.New("--namespace is required and must be a DNS-style name")
	case !nameRE.MatchString(device):
		return errors.New("--device is required and must be a DNS-style name")
	case port < 1 || port > 65535:
		return errors.New("--port must be between 1 and 65535")
	}
	if err := knownhosts.ValidAlias(api.KnownHostsAlias(namespace, device)); err != nil {
		return fmt.Errorf("namespace/device: %w", err)
	}
	return nil
}

// validateHubHost refuses a hub outside the logged-in domain: the Keycloak
// access token for the domain must not be sent to an arbitrary host (a
// poisoned TNCTL_WG_HUB or a pasted command line). Loopback is allowed for tests.
func validateHubHost(raw, domain string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return errors.New("the hub URL is not a valid URL")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	d := strings.ToLower(strings.Trim(domain, "."))
	if d != "" && (host == d || strings.HasSuffix(host, "."+d)) {
		return nil
	}
	return fmt.Errorf("the hub host %q is outside the logged-in domain %q; refusing to send your login token there", host, domain)
}

// newWGCredential returns the wgclient credential func: the token is read from
// ~/.tnctl.yaml (and refreshed) on every call, never from argv or the
// environment. Every call, session creation and every renewal, redeems the
// refresh token for a newly issued hub token (auth.HubAccessToken: the scope
// teknoir-ztna when the login has it). The hub refuses a token it has already
// accepted and requires the hub audience, which the main token (the one
// Backstage and the fleet API see) never has, so nothing is cached or reused.
func newWGCredential(domain string) func(ctx context.Context, wgPublicKey string) (string, error) {
	return func(ctx context.Context, _ string) (string, error) {
		tok, _, err := auth.HubAccessToken(ctx, domain)
		if errors.Is(err, auth.ErrSessionExpired) {
			return "", &wgLoginExpired{err}
		}
		return tok, err
	}
}

// wgLoginExpired is the credential error of a dead login. The wgclient session retries a failing
// credential until the hub session runs out, which would leave an unusable tunnel open for
// minutes. It therefore presents itself as a definitive hub denial (errors.As to *wgclient.Error:
// 401 unauthenticated), which ends the session at once; errors.Is still matches
// auth.ErrSessionExpired, and describeWGError prints the login message.
type wgLoginExpired struct{ err error }

func (e *wgLoginExpired) Error() string { return e.err.Error() }
func (e *wgLoginExpired) Unwrap() error { return e.err }

func (e *wgLoginExpired) As(target any) bool {
	if t, ok := target.(**wgclient.Error); ok {
		*t = &wgclient.Error{Status: http.StatusUnauthorized, Reason: api.ReasonUnauthenticated}
		return true
	}
	return false
}

// botWGCredential is a bot's wgclient credential: every create and every renewal asks the platform
// for a fresh single-use hub ticket, for the same device, service and WireGuard key (contract 5.2).
type botWGCredential struct {
	fl      *cliapi.Fleet
	grant   string
	device  string
	service string
	// namespace is the bot's teamspace, for the hub's hints in tnctl's text.
	namespace string

	mu          sync.Mutex
	lastStatus  int
	lastCode    string
	lastMessage string
}

// newBotWGCredential returns the credential of a bot's tunnel to device/service with grant.
func newBotWGCredential(fl *cliapi.Fleet, grant, device, service string) *botWGCredential {
	return &botWGCredential{fl: fl, grant: grant, device: device, service: service, namespace: botNamespace()}
}

// botNamespace is the bot's own teamspace, for messages; empty outside bot mode.
func botNamespace() string {
	_, _, ns, _ := botEnabled()
	return ns
}

// credential is the wgclient.Credential: a new ticket on every call. A definitive Backstage refusal
// (403) is presented as a hub denial, so wgclient ends the session at once instead of retrying for
// minutes; everything else is a plain error, which renewal retries within the session TTL.
func (c *botWGCredential) credential(ctx context.Context, wgPublicKey string) (string, error) {
	ticket, err := c.fl.TunnelTicket(ctx, c.grant, c.device, c.service, wgPublicKey)
	if err != nil {
		var ae *cliapi.Error
		if errors.As(err, &ae) {
			c.remember(ae.Status, ae.Code, ae.Message)
			switch ae.Status {
			case http.StatusForbidden:
				return "", &botAccessDenied{status: ae.Status, code: ae.Code, message: ae.Message}
			case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnauthorized:
				// tnctl's own request or key was refused for good: asking again changes nothing.
				return "", &botRouteRefused{status: ae.Status, code: ae.Code, message: ae.Message}
			}
		}
		return "", fmt.Errorf("device tunnels are not available right now; try again: %w", err)
	}
	// A ticket at last: an earlier refusal is not this session's answer anymore, and a tunnel that
	// dies later must not be reported as it.
	c.forget()
	return ticket, nil
}

// forget drops the last Backstage answer: a refusal that a later ticket route call no longer
// repeats must not outlive it.
func (c *botWGCredential) forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastStatus, c.lastCode, c.lastMessage = 0, "", ""
}

// botRouteRefused is a grant route's answer that retrying will not change (a 400, 401 or 413).
// It is a *wgclient.Error to wgclient, which then ends the session at once, and it keeps the
// Backstage code so tnctl's own mapper can name the refusal.
type botRouteRefused struct {
	status  int
	code    string
	message string
}

func (e *botRouteRefused) Error() string {
	if s := strings.TrimSpace(e.message); s != "" {
		return s
	}
	switch e.status {
	case http.StatusUnauthorized:
		return "the platform did not accept the bot's key"
	case http.StatusRequestEntityTooLarge:
		return "the platform refused the device request as too large"
	}
	return "the platform refused the device request as malformed"
}

func (e *botRouteRefused) As(target any) bool {
	if t, ok := target.(**wgclient.Error); ok {
		reason := e.code
		if reason == "" {
			reason = api.ReasonBadRequest
		}
		*t = &wgclient.Error{Status: e.status, Reason: reason, Message: e.message}
		return true
	}
	return false
}

func (c *botWGCredential) remember(status int, code, message string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastStatus, c.lastCode, c.lastMessage = status, code, message
}

// last is the last Backstage answer the credential saw, so the caller can tell device_tunnels_off
// from the other bot_access causes.
func (c *botWGCredential) last() (status int, code, message string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastStatus, c.lastCode, c.lastMessage
}

// botAccessDenied is a definitive Backstage refusal of a tunnel ticket. It is a *wgclient.Error
// (403 bot_access) to wgclient, which then ends the session, and it keeps the Backstage code so
// tnctl's message can say which refusal it was.
type botAccessDenied struct {
	status  int
	code    string
	message string
}

func (e *botAccessDenied) Error() string {
	switch e.code {
	case "device_tunnels_off", "device_access_off":
		return "device tunnels for TeknoirBots are off on this platform"
	case "device_tunnels_unavailable":
		return "device tunnels are not available right now; try again"
	case "grant_required", "grant_invalid", "grant_mismatch":
		return "the device grant is no longer valid; run the command again"
	case "no_write":
		return "the bot's creator may not change this device"
	case "no_exec":
		return "the bot's creator may not run commands on this device"
	case "no_device_access":
		return "Act as me is off for this bot"
	}
	if s := strings.TrimSpace(e.message); s != "" {
		return s
	}
	return "the bot may not open a tunnel to this device"
}

func (e *botAccessDenied) As(target any) bool {
	if t, ok := target.(**wgclient.Error); ok {
		*t = &wgclient.Error{Status: http.StatusForbidden, Reason: reasonBotAccess}
		return true
	}
	return false
}

// refusalOf reads the {status, code, message} a failed bot tunnel carried: a Backstage refusal
// first, then the hub's own answer.
func refusalOf(err error) (status int, code, message string, ok bool) {
	var bad *botAccessDenied
	if errors.As(err, &bad) {
		return bad.status, bad.code, bad.message, true
	}
	var refused *botRouteRefused
	if errors.As(err, &refused) {
		return refused.status, refused.code, refused.message, true
	}
	var he *wgclient.Error
	if errors.As(err, &he) {
		return he.Status, he.Reason, he.Message, true
	}
	return 0, "", "", false
}

// createWGClient creates the hub session, and on a 401 ticket_invalid asks once more: the ticket
// may have been used or have expired between minting and the hub's check, and a new ticket comes
// with the new WireGuard key wgclient generates (contract 5.3). Only the second failure is reported.
func createWGClient(ctx context.Context, opts wgclient.Options, bot bool) (*wgclient.Session, error) {
	sess, err := wgclient.Create(ctx, opts)
	if err == nil || !bot || !isTicketInvalid(err) {
		return sess, err
	}
	return wgclient.Create(ctx, opts)
}

// isTicketInvalid reports the hub's 401 ticket_invalid answer.
func isTicketInvalid(err error) bool {
	var he *wgclient.Error
	return errors.As(err, &he) && he.Status == http.StatusUnauthorized && he.Reason == reasonTicketInvalid
}

// wgPosture describes this tnctl to the hub's posture check.
func wgPosture() api.Posture {
	host, _ := os.Hostname()
	return api.Posture{Software: "tnctl", Version: Version, OS: runtime.GOOS, Arch: runtime.GOARCH, Hostname: host}
}
