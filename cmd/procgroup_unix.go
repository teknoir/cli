//go:build unix

package cmd

import (
	"os"
	"os/exec"
	"syscall"
)

// setProcessGroup puts c in a process group of its own, so that killProcessGroup ends everything it
// starts (a shell that runs the actual command). On Linux the command also dies with tnctl.
func setProcessGroup(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	setParentDeath(c)
}

// killProcessGroup kills pid's whole process group.
func killProcessGroup(pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }

// signalProcessGroup forwards sig to pid's whole process group.
func signalProcessGroup(pid int, sig os.Signal) {
	if s, ok := sig.(syscall.Signal); ok {
		_ = syscall.Kill(-pid, s)
	}
}
