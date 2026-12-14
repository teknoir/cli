package council

// Shared-desktop tools for the council (design §8–§9):
//   - Anthropic computer_toolset_20260801 (17 members; look-only at read, full at creator with XI2)
//   - desktop_windows, desktop_peek (read + creator)
//   - desktop_window, desktop_open, desktop_clipboard (creator)
//   - run_desktop (act group, creator, via desk agent POST /v1/exec with login env & privacy pause)
//
// All seven tools are daemon-local and offered only when the hub snapshot sets DesktopShared=true
// AND the daemon has a live Desk client.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/teknoir/cli/pkg/council/coder"
	"github.com/teknoir/cli/pkg/council/hub"
	"github.com/teknoir/cli/pkg/council/tools"
	"github.com/teknoir/cli/pkg/desktop"
	"github.com/teknoir/cli/pkg/redact"
)

// The daemon-local desktop tool names, matching Backstage catalog.ts DESKTOP_TOOLS + ACT_TOOLS.
const (
	toolComputer         = "computer"
	toolDesktopWindows   = "desktop_windows"
	toolDesktopPeek      = "desktop_peek"
	toolDesktopWindow    = "desktop_window"
	toolDesktopOpen      = "desktop_open"
	toolDesktopClipboard = "desktop_clipboard"
	toolRunDesktop       = "run_desktop"

	computerToolsetName = "computer"
)

// Limits for desktop tools and image budgets (§8.3, §9.2).
const (
	captainImageBudget = 3
	memberImageBudget  = 16
	memberImageWarnAt  = 14

	defaultRunDesktopTimeout = 60
	maxRunDesktopTimeout     = 120
	maxDesktopEventText      = 200
	maxDesktopURLBytes       = 4096
	maxDesktopAppBytes       = 256
	maxDesktopIDBytes        = 64
)

// toolImage carries a base64-encoded image returned by screenshot, zoom, or desktop_peek.
type toolImage struct {
	Data      string
	MediaType string
}

// Desk is the council's client of the shared desktop container's desk agent.
// *desktop.Client implements this interface.
type Desk interface {
	Info(ctx context.Context) (desktop.Info, error)
	Windows(ctx context.Context) ([]desktop.Window, error)
	WindowAction(ctx context.Context, req desktop.WindowActionRequest) error
	Open(ctx context.Context, req desktop.OpenRequest) error
	ReadClipboard(ctx context.Context) (desktop.ClipboardPayload, error)
	SetClipboard(ctx context.Context, payload desktop.ClipboardPayload) error
	Peek(ctx context.Context, req desktop.PeekRequest) (desktop.PeekResponse, error)
	Computer(ctx context.Context, req desktop.ComputerRequest) (desktop.ComputerResponse, error)
	Exec(ctx context.Context, req desktop.ExecRequest, onChunk func(desktop.ExecChunk)) (int, error)
}

// DesktopToolNames returns the six tools of the desktop group in catalog order.
func DesktopToolNames() []string {
	return []string{
		toolComputer,
		toolDesktopWindows,
		toolDesktopPeek,
		toolDesktopWindow,
		toolDesktopOpen,
		toolDesktopClipboard,
	}
}

// SharedDesktopToolNames returns every daemon-local tool advertised only when a live desk agent
// is running (the six desktop-group tools plus act tool run_desktop).
func SharedDesktopToolNames() []string {
	return append(DesktopToolNames(), toolRunDesktop)
}

// isDesktopTool reports whether name is one of the six desktop-group tools.
func isDesktopTool(name string) bool {
	switch name {
	case toolComputer, toolDesktopWindows, toolDesktopPeek, toolDesktopWindow, toolDesktopOpen, toolDesktopClipboard:
		return true
	}
	return false
}

// desktopLevelAllows reports whether a role at level may hold desktop tool name.
func desktopLevelAllows(level, name string) bool {
	if !isDesktopTool(name) {
		return false
	}
	switch level {
	case tools.LevelCreator:
		return true
	case tools.LevelRead:
		return name == toolComputer || name == toolDesktopWindows || name == toolDesktopPeek
	}
	return false
}

// isComputerImageMember reports whether a computer_toolset_20260801 member returns an image.
func isComputerImageMember(name string) bool {
	return name == "screenshot" || name == "zoom"
}

// isComputerActMember reports whether a computer_toolset_20260801 member mutates the desktop.
func isComputerActMember(name string) bool {
	return desktop.IsKnownComputerAction(name) && !desktop.IsLookAction(name)
}

// imageBudget tracks screenshot/zoom/peek images returned within one conversation without
// client-side pruning (design §9.2).
type imageBudget struct {
	mu     sync.Mutex
	cap    int
	warnAt int
	used   int
}

func newImageBudget(cap, warnAt int) *imageBudget {
	return &imageBudget{cap: cap, warnAt: warnAt}
}

func (b *imageBudget) remaining() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used >= b.cap {
		return 0
	}
	return b.cap - b.used
}

// consume records one returned image and returns an optional warning line for the model.
func (b *imageBudget) consume() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used++
	if b.warnAt > 0 && b.used >= b.warnAt && b.used < b.cap {
		left := b.cap - b.used
		if left == 1 {
			return "1 screenshot left in this task: finish or report what is left"
		}
		return fmt.Sprintf("%d screenshots left in this task: finish or report what is left", left)
	}
	return ""
}

// desktopEnabled reports whether this turn has both a live Desk client and a shared-desktop snapshot.
func (t *turn) desktopEnabled() bool {
	return t != nil && t.d != nil && t.d.cfg.Desk != nil && t.council != nil && t.council.snap != nil && t.council.snap.DesktopShared
}

