//go:build unix

package desktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"math/bits"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/composite"
	"github.com/jezek/xgb/xproto"
	"github.com/jezek/xgb/xtest"
)

const (
	x11KeyPress      byte = 2
	x11KeyRelease    byte = 3
	x11ButtonPress   byte = 4
	x11ButtonRelease byte = 5
	x11MotionNotify  byte = 6
)

var validDesktopIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// X11Config configures a direct X11 Backend connection.
type X11Config struct {
	Display        string
	XAuth          string
	Version        string
	EagerComposite bool // redirect subwindows at startup (used by desk-agent serve; lazy otherwise)
	Logf           func(format string, args ...any)
}

// X11Backend implements Backend directly against an X11 server (Xtigervnc or Xvfb)
// using pure-Go xgb plus the dedicated XI2 wire monitor.
type X11Backend struct {
	display string
	xauth   string
	version string
	logf    func(format string, args ...any)

	conn                *xgb.Conn
	setup               *xproto.SetupInfo
	screen              *xproto.ScreenInfo
	root                xproto.Window
	depth               byte
	redMask             uint32
	greenMask           uint32
	blueMask            uint32
	bpp                 int
	hasXTest            bool
	hasComposite        bool
	compositeRedirected bool
	xi2                 *xi2Monitor

	mu           sync.Mutex
	atoms        map[string]xproto.Atom
	heldKeys     map[byte]bool
	heldButtons  map[byte]bool
	spareKeycode xproto.Keycode
}

// NewX11Backend dials the X11 display, initializes XTEST and Composite Automatic
// redirection, and starts the dedicated XI2 raw-input monitor.
func NewX11Backend(cfg X11Config) (*X11Backend, error) {
	disp := strings.TrimSpace(cfg.Display)
	if disp == "" {
		disp = strings.TrimSpace(os.Getenv("DISPLAY"))
	}
	if disp == "" {
		return nil, errors.New("DISPLAY is not set")
	}
	xauth := strings.TrimSpace(cfg.XAuth)
	if xauth != "" {
		_ = os.Setenv("XAUTHORITY", xauth)
	} else {
		xauth = strings.TrimSpace(os.Getenv("XAUTHORITY"))
	}

	conn, err := xgb.NewConnDisplay(disp)
	if err != nil {
		return nil, fmt.Errorf("connect X11 %s: %w", disp, err)
	}
	setup := xproto.Setup(conn)
	screen := setup.DefaultScreen(conn)
	if screen == nil {
		conn.Close()
		return nil, errors.New("X11 display has no default screen")
	}

	rMask, gMask, bMask := findVisualMasks(screen, screen.RootVisual)
	bpp := findPixmapBPP(setup, screen.RootDepth)

	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	b := &X11Backend{
		display:     disp,
		xauth:       xauth,
		version:     cfg.Version,
		logf:        logf,
		conn:        conn,
		setup:       setup,
		screen:      screen,
		root:        screen.Root,
		depth:       screen.RootDepth,
		redMask:     rMask,
		greenMask:   gMask,
		blueMask:    bMask,
		bpp:         bpp,
		atoms:       make(map[string]xproto.Atom),
		heldKeys:    make(map[byte]bool),
		heldButtons: make(map[byte]bool),
	}

	if err := xtest.Init(conn); err == nil {
		b.hasXTest = true
	}
	if err := composite.Init(conn); err == nil {
		if _, err := composite.QueryVersion(conn, 0, 4).Reply(); err == nil {
			b.hasComposite = true
			if cfg.EagerComposite {
				if err := composite.RedirectSubwindowsChecked(conn, b.root, composite.RedirectAutomatic).Check(); err == nil {
					b.compositeRedirected = true
				} else {
					b.hasComposite = false
					logf("composite redirect failed: %v", err)
				}
			}
		}
	}
	if mon, err := startXI2Monitor(disp, xauth, logf); err == nil {
		b.xi2 = mon
	} else {
		logf("xi2 monitor unavailable: %v (human-input yield inactive)", err)
	}

	return b, nil
}

// Close closes the XI2 monitor and X11 connection.
func (b *X11Backend) Close() error {
	_ = b.ReleaseAll(context.Background())
	if b.xi2 != nil {
		_ = b.xi2.Close()
	}
	if b.conn != nil {
		b.conn.Close()
	}
	return nil
}

// HumanEvents returns the XI2 human-input channel (or nil if XI2 is unavailable).
func (b *X11Backend) HumanEvents() <-chan time.Time {
	if b.xi2 == nil {
		return nil
	}
	return b.xi2.Events()
}

func (b *X11Backend) atom(name string) (xproto.Atom, error) {
	if a, ok := b.atoms[name]; ok {
		return a, nil
	}
	rep, err := xproto.InternAtom(b.conn, false, uint16(len(name)), name).Reply()
	if err != nil {
		return 0, err
	}
	b.atoms[name] = rep.Atom
	return rep.Atom, nil
}

