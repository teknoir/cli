package api

// Device access for a TeknoirBot at Act as me: one check per device command, and the grant-gated
// routes that hand out the device login's public parts, sign an SSH user auth request and mint a
// hub tunnel ticket. See plans/teknoirbot/council-v2-stage3-act/stage3b-contracts.md.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

// ErrDeviceAccessUnsupported is the answer of a platform whose bot API has no device check: an old
// Backstage, or no council mounted.
var ErrDeviceAccessUnsupported = errors.New("this platform does not give TeknoirBots device access yet")

// deviceGrantHeader carries a device grant on the fleet routes (contract 2.2). A grant is never put
// in a URL or a log.
const deviceGrantHeader = "X-Teknoir-Device-Grant"

// DeviceCheckRequest is the body of POST {bot API}/council/device/check (contract 1.2).
type DeviceCheckRequest struct {
	Turn           string   `json:"turn"`
	Claim          string   `json:"claim"`
	Member         string   `json:"member,omitempty"`
	BotNamespace   string   `json:"botNamespace,omitempty"`
	BotName        string   `json:"botName,omitempty"`
	Verb           string   `json:"verb"`
	Devices        []string `json:"devices"`
	Root           bool     `json:"root"`
	Command        string   `json:"command"`
	Cwd            string   `json:"cwd,omitempty"`
	Service        string   `json:"service,omitempty"`
	LocalCommand   string   `json:"localCommand,omitempty"`
	PlaybookPath   string   `json:"playbookPath,omitempty"`
	PlaybookSha256 string   `json:"playbookSha256,omitempty"`
	Seconds        int      `json:"seconds"`
}

// DeviceGrant is the short-lived grant a check answers with on allow (contract 1.5). The token is a
// secret: never log, print or put it in a URL.
type DeviceGrant struct {
	Token     string   `json:"token"`
	ExpiresAt int64    `json:"expiresAt"`
	Devices   []string `json:"devices"`
	Root      bool     `json:"root"`
}

// DeviceCheckAnswer is the answer of the device check. Every decision is HTTP 200 (contract 1.5).
type DeviceCheckAnswer struct {
	Decision string       `json:"decision"` // allow, confirm or refuse
	Code     string       `json:"code,omitempty"`
	Message  string       `json:"message,omitempty"`
	Class    string       `json:"class,omitempty"`
	Approval *Approval    `json:"approval,omitempty"`
	Grant    *DeviceGrant `json:"grant,omitempty"`
}

// DeviceCheck asks the platform whether this council turn may run the command on the devices: allow
// with a grant, confirm (an approval card), or refuse. A platform without the route answers
// ErrDeviceAccessUnsupported.
func (f *Fleet) DeviceCheck(ctx context.Context, req DeviceCheckRequest) (*DeviceCheckAnswer, json.RawMessage, error) {
	if !f.bot {
		return nil, nil, ErrNotBotFleet
	}
	token, err := f.Token(ctx)
	if err != nil {
		return nil, nil, err
	}
	raw, err := f.do(ctx, http.MethodPost, f.apiBase()+"/council/device/check", token, req)
	if err != nil {
		var ae *Error
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
			return nil, nil, ErrDeviceAccessUnsupported
		}
		return nil, nil, err
	}
	v, raw, err := decode[DeviceCheckAnswer](raw, nil)
	return &v, raw, err
}

// BotDeviceLogin is one device's login as the bot route sends it (contract 2.3): the values are
// PLAIN text, not base64, and never include the private key. Username and publicSshKey are public;
// Password is a secret and present only for a root grant.
type BotDeviceLogin struct {
	Name         string `json:"name"`
	Namespace    string `json:"namespace"`
	Username     string `json:"username"`
	PublicSSHKey string `json:"publicSshKey"`
	Password     string `json:"password,omitempty"`
}

// BotLoginResponse is the answer of POST /:namespace/devices/login.
type BotLoginResponse struct {
	Devices  []BotDeviceLogin `json:"devices"`
	Missing  []string         `json:"missing"`
	NotReady []string         `json:"notReady"`
}