// offersDesktop reports whether role r may call desktop-group tool name in this turn.
func (t *turn) offersDesktop(r *runRole, name string) bool {
	if r == nil || !t.desktopEnabled() || !desktopLevelAllows(r.runLevel, name) {
		return false
	}
	return slices.Contains(r.Tools, name)
}

// deskInfo fetches GET /v1/info from the desk agent, returning screen scale and XI2 state.
func (t *turn) deskInfo(ctx context.Context) (desktop.Info, error) {
	if t == nil || t.d == nil || t.d.cfg.Desk == nil {
		return desktop.Info{}, errors.New("shared desktop is not available")
	}
	ictx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return t.d.cfg.Desk.Info(ictx)
}

// computerToolsetParam builds Anthropic's computer_toolset_20260801 tool parameter with all 17
// member flags set explicitly. At read (or when XI2 monitoring is unavailable), every acting
// member is explicitly disabled so only screenshot, zoom, cursor_position and wait are served.
func computerToolsetParam(allowAct bool) anthropic.ToolUnionParam {
	on := anthropic.Bool(true)
	act := anthropic.Bool(allowAct)
	return anthropic.ToolUnionParam{
		OfComputerToolset20260801: &anthropic.ComputerToolset20260801Param{
			Configs: anthropic.ComputerToolsetConfigsParam{
				Screenshot:     anthropic.ComputerScreenshotConfigParam{Enabled: on},
				Zoom:           anthropic.ComputerZoomConfigParam{Enabled: on},
				CursorPosition: anthropic.ComputerCursorPositionConfigParam{Enabled: on},
				Wait:           anthropic.ComputerWaitConfigParam{Enabled: on},
				LeftClick:      anthropic.ComputerLeftClickConfigParam{Enabled: act},
				RightClick:     anthropic.ComputerRightClickConfigParam{Enabled: act},
				MiddleClick:    anthropic.ComputerMiddleClickConfigParam{Enabled: act},
				DoubleClick:    anthropic.ComputerDoubleClickConfigParam{Enabled: act},
				TripleClick:    anthropic.ComputerTripleClickConfigParam{Enabled: act},
				LeftClickDrag:  anthropic.ComputerLeftClickDragConfigParam{Enabled: act},
				LeftMouseDown:  anthropic.ComputerLeftMouseDownConfigParam{Enabled: act},
				LeftMouseUp:    anthropic.ComputerLeftMouseUpConfigParam{Enabled: act},
				MouseMove:      anthropic.ComputerMouseMoveConfigParam{Enabled: act},
				Scroll:         anthropic.ComputerScrollConfigParam{Enabled: act},
				Type:           anthropic.ComputerTypeConfigParam{Enabled: act},
				Key:            anthropic.ComputerKeyConfigParam{Enabled: act},
				HoldKey:        anthropic.ComputerHoldKeyConfigParam{Enabled: act},
			},
		},
	}
}

// desktopToolsFor builds the desktop-group tool parameters a role was offered.
// When computer is included, it is placed first so custom tools after it hold the cache breakpoint.
func (t *turn) desktopToolsFor(ctx context.Context, r *runRole) []anthropic.ToolUnionParam {
	if !t.desktopEnabled() || r == nil {
		return nil
	}
	var out []anthropic.ToolUnionParam
	if t.offersDesktop(r, toolComputer) {
		allowAct := false
		if r.runLevel == tools.LevelCreator {
			if info, err := t.deskInfo(ctx); err == nil && info.XI2 {
				allowAct = true
			}
		}
		out = append(out, computerToolsetParam(allowAct))
	}
	for _, name := range []string{toolDesktopWindows, toolDesktopPeek, toolDesktopWindow, toolDesktopOpen, toolDesktopClipboard} {
		if !t.offersDesktop(r, name) {
			continue
		}
		switch name {
		case toolDesktopWindows:
			out = append(out, desktopWindowsTool())
		case toolDesktopPeek:
			out = append(out, desktopPeekTool())
		case toolDesktopWindow:
			out = append(out, desktopWindowTool())
		case toolDesktopOpen:
			out = append(out, desktopOpenTool())
		case toolDesktopClipboard:
			out = append(out, desktopClipboardTool())
		}
	}
	return out
}

func desktopWindowsTool() anthropic.ToolUnionParam {
	return anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
		Name:        toolDesktopWindows,
		Description: anthropic.String("List open windows on the shared desktop (id, title, class, pid, workspace, geometry, focus/minimized state). Cheap text call: use this before taking a screenshot."),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties: map[string]any{},
			ExtraFields: map[string]any{
				"additionalProperties": false,
			},
		},
		Strict: anthropic.Bool(true),
	}}
}

func desktopPeekTool() anthropic.ToolUnionParam {
	return anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
		Name:        toolDesktopPeek,
		Description: anthropic.String("Capture one window's pixels by window id from desktop_windows, even when covered by another window (read-only; counts toward your screenshot budget). Minimized or other-workspace windows are unmapped."),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties: map[string]any{
				"id": map[string]any{"type": "string", "description": "Window id from desktop_windows (e.g. 0x1e00003)."},
			},
			Required: []string{"id"},
			ExtraFields: map[string]any{
				"additionalProperties": false,
			},
		},
		Strict: anthropic.Bool(true),
	}}
}

func desktopWindowTool() anthropic.ToolUnionParam {
	return anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
		Name:        toolDesktopWindow,
		Description: anthropic.String("Control one window on the shared desktop (focus, raise, minimize, maximize, unmaximize, fullscreen, close, move, resize, to_workspace)."),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties: map[string]any{
				"id": map[string]any{"type": "string", "description": "Window id from desktop_windows."},
				"action": map[string]any{
					"type": "string",
					"enum": []string{"focus", "raise", "minimize", "maximize", "unmaximize", "fullscreen", "close", "move", "resize", "to_workspace"},
				},
				"x":         map[string]any{"type": "integer", "description": "Target x pixel coordinate for move."},
				"y":         map[string]any{"type": "integer", "description": "Target y pixel coordinate for move."},
				"width":     map[string]any{"type": "integer", "description": "Target width in pixels for resize."},
				"height":    map[string]any{"type": "integer", "description": "Target height in pixels for resize."},
				"workspace": map[string]any{"type": "integer", "description": "Zero-based workspace index for to_workspace."},
			},
			Required: []string{"id", "action"},
			ExtraFields: map[string]any{
				"additionalProperties": false,
			},
		},
		Strict: anthropic.Bool(true),
	}}
}

func desktopOpenTool() anthropic.ToolUnionParam {
	return anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
		Name:        toolDesktopOpen,
		Description: anthropic.String("Open a URL (http/https) or a desktop application id on the shared desktop. Pass exactly one of url or app."),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties: map[string]any{
				"url": map[string]any{"type": "string", "description": "http:// or https:// URL to open."},
				"app": map[string]any{"type": "string", "description": "Desktop application id (e.g. xfce4-terminal or chromium)."},
			},
			ExtraFields: map[string]any{
				"additionalProperties": false,
			},
		},
		Strict: anthropic.Bool(true),
	}}
}

func desktopClipboardTool() anthropic.ToolUnionParam {
	return anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
		Name:        toolDesktopClipboard,
		Description: anthropic.String("Read or write the shared desktop clipboard (CLIPBOARD selection, up to 256 KiB)."),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties: map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"get", "set"}},
				"text":   map[string]any{"type": "string", "description": "Text to copy to the clipboard when action is set."},
			},
			Required: []string{"action"},
			ExtraFields: map[string]any{
				"additionalProperties": false,
			},
		},
		Strict: anthropic.Bool(true),
	}}
}

func runDesktopTool() anthropic.ToolUnionParam {
	return anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
		Name:        toolRunDesktop,
		Description: anthropic.String("Run one bash command as the desktop user on this bot's shared computer (with login PATH, Homebrew, browsers and tools installed on the desktop; at most 120 s). Refused while privacy pause is on."),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties: map[string]any{
				"command":    map[string]any{"type": "string", "description": fmt.Sprintf("Bash command to run (at most %d bytes).", maxActCommand)},
				"cwd":        map[string]any{"type": "string", "description": fmt.Sprintf("Optional absolute working directory (default is this chat's work dir, at most %d bytes).", maxActCwd)},
				"timeoutSec": map[string]any{"type": "integer", "description": fmt.Sprintf("Optional timeout in seconds (1 to %d; default %d).", maxRunDesktopTimeout, defaultRunDesktopTimeout)},
				"why":        map[string]any{"type": "string", "description": fmt.Sprintf("Why, in one sentence for the person (at most %d bytes).", maxActWhy)},
			},
			Required: []string{"command", "why"},
			ExtraFields: map[string]any{
				"additionalProperties": false,
			},
		},
		Strict: anthropic.Bool(true),
	}}
}

// toolResultBlock constructs an Anthropic tool_result content block supporting optional
// toolset_name and an optional base64 image alongside text.
func toolResultBlock(toolUseID, toolsetName, text string, img *toolImage, isError bool) anthropic.ContentBlockParamUnion {
	p := &anthropic.ToolResultBlockParam{
		ToolUseID: toolUseID,
		IsError:   anthropic.Bool(isError),
	}
	if toolsetName != "" {
		p.ToolsetName = anthropic.String(toolsetName)
	}
	if text != "" {
		p.Content = append(p.Content, anthropic.ToolResultBlockParamContentUnion{
			OfText: &anthropic.TextBlockParam{Text: text},
		})
	}
	if img != nil && img.Data != "" {
		mt := anthropic.Base64ImageSourceMediaTypeImagePNG
		if img.MediaType == "image/jpeg" {
			mt = anthropic.Base64ImageSourceMediaTypeImageJPEG
		}
		p.Content = append(p.Content, anthropic.ToolResultBlockParamContentUnion{
			OfImage: &anthropic.ImageBlockParam{
				Source: anthropic.ImageBlockParamSourceUnion{
					OfBase64: &anthropic.Base64ImageSourceParam{
						MediaType: mt,
						Data:      img.Data,
					},
				},
			},
		})
	}
	return anthropic.ContentBlockParamUnion{OfToolResult: p}
}

// budgetExhaustedMessage returns the screenshot-budget error text for either the Captain or a member.
func (t *turn) budgetExhaustedMessage(task int) string {
	if task >= 0 {
		return "Screenshot budget of this task used; report what you did and what is left"
	}
	if t.council != nil && t.council.desktopMember() != nil {
		return "Screenshot budget of this turn used; convene " + t.council.desktopMember().Slug + " for further desktop work"
	}
	return "Screenshot budget of this turn used; report what you saw and what is left"
}

// computerEventInput builds the sanitized tool_call event input for a computer_toolset member:
// {"action": "<member>", ...}, with typed text cut to 200 chars and secret-masked.
func computerEventInput(action string, raw json.RawMessage) map[string]any {
	out := map[string]any{"action": action}
	var m map[string]any
	if len(raw) > 0 && json.Unmarshal(raw, &m) == nil {
		for k, v := range m {
			if k == "action" {
				continue
			}
			if s, ok := v.(string); ok {
				s = redact.Text(s)
				if action == "type" || utf8.RuneCountInString(s) > maxDesktopEventText {
					s = cutRunesEllipsis(s, maxDesktopEventText)
				}
				out[k] = s
				continue
			}
			out[k] = v
		}
	}
	return out
}

