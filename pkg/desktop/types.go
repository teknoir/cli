// Package desktop implements the TeknoirBot shared-desktop agent, X11 backend,
// CDP browser helper, and HTTP-over-UDS client/server (shared-desktop design §8).
package desktop

import (
	"encoding/json"
	"time"
)

const (
	// DefaultSocketPath is where desktop-entrypoint exposes the desk agent UDS.
	DefaultSocketPath = "/run/teknoir-council/desk.sock"
	// DefaultStatusFile is read by noVNC's teknoir-notice.js via symlink.
	DefaultStatusFile = "/run/desktop/agent.json"
	// DefaultPrivacyFile presence pauses the bot's view and control of the desktop.
	DefaultPrivacyFile = "/run/desktop/privacy"

	// MaxClipboardBytes caps clipboard reads and writes (design §8.2).
	MaxClipboardBytes = 256 << 10
	// MaxScreenshotWidth is the maximum screenshot width sent to vision models (§9.2).
	MaxScreenshotWidth = 1456
	// PNGToJPEGThreshold switches encoded screenshots to JPEG q=85 when PNG exceeds 800 KB (§8.2).
	PNGToJPEGThreshold = 800 * 1024
	// YieldCooldown is how long acting tools pause after human X11 input (§8.5).
	YieldCooldown = 8 * time.Second
	// MaxWaitDuration caps computer toolset wait/hold_key durations.
	MaxWaitDuration = 60 * time.Second

	// Exact refusal and batch-abort messages required by design §8.5 and computer_toolset_20260801.
	ErrYieldAbort    = "Not executed: the person is using the desktop."
	ErrEarlierFailed = "Not executed: an earlier computer action in this turn failed."
	ErrYieldCooldown = "The person is using the desktop; ask before continuing"
	ErrPrivacyPaused = "The person paused the bot's view of the desktop"
	ErrActDisallowed = "This action is not allowed in look-only mode"
)

// Info describes the active X11 display and desk-agent capabilities (GET /v1/info).
type Info struct {
	Width            int     `json:"width"`
	Height           int     `json:"height"`
	Depth            int     `json:"depth"`
	Scale            float64 `json:"scale"`
	ScaledWidth      int     `json:"scaledWidth"`
	ScaledHeight     int     `json:"scaledHeight"`
	Workspaces       int     `json:"workspaces"`
	CurrentWorkspace int     `json:"currentWorkspace"`
	Composite        bool    `json:"composite"`
	XI2              bool    `json:"xi2"`
	Version          string  `json:"version,omitempty"`
	Display          string  `json:"display,omitempty"`
}

// Rect is a rectangle in native root-window pixels.
type Rect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// Window describes a top-level EWMH client window (GET /v1/windows).
type Window struct {
	ID         uint32 `json:"id"`
	Title      string `json:"title"`
	Class      string `json:"class,omitempty"`
	Instance   string `json:"instance,omitempty"`
	PID        uint32 `json:"pid,omitempty"`
	Workspace  int    `json:"workspace"`
	Frame      Rect   `json:"frame"`
	Client     Rect   `json:"client"`
	Focused    bool   `json:"focused"`
	Minimized  bool   `json:"minimized"`
	Maximized  bool   `json:"maximized"`
	Above      bool   `json:"above"`
	Fullscreen bool   `json:"fullscreen"`
	Mapped     bool   `json:"mapped"`
}

// Activity describes human/bot co-presence state (GET /v1/activity).
type Activity struct {
	LastHumanInput      string `json:"lastHumanInput,omitempty"`
	Acting              bool   `json:"acting"`
	Label               string `json:"label,omitempty"`
	Since               string `json:"since,omitempty"`
	Paused              bool   `json:"paused"`
	YieldActive         bool   `json:"yieldActive"`
	CooldownRemainingMs int64  `json:"cooldownRemainingMs"`
}

// AgentStatus is written atomically to /run/desktop/agent.json for noVNC.
type AgentStatus struct {
	Acting bool   `json:"acting"`
	Label  string `json:"label"`
	Paused bool   `json:"paused"`
	Since  string `json:"since,omitempty"`
}

// ComputerAction is one member call from computer_toolset_20260801.
type ComputerAction struct {
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input,omitempty"`
}