// Info returns current display geometry, workspaces, and active extensions.
func (b *X11Backend) Info(_ context.Context) (Info, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	w := int(b.screen.WidthInPixels)
	h := int(b.screen.HeightInPixels)
	if geom, err := xproto.GetGeometry(b.conn, xproto.Drawable(b.root)).Reply(); err == nil {
		w = int(geom.Width)
		h = int(geom.Height)
	}
	scale, sw, sh := ComputeScale(w, h, MaxScreenshotWidth)
	numWS := b.getCard32Prop(b.root, "_NET_NUMBER_OF_DESKTOPS", 1)
	curWS := b.getCard32Prop(b.root, "_NET_CURRENT_DESKTOP", 0)
	return Info{
		Width:            w,
		Height:           h,
		Depth:            int(b.depth),
		Scale:            scale,
		ScaledWidth:      sw,
		ScaledHeight:     sh,
		Workspaces:       int(numWS),
		CurrentWorkspace: int(curWS),
		Composite:        b.hasComposite,
		XI2:              b.xi2 != nil && b.xi2.Alive(),
		Version:          b.version,
		Display:          b.display,
	}, nil
}

// Screenshot captures the full root framebuffer via GetImage.
func (b *X11Backend) Screenshot(_ context.Context) (image.Image, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.captureDrawable(xproto.Drawable(b.root))
}

func (b *X11Backend) captureDrawable(drawable xproto.Drawable) (image.Image, error) {
	geom, err := xproto.GetGeometry(b.conn, drawable).Reply()
	if err != nil {
		return nil, fmt.Errorf("get geometry: %w", err)
	}
	w, h := int(geom.Width), int(geom.Height)
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("drawable has empty geometry %dx%d", w, h)
	}
	rep, err := xproto.GetImage(b.conn, xproto.ImageFormatZPixmap, drawable, 0, 0, geom.Width, geom.Height, 0xffffffff).Reply()
	if err != nil {
		return nil, fmt.Errorf("get image: %w", err)
	}
	return b.decodeZPixmap(rep.Data, w, h, rep.Depth)
}

func (b *X11Backend) decodeZPixmap(data []byte, w, h int, depth byte) (*image.RGBA, error) {
	bpp := findPixmapBPP(b.setup, depth)
	bytesPerPixel := bpp / 8
	if bytesPerPixel < 3 {
		bytesPerPixel = 4
	}
	stride := w * bytesPerPixel
	if len(data) < stride*h {
		return nil, fmt.Errorf("short image data: got %d, need %d", len(data), stride*h)
	}
	rShift, rMax := maskShiftMax(b.redMask)
	gShift, gMax := maskShiftMax(b.greenMask)
	bShift, bMax := maskShiftMax(b.blueMask)
	lsb := b.setup.ImageByteOrder == xproto.ImageOrderLSBFirst

	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		rowOff := y * stride
		dstOff := y * img.Stride
		for x := 0; x < w; x++ {
			off := rowOff + x*bytesPerPixel
			var px uint32
			if bytesPerPixel == 4 {
				if lsb {
					px = binary.LittleEndian.Uint32(data[off : off+4])
				} else {
					px = binary.BigEndian.Uint32(data[off : off+4])
				}
			} else {
				if lsb {
					px = uint32(data[off]) | uint32(data[off+1])<<8 | uint32(data[off+2])<<16
				} else {
					px = uint32(data[off])<<16 | uint32(data[off+1])<<8 | uint32(data[off+2])
				}
			}
			r := scaleChannel((px&b.redMask)>>rShift, rMax)
			g := scaleChannel((px&b.greenMask)>>gShift, gMax)
			bl := scaleChannel((px&b.blueMask)>>bShift, bMax)
			img.Pix[dstOff+x*4] = r
			img.Pix[dstOff+x*4+1] = g
			img.Pix[dstOff+x*4+2] = bl
			img.Pix[dstOff+x*4+3] = 0xff
		}
	}
	return img, nil
}

// Windows returns all top-level EWMH client windows in stacking order.
func (b *X11Backend) Windows(_ context.Context) ([]Window, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.windowsLocked()
}

