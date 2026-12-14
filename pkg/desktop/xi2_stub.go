//go:build !unix

package desktop

import "errors"

type xi2Monitor struct{}

func startXI2Monitor(_, _ string) (*xi2Monitor, error) {
	return nil, errors.New("XI2 monitoring is only supported on Unix")
}