// toolEventInput formats a non-computer tool's input for EventToolCall, masking secrets in
// clipboard writes so secrets never land in council event logs.
func toolEventInput(name string, raw json.RawMessage) any {
	if name == toolDesktopClipboard {
		var in struct {
			Action string `json:"action"`
			Text   string `json:"text"`
		}
		if json.Unmarshal(raw, &in) == nil {
			out := map[string]any{"action": in.Action}
			if in.Text != "" {
				out["text"] = cutRunesEllipsis(redact.Text(in.Text), maxDesktopEventText)
			}
			return out
		}
	}
	return eventInput(raw)
}

func cutRunesEllipsis(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return cutRunes(s, maxRunes) + "…"
}

func parseWindowID(raw string) (uint32, error) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > maxDesktopIDBytes {
		return 0, errors.New("window id is required")
	}
	v, err := strconv.ParseUint(s, 0, 32)
	if err != nil || v == 0 {
		return 0, errors.New("invalid window id (use the hex id from desktop_windows, e.g. 0x1e00003)")
	}
	return uint32(v), nil
}

// computerBatchLabel builds a short human-readable status label for noVNC's agent.json banner.
func computerBatchLabel(r *runRole, batch []toolUse) string {
	who := "TeknoirBot"
	if r != nil && strings.TrimSpace(r.Name) != "" {
		who = r.Name
	}
	if len(batch) == 1 {
		return who + ": " + batch[0].Name
	}
	return fmt.Sprintf("%s: %s (+%d)", who, batch[0].Name, len(batch)-1)
}

// computerResultSummary builds a short text-only summary for EventToolResult and Critic evidence.
// Image bytes never appear in summaries.
func computerResultSummary(action string, raw json.RawMessage, res desktop.ComputerResult) string {
	if !res.OK {
		msg := res.Error
		if msg == "" {
			msg = res.Text
		}
		return cutUTF8(redact.Text(msg), 240, "…")
	}
	if res.ImageBase64 != "" {
		if action == "zoom" {
			return fmt.Sprintf("zoom %dx%d", res.Width, res.Height)
		}
		return fmt.Sprintf("screenshot %dx%d", res.Width, res.Height)
	}
	switch action {
	case "left_click", "right_click", "middle_click", "double_click", "triple_click", "mouse_move":
		var in struct {
			Coordinate []int `json:"coordinate"`
		}
		if json.Unmarshal(raw, &in) == nil && len(in.Coordinate) == 2 {
			return fmt.Sprintf("%s (%d,%d)", action, in.Coordinate[0], in.Coordinate[1])
		}
		return action
	case "type":
		return "typed text"
	case "key", "hold_key":
		var in struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &in) == nil && strings.TrimSpace(in.Text) != "" {
			return action + " " + cutRunesEllipsis(redact.Text(in.Text), 40)
		}
		return action
	case "cursor_position":
		if res.Cursor != nil {
			return fmt.Sprintf("cursor (%d,%d)", res.Cursor[0], res.Cursor[1])
		}
		if strings.TrimSpace(res.Text) != "" {
			return cutUTF8(redact.Text(res.Text), 120, "…")
		}
	}
	if strings.TrimSpace(res.Text) != "" {
		return cutUTF8(redact.Text(res.Text), 120, "…")
	}
	return action + " ok"
}

