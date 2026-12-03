//go:build unix

package council

import (
	"os"
	"os/exec"
	"syscall"
	"time"
)

// The two steps of stopping an act command's process group.
var (
	actGraceSignal os.Signal = syscall.SIGTERM
	actKillSignal  os.Signal = syscall.SIGKILL
)

// actGrace is how long a stopped group has between SIGTERM and SIGKILL.
const actGrace = 5 * time.Second

// actNoFollow is O_NOFOLLOW: the act report is refused where a link is planted at its path.
const actNoFollow = syscall.O_NOFOLLOW

// actNonBlock is O_NONBLOCK: opening the act report never blocks, whatever is planted at its path.
const actNonBlock = syscall.O_NONBLOCK

// setActProcessGroup puts the command at the head of its own process group, so a stop reaches the
// shells and programs it started.
func setActProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// signalActGroup sends sig to the process group whose leader's pid is pgid. The group is not looked
// up again: the leader may be reaped by then and its pid reused.
func signalActGroup(pgid int, sig os.Signal) error {
	if pgid <= 0 {
		return nil
	}
	s, ok := sig.(syscall.Signal)
	if !ok {
		s = syscall.SIGTERM
	}
	return syscall.Kill(-pgid, s)
}
