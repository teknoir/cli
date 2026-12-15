package council

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/teknoir/cli/pkg/council/coder"
	"github.com/teknoir/cli/pkg/council/hub"
	"github.com/teknoir/cli/pkg/council/model"
	"github.com/teknoir/cli/pkg/council/relay"
	"github.com/teknoir/cli/pkg/council/tools"
	"github.com/teknoir/cli/pkg/desktop"
)

type fakeDesk struct {
	mu         sync.Mutex
	info       desktop.Info
	infoErr    error
	windows    []desktop.Window
	peekResp   desktop.PeekResponse
	peekErr    error
	compCalls  []desktop.ComputerRequest
	compFn     func(ctx context.Context, req desktop.ComputerRequest) (desktop.ComputerResponse, error)
	winActions []desktop.WindowActionRequest
	openCalls  []desktop.OpenRequest
	clipText   string
	execCalls  []desktop.ExecRequest
	execFn     func(ctx context.Context, req desktop.ExecRequest, onChunk func(desktop.ExecChunk)) (int, error)
}

func defaultFakeDesk() *fakeDesk {
	return &fakeDesk{
		info: desktop.Info{
			Width: 1280, Height: 800, Depth: 24,
			Scale: 1.0, ScaledWidth: 1280, ScaledHeight: 800,
			Workspaces: 2, Composite: true, XI2: true,
		},
		windows: []desktop.Window{
			{ID: 0x1e00003, Title: "Terminal Authorization: Bearer secret1234567890", Class: "xfce4-terminal", Mapped: true, Focused: true},
		},
		peekResp: desktop.PeekResponse{
			Window:      desktop.Window{ID: 0x1e00003, Title: "Terminal tbk1.abcdef0123456789", Class: "xfce4-terminal"},
			ImageBase64: "iVBORw0KGgo=",
			MediaType:   "image/png",
			Width:       640,
			Height:      480,
			Method:      "composite",
		},
		clipText: "copied Authorization: Bearer supersecret99999999",
	}
}

func (f *fakeDesk) Info(ctx context.Context) (desktop.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.info, f.infoErr
}

func (f *fakeDesk) Windows(ctx context.Context) ([]desktop.Window, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]desktop.Window(nil), f.windows...), nil
}

func (f *fakeDesk) WindowAction(ctx context.Context, req desktop.WindowActionRequest) error {
	f.mu.Lock()
	f.winActions = append(f.winActions, req)
	f.mu.Unlock()
	return nil
}

func (f *fakeDesk) Open(ctx context.Context, req desktop.OpenRequest) error {
	f.mu.Lock()
	f.openCalls = append(f.openCalls, req)
	f.mu.Unlock()
	return nil
}

func (f *fakeDesk) ReadClipboard(ctx context.Context) (desktop.ClipboardPayload, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return desktop.ClipboardPayload{Text: f.clipText}, nil
}

func (f *fakeDesk) SetClipboard(ctx context.Context, payload desktop.ClipboardPayload) error {
	f.mu.Lock()
	f.clipText = payload.Text
	f.mu.Unlock()
	return nil
}

func (f *fakeDesk) Peek(ctx context.Context, req desktop.PeekRequest) (desktop.PeekResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.peekResp, f.peekErr
}

func (f *fakeDesk) Computer(ctx context.Context, req desktop.ComputerRequest) (desktop.ComputerResponse, error) {
	f.mu.Lock()
	f.compCalls = append(f.compCalls, req)
	fn := f.compFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	res := make([]desktop.ComputerResult, len(req.Actions))
	for i, a := range req.Actions {
		r := desktop.ComputerResult{Name: a.Name, OK: true}
		if a.Name == "screenshot" || a.Name == "zoom" {
			r.ImageBase64 = "iVBORw0KGgo="
			r.MediaType = "image/png"
			r.Width = 1280
			r.Height = 800
		}
		res[i] = r
	}
	return desktop.ComputerResponse{Results: res, Scale: 1.0}, nil
}

func (f *fakeDesk) Exec(ctx context.Context, req desktop.ExecRequest, onChunk func(desktop.ExecChunk)) (int, error) {
	f.mu.Lock()
	f.execCalls = append(f.execCalls, req)
	fn := f.execFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req, onChunk)
	}
	if onChunk != nil {
		onChunk(desktop.ExecChunk{Out: "ok\n"})
	}
	return 0, nil
}

