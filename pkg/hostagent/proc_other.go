//go:build !unix

package hostagent

import (
	"os"
	"os/exec"
	"time"
)

// killSignal and graceSignal are the two steps of a stop where there are no process groups.
var (
	killSignal  os.Signal = os.Kill
	graceSignal os.Signal = os.Interrupt
)

// Grace is how long a stopped command has between the two signals.
const Grace = 5 * time.Second

func setProcessGroup(*exec.Cmd)        {}
func signalGroup(int, os.Signal) error { return nil }
func signalOf(*os.ProcessState) string { return "" }
