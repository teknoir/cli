//go:build unix

package cmd

import (
	"os/exec"
	"syscall"
)

// setProcessGroup puts c in a process group of its own, so that killProcessGroup ends everything it
// starts (a shell that runs the actual command).
func setProcessGroup(c *exec.Cmd) { c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

// killProcessGroup kills pid's whole process group.
func killProcessGroup(pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }
