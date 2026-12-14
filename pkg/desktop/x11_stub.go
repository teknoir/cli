//go:build !unix

package desktop

import "errors"

// X11Config configures a direct X11 Backend connection.
type X11Config struct {
	Display string
	XAuth   string
	Version string
}

// NewX11Backend returns an error on non-Unix platforms.
func NewX11Backend(X11Config) (Backend, error) {
	return nil, errors.New("X11 desktop control is only supported on Unix")
}
