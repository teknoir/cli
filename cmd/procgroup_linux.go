//go:build linux

package cmd

import (
	"os/exec"
	"syscall"
)

// setParentDeath makes the kernel kill c when the thread that started it ends: tnctl itself dying
// (even by SIGKILL) must not leave the command or its children behind.
func setParentDeath(c *exec.Cmd) { c.SysProcAttr.Pdeathsig = syscall.SIGKILL }