// BotLogin returns the public parts of the named devices' logins, for a device grant. A name that
// does not resolve is in Missing, one without a usable key or username in NotReady.
func (f *Fleet) BotLogin(ctx context.Context, grant string, names []string) (*BotLoginResponse, json.RawMessage, error) {
	raw, err := f.deviceDo(ctx, http.MethodPost, f.Base+"/devices/login", grant, map[string]any{"names": names})
	if err != nil {
		return nil, nil, err
	}
	v, raw, err := decode[BotLoginResponse](raw, nil)
	return &v, raw, err
}

// SSHSign asks the platform to sign one SSH user authentication payload with the device's key and
// returns the decoded signature blob: uint32 len(alg) || alg || uint32 len(sig) || sig. dataB64 is
// the standard base64 of the exact payload (contract 2.4).
func (f *Fleet) SSHSign(ctx context.Context, grant, device, dataB64, alg string) ([]byte, error) {
	raw, err := f.deviceDo(ctx, http.MethodPost, f.Base+"/devices/"+url.PathEscape(device)+"/ssh-sign", grant,
		map[string]string{"data": dataB64, "alg": alg})
	if err != nil {
		return nil, err
	}
	var v struct {
		Signature string `json:"signature"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("unexpected answer from the device signer: %w", err)
	}
	blob, err := base64.StdEncoding.DecodeString(v.Signature)
	if err != nil {
		return nil, fmt.Errorf("the device signer sent a signature that is not base64: %w", err)
	}
	return blob, nil
}

// TunnelTicket mints one single-use hub ticket for a device tunnel, for a device grant (contract
// 2.5). The ticket is a secret: it is only ever carried as the hub's bearer.
func (f *Fleet) TunnelTicket(ctx context.Context, grant, device, service, wgPublicKey string) (string, error) {
	raw, err := f.deviceDo(ctx, http.MethodPost, f.Base+"/devices/"+url.PathEscape(device)+"/tunnel-ticket", grant,
		map[string]string{"wgPublicKey": wgPublicKey, "service": service})
	if err != nil {
		return "", err
	}
	var v struct {
		Ticket string `json:"ticket"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", fmt.Errorf("unexpected answer from the tunnel ticket route: %w", err)
	}
	if v.Ticket == "" {
		return "", errors.New("the tunnel ticket route answered without a ticket")
	}
	return v.Ticket, nil
}

// ApprovalResult posts the outcome of a device approval's command once, after it ran (contract
// 7.4). output is the last 16 KiB of what the command printed.
func (f *Fleet) ApprovalResult(ctx context.Context, id string, exit int, output string) error {
	if !f.bot {
		return ErrNotBotFleet
	}
	token, err := f.Token(ctx)
	if err != nil {
		return err
	}
	_, err = f.do(ctx, http.MethodPost, f.apiBase()+"/council/approvals/"+url.PathEscape(id)+"/result", token,
		map[string]any{"exit": exit, "output": output})
	return err
}

// deviceDo calls a grant-gated device route: the grant travels in X-Teknoir-Device-Grant, never in
// the URL, and the bot's turn, claim, member and intent headers are sent as on every bot call.
func (f *Fleet) deviceDo(ctx context.Context, method, rawURL, grant string, body any) (json.RawMessage, error) {
	if !f.bot {
		return nil, ErrNotBotFleet
	}
	token, err := f.Token(ctx)
	if err != nil {
		return nil, err
	}
	h := botHeaders()
	h.Set(deviceGrantHeader, grant)
	return doRawHeaders(ctx, method, rawURL, token, h, body)
}

// DeviceApprovalRunning is a device approval that is already executing: the command is running, so
// this tnctl must not run it too. Exit code 8.
type DeviceApprovalRunning struct{ ID, Summary string }

func (e *DeviceApprovalRunning) Error() string {
	if s := cleanMessage(e.Summary); s != "" {
		return "already running for that approval: " + s
	}
	return "already running for that approval"
}

// DeviceApprovalRan is a device approval that already ran (done or failed): it is never treated as
// a successful wait, whatever its result was. Exit code 11.
type DeviceApprovalRan struct{ ID, Summary string }

func (e *DeviceApprovalRan) Error() string {
	s := cleanMessage(e.Summary)
	if s == "" {
		s = "no summary"
	}
	return "the approval already ran (" + s + ")"
}