func desktopSnapshot(t *testing.T, level string, shared bool) *hub.Snapshot {
	t.Helper()
	baseLevel := level
	if baseLevel == tools.LevelNone {
		baseLevel = tools.LevelRead
	}
	snap := stdSnapshot(t, baseLevel)
	snap.Level = level
	snap.DesktopShared = shared
	if level == tools.LevelNone {
		snap.Lead.Tools = []string{"whoami"}
		for i := range snap.Members {
			snap.Members[i].Level = level
			if snap.Members[i].Runtime == runtimeInproc {
				snap.Members[i].Tools = []string{"whoami"}
			}
		}
	}
	leadTools := append([]string{}, snap.Lead.Tools...)
	if shared {
		snap.Lead.Groups = append(snap.Lead.Groups, "act", "desktop")
		switch level {
		case tools.LevelCreator:
			leadTools = append(leadTools, SharedDesktopToolNames()...)
			leadTools = append(leadTools, toolRunTnctl)
		case tools.LevelRead:
			leadTools = append(leadTools, toolComputer, toolDesktopWindows, toolDesktopPeek)
		}
	}
	snap.Lead.Level = level
	snap.Lead.Tools = leadTools

	opTools := []string{}
	if shared {
		switch level {
		case tools.LevelCreator:
			opTools = append(SharedDesktopToolNames(), toolRunTnctl)
		case tools.LevelRead:
			opTools = []string{toolComputer, toolDesktopWindows, toolDesktopPeek}
		}
	}
	opPersona := "the desktop operator"
	snap.Members = append(snap.Members, hub.RoleSnapshot{
		ID:           "tpl:operator",
		Version:      1,
		Slug:         "operator",
		Name:         "Desktop operator",
		Persona:      &opPersona,
		Description:  "sees and operates the shared desktop.",
		Instructions: "Work within screenshot budget.",
		Kind:         kindRole,
		Runtime:      runtimeInproc,
		Model:        "sonnet",
		Effort:       "high",
		Level:        level,
		Groups:       []string{"results", "act", "desktop"},
		Tools:        opTools,
		Results:      true,
		Budget:       &hub.RoleBudget{MaxToolRounds: 10, MaxTokens: 120000},
	})
	return snap
}

