package desktop

import (
	"context"
	"image"
	"time"
)

// Backend abstracts the X11 server, clipboard, and desktop launcher so the desk
// agent can be unit-tested deterministically over a fake backend and run live
// against Xtigervnc or Xvfb.
type Backend interface {
	Close() error
	Info(ctx context.Context) (Info, error)
	Screenshot(ctx context.Context) (image.Image, error)
	PeekWindow(ctx context.Context, id uint32) (img image.Image, win Window, method string, err error)
	Windows(ctx context.Context) ([]Window, error)
	WindowAction(ctx context.Context, req WindowActionRequest) error
	CursorPosition(ctx context.Context) (int, int, error)
	MouseMove(ctx context.Context, x, y int) error
	MouseButton(ctx context.Context, button byte, down bool) error
	KeyCombo(ctx context.Context, combo string) error
	HoldKey(ctx context.Context, combo string, d time.Duration) error
	TypeText(ctx context.Context, text string) error
	// ReleaseAll releases every mouse button and keyboard key currently held by
	// this backend (called on human yield, cancel, or batch abort).
	ReleaseAll(ctx context.Context) error
	ReadClipboard(ctx context.Context) (text string, truncated bool, err error)
	WriteClipboard(ctx context.Context, text string) error
	OpenURL(ctx context.Context, rawURL string) error
	OpenApp(ctx context.Context, appID string) error
	// HumanEvents emits a timestamp whenever non-XTEST human X11 input arrives.
	// May return nil when XI2 monitoring is unavailable.
	HumanEvents() <-chan time.Time
}