func (b *X11Backend) windowsLocked() ([]Window, error) {
	ids := b.getWindowListProp(b.root, "_NET_CLIENT_LIST_STACKING")
	if len(ids) == 0 {
		ids = b.getWindowListProp(b.root, "_NET_CLIENT_LIST")
	}
	active := b.getWindowProp(b.root, "_NET_ACTIVE_WINDOW")
	aHidden, _ := b.atom("_NET_WM_STATE_HIDDEN")
	aMaxV, _ := b.atom("_NET_WM_STATE_MAXIMIZED_VERT")
	aMaxH, _ := b.atom("_NET_WM_STATE_MAXIMIZED_HORZ")
	aAbove, _ := b.atom("_NET_WM_STATE_ABOVE")
	aFull, _ := b.atom("_NET_WM_STATE_FULLSCREEN")

	out := make([]Window, 0, len(ids))
	for _, wid := range ids {
		w := Window{
			ID:        uint32(wid),
			Title:     b.getWindowTitle(wid),
			PID:       b.getCard32Prop(wid, "_NET_WM_PID", 0),
			Workspace: b.getWindowWorkspace(wid),
			Focused:   wid == active,
		}
		w.Instance, w.Class = b.getWMClass(wid)
		if attrs, err := xproto.GetWindowAttributes(b.conn, wid).Reply(); err == nil {
			w.Mapped = attrs.MapState == xproto.MapStateViewable
		}
		states := b.getAtomListProp(wid, "_NET_WM_STATE")
		var maxV, maxH bool
		for _, st := range states {
			switch st {
			case aHidden:
				w.Minimized = true
			case aMaxV:
				maxV = true
			case aMaxH:
				maxH = true
			case aAbove:
				w.Above = true
			case aFull:
				w.Fullscreen = true
			}
		}
		w.Maximized = maxV && maxH

		if geom, err := xproto.GetGeometry(b.conn, xproto.Drawable(wid)).Reply(); err == nil {
			cx, cy := int(geom.X), int(geom.Y)
			if tr, err := xproto.TranslateCoordinates(b.conn, wid, b.root, 0, 0).Reply(); err == nil {
				cx, cy = int(tr.DstX), int(tr.DstY)
			}
			w.Client = Rect{X: cx, Y: cy, W: int(geom.Width), H: int(geom.Height)}
			w.Frame = w.Client
			if ext := b.getCard32ListProp(wid, "_NET_FRAME_EXTENTS"); len(ext) == 4 {
				left, right, top, bottom := int(ext[0]), int(ext[1]), int(ext[2]), int(ext[3])
				w.Frame = Rect{
					X: cx - left,
					Y: cy - top,
					W: int(geom.Width) + left + right,
					H: int(geom.Height) + top + bottom,
				}
			}
		}
		out = append(out, w)
	}
	return out, nil
}

// PeekWindow captures a single window's pixels, using Composite NameWindowPixmap when
// available (even when occluded) and falling back to raise-capture-restore otherwise.
func (b *X11Backend) PeekWindow(_ context.Context, id uint32) (image.Image, Window, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	wins, err := b.windowsLocked()
	if err != nil {
		return nil, Window{}, "", err
	}
	var target *Window
	for i := range wins {
		if wins[i].ID == id {
			target = &wins[i]
			break
		}
	}
	if target == nil {
		return nil, Window{}, "", fmt.Errorf("window 0x%x not found", id)
	}
	curWS := int(b.getCard32Prop(b.root, "_NET_CURRENT_DESKTOP", 0))
	if !target.Mapped || target.Minimized || (target.Workspace >= 0 && target.Workspace != curWS) {
		return nil, *target, "", fmt.Errorf("window 0x%x (%q) is minimized or on another workspace; use desktop_window focus first", id, target.Title)
	}

	wid := xproto.Window(id)
	frame := b.topLevelFrame(wid)

	if b.hasComposite {
		if !b.compositeRedirected {
			if err := composite.RedirectSubwindowsChecked(b.conn, b.root, composite.RedirectAutomatic).Check(); err == nil {
				b.compositeRedirected = true
			} else {
				b.hasComposite = false
			}
		}
	}
	if b.hasComposite {
		pixID, err := xproto.NewPixmapId(b.conn)
		if err == nil {
			if err := composite.NameWindowPixmapChecked(b.conn, frame, pixID).Check(); err == nil {
				defer func() { _ = xproto.FreePixmapChecked(b.conn, pixID).Check() }()
				if img, err := b.captureDrawable(xproto.Drawable(pixID)); err == nil {
					return img, *target, "composite", nil
				}
			}
		}
	}

	// Fallback when Composite backing pixmap is unavailable: raise, capture root crop, restore focus.
	prevActive := b.getWindowProp(b.root, "_NET_ACTIVE_WINDOW")
	_ = b.sendEWMHClientMsg(wid, "_NET_ACTIVE_WINDOW", 2, 0, uint32(prevActive), 0, 0)
	_ = xproto.ConfigureWindowChecked(b.conn, frame, xproto.ConfigWindowStackMode, []uint32{xproto.StackModeAbove}).Check()
	time.Sleep(100 * time.Millisecond)

	rootImg, err := b.captureDrawable(xproto.Drawable(b.root))
	if prevActive != 0 && prevActive != wid {
		_ = b.sendEWMHClientMsg(prevActive, "_NET_ACTIVE_WINDOW", 2, 0, uint32(wid), 0, 0)
	}
	if err != nil {
		return nil, *target, "", err
	}
	crop, err := CropImage(rootImg, target.Frame.X, target.Frame.Y, target.Frame.X+target.Frame.W, target.Frame.Y+target.Frame.H)
	if err != nil {
		return nil, *target, "", err
	}
	return crop, *target, "raise_restore", nil
}