// runComputerBatch executes a contiguous run of toolset_name=="computer" tool_use blocks in order
// through a single POST /v1/computer call, enforcing access level, XI2 availability, image budgets,
// stop-on-first-failure, redaction, and event emission. Returns ok=false only if ctx ended.
func (t *turn) runComputerBatch(
	ctx context.Context,
	r *runRole,
	task int,
	batch []toolUse,
	imgBudget *imageBudget,
) ([]anthropic.ContentBlockParamUnion, []evidence, bool) {
	// Emit tool_call events for every block in the batch up front, in order.
	for _, b := range batch {
		data := map[string]any{
			"member": r.wire,
			"id":     b.ID,
			"tool":   toolComputer,
			"input":  computerEventInput(b.Name, b.Input),
		}
		if task >= 0 {
			data["task"] = task
		}
		t.poster.Emit(hub.EventToolCall, data)
	}

	failAll := func(firstMsg string) ([]anthropic.ContentBlockParamUnion, []evidence, bool) {
		out := make([]anthropic.ContentBlockParamUnion, 0, len(batch))
		ev := make([]evidence, 0, len(batch))
		for i, b := range batch {
			msg := firstMsg
			if i > 0 {
				msg = desktop.ErrEarlierFailed
			}
			data := map[string]any{"member": r.wire, "id": b.ID, "ok": false, "summary": msg}
			if task >= 0 {
				data["task"] = task
			}
			t.poster.Emit(hub.EventToolResult, data)
			if task >= 0 {
				ev = append(ev, evidence{Member: r.wire, ID: b.ID, Tool: toolComputer, Digest: msg})
			}
			out = append(out, toolResultBlock(b.ID, computerToolsetName, msg, nil, true))
		}
		return out, ev, true
	}

	cancelAll := func() ([]anthropic.ContentBlockParamUnion, []evidence, bool) {
		for _, b := range batch {
			data := map[string]any{"member": r.wire, "id": b.ID, "ok": false, "summary": "cancelled"}
			if task >= 0 {
				data["task"] = task
			}
			t.poster.Emit(hub.EventToolResult, data)
		}
		return nil, nil, false
	}

	if !t.offersDesktop(r, toolComputer) {
		return failAll(`"computer" is not a tool this council member may call`)
	}

	info, err := t.deskInfo(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return cancelAll()
		}
		return failAll("The shared desktop agent is not reachable: " + redact.Text(err.Error()))
	}

	allowAct := r.runLevel == tools.LevelCreator && info.XI2
	xi2Missing := r.runLevel == tools.LevelCreator && !info.XI2

	// Determine the prefix that passes local gates (screenshot budget and XI2 acting check) so we
	// stop before the first locally-refused action and never run actions past it.
	sendCount := len(batch)
	localStopMsg := ""
	remImages := imgBudget.remaining()
	for i, b := range batch {
		if xi2Missing && isComputerActMember(b.Name) {
			sendCount = i
			localStopMsg = "Desktop input monitoring (XI2) is unavailable; only look actions are allowed right now."
			break
		}
		if isComputerImageMember(b.Name) {
			if remImages <= 0 {
				sendCount = i
				localStopMsg = t.budgetExhaustedMessage(task)
				break
			}
			remImages--
		}
	}

	var agentResults []desktop.ComputerResult
	if sendCount > 0 {
		actions := make([]desktop.ComputerAction, sendCount)
		for i := 0; i < sendCount; i++ {
			inp := batch[i].Input
			if len(bytes.TrimSpace(inp)) == 0 {
				inp = json.RawMessage(`{}`)
			}
			actions[i] = desktop.ComputerAction{Name: batch[i].Name, Input: inp}
		}
		resp, cerr := t.d.cfg.Desk.Computer(ctx, desktop.ComputerRequest{
			Actions:  actions,
			Scale:    info.Scale,
			MaxWidth: desktop.MaxScreenshotWidth,
			AllowAct: &allowAct,
			Label:    computerBatchLabel(r, batch[:sendCount]),
		})
		if cerr != nil {
			if ctx.Err() != nil {
				return cancelAll()
			}
			return failAll("Desktop action failed: " + redact.Text(cerr.Error()))
		}
		agentResults = resp.Results
	}

	out := make([]anthropic.ContentBlockParamUnion, 0, len(batch))
	ev := make([]evidence, 0, len(batch))
	earlierFailed := false

	for i, b := range batch {
		var ar desktop.ComputerResult
		switch {
		case i < sendCount:
			if i < len(agentResults) {
				ar = agentResults[i]
			} else {
				ar = desktop.ComputerResult{Name: b.Name, OK: false, Error: desktop.ErrEarlierFailed}
			}
			if !ar.OK {
				earlierFailed = true
			}
		case i == sendCount && localStopMsg != "":
			if earlierFailed {
				ar = desktop.ComputerResult{Name: b.Name, OK: false, Error: desktop.ErrEarlierFailed}
			} else {
				ar = desktop.ComputerResult{Name: b.Name, OK: false, Error: localStopMsg}
				earlierFailed = true
			}
		default:
			ar = desktop.ComputerResult{Name: b.Name, OK: false, Error: desktop.ErrEarlierFailed}
		}

		isErr := !ar.OK
		summary := computerResultSummary(b.Name, b.Input, ar)
		var resultText string
		var resultImg *toolImage

		if isErr {
			// Keep exact toolset error text (e.g. ErrEarlierFailed, yield message) redacted.
			errText := ar.Error
			if errText == "" {
				errText = ar.Text
			}
			resultText = redact.Text(errText)
		} else if ar.ImageBase64 != "" {
			resultImg = &toolImage{Data: ar.ImageBase64, MediaType: ar.MediaType}
			warn := imgBudget.consume()
			meta := fmt.Sprintf("%s %dx%d", b.Name, ar.Width, ar.Height)
			if strings.TrimSpace(ar.Text) != "" {
				meta += ": " + redact.Text(ar.Text)
			}
			rendered, _ := tools.Render(toolComputer, tools.Output("desktop", meta), "")
			if warn != "" {
				rendered += "\n" + warn
			}
			resultText = rendered
		} else if ar.Cursor != nil {
			resultText = fmt.Sprintf("cursor (%d, %d)", ar.Cursor[0], ar.Cursor[1])
		} else if strings.TrimSpace(ar.Text) != "" {
			rendered, _ := tools.Render(toolComputer, tools.Output("desktop", redact.Text(ar.Text)), "")
			resultText = rendered
		} else {
			resultText = summary
		}

		data := map[string]any{"member": r.wire, "id": b.ID, "ok": !isErr, "summary": summary}
		if task >= 0 {
			data["task"] = task
		}
		t.poster.Emit(hub.EventToolResult, data)

		isAct := isComputerActMember(b.Name)
		if task >= 0 || isAct {
			e := evidence{Member: r.wire, ID: b.ID, Tool: toolComputer, Digest: summary}
			if isAct {
				e.Act = true
				e.Command = cutUTF8(summary, actEvidenceHead, "")
				if !isErr {
					z := 0
					e.Exit = &z
				}
			}
			if task >= 0 {
				ev = append(ev, e)
			} else {
				t.recordAct(e)
			}
		}

		out = append(out, toolResultBlock(b.ID, computerToolsetName, resultText, resultImg, isErr))
	}
	return out, ev, true
}

