//go:build unix

package cmd

import "syscall"

// setSharedUmask sets the process umask to 0007 in shared-desktop mode so directories and files
// created by uid-1001 council inside /work (group 1000 via setgid) are group-readable and
// group-writable by uid-1000 processes in the desktop container.
func setSharedUmask() {
	syscall.Umask(0o007)
}