func (b *X11Backend) topLevelFrame(w xproto.Window) xproto.Window {
	cur := w
	for depth := 0; depth < 16; depth++ {
		qt, err := xproto.QueryTree(b.conn, cur).Reply()
		if err != nil || qt.Parent == 0 || qt.Parent == b.root || qt.Parent == qt.Root {
			return cur
		}
		cur = qt.Parent
	}
	return cur
}

// WindowAction executes EWMH/ICCCM window management operations.
func (b *X11Backend) WindowAction(_ context.Context, req WindowActionRequest) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if req.ID == 0 {
		return errors.New("window id is required")
	}
	wid := xproto.Window(req.ID)
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "focus":
		if ws := b.getWindowWorkspace(wid); ws >= 0 {
			curWS := int(b.getCard32Prop(b.root, "_NET_CURRENT_DESKTOP", 0))
			if ws != curWS {
				_ = b.sendEWMHClientMsg(b.root, "_NET_CURRENT_DESKTOP", uint32(ws), 0, 0, 0, 0)
			}
		}
		return b.sendEWMHClientMsg(wid, "_NET_ACTIVE_WINDOW", 2, 0, 0, 0, 0)
	case "raise":
		frame := b.topLevelFrame(wid)
		return xproto.ConfigureWindowChecked(b.conn, frame, xproto.ConfigWindowStackMode, []uint32{xproto.StackModeAbove}).Check()
	case "minimize", "min":
		return b.sendEWMHClientMsg(wid, "WM_CHANGE_STATE", 3 /* IconicState */, 0, 0, 0, 0)
	case "maximize", "max":
		aV, err := b.atom("_NET_WM_STATE_MAXIMIZED_VERT")
		if err != nil {
			return err
		}
		aH, err := b.atom("_NET_WM_STATE_MAXIMIZED_HORZ")
		if err != nil {
			return err
		}
		return b.sendEWMHClientMsg(wid, "_NET_WM_STATE", 1 /* _NET_WM_STATE_ADD */, uint32(aV), uint32(aH), 2, 0)
	case "unmaximize":
		aV, err := b.atom("_NET_WM_STATE_MAXIMIZED_VERT")
		if err != nil {
			return err
		}
		aH, err := b.atom("_NET_WM_STATE_MAXIMIZED_HORZ")
		if err != nil {
			return err
		}
		return b.sendEWMHClientMsg(wid, "_NET_WM_STATE", 0 /* _NET_WM_STATE_REMOVE */, uint32(aV), uint32(aH), 2, 0)
	case "fullscreen":
		aF, err := b.atom("_NET_WM_STATE_FULLSCREEN")
		if err != nil {
			return err
		}
		return b.sendEWMHClientMsg(wid, "_NET_WM_STATE", 2 /* _NET_WM_STATE_TOGGLE */, uint32(aF), 0, 2, 0)
	case "close":
		return b.sendEWMHClientMsg(wid, "_NET_CLOSE_WINDOW", 0, 2, 0, 0, 0)
	case "move":
		flags := uint32(1<<8 | 1<<9 | 2<<12) // x, y, source=pager
		return b.sendEWMHClientMsg(wid, "_NET_MOVERESIZE_WINDOW", flags, uint32(int32(req.X)), uint32(int32(req.Y)), 0, 0)
	case "resize":
		if req.W <= 0 || req.H <= 0 {
			return errors.New("resize requires positive width and height")
		}
		flags := uint32(1<<10 | 1<<11 | 2<<12) // w, h, source=pager
		return b.sendEWMHClientMsg(wid, "_NET_MOVERESIZE_WINDOW", flags, 0, 0, uint32(req.W), uint32(req.H))
	case "to_workspace":
		return b.sendEWMHClientMsg(wid, "_NET_WM_DESKTOP", uint32(req.Workspace), 2, 0, 0, 0)
	default:
		return fmt.Errorf("unknown window action %q", req.Action)
	}
}

func (b *X11Backend) sendEWMHClientMsg(target xproto.Window, atomName string, d0, d1, d2, d3, d4 uint32) error {
	a, err := b.atom(atomName)
	if err != nil {
		return err
	}
	ev := xproto.ClientMessageEvent{
		Format: 32,
		Window: target,
		Type:   a,
		Data:   xproto.ClientMessageDataUnionData32New([]uint32{d0, d1, d2, d3, d4}),
	}
	mask := uint32(xproto.EventMaskSubstructureRedirect | xproto.EventMaskSubstructureNotify)
	return xproto.SendEventChecked(b.conn, false, b.root, mask, string(ev.Bytes())).Check()
}