// desktopPeekCall executes desktop_peek, returning both text metadata and a base64 image.
func (t *turn) desktopPeekCall(ctx context.Context, r *runRole, task int, input json.RawMessage, imgBudget *imageBudget) (tools.Result, *toolImage, error) {
	if !t.offersDesktop(r, toolDesktopPeek) {
		return actError(`"desktop_peek" is not a tool this council member may call`), nil, nil
	}
	var in struct {
		ID string `json:"id"`
	}
	d := json.NewDecoder(bytes.NewReader(input))
	d.DisallowUnknownFields()
	if err := d.Decode(&in); err != nil {
		return actError(`give {"id": "0x1e00003"} from desktop_windows`), nil, nil
	}
	winID, err := parseWindowID(in.ID)
	if err != nil {
		return actError(err.Error()), nil, nil
	}
	if imgBudget.remaining() <= 0 {
		return actError(t.budgetExhaustedMessage(task)), nil, nil
	}
	resp, err := t.d.cfg.Desk.Peek(ctx, desktop.PeekRequest{
		ID:       winID,
		MaxWidth: desktop.MaxScreenshotWidth,
	})
	if err != nil {
		if ctx.Err() != nil {
			return tools.Result{}, nil, ctx.Err()
		}
		return actError("desktop_peek failed: " + redact.Text(err.Error())), nil, nil
	}
	if resp.ImageBase64 == "" {
		return actError("desktop_peek returned no image"), nil, nil
	}
	warn := imgBudget.consume()
	hexID := fmt.Sprintf("0x%x", resp.Window.ID)
	title := redact.Text(resp.Window.Title)
	meta := fmt.Sprintf("window %s (%dx%d) title=%q class=%q method=%s", hexID, resp.Width, resp.Height, title, redact.Text(resp.Window.Class), resp.Method)
	res := tools.Output("desktop", meta)
	res.Digest = fmt.Sprintf("peek %s %dx%d", hexID, resp.Width, resp.Height)
	if warn != "" {
		res.Lead = warn
	}
	return res, &toolImage{Data: resp.ImageBase64, MediaType: resp.MediaType}, nil
}

// desktopWindowView formats desktop.Window with a hex id string so the model passes exact ids to
// desktop_peek and desktop_window.
type desktopWindowView struct {
	ID         string       `json:"id"`
	Title      string       `json:"title"`
	Class      string       `json:"class,omitempty"`
	Instance   string       `json:"instance,omitempty"`
	PID        uint32       `json:"pid,omitempty"`
	Workspace  int          `json:"workspace"`
	Frame      desktop.Rect `json:"frame"`
	Client     desktop.Rect `json:"client"`
	Focused    bool         `json:"focused"`
	Minimized  bool         `json:"minimized"`
	Maximized  bool         `json:"maximized"`
	Above      bool         `json:"above"`
	Fullscreen bool         `json:"fullscreen"`
	Mapped     bool         `json:"mapped"`
}

// desktopWindowsCall executes desktop_windows (read + creator).
func (t *turn) desktopWindowsCall(ctx context.Context, r *runRole, input json.RawMessage) (tools.Result, error) {
	if !t.offersDesktop(r, toolDesktopWindows) {
		return actError(`"desktop_windows" is not a tool this council member may call`), nil
	}
	if trimmed := bytes.TrimSpace(input); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("{}")) {
		var m map[string]any
		if json.Unmarshal(trimmed, &m) != nil || len(m) > 0 {
			return actError("desktop_windows takes no arguments ({})"), nil
		}
	}
	wins, err := t.d.cfg.Desk.Windows(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return tools.Result{}, ctx.Err()
		}
		return actError("desktop_windows failed: " + redact.Text(err.Error())), nil
	}
	views := make([]desktopWindowView, len(wins))
	for i, w := range wins {
		views[i] = desktopWindowView{
			ID:         fmt.Sprintf("0x%x", w.ID),
			Title:      redact.Text(w.Title),
			Class:      redact.Text(w.Class),
			Instance:   redact.Text(w.Instance),
			PID:        w.PID,
			Workspace:  w.Workspace,
			Frame:      w.Frame,
			Client:     w.Client,
			Focused:    w.Focused,
			Minimized:  w.Minimized,
			Maximized:  w.Maximized,
			Above:      w.Above,
			Fullscreen: w.Fullscreen,
			Mapped:     w.Mapped,
		}
	}
	raw, _ := json.MarshalIndent(map[string]any{"windows": views}, "", "  ")
	res := tools.Output("desktop", redact.Text(string(raw)))
	res.Digest = fmt.Sprintf("%d window(s)", len(views))
	return res, nil
}

// desktopWindowCall executes desktop_window (creator only).
func (t *turn) desktopWindowCall(ctx context.Context, r *runRole, input json.RawMessage) (tools.Result, error) {
	if !t.offersDesktop(r, toolDesktopWindow) {
		return actError(`"desktop_window" is not a tool this council member may call`), nil
	}
	var in struct {
		ID        string `json:"id"`
		Action    string `json:"action"`
		X         int    `json:"x"`
		Y         int    `json:"y"`
		Width     int    `json:"width"`
		Height    int    `json:"height"`
		Workspace int    `json:"workspace"`
	}
	d := json.NewDecoder(bytes.NewReader(input))
	d.DisallowUnknownFields()
	if err := d.Decode(&in); err != nil {
		return actError(`give {"id": "0x...", "action": "focus|raise|minimize|maximize|unmaximize|fullscreen|close|move|resize|to_workspace"}`), nil
	}
	winID, err := parseWindowID(in.ID)
	if err != nil {
		return actError(err.Error()), nil
	}
	switch in.Action {
	case "focus", "raise", "minimize", "maximize", "unmaximize", "fullscreen", "close", "move", "resize", "to_workspace":
	default:
		return actError("unknown window action: " + cutUTF8(in.Action, 32, "…")), nil
	}
	req := desktop.WindowActionRequest{
		ID:        winID,
		Action:    in.Action,
		X:         in.X,
		Y:         in.Y,
		W:         in.Width,
		H:         in.Height,
		Workspace: in.Workspace,
	}
	if err := t.d.cfg.Desk.WindowAction(ctx, req); err != nil {
		if ctx.Err() != nil {
			return tools.Result{}, ctx.Err()
		}
		return actError("desktop_window failed: " + redact.Text(err.Error())), nil
	}
	msg := fmt.Sprintf("window 0x%x: %s ok", winID, in.Action)
	z := 0
	return tools.Result{Text: msg, Digest: msg, Exit: &z}, nil
}

