package hostagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// DefaultURL is where the bot's host agent serves: the ClusterIP Service of the deployment
// device-controller renders in the bot's guest cluster.
const DefaultURL = "http://teknoir-host-agent.teknoir-host.svc.cluster.local:8790"

// EnvURL overrides DefaultURL.
const EnvURL = "TEKNOIR_HOST_AGENT"

// runMargin is added to a command's timeout for the client's own HTTP deadline: the agent may wait
// up to ConfirmWait for a person's OK, then runs the command, then reports the result.
const runMargin = 240 * time.Second

// Client is the caller of a bot's host agent.
type Client struct {
	// BaseURL is the agent's address; empty for $TEKNOIR_HOST_AGENT or DefaultURL.
	BaseURL string
	// RunPath is the request path appended to BaseURL; empty defaults to "/v1/run".
	RunPath string
	// Key returns the bot's key (or relay task token) for each request; nil reads $TNCTL_BOT_KEY_FILE.
	Key func() (string, error)
}

// MsgNotReady is what tnctl and the council say when no host agent answers: root arrives with the
// next update of the bot's computer.
const MsgNotReady = "Root on this bot's computer is not ready yet: it arrives with the next update of the bot's computer."

// ErrUnreachable is what Run reports when no host agent answers: this bot's computer has none yet.
var ErrUnreachable = errors.New("root on this bot's computer is not ready yet: it arrives with the next update of the bot's computer")

// Base is the agent's address: BaseURL, then $TEKNOIR_HOST_AGENT, then DefaultURL.
func (c Client) Base() string {
	if b := strings.TrimSpace(c.BaseURL); b != "" {
		return strings.TrimRight(b, "/")
	}
	if b := strings.TrimSpace(os.Getenv(EnvURL)); b != "" {
		return strings.TrimRight(b, "/")
	}
	return DefaultURL
}

// key is the bot's key.
func (c Client) key() (string, error) {
	if c.Key != nil {
		return c.Key()
	}
	return KeyFromFile(strings.TrimSpace(os.Getenv("TNCTL_BOT_KEY_FILE")))
}

// KeyFromFile is the trimmed content of a bot's key file; an empty file or path is an error that
// names the file, never its content.
func KeyFromFile(file string) (string, error) {
	if file == "" {
		return "", errors.New("no bot key: $TNCTL_BOT_KEY_FILE is empty")
	}
	b, err := os.ReadFile(file)
	if err != nil || strings.TrimSpace(string(b)) == "" {
		return "", fmt.Errorf("the bot key is missing or empty (%s)", file)
	}
	return strings.TrimSpace(string(b)), nil
}

// runDeadline is how long the client waits for the agent: the command's timeout plus runMargin,
// which covers the agent's wait for a person's OK.
func runDeadline(req RunRequest) time.Duration { return req.timeout() + runMargin }

// Run asks the agent to run req.Command and returns its answer. The HTTP deadline is the command's
// timeout plus runMargin. When no agent answers (a connection error), the error wraps ErrUnreachable.
func (c Client) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	key, err := c.key()
	if err != nil {
		return RunResult{}, err
	}
	b, err := json.Marshal(req)
	if err != nil {
		return RunResult{}, err
	}
	// A request that waits for a person carries no timeout of the command's: keep the deadline there.
	hctx, cancel := context.WithTimeout(ctx, runDeadline(req))
	defer cancel()
	runPath := c.RunPath
	if runPath == "" {
		runPath = "/v1/run"
	}
	httpReq, err := http.NewRequestWithContext(hctx, http.MethodPost, c.Base()+runPath, bytes.NewReader(b))
	if err != nil {
		return RunResult{}, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+key)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	resp, err := (&http.Client{CheckRedirect: NoRedirect}).Do(httpReq)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() && ctx.Err() == nil {
			return RunResult{}, fmt.Errorf("the host agent did not answer in time: %w", err)
		}
		return RunResult{}, fmt.Errorf("%w (%v)", ErrUnreachable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out RunResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return RunResult{}, fmt.Errorf("%w: its answer could not be read (%v)", ErrUnreachable, err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return out, fmt.Errorf("the host agent refused the bot's key (HTTP 401): %s", out.Message)
	}
	return out, nil
}

// NoRedirect stops a redirect from carrying the bot's key to another host.
func NoRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