// ComputerRequest executes an ordered batch of computer toolset member actions (POST /v1/computer).
// AllowAct is fail-closed: when omitted or false, only look-only actions (screenshot, zoom,
// cursor_position, wait) are permitted.
type ComputerRequest struct {
	Actions   []ComputerAction `json:"actions"`
	Scale     float64          `json:"scale,omitempty"`
	MaxWidth  int              `json:"maxWidth,omitempty"`
	AllowAct  *bool            `json:"allowAct,omitempty"`
	SkipYield bool             `json:"skipYield,omitempty"`
	Label     string           `json:"label,omitempty"`
}

// ComputerResult is the per-member outcome in a ComputerResponse, aligned 1:1 with Request.Actions.
type ComputerResult struct {
	Name        string  `json:"name"`
	OK          bool    `json:"ok"`
	Error       string  `json:"error,omitempty"`
	Text        string  `json:"text,omitempty"`
	ImageBase64 string  `json:"imageBase64,omitempty"`
	MediaType   string  `json:"mediaType,omitempty"`
	Width       int     `json:"width,omitempty"`
	Height      int     `json:"height,omitempty"`
	Scale       float64 `json:"scale,omitempty"`
	Cursor      *[2]int `json:"cursor,omitempty"`
}

// ComputerResponse is returned by POST /v1/computer.
type ComputerResponse struct {
	Results []ComputerResult `json:"results"`
	Scale   float64          `json:"scale"`
	Yielded bool             `json:"yielded,omitempty"`
}

// WindowActionRequest controls one EWMH window (POST /v1/window).
type WindowActionRequest struct {
	ID        uint32 `json:"id"`
	Action    string `json:"action"`
	X         int    `json:"x,omitempty"`
	Y         int    `json:"y,omitempty"`
	W         int    `json:"w,omitempty"`
	H         int    `json:"h,omitempty"`
	Workspace int    `json:"workspace,omitempty"`
	SkipYield bool   `json:"skipYield,omitempty"`
}

// OpenRequest opens a URL or .desktop application ID (POST /v1/open).
type OpenRequest struct {
	URL       string `json:"url,omitempty"`
	App       string `json:"app,omitempty"`
	SkipYield bool   `json:"skipYield,omitempty"`
}

// ClipboardPayload is used by GET/POST /v1/clipboard.
type ClipboardPayload struct {
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
	SkipYield bool   `json:"skipYield,omitempty"`
}

// PeekRequest captures a single window's pixels without raising it when Composite is available.
type PeekRequest struct {
	ID       uint32 `json:"id"`
	MaxWidth int    `json:"maxWidth,omitempty"`
}

// PeekResponse is returned by POST /v1/peek.
type PeekResponse struct {
	Window      Window `json:"window"`
	ImageBase64 string `json:"imageBase64"`
	MediaType   string `json:"mediaType"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	Method      string `json:"method"`
}

// ExecRequest spawns a command inside the desktop container (POST /v1/exec).
type ExecRequest struct {
	Argv              []string          `json:"argv"`
	Env               map[string]string `json:"env,omitempty"`
	Dir               string            `json:"dir,omitempty"`
	TimeoutSec        int               `json:"timeoutSec,omitempty"`
	LoginEnv          bool              `json:"loginEnv,omitempty"`
	CleanOpenCodeAuth bool              `json:"cleanOpenCodeAuth,omitempty"`
	RespectPrivacy    bool              `json:"respectPrivacy,omitempty"`
}

// ExecChunk is one NDJSON line streamed by POST /v1/exec.
type ExecChunk struct {
	Out   string `json:"out,omitempty"`
	Err   string `json:"err,omitempty"`
	Exit  *int   `json:"exit,omitempty"`
	Error string `json:"error,omitempty"`
}

// IsLookAction reports whether a computer_toolset_20260801 member is read-only.
func IsLookAction(name string) bool {
	switch name {
	case "screenshot", "zoom", "cursor_position", "wait":
		return true
	default:
		return false
	}
}

// IsKnownComputerAction reports whether name is one of the 17 computer_toolset_20260801 members.
func IsKnownComputerAction(name string) bool {
	switch name {
	case "screenshot", "zoom", "cursor_position", "wait",
		"mouse_move", "left_click", "right_click", "middle_click",
		"double_click", "triple_click", "left_mouse_down", "left_mouse_up",
		"left_click_drag", "scroll", "type", "key", "hold_key":
		return true
	default:
		return false
	}
}