// desktopOpenCall executes desktop_open (creator only).
func (t *turn) desktopOpenCall(ctx context.Context, r *runRole, input json.RawMessage) (tools.Result, error) {
	if !t.offersDesktop(r, toolDesktopOpen) {
		return actError(`"desktop_open" is not a tool this council member may call`), nil
	}
	var in struct {
		URL string `json:"url"`
		App string `json:"app"`
	}
	d := json.NewDecoder(bytes.NewReader(input))
	d.DisallowUnknownFields()
	if err := d.Decode(&in); err != nil {
		return actError(`give {"url": "https://..."} or {"app": "xfce4-terminal"}`), nil
	}
	urlStr := strings.TrimSpace(in.URL)
	appStr := strings.TrimSpace(in.App)
	if (urlStr == "") == (appStr == "") {
		return actError("pass exactly one of url or app"), nil
	}
	if len(urlStr) > maxDesktopURLBytes || strings.IndexByte(urlStr, 0) >= 0 {
		return actError("url is invalid or too long"), nil
	}
	if len(appStr) > maxDesktopAppBytes || strings.IndexByte(appStr, 0) >= 0 {
		return actError("app is invalid or too long"), nil
	}
	if urlStr != "" && !strings.HasPrefix(strings.ToLower(urlStr), "http://") && !strings.HasPrefix(strings.ToLower(urlStr), "https://") {
		return actError("url must start with http:// or https://"), nil
	}
	if err := t.d.cfg.Desk.Open(ctx, desktop.OpenRequest{URL: urlStr, App: appStr}); err != nil {
		if ctx.Err() != nil {
			return tools.Result{}, ctx.Err()
		}
		return actError("desktop_open failed: " + redact.Text(err.Error())), nil
	}
	target := appStr
	if urlStr != "" {
		target = cutUTF8(redact.Text(urlStr), 120, "…")
	}
	msg := "opened " + target
	z := 0
	return tools.Result{Text: msg, Digest: msg, Exit: &z}, nil
}

// desktopClipboardCall executes desktop_clipboard (creator only).
func (t *turn) desktopClipboardCall(ctx context.Context, r *runRole, input json.RawMessage) (tools.Result, error) {
	if !t.offersDesktop(r, toolDesktopClipboard) {
		return actError(`"desktop_clipboard" is not a tool this council member may call`), nil
	}
	var in struct {
		Action string `json:"action"`
		Text   string `json:"text"`
	}
	d := json.NewDecoder(bytes.NewReader(input))
	d.DisallowUnknownFields()
	if err := d.Decode(&in); err != nil {
		return actError(`give {"action": "get"} or {"action": "set", "text": "..."}`), nil
	}
	switch in.Action {
	case "get":
		p, err := t.d.cfg.Desk.ReadClipboard(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return tools.Result{}, ctx.Err()
			}
			return actError("desktop_clipboard get failed: " + redact.Text(err.Error())), nil
		}
		res := tools.Output("desktop_clipboard", redact.Text(p.Text))
		res.ActRead = true
		return res, nil
	case "set":
		if in.Text == "" {
			return actError("text is required when action is set"), nil
		}
		if len(in.Text) > desktop.MaxClipboardBytes {
			return actError(fmt.Sprintf("clipboard text exceeds %d bytes", desktop.MaxClipboardBytes)), nil
		}
		if err := t.d.cfg.Desk.SetClipboard(ctx, desktop.ClipboardPayload{Text: in.Text}); err != nil {
			if ctx.Err() != nil {
				return tools.Result{}, ctx.Err()
			}
			return actError("desktop_clipboard set failed: " + redact.Text(err.Error())), nil
		}
		msg := fmt.Sprintf("clipboard updated (%d bytes)", len(in.Text))
		z := 0
		return tools.Result{Text: msg, Digest: msg, Exit: &z}, nil
	default:
		return actError(`action must be "get" or "set"`), nil
	}
}

// desktopInput is one run_desktop input.
type desktopInput struct {
	Command    string `json:"command"`
	Cwd        string `json:"cwd"`
	TimeoutSec int    `json:"timeoutSec"`
	Why        string `json:"why"`
}

