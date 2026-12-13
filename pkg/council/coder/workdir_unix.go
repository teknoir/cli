//go:build unix

package coder

import (
	"os"
	"syscall"
)

// OpenNoFollow opens name within root read-only without following symlinks (O_NOFOLLOW).
func OpenNoFollow(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
}

// IsSingleLink reports whether fi has a link count of exactly 1 (rejecting hardlinks).
func IsSingleLink(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return st.Nlink == 1
}
