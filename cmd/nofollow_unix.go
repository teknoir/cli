//go:build unix

package cmd

import "syscall"

// openNoFollow makes an open refuse a symbolic link at the path.
const openNoFollow = syscall.O_NOFOLLOW

// openNonBlock makes an open never wait on a FIFO or a device planted at the path.
const openNonBlock = syscall.O_NONBLOCK
