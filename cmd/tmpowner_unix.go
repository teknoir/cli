//go:build unix

package cmd

import (
	"os"
	"syscall"
)

// ownedByMe reports whether fi belongs to this user. A file whose owner cannot be read is taken as
// not ours: removing another user's directory is never this sweep's job.
func ownedByMe(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return int(st.Uid) == os.Getuid()
}
