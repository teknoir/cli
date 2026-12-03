//go:build !unix

package council

import (
	"os"
	"os/exec"
	"time"
)

// The two steps of stopping an act command: a platform without process groups has no polite stop.
var (
	actGraceSignal os.Signal = os.Kill
	actKillSignal  os.Signal = os.Kill
)

// actGrace is how long a stopped command has between the two signals.
const actGrace = 5 * time.Second

// actNoFollow is 0: a platform without O_NOFOLLOW checks the open file's mode instead.
const actNoFollow = 0

// actNonBlock is 0: a platform without O_NONBLOCK checks the path with Lstat first.
const actNonBlock = 0

// setActProcessGroup does nothing: there are no process groups to join.
func setActProcessGroup(*exec.Cmd) {}

// signalActGroup stops the process at pid; the children it started are not reached.
func signalActGroup(pid int, sig os.Signal) error {
	if pid <= 0 {
		return nil
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if err := p.Signal(sig); err != nil {
		return p.Kill()
	}
	return nil
}