// CursorPosition queries the current pointer position relative to the root window.
func (b *X11Backend) CursorPosition(_ context.Context) (int, int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rep, err := xproto.QueryPointer(b.conn, b.root).Reply()
	if err != nil {
		return 0, 0, err
	}
	return int(rep.RootX), int(rep.RootY), nil
}

// MouseMove moves the pointer to root pixel coordinates (x, y) via XTEST.
func (b *X11Backend) MouseMove(_ context.Context, x, y int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.hasXTest {
		return errors.New("XTEST extension not available")
	}
	return xtest.FakeInputChecked(b.conn, x11MotionNotify, 0, 0, b.root, int16(x), int16(y), 0).Check()
}

// MouseButton presses or releases an X11 mouse button (1=left, 2=middle, 3=right, 4..7=scroll).
func (b *X11Backend) MouseButton(_ context.Context, button byte, down bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.hasXTest {
		return errors.New("XTEST extension not available")
	}
	typ := x11ButtonRelease
	if down {
		typ = x11ButtonPress
		b.heldButtons[button] = true
	} else {
		delete(b.heldButtons, button)
	}
	return xtest.FakeInputChecked(b.conn, typ, button, 0, b.root, 0, 0, 0).Check()
}

// KeyCombo presses and releases a key or modifier+key combination (e.g. "ctrl+l", "Return").
func (b *X11Backend) KeyCombo(ctx context.Context, combo string) error {
	return b.HoldKey(ctx, combo, 0)
}

// HoldKey presses a key combo, holds it for d (interruptible by ctx), and releases in reverse order.
func (b *X11Backend) HoldKey(ctx context.Context, combo string, d time.Duration) error {
	syms, err := ParseKeyCombo(combo)
	if err != nil {
		return err
	}
	b.mu.Lock()
	if !b.hasXTest {
		b.mu.Unlock()
		return errors.New("XTEST extension not available")
	}
	km, err := b.loadKeymapLocked()
	if err != nil {
		b.mu.Unlock()
		return err
	}
	type step struct {
		code  byte
		shift bool
	}
	steps := make([]step, 0, len(syms))
	var tempBound bool
	for _, sym := range syms {
		kc, needShift, ok := km.lookup(sym)
		if !ok {
			if km.spare == 0 {
				b.mu.Unlock()
				return fmt.Errorf("no keycode available for keysym 0x%x (%q)", sym, combo)
			}
			if err := b.bindSpareKeycodeLocked(km.spare, xproto.Keysym(sym)); err != nil {
				b.mu.Unlock()
				return err
			}
			kc = byte(km.spare)
			needShift = false
			tempBound = true
		}
		steps = append(steps, step{code: kc, shift: needShift})
	}
	shiftKC, _, hasShift := km.lookup(xkShiftL)
	var pressed []byte
	press := func(kc byte) error {
		if err := xtest.FakeInputChecked(b.conn, x11KeyPress, kc, 0, b.root, 0, 0, 0).Check(); err != nil {
			return err
		}
		b.heldKeys[kc] = true
		pressed = append(pressed, kc)
		return nil
	}
	for _, st := range steps {
		if st.shift && hasShift && !b.heldKeys[shiftKC] {
			if err := press(shiftKC); err != nil {
				b.releaseSliceLocked(pressed)
				if tempBound {
					_ = b.bindSpareKeycodeLocked(km.spare, 0)
				}
				b.mu.Unlock()
				return err
			}
		}
		if err := press(st.code); err != nil {
			b.releaseSliceLocked(pressed)
			if tempBound {
				_ = b.bindSpareKeycodeLocked(km.spare, 0)
			}
			b.mu.Unlock()
			return err
		}
	}
	b.mu.Unlock()

	if d > 0 {
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}

	b.mu.Lock()
	b.releaseSliceLocked(pressed)
	if tempBound {
		_ = b.bindSpareKeycodeLocked(km.spare, 0)
	}
	b.mu.Unlock()
	return ctx.Err()
}

// TypeText types UTF-8 text via XTEST using the active keyboard map and a temporary
// spare keycode mapping for characters not present in the base map (no xdotool required).
func (b *X11Backend) TypeText(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	b.mu.Lock()
	if !b.hasXTest {
		b.mu.Unlock()
		return errors.New("XTEST extension not available")
	}
	km, err := b.loadKeymapLocked()
	if err != nil {
		b.mu.Unlock()
		return err
	}
	shiftKC, _, hasShift := km.lookup(xkShiftL)
	spareUsed := false
	defer func() {
		if spareUsed {
			_ = b.bindSpareKeycodeLocked(km.spare, 0)
		}
		b.mu.Unlock()
	}()

	text = strings.ReplaceAll(text, "\r\n", "\n")
	for _, r := range text {
		if err := ctx.Err(); err != nil {
			return err
		}
		sym := RuneToKeysym(r)
		kc, needShift, ok := km.lookup(sym)
		if !ok {
			if km.spare == 0 {
				return fmt.Errorf("cannot type character %q: no spare keycode", r)
			}
			if err := b.bindSpareKeycodeLocked(km.spare, xproto.Keysym(sym)); err != nil {
				return err
			}
			spareUsed = true
			kc = byte(km.spare)
			needShift = false
		}
		var pressed []byte
		if needShift && hasShift {
			if err := xtest.FakeInputChecked(b.conn, x11KeyPress, shiftKC, 0, b.root, 0, 0, 0).Check(); err != nil {
				return err
			}
			b.heldKeys[shiftKC] = true
			pressed = append(pressed, shiftKC)
		}
		if err := xtest.FakeInputChecked(b.conn, x11KeyPress, kc, 0, b.root, 0, 0, 0).Check(); err != nil {
			b.releaseSliceLocked(pressed)
			return err
		}
		b.heldKeys[kc] = true
		pressed = append(pressed, kc)
		b.releaseSliceLocked(pressed)
	}
	return nil
}