// parseRunDesktop validates a run_desktop input: command 1..16384 bytes (no NUL), optional absolute
// cwd <= 4096 bytes, optional timeoutSec 1..120, and a non-empty why <= 500 bytes.
func parseRunDesktop(input json.RawMessage) (desktopInput, error) {
	var in desktopInput
	d := json.NewDecoder(bytes.NewReader(input))
	d.DisallowUnknownFields()
	if err := d.Decode(&in); err != nil {
		return in, errors.New(`give {"command": "ls -la", "why": "why the person asked"}`)
	}
	switch {
	case in.Command == "":
		return in, errors.New("command is empty")
	case len(in.Command) > maxActCommand:
		return in, fmt.Errorf("command is %d bytes, and it may be %d", len(in.Command), maxActCommand)
	case strings.IndexByte(in.Command, 0) >= 0:
		return in, errors.New("command has a NUL byte")
	case len(in.Cwd) > maxActCwd:
		return in, fmt.Errorf("cwd is %d bytes, and it may be %d", len(in.Cwd), maxActCwd)
	case in.Cwd != "" && !filepath.IsAbs(in.Cwd):
		return in, errors.New("cwd must be an absolute path")
	case in.Cwd != "" && strings.IndexByte(in.Cwd, 0) >= 0:
		return in, errors.New("cwd has a NUL byte")
	case in.TimeoutSec != 0 && (in.TimeoutSec < minActTimeout || in.TimeoutSec > maxRunDesktopTimeout):
		return in, fmt.Errorf("timeoutSec is %d, and it is %d to %d", in.TimeoutSec, minActTimeout, maxRunDesktopTimeout)
	}
	if err := checkWhy(in.Why); err != nil {
		return in, err
	}
	return in, nil
}

// runDesktop executes one bash command inside the shared desktop container as the desktop user
// with login env, privacy-pause enforcement, TEKNOIRBOT_TURN set (keeping inCouncilTurn true),
// and redacted/untrusted output wrapping.
func (t *turn) runDesktop(ctx context.Context, r *runRole, input json.RawMessage) (tools.Result, error) {
	in, err := parseRunDesktop(input)
	if err != nil {
		return actError(err.Error()), nil
	}
	dir := in.Cwd
	if dir == "" {
		dir, err = t.actWorkDir()
		if err != nil {
			if errors.Is(err, coder.ErrWorkdirConflict) {
				t.cancel(coder.ErrWorkdirConflict)
			}
			return actError(err.Error()), nil
		}
	}
	timeoutSec := in.TimeoutSec
	if timeoutSec == 0 {
		timeoutSec = defaultRunDesktopTimeout
	}
	left := t.D.Sub(t.d.cfg.Now()) - actApprovalMargin
	if left <= 0 {
		return actError("the turn has no time left for a command"), nil
	}
	if leftSec := int(left.Seconds()); leftSec < timeoutSec {
		if leftSec < 1 {
			leftSec = 1
		}
		timeoutSec = leftSec
	}

	req := desktop.ExecRequest{
		Argv: []string{"/bin/bash", "-c", in.Command},
		Dir:  dir,
		Env: map[string]string{
			"TEKNOIRBOT_TURN":    t.work.ID,
			"TEKNOIRBOT_MEMBER":  r.wire,
			"TNCTL_BOT_KEY_FILE": "",
			"TEKNOIRBOT_API":     "",
			"TEKNOIRBOT_CLAIM":   "",
			"TNCTL_PROFILE":      "",
		},
		TimeoutSec:     timeoutSec,
		LoginEnv:       true,
		RespectPrivacy: true,
	}

	execCtx, cancelExec := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second+deskExecGrace)
	defer cancelExec()

	buf := &headBuffer{max: actOutputLimit}
	exit, execErr := t.d.cfg.Desk.Exec(execCtx, req, func(ch desktop.ExecChunk) {
		if ch.Out != "" {
			_, _ = buf.Write([]byte(ch.Out))
		}
		if ch.Err != "" {
			_, _ = buf.Write([]byte(ch.Err))
		}
	})
	if execErr != nil && ctx.Err() != nil {
		return tools.Result{}, ctx.Err()
	}
	if execErr != nil && errors.Is(execCtx.Err(), context.DeadlineExceeded) {
		exit = timeoutExit
		execErr = nil
	}
	if execErr != nil && exit == 1 && len(buf.buf) == 0 {
		return actError("run_desktop failed: " + redact.Text(execErr.Error())), nil
	}
	out := buf.String()
	if buf.dropped > 0 {
		out += fmt.Sprintf("\n(the output was cut: %d more bytes)", buf.dropped)
	}
	res := tools.Output("desktop", redact.Text(out))
	lead := fmt.Sprintf("exit %d", exit)
	if exit == timeoutExit {
		lead = fmt.Sprintf("exit %d (timed out)", exit)
	} else if execErr != nil {
		lead += " (" + redact.Text(execErr.Error()) + ")"
	}
	res.Lead = lead
	res.Exit = &exit
	return res, nil
}

// isDesktopActCall reports whether a non-computer desktop tool mutates desktop state for Critic evidence.
func isDesktopActCall(name string, input json.RawMessage) bool {
	switch name {
	case toolDesktopWindow, toolDesktopOpen:
		return true
	case toolDesktopClipboard:
		var in struct {
			Action string `json:"action"`
		}
		return json.Unmarshal(input, &in) == nil && in.Action == "set"
	}
	return false
}

// desktopEvidenceCommand returns a short summary of a desktop act call for Critic evidence.
func desktopEvidenceCommand(name string, input json.RawMessage) string {
	switch name {
	case toolDesktopWindow:
		var in struct {
			ID     string `json:"id"`
			Action string `json:"action"`
		}
		if json.Unmarshal(input, &in) == nil {
			return cutUTF8(in.Action+" "+in.ID, actEvidenceHead, "")
		}
	case toolDesktopOpen:
		var in struct {
			URL string `json:"url"`
			App string `json:"app"`
		}
		if json.Unmarshal(input, &in) == nil {
			if in.URL != "" {
				return cutUTF8("open "+redact.Text(in.URL), actEvidenceHead, "")
			}
			return cutUTF8("open "+in.App, actEvidenceHead, "")
		}
	case toolDesktopClipboard:
		return "clipboard set"
	}
	return name
}
