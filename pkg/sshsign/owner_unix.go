//go:build unix

package sshsign

import (
	"os"
	"syscall"
)

// fileOwnerUID returns the uid of the file's owner, when the platform records one.
func fileOwnerUID(info os.FileInfo) (uint32, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Uid, true
}
