//go:build unix

package hostagent

import (
	"os"
	"os/exec"
	"syscall"
	"time"
)

// killSignal is the signal that ends what is left of a stopped command's group.
var killSignal os.Signal = syscall.SIGKILL

// graceSignal is the first signal a stopped group gets.
var graceSignal os.Signal = syscall.SIGTERM

// Grace is how long a stopped command has between SIGTERM and SIGKILL.
const Grace = 5 * time.Second

// setProcessGroup puts the command at the head of its own process group, so a stop reaches the
// shells and programs it started.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// signalGroup sends sig to the process group whose leader's pid is pgid. The group is not looked up
// again: the leader may be reaped by then and its pid reused.
func signalGroup(pgid int, sig os.Signal) error {
	if pgid <= 0 {
		return nil
	}
	s, ok := sig.(syscall.Signal)
	if !ok {
		s = syscall.SIGTERM
	}
	return syscall.Kill(-pgid, s)
}
