//go:build !unix

package coder

import (
	"fmt"
	"os"
)

// OpenNoFollow opens name within root read-only after checking Lstat is not a symlink.
func OpenNoFollow(root *os.Root, name string) (*os.File, error) {
	st, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s: symlink not allowed", name)
	}
	return root.Open(name)
}

// IsSingleLink reports whether fi is a regular file on non-Unix platforms without Nlink.
func IsSingleLink(fi os.FileInfo) bool {
	return fi.Mode().IsRegular()
}