// ReleaseAll releases every held keyboard key and mouse button immediately.
func (b *X11Backend) ReleaseAll(_ context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.hasXTest || b.conn == nil {
		clear(b.heldKeys)
		clear(b.heldButtons)
		return nil
	}
	for kc := range b.heldKeys {
		_ = xtest.FakeInputChecked(b.conn, x11KeyRelease, kc, 0, b.root, 0, 0, 0).Check()
		delete(b.heldKeys, kc)
	}
	for btn := range b.heldButtons {
		_ = xtest.FakeInputChecked(b.conn, x11ButtonRelease, btn, 0, b.root, 0, 0, 0).Check()
		delete(b.heldButtons, btn)
	}
	return nil
}

func (b *X11Backend) releaseSliceLocked(pressed []byte) {
	for i := len(pressed) - 1; i >= 0; i-- {
		kc := pressed[i]
		_ = xtest.FakeInputChecked(b.conn, x11KeyRelease, kc, 0, b.root, 0, 0, 0).Check()
		delete(b.heldKeys, kc)
	}
}

type x11Keymap struct {
	bySym map[uint32]struct {
		code  byte
		shift bool
	}
	spare xproto.Keycode
}

func (km *x11Keymap) lookup(sym uint32) (byte, bool, bool) {
	e, ok := km.bySym[sym]
	return e.code, e.shift, ok
}

func (b *X11Backend) loadKeymapLocked() (*x11Keymap, error) {
	minKC := b.setup.MinKeycode
	maxKC := b.setup.MaxKeycode
	count := byte(int(maxKC) - int(minKC) + 1)
	rep, err := xproto.GetKeyboardMapping(b.conn, minKC, count).Reply()
	if err != nil {
		return nil, fmt.Errorf("get keyboard mapping: %w", err)
	}
	perKC := int(rep.KeysymsPerKeycode)
	km := &x11Keymap{
		bySym: make(map[uint32]struct {
			code  byte
			shift bool
		}, int(count)*2),
	}
	// Prefer unshifted column 0 first, then shifted column 1.
	for col := 0; col < 2 && col < perKC; col++ {
		for i := 0; i < int(count); i++ {
			kc := byte(int(minKC) + i)
			sym := uint32(rep.Keysyms[i*perKC+col])
			if sym == 0 {
				continue
			}
			if _, exists := km.bySym[sym]; !exists {
				km.bySym[sym] = struct {
					code  byte
					shift bool
				}{code: kc, shift: col == 1}
			}
		}
	}
	// Pick highest unused keycode as spare for dynamic Unicode typing.
	if b.spareKeycode != 0 {
		km.spare = b.spareKeycode
	} else {
		for i := int(count) - 1; i >= 0; i-- {
			allZero := true
			for col := 0; col < perKC; col++ {
				if rep.Keysyms[i*perKC+col] != 0 {
					allZero = false
					break
				}
			}
			if allZero {
				km.spare = xproto.Keycode(int(minKC) + i)
				b.spareKeycode = km.spare
				break
			}
		}
	}
	return km, nil
}

func (b *X11Backend) bindSpareKeycodeLocked(kc xproto.Keycode, sym xproto.Keysym) error {
	if err := xproto.ChangeKeyboardMappingChecked(b.conn, 1, kc, 1, []xproto.Keysym{sym}).Check(); err != nil {
		return err
	}
	_, _ = xproto.GetInputFocus(b.conn).Reply()
	time.Sleep(15 * time.Millisecond)
	return nil
}

// ReadClipboard reads the X11 CLIPBOARD selection via xclip, capped at MaxClipboardBytes.
func (b *X11Backend) ReadClipboard(ctx context.Context) (string, bool, error) {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "xclip", "-selection", "clipboard", "-o")
	cmd.Env = b.displayEnv()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &stdout, max: MaxClipboardBytes + 1}
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		// xclip exits 1 when clipboard is empty ("Error: target STRING not available").
		var ee *exec.ExitError
		msg := strings.ToLower(stderr.String())
		if errors.As(err, &ee) && (strings.Contains(msg, "not available") || strings.Contains(msg, "empty") || (stderr.Len() == 0 && stdout.Len() == 0)) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("read clipboard: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	raw := stdout.Bytes()
	truncated := false
	if len(raw) > MaxClipboardBytes {
		raw = raw[:MaxClipboardBytes]
		truncated = true
	}
	return string(raw), truncated, nil
}

