//go:build !unix

package coder

import (
	"errors"
	"os"
)

// OpenNoFollow opens name within root read-only after checking Lstat is a regular non-symlink file.
func OpenNoFollow(root *os.Root, name string) (*os.File, error) {
	st, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	return root.Open(name)
}

// IsSingleLink reports whether fi is a regular file on non-Unix platforms without Nlink.
func IsSingleLink(fi os.FileInfo) bool {
	return fi.Mode().IsRegular()
}
