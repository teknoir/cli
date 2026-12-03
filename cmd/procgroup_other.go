//go:build !unix

package cmd

import (
	"os"
	"os/exec"
)

// setProcessGroup is a no-op where process groups work differently.
func setProcessGroup(*exec.Cmd) {}

// killProcessGroup is a no-op there too: exec's own kill of the command still ends it.
func killProcessGroup(int) {}

// signalProcessGroup is a no-op there too.
func signalProcessGroup(int, os.Signal) {}