// WriteClipboard writes text (capped at MaxClipboardBytes) to the X11 CLIPBOARD selection.
func (b *X11Backend) WriteClipboard(ctx context.Context, text string) error {
	if len(text) > MaxClipboardBytes {
		return fmt.Errorf("clipboard text exceeds %d bytes", MaxClipboardBytes)
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "xclip", "-selection", "clipboard", "-i")
	cmd.Env = b.displayEnv()
	cmd.Stdin = strings.NewReader(text)
	// xclip forks a background selection holder that inherits stdout/stderr unless closed/devnull.
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("write clipboard: %w", err)
	}
	return nil
}

// OpenURL validates rawURL and opens it via xdg-open on the display.
func (b *X11Backend) OpenURL(_ context.Context, rawURL string) error {
	uStr := strings.TrimSpace(rawURL)
	if uStr == "" || strings.HasPrefix(uStr, "-") {
		return errors.New("invalid URL")
	}
	for _, r := range uStr {
		if r < 0x20 || r == 0x7f {
			return errors.New("URL contains control characters")
		}
	}
	u, err := url.Parse(uStr)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "about":
	default:
		return fmt.Errorf("unsupported URL scheme %q (allowed: http, https, about)", u.Scheme)
	}
	cmd := exec.Command("xdg-open", uStr)
	cmd.Env = b.displayEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("xdg-open: %w", err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// OpenApp resolves a .desktop entry in ~/.local/share/applications or /usr/share/applications
// and launches its Exec command detached on the display.
func (b *X11Backend) OpenApp(_ context.Context, appID string) error {
	id := strings.TrimSpace(appID)
	if id == "" {
		return errors.New("app id is required")
	}
	if !strings.HasSuffix(id, ".desktop") {
		id += ".desktop"
	}
	if !validDesktopIDPattern.MatchString(id) || strings.Contains(id, "..") {
		return fmt.Errorf("invalid desktop application id %q", appID)
	}
	var dirs []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, ".local", "share", "applications"))
	}
	dirs = append(dirs, "/usr/share/applications", "/usr/local/share/applications")

	var desktopFile string
	for _, d := range dirs {
		p := filepath.Join(d, id)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			desktopFile = p
			break
		}
	}
	if desktopFile == "" {
		return fmt.Errorf("application %q not found in applications directories", appID)
	}
	argv, err := parseDesktopExec(desktopFile)
	if err != nil {
		return err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = b.displayEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("launch %s: %w", appID, err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func (b *X11Backend) displayEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if strings.HasPrefix(kv, "DISPLAY=") || strings.HasPrefix(kv, "XAUTHORITY=") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "DISPLAY="+b.display)
	if b.xauth != "" {
		out = append(out, "XAUTHORITY="+b.xauth)
	}
	return out
}

// --- X11 property helpers ---

func (b *X11Backend) getProp(w xproto.Window, name string, typ xproto.Atom) *xproto.GetPropertyReply {
	a, err := b.atom(name)
	if err != nil {
		return nil
	}
	rep, err := xproto.GetProperty(b.conn, false, w, a, typ, 0, 1024).Reply()
	if err != nil || rep.ValueLen == 0 {
		return nil
	}
	return rep
}

func (b *X11Backend) getCard32Prop(w xproto.Window, name string, def uint32) uint32 {
	rep := b.getProp(w, name, xproto.AtomCardinal)
	if rep == nil || len(rep.Value) < 4 {
		return def
	}
	return binary.LittleEndian.Uint32(rep.Value[:4])
}

func (b *X11Backend) getCard32ListProp(w xproto.Window, name string) []uint32 {
	rep := b.getProp(w, name, xproto.AtomCardinal)
	if rep == nil || rep.Format != 32 {
		return nil
	}
	n := len(rep.Value) / 4
	out := make([]uint32, n)
	for i := 0; i < n; i++ {
		out[i] = binary.LittleEndian.Uint32(rep.Value[i*4 : i*4+4])
	}
	return out
}

func (b *X11Backend) getWindowProp(w xproto.Window, name string) xproto.Window {
	rep := b.getProp(w, name, xproto.AtomWindow)
	if rep == nil || len(rep.Value) < 4 {
		return 0
	}
	return xproto.Window(binary.LittleEndian.Uint32(rep.Value[:4]))
}