func makeDesktopTurn(t *testing.T, level string, shared bool, desk Desk, relayTokens *relay.TokenStore, relayURL string) (*turn, *fakePoster) {
	t.Helper()
	snap := desktopSnapshot(t, level, shared)
	work := newWork(kindAsk, "", "check the desktop")
	work.Council = snap
	work.ClaimID = "clm_desktop_test_1"
	work.Deadline = time.Now().Add(10 * time.Minute).UnixMilli()
	p := &fakePoster{}
	d, err := New(Config{
		Hub:         &fakeHub{},
		Model:       &fakeModel{t: t},
		Tools:       newFakeTools(),
		Coder:       &fakeCoder{},
		Whoami:      func(context.Context) (string, json.RawMessage, error) { return level, nil, nil },
		WorkRoot:    t.TempDir(),
		Desk:        desk,
		RelayTokens: relayTokens,
		RelayURL:    relayURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := newTurnCouncil(work, level, d.cfg.Tools.Names, d.book.names())
	if err != nil {
		t.Fatal(err)
	}
	tt := d.newTurn(work)
	c.deskDisabled = d.cfg.Desk == nil
	tt.council = c
	tt.poster = p
	return tt, p
}

func TestComputerToolsetParamPerLevelAndXI2(t *testing.T) {
	// At read, all 13 acting members are explicitly disabled and look members are enabled.
	desk := defaultFakeDesk()
	ttRead, _ := makeDesktopTurn(t, tools.LevelRead, true, desk, nil, "")
	params := ttRead.localToolsFor(ttRead.council.lead)
	if len(params) == 0 || params[0].OfComputerToolset20260801 == nil {
		t.Fatalf("expected computer_toolset_20260801 as first local tool, got %+v", params)
	}
	if params[len(params)-1].OfTool == nil {
		t.Fatalf("expected last tool to be a custom tool (carrying cache breakpoint), got %+v", params[len(params)-1])
	}
	raw, err := json.Marshal(params[0])
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	if obj["type"] != "computer_toolset_20260801" {
		t.Fatalf("type = %v, want computer_toolset_20260801", obj["type"])
	}
	cfgs := obj["configs"].(map[string]any)
	for _, look := range []string{"screenshot", "zoom", "cursor_position", "wait"} {
		m, ok := cfgs[look].(map[string]any)
		if !ok || m["enabled"] != true {
			t.Errorf("read config[%s] = %v, want enabled:true", look, cfgs[look])
		}
	}
	for _, act := range []string{
		"left_click", "right_click", "middle_click", "double_click", "triple_click",
		"left_click_drag", "left_mouse_down", "left_mouse_up", "mouse_move",
		"scroll", "type", "key", "hold_key",
	} {
		m, ok := cfgs[act].(map[string]any)
		if !ok || m["enabled"] != false {
			t.Errorf("read config[%s] = %v, want enabled:false", act, cfgs[act])
		}
	}

	// At creator with XI2=true, all 17 members (4 look + 13 act) are explicitly enabled.
	ttCreator, _ := makeDesktopTurn(t, tools.LevelCreator, true, desk, nil, "")
	cParams := ttCreator.localToolsFor(ttCreator.council.lead)
	rawCreator, _ := json.Marshal(cParams[0])
	var objCreator map[string]any
	_ = json.Unmarshal(rawCreator, &objCreator)
	cfgsCreator := objCreator["configs"].(map[string]any)
	all17 := []string{
		"screenshot", "zoom", "cursor_position", "wait",
		"left_click", "right_click", "middle_click", "double_click", "triple_click",
		"left_click_drag", "left_mouse_down", "left_mouse_up", "mouse_move",
		"scroll", "type", "key", "hold_key",
	}
	for _, member := range all17 {
		m, ok := cfgsCreator[member].(map[string]any)
		if !ok || m["enabled"] != true {
			t.Errorf("creator config[%s] = %v, want enabled:true", member, cfgsCreator[member])
		}
	}

	// At creator with XI2=false, acting members are withheld (look-only fallback).
	desk.info.XI2 = false
	noXI2Params := ttCreator.localToolsFor(ttCreator.council.lead)
	rawNoXI2, _ := json.Marshal(noXI2Params[0])
	if !strings.Contains(string(rawNoXI2), `"left_click":{"enabled":false}`) {
		t.Fatalf("creator with XI2=false should disable left_click, got %s", rawNoXI2)
	}
}

func TestComputerBatchMultimodalRedactionAndYieldStop(t *testing.T) {
	desk := defaultFakeDesk()
	desk.compFn = func(ctx context.Context, req desktop.ComputerRequest) (desktop.ComputerResponse, error) {
		if req.AllowAct == nil || !*req.AllowAct {
			t.Errorf("AllowAct = %v, want true", req.AllowAct)
		}
		if len(req.Actions) != 3 {
			t.Fatalf("expected 3 batched actions, got %d", len(req.Actions))
		}
		return desktop.ComputerResponse{
			Scale: 1.0,
			Results: []desktop.ComputerResult{
				{Name: "left_click", OK: true},
				{Name: "type", OK: false, Error: desktop.ErrYieldAbort},
				{Name: "screenshot", OK: false, Error: desktop.ErrEarlierFailed},
			},
			Yielded: true,
		}, nil
	}

	tt, poster := makeDesktopTurn(t, tools.LevelCreator, true, desk, nil, "")
	op := tt.council.member("operator")
	budget := newImageBudget(memberImageBudget, memberImageWarnAt)
	longSecret := "Authorization: Bearer superSecretToken123456789 " + strings.Repeat("a", 260)

	blocks := []toolUse{
		{ID: "tu_1", Name: "left_click", ToolsetName: "computer", Input: json.RawMessage(`{"coordinate":[100,200]}`)},
		{ID: "tu_2", Name: "type", ToolsetName: "computer", Input: json.RawMessage(`{"text":` + jsonText(longSecret) + `}`)},
		{ID: "tu_3", Name: "screenshot", ToolsetName: "computer", Input: json.RawMessage(`{}`)},
	}
	results, ev, ok := tt.runToolBlocksWithBudget(context.Background(), op, 0, blocks, nil, budget)
	if !ok {
		t.Fatal("runToolBlocksWithBudget returned ok=false")
	}
	if len(results) != 3 || len(ev) != 3 {
		t.Fatalf("got %d results, %d evidence, want 3/3", len(results), len(ev))
	}
	// Skipped screenshot must NOT consume image budget.
	if budget.remaining() != memberImageBudget {
		t.Fatalf("remaining budget = %d, want %d (skipped screenshot must not burn budget)", budget.remaining(), memberImageBudget)
	}
	// Every tool_result must carry toolset_name: "computer".
	for i, res := range results {
		b, _ := json.Marshal(res)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		if m["toolset_name"] != "computer" {
			t.Errorf("result[%d] missing toolset_name=computer: %s", i, b)
		}
	}
	// Exact required text for block 2 and 3.
	b2, _ := json.Marshal(results[1])
	b3, _ := json.Marshal(results[2])
	if !strings.Contains(string(b2), desktop.ErrYieldAbort) {
		t.Errorf("result[1] = %s, want %q", b2, desktop.ErrYieldAbort)
	}
	if !strings.Contains(string(b3), desktop.ErrEarlierFailed) {
		t.Errorf("result[2] = %s, want %q", b3, desktop.ErrEarlierFailed)
	}
	// Check events: typed text redacted & cut to <=200 runes, no raw secret in any event.
	for _, e := range poster.events {
		raw, _ := json.Marshal(e.Data)
		if strings.Contains(string(raw), "superSecretToken123456789") {
			t.Fatalf("secret leaked in event %s: %s", e.Type, raw)
		}
	}
}

func TestScreenshotBudgetMemberAndCaptain(t *testing.T) {
	desk := defaultFakeDesk()
	tt, poster := makeDesktopTurn(t, tools.LevelCreator, true, desk, nil, "")
	op := tt.council.member("operator")
	budget := newImageBudget(memberImageBudget, memberImageWarnAt)

	for i := 1; i <= 17; i++ {
		id := "tu_" + string(rune('a'+i))
		blocks := []toolUse{{ID: id, Name: "screenshot", ToolsetName: "computer", Input: json.RawMessage(`{}`)}}
		results, _, ok := tt.runToolBlocksWithBudget(context.Background(), op, 0, blocks, nil, budget)
		if !ok {
			t.Fatalf("iter %d returned ok=false", i)
		}
		raw, _ := json.Marshal(results[0])
		s := string(raw)
		switch i {
		case 14:
			if !strings.Contains(s, "2 screenshots left in this task: finish or report what is left") {
				t.Errorf("shot 14 missing warning: %s", s)
			}
			if !strings.Contains(s, `"type":"image"`) {
				t.Errorf("shot 14 missing image block: %s", s)
			}
		case 15:
			if !strings.Contains(s, "1 screenshot left in this task: finish or report what is left") {
				t.Errorf("shot 15 missing warning: %s", s)
			}
		case 17:
			if !strings.Contains(s, `"is_error":true`) || !strings.Contains(s, "Screenshot budget of this task used") {
				t.Errorf("shot 17 should fail with budget error: %s", s)
			}
			if strings.Contains(s, `"type":"image"`) {
				t.Errorf("shot 17 must not contain image: %s", s)
			}
		}
	}
	if len(desk.compCalls) != 16 {
		t.Fatalf("desk.Computer called %d times, want 16 (17th rejected locally)", len(desk.compCalls))
	}
	// Verify zero base64 image data ever leaked into EventToolResult.
	for _, e := range poster.events {
		raw, _ := json.Marshal(e.Data)
		if strings.Contains(string(raw), "iVBORw0KGgo=") {
			t.Fatalf("base64 image leaked into event %s", e.Type)
		}
	}

	// Captain cap is 3 (shared across screenshot + desktop_peek).
	for i := 1; i <= 3; i++ {
		_, _, ok := tt.runToolBlocks(context.Background(), tt.council.lead, -1, []toolUse{
			{ID: "cap_shot", Name: "screenshot", ToolsetName: "computer", Input: json.RawMessage(`{}`)},
		}, nil)
		if !ok {
			t.Fatal("captain shot failed")
		}
	}
	res4, _, ok := tt.runToolBlocks(context.Background(), tt.council.lead, -1, []toolUse{
		{ID: "cap_peek4", Name: toolDesktopPeek, Input: json.RawMessage(`{"id":"0x1e00003"}`)},
	}, nil)
	if !ok {
		t.Fatal("captain 4th peek returned ok=false")
	}
	raw4, _ := json.Marshal(res4[0])
	if !strings.Contains(string(raw4), `"is_error":true`) || !strings.Contains(string(raw4), "convene operator") {
		t.Fatalf("captain 4th image should fail naming operator: %s", raw4)
	}
}

func TestDesktopToolsValidationRedactionAndRunDesktop(t *testing.T) {
	desk := defaultFakeDesk()
	desk.execFn = func(ctx context.Context, req desktop.ExecRequest, onChunk func(desktop.ExecChunk)) (int, error) {
		if !req.LoginEnv || !req.RespectPrivacy {
			t.Errorf("run_desktop LoginEnv=%v RespectPrivacy=%v, want true/true", req.LoginEnv, req.RespectPrivacy)
		}
		if req.Env["TEKNOIRBOT_TURN"] == "" {
			t.Errorf("run_desktop must set TEKNOIRBOT_TURN so inCouncilTurn() stays true")
		}
		onChunk(desktop.ExecChunk{Out: "hello tbk1.abcdef0123456789\n"})
		return 0, nil
	}
	tt, poster := makeDesktopTurn(t, tools.LevelCreator, true, desk, nil, "")

	blocks := []toolUse{
		{ID: "w1", Name: toolDesktopWindows, Input: json.RawMessage(`{}`)},
		{ID: "p1", Name: toolDesktopPeek, Input: json.RawMessage(`{"id":"0x1e00003"}`)},
		{ID: "win1", Name: toolDesktopWindow, Input: json.RawMessage(`{"id":"0x1e00003","action":"focus"}`)},
		{ID: "o1", Name: toolDesktopOpen, Input: json.RawMessage(`{"url":"https://example.com"}`)},
		{ID: "o2", Name: toolDesktopOpen, Input: json.RawMessage(`{"url":"file:///etc/passwd"}`)},
		{ID: "c1", Name: toolDesktopClipboard, Input: json.RawMessage(`{"action":"get"}`)},
		{ID: "c2", Name: toolDesktopClipboard, Input: json.RawMessage(`{"action":"set","text":"Bearer secretClipToken9999999"}`)},
		{ID: "r1", Name: toolRunDesktop, Input: json.RawMessage(`{"command":"echo hi","why":"check desktop"}`)},
	}
	results, _, ok := tt.runToolBlocks(context.Background(), tt.council.lead, -1, blocks, nil)
	if !ok {
		t.Fatal("runToolBlocks returned ok=false")
	}

	// desktop_windows redacts title and wraps untrusted.
	txtW1 := results[0].OfToolResult.Content[0].OfText.Text
	if strings.Contains(txtW1, "secret1234567890") || !strings.Contains(txtW1, "<untrusted") {
		t.Errorf("desktop_windows result = %s", txtW1)
	}
	// desktop_peek returns multimodal image + redacted metadata.
	rawP1, _ := json.Marshal(results[1])
	if !strings.Contains(string(rawP1), `"type":"image"`) || strings.Contains(string(rawP1), "tbk1.abcdef0123456789") {
		t.Errorf("desktop_peek result = %s", rawP1)
	}
	// desktop_open refuses file://.
	rawO2, _ := json.Marshal(results[4])
	if !strings.Contains(string(rawO2), `"is_error":true`) {
		t.Errorf("desktop_open file:// should fail: %s", rawO2)
	}
	// desktop_clipboard get redacts secret.
	rawC1, _ := json.Marshal(results[5])
	if strings.Contains(string(rawC1), "supersecret99999999") {
		t.Errorf("clipboard get leaked secret: %s", rawC1)
	}
	// run_desktop redacts bot key.
	rawR1, _ := json.Marshal(results[7])
	if strings.Contains(string(rawR1), "tbk1.abcdef0123456789") || !strings.Contains(string(rawR1), "exit 0") {
		t.Errorf("run_desktop result = %s", rawR1)
	}
	// Critic evidence records run_desktop + desktop act calls so needCritique triggers.
	acts := tt.actEvidence()
	need, why := needCritique(false, false, false, nil, acts)
	if !need || why != "changes" {
		t.Errorf("needCritique = (%v, %q), want (true, changes); acts=%+v", need, why, acts)
	}
	// Clipboard set secret must not appear in EventToolCall.
	for _, e := range poster.events {
		raw, _ := json.Marshal(e.Data)
		if strings.Contains(string(raw), "secretClipToken9999999") {
			t.Fatalf("clipboard set secret leaked into event %s: %s", e.Type, raw)
		}
	}
}

func TestRunTnctlSharedModeKeyBoundaryAndRefusedDesktop(t *testing.T) {
	desk := defaultFakeDesk()
	tokens := relay.NewTokenStore(4, nil)
	var seenTok string
	var tokValidDuring bool
	desk.execFn = func(ctx context.Context, req desktop.ExecRequest, onChunk func(desktop.ExecChunk)) (int, error) {
		if len(req.Argv) == 0 || req.Argv[0] != defaultDeskTnctlBinary {
			t.Errorf("desk tnctl Argv[0] = %v, want %q", req.Argv, defaultDeskTnctlBinary)
		}
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			t.Error("runTnctlViaDesk passed context without daemon-side deadline")
		}
		seenTok = req.Env["TEKNOIRBOT_TASK_TOKEN"]
		_, tokValidDuring = tokens.Validate(seenTok)
		for _, blanked := range []string{"TNCTL_BOT_KEY_FILE", "TEKNOIRBOT_CLAIM", "TEKNOIRBOT_API", "TNCTL_PROFILE"} {
			if val, present := req.Env[blanked]; !present || val != "" {
				t.Errorf("Env[%q] = (%q, present=%v), want explicitly blanked \"\"", blanked, val, present)
			}
		}
		onChunk(desktop.ExecChunk{Out: "PLAY RECAP ok\n"})
		return 0, nil
	}

	tt, _ := makeDesktopTurn(t, tools.LevelCreator, true, desk, tokens, "http://127.0.0.1:8091")

	// 1. ansible-playbook routes through Desk.Exec with a short-lived relay task token (zero bot key).
	calledLocal := false
	var localDir string
	fakeActExec(t, func(_ context.Context, _ string, _ []string, _ []string, dir string, _ time.Duration) (int, string, bool, error) {
		calledLocal = true
		localDir = dir
		return 0, "ok", false, nil
	})
	resAns := tt.runTnctl(tt.council.lead, json.RawMessage(`{"args":["ansible-playbook","site.yml"],"why":"run playbook"}`))
	if resAns.IsError || calledLocal {
		t.Fatalf("ansible-playbook should route via desk agent, got err=%v local=%v text=%q", resAns.IsError, calledLocal, resAns.Text)
	}
	if !tokValidDuring || !strings.HasPrefix(seenTok, relay.TokenPrefix) {
		t.Fatalf("relay task token not valid during ansible-playbook exec: tok=%q valid=%v", seenTok, tokValidDuring)
	}
	if _, still := tokens.Validate(seenTok); still {
		t.Fatal("relay task token not revoked after ansible-playbook")
	}

	// 2. Normal run_tnctl runs locally with cwd in the private 0700 reportDir, NOT under WorkRoot,
	// and redacts secrets in output in shared mode.
	fakeActExec(t, func(_ context.Context, _ string, _ []string, _ []string, dir string, _ time.Duration) (int, string, bool, error) {
		calledLocal = true
		localDir = dir
		return 0, "ok tbk1.secretkey1234567890", false, nil
	})
	resGet := tt.runTnctl(tt.council.lead, json.RawMessage(`{"args":["robots","get"],"why":"list"}`))
	if resGet.IsError || !calledLocal {
		t.Fatalf("robots get failed: err=%v local=%v text=%q", resGet.IsError, calledLocal, resGet.Text)
	}
	if strings.Contains(resGet.Text, "tbk1.secretkey1234567890") {
		t.Fatalf("shared-mode run_tnctl output leaked secret: %q", resGet.Text)
	}
	if strings.HasPrefix(filepath.Clean(localDir), filepath.Clean(tt.d.cfg.WorkRoot)) {
		t.Fatalf("shared-mode run_tnctl ran with cwd %q inside WorkRoot %q", localDir, tt.d.cfg.WorkRoot)
	}

	// 3. run_tnctl refuses "tnctl desktop ...".
	resDesk := tt.runTnctl(tt.council.lead, json.RawMessage(`{"args":["desktop","windows"],"why":"list"}`))
	if !resDesk.IsError || !strings.Contains(resDesk.Text, `"tnctl desktop"`) {
		t.Fatalf("tnctl desktop should be refused via run_tnctl, got %+v", resDesk)
	}

	// 4. ansible-playbook fails closed if relay is missing in shared mode.
	ttNoRelay, _ := makeDesktopTurn(t, tools.LevelCreator, true, desk, nil, "")
	resFail := ttNoRelay.runTnctl(ttNoRelay.council.lead, json.RawMessage(`{"args":["ansible-playbook","site.yml"],"why":"run"}`))
	if !resFail.IsError {
		t.Fatalf("expected fail-closed without relay, got %+v", resFail)
	}
}

func TestDesktopSnapshotValidationAndOperatorDataRole(t *testing.T) {
	names := newFakeTools().Names
	// Shared=true at read accepts read desktop subset, refuses creator-only desktop tools.
	sRead := desktopSnapshot(t, tools.LevelRead, true)
	if err := validateSnapshot(sRead, newWork(kindAsk, "", "q"), names, skillNames); err != nil {
		t.Fatalf("valid read shared snapshot rejected: %v", err)
	}
	sReadBad := desktopSnapshot(t, tools.LevelRead, true)
	sReadBad.Lead.Tools = append(sReadBad.Lead.Tools, toolDesktopOpen)
	if err := validateSnapshot(sReadBad, newWork(kindAsk, "", "q"), names, skillNames); err == nil {
		t.Fatal("read snapshot with desktop_open should be rejected")
	}

	// Shared=false rejects any desktop tool or run_desktop.
	sOff := desktopSnapshot(t, tools.LevelCreator, false)
	sOff.Lead.Tools = append(sOff.Lead.Tools, toolComputer)
	if err := validateSnapshot(sOff, newWork(kindAsk, "", "q"), names, skillNames); err == nil {
		t.Fatal("non-shared snapshot with computer should be rejected")
	}
	sOffRun := desktopSnapshot(t, tools.LevelCreator, false)
	sOffRun.Lead.Tools = append(sOffRun.Lead.Tools, toolRunDesktop)
	if err := validateSnapshot(sOffRun, newWork(kindAsk, "", "q"), names, skillNames); err == nil {
		t.Fatal("non-shared snapshot with run_desktop should be rejected")
	}

	// operator is a dataRole (group "desktop"): not convenable at level none.
	ttNone, _ := makeDesktopTurn(t, tools.LevelNone, true, defaultFakeDesk(), nil, "")
	op := ttNone.council.member("operator")
	if op == nil || !op.dataRole() {
		t.Fatalf("operator should be a dataRole, got %+v", op)
	}
	if op.convenable() {
		t.Fatal("operator should not be convenable at level none")
	}
	if slices.Contains(ttNone.council.convenableEnum(), "operator") {
		t.Fatal("operator should be absent from convenableEnum at level none")
	}
}

func TestDesktopPromptsOnlyWhenShared(t *testing.T) {
	ttOff, _ := makeDesktopTurn(t, tools.LevelCreator, false, nil, nil, "")
	offSys := captainRouteSystem(factsOf("creator", nil, "Anders"), modeAuto, ttOff.council, testBook())
	if strings.Contains(offSys, "Desktop: you share") {
		t.Fatalf("non-shared prompt should not include desktop paragraph")
	}

	ttOn, _ := makeDesktopTurn(t, tools.LevelCreator, true, defaultFakeDesk(), nil, "")
	onSys := captainRouteSystem(factsOf("creator", nil, "Anders"), modeAuto, ttOn.council, testBook())
	if !strings.Contains(onSys, "Desktop: you share") || !strings.Contains(onSys, "Convene operator for GUI work") {
		t.Fatalf("shared Captain prompt missing desktop/operator guidance: %s", onSys)
	}
	if !strings.Contains(onSys, "run_desktop for commands on the shared desktop") || !strings.Contains(onSys, "teknoirbot-build") {
		t.Fatalf("shared Captain prompt missing run_desktop/teknoirbot-build clause: %s", onSys)
	}
	if strings.Contains(onSys, "teknoirbot-app-key") {
		t.Fatalf("shared Captain prompt without MQTTRelay should not include MQTT relay line: %s", onSys)
	}
	ttOn.council.mqttRelay = true
	onMQTTSys := captainRouteSystem(factsOf("creator", nil, "Anders"), modeAuto, ttOn.council, testBook())
	if !strings.Contains(onMQTTSys, "$TEKNOIRBOT_MQTT_RELAY/mqtt/stream") || !strings.Contains(onMQTTSys, "never tell anyone to run teknoirbot-app-key") {
		t.Fatalf("shared+mqttRelay Captain prompt missing keyless MQTT relay guidance: %s", onMQTTSys)
	}
	// Coder prompt stays unchanged when MQTTRelay is false, and carries keyless relay guidance when true.
	baseCoder := coderPromptFull("build a map", conveneTask{}, false, coderAccess{Level: tools.LevelCreator}, nil, nil, "")
	if strings.Contains(baseCoder, "TEKNOIRBOT_MQTT_RELAY") || strings.Contains(baseCoder, "teknoirbot-app-key") {
		t.Fatalf("two-pod Coder prompt should not include shared MQTT relay rule: %s", baseCoder)
	}
	sharedCoder := coderPromptFull("build a map", conveneTask{}, false, coderAccess{Level: tools.LevelCreator, MQTTRelay: true}, nil, nil, "")
	if !strings.Contains(sharedCoder, "$TEKNOIRBOT_MQTT_RELAY/mqtt/stream") || !strings.Contains(sharedCoder, "if a manifest in this directory uses them, replace it") {
		t.Fatalf("shared+mqttRelay Coder prompt missing keyless MQTT relay rule: %s", sharedCoder)
	}
	// Member-turn Coder (@coder) also carries the keyless MQTT relay rule only when shared+mqttRelay is active.
	ttMem, _ := makeDesktopTurn(t, tools.LevelCreator, true, defaultFakeDesk(), nil, "")
	ttMem.work.Kind = kindMember
	ttMem.work.Prompt = "@coder build a live GPS map"
	var gotMemberPrompts []string
	ttMem.d.cfg.Coder = &fakeCoder{run: func(_ context.Context, task coder.Task) coder.Report {
		gotMemberPrompts = append(gotMemberPrompts, task.Prompt)
		return coder.Report{State: coder.StateDone, Text: "ok"}
	}}
	cr := ttMem.council.coderRole()
	ttMem.coderTask(context.Background(), cr, 0, conveneTask{Member: "coder", Task: ttMem.work.Prompt}, false)
	ttMem.council.mqttRelay = true
	ttMem.coderTask(context.Background(), cr, 0, conveneTask{Member: "coder", Task: ttMem.work.Prompt}, false)
	if len(gotMemberPrompts) != 2 {
		t.Fatalf("expected 2 member coder prompts, got %d", len(gotMemberPrompts))
	}
	if strings.Contains(gotMemberPrompts[0], "TEKNOIRBOT_MQTT_RELAY") {
		t.Fatalf("member coder prompt without MQTTRelay should not include relay rule: %s", gotMemberPrompts[0])
	}
	if !strings.Contains(gotMemberPrompts[1], "$TEKNOIRBOT_MQTT_RELAY/mqtt/stream") || !strings.Contains(gotMemberPrompts[1], "if a manifest in this directory uses them, replace it") {
		t.Fatalf("member coder prompt with MQTTRelay missing relay rule: %s", gotMemberPrompts[1])
	}
	op := ttOn.council.member("operator")
	opSys := memberSystemWithDesktop(op, factsOf("creator", nil, "Anders"), op.runLevel, true, "", memberDesktopLine(op, true), ttOn.council.kitView(op), testBook())
	if !strings.Contains(opSys, "16-screenshot budget") {
		t.Fatalf("operator prompt missing screenshot budget guidance: %s", opSys)
	}

	// Consistency: when snapshot has DesktopShared=true but daemon has Desk=nil, desktop prompt
	// helpers must all report disabled consistently with desktopEnabled().
	ttNoDesk, _ := makeDesktopTurn(t, tools.LevelCreator, true, nil, nil, "")
	if ttNoDesk.council.leadHasDesktop() || ttNoDesk.council.leadRunsDesktop() || ttNoDesk.council.desktopMember() != nil {
		t.Fatalf("expected desktop helpers disabled when Desk==nil")
	}
	_ = errors.New
	_ = anthropic.Bool
	_ = model.ModelSonnet
}

func TestComputerBatchCancelEmitsResultsAndPeekRecoversPanic(t *testing.T) {
	// 1. Mid-batch context cancellation emits cancelled tool_result for every emitted tool_call.
	desk := defaultFakeDesk()
	ctx, cancel := context.WithCancel(context.Background())
	desk.compFn = func(cctx context.Context, req desktop.ComputerRequest) (desktop.ComputerResponse, error) {
		cancel()
		return desktop.ComputerResponse{}, cctx.Err()
	}
	tt, poster := makeDesktopTurn(t, tools.LevelCreator, true, desk, nil, "")
	blocks := []toolUse{
		{ID: "c1", Name: "left_click", ToolsetName: computerToolsetName, Input: json.RawMessage(`{"coordinate":[10,20]}`)},
		{ID: "c2", Name: "screenshot", ToolsetName: computerToolsetName, Input: json.RawMessage(`{}`)},
	}
	_, _, ok := tt.runToolBlocks(ctx, tt.council.lead, -1, blocks, nil)
	if ok {
		t.Fatal("expected runToolBlocks to return ok=false on cancel")
	}
	var calls, resCount int
	for _, e := range poster.events {
		switch e.Type {
		case hub.EventToolCall:
			calls++
		case hub.EventToolResult:
			resCount++
			if m, _ := e.Data.(map[string]any); m["summary"] != "cancelled" {
				t.Errorf("cancelled tool_result summary = %v, want cancelled", m["summary"])
			}
		}
	}
	if calls != 2 || resCount != 2 {
		t.Fatalf("calls=%d results=%d, want 2/2", calls, resCount)
	}

	// 2. desktop_peek recovers from a panic in Desk.Peek without crashing the daemon.
	ttPanic, _ := makeDesktopTurn(t, tools.LevelCreator, true, panicPeekDesk{fakeDesk: defaultFakeDesk()}, nil, "")
	res, _, ok := ttPanic.runToolBlocks(context.Background(), ttPanic.council.lead, -1, []toolUse{
		{ID: "p1", Name: toolDesktopPeek, Input: json.RawMessage(`{"id":"0x1e00003"}`)},
	}, nil)
	if !ok || len(res) != 1 || res[0].OfToolResult == nil || !res[0].OfToolResult.IsError.Value {
		t.Fatalf("expected recovered error tool_result, got ok=%v res=%+v", ok, res)
	}

	// 3. run_desktop uses /bin/bash, blanks sensitive env vars, and passes a context deadline.
	deskRun := defaultFakeDesk()
	var seenReq desktop.ExecRequest
	var seenDeadline bool
	deskRun.execFn = func(cctx context.Context, req desktop.ExecRequest, onChunk func(desktop.ExecChunk)) (int, error) {
		seenReq = req
		_, seenDeadline = cctx.Deadline()
		onChunk(desktop.ExecChunk{Out: "hi\n"})
		return 0, nil
	}
	ttRun, _ := makeDesktopTurn(t, tools.LevelCreator, true, deskRun, nil, "")
	resRun, err := ttRun.runDesktop(context.Background(), ttRun.council.lead, json.RawMessage(`{"command":"echo hi","why":"check","timeoutSec":5}`))
	if err != nil || resRun.IsError {
		t.Fatalf("runDesktop failed: err=%v res=%+v", err, resRun)
	}
	if len(seenReq.Argv) == 0 || seenReq.Argv[0] != "/bin/bash" {
		t.Errorf("run_desktop Argv[0] = %v, want /bin/bash", seenReq.Argv)
	}
	if !seenDeadline {
		t.Error("run_desktop passed context without daemon-side deadline")
	}
	for _, blanked := range []string{"TNCTL_BOT_KEY_FILE", "TEKNOIRBOT_CLAIM", "TEKNOIRBOT_API", "TNCTL_PROFILE"} {
		if val, present := seenReq.Env[blanked]; !present || val != "" {
			t.Errorf("run_desktop Env[%q] = (%q, present=%v), want explicitly blanked \"\"", blanked, val, present)
		}
	}
}

type panicPeekDesk struct {
	*fakeDesk
}

func (panicPeekDesk) Peek(context.Context, desktop.PeekRequest) (desktop.PeekResponse, error) {
	panic("simulated peek panic")
}