func (b *X11Backend) getWindowListProp(w xproto.Window, name string) []xproto.Window {
	rep := b.getProp(w, name, xproto.AtomWindow)
	if rep == nil || rep.Format != 32 {
		return nil
	}
	n := len(rep.Value) / 4
	out := make([]xproto.Window, n)
	for i := 0; i < n; i++ {
		out[i] = xproto.Window(binary.LittleEndian.Uint32(rep.Value[i*4 : i*4+4]))
	}
	return out
}

func (b *X11Backend) getAtomListProp(w xproto.Window, name string) []xproto.Atom {
	rep := b.getProp(w, name, xproto.AtomAtom)
	if rep == nil || rep.Format != 32 {
		return nil
	}
	n := len(rep.Value) / 4
	out := make([]xproto.Atom, n)
	for i := 0; i < n; i++ {
		out[i] = xproto.Atom(binary.LittleEndian.Uint32(rep.Value[i*4 : i*4+4]))
	}
	return out
}

func (b *X11Backend) getWindowWorkspace(w xproto.Window) int {
	rep := b.getProp(w, "_NET_WM_DESKTOP", xproto.AtomCardinal)
	if rep == nil || len(rep.Value) < 4 {
		return 0
	}
	v := binary.LittleEndian.Uint32(rep.Value[:4])
	if v == 0xffffffff {
		return -1
	}
	return int(v)
}

func (b *X11Backend) getWindowTitle(w xproto.Window) string {
	if utf8Atom, err := b.atom("UTF8_STRING"); err == nil {
		if rep := b.getProp(w, "_NET_WM_NAME", utf8Atom); rep != nil {
			return strings.TrimRight(string(rep.Value), "\x00")
		}
	}
	if rep := b.getProp(w, "WM_NAME", xproto.GetPropertyTypeAny); rep != nil {
		return strings.TrimRight(string(rep.Value), "\x00")
	}
	return ""
}

func (b *X11Backend) getWMClass(w xproto.Window) (instance, class string) {
	rep := b.getProp(w, "WM_CLASS", xproto.AtomString)
	if rep == nil {
		return "", ""
	}
	parts := bytes.Split(bytes.TrimRight(rep.Value, "\x00"), []byte{0})
	if len(parts) >= 1 {
		instance = string(parts[0])
	}
	if len(parts) >= 2 {
		class = string(parts[1])
	}
	return instance, class
}

func findVisualMasks(screen *xproto.ScreenInfo, vid xproto.Visualid) (r, g, b uint32) {
	for _, d := range screen.AllowedDepths {
		for _, v := range d.Visuals {
			if v.VisualId == vid {
				return v.RedMask, v.GreenMask, v.BlueMask
			}
		}
	}
	return 0x00ff0000, 0x0000ff00, 0x000000ff
}

func findPixmapBPP(setup *xproto.SetupInfo, depth byte) int {
	for _, f := range setup.PixmapFormats {
		if f.Depth == depth {
			return int(f.BitsPerPixel)
		}
	}
	return 32
}

func maskShiftMax(mask uint32) (uint, uint32) {
	if mask == 0 {
		return 0, 255
	}
	shift := uint(bits.TrailingZeros32(mask))
	return shift, mask >> shift
}

func scaleChannel(val, maxVal uint32) uint8 {
	if maxVal == 0 || maxVal == 255 {
		return uint8(val)
	}
	return uint8((val*255 + maxVal/2) / maxVal)
}

type limitedWriter struct {
	w   io.Writer
	max int
	n   int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	orig := len(p)
	if l.n >= l.max {
		return orig, nil
	}
	rem := l.max - l.n
	if len(p) > rem {
		p = p[:rem]
	}
	nw, err := l.w.Write(p)
	l.n += nw
	if err != nil {
		return nw, err
	}
	return orig, nil
}

// parseDesktopExec parses the Exec= line of a freedesktop .desktop file.
func parseDesktopExec(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	inEntry := false
	var execLine string
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inEntry = (line == "[Desktop Entry]")
			continue
		}
		if !inEntry {
			continue
		}
		if strings.HasPrefix(line, "Exec=") {
			execLine = strings.TrimSpace(strings.TrimPrefix(line, "Exec="))
			break
		}
	}
	if execLine == "" {
		return nil, fmt.Errorf("%s has no Exec= entry", path)
	}
	tokens := splitDesktopExec(execLine)
	out := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		// Strip freedesktop field codes (%f, %F, %u, %U, %i, %c, %k, etc.).
		if len(tok) == 2 && tok[0] == '%' && tok[1] != '%' {
			continue
		}
		tok = strings.ReplaceAll(tok, "%%", "%")
		if tok != "" {
			out = append(out, tok)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s Exec= resolved to empty command", path)
	}
	return out, nil
}

func splitDesktopExec(s string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	escaped := false
	for _, r := range s {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
			continue
		}
		if r == '"' || r == '\'' {
			quote = r
			continue
		}
		if r == ' ' || r == '\t' {
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteRune(r)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// Keep unused color import away; color is used by image.go.
var _ color.Color
