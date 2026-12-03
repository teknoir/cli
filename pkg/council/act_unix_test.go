//go:build unix

package council

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/teknoir/cli/pkg/council/tools"
)

// TestRunTnctlReportFIFO: a FIFO planted at the report's path is no report, and reading it never
// blocks the turn.
func TestRunTnctlReportFIFO(t *testing.T) {
	c := actCouncil(t, actSnapshot(t, false, toolRunTnctl), "creator")
	tt := actTurn(t, newWork(kindAsk, "", "q"), c)
	fakeActExec(t, func(_ context.Context, _ string, _, env []string, _ string, _ time.Duration) (int, string, bool, error) {
		if err := syscall.Mkfifo(envMap(env)["TNCTL_ACT_REPORT"], 0o600); err != nil {
			t.Errorf("plant the FIFO: %v", err)
		}
		return 0, "", false, nil
	})
	type outcome struct {
		res  tools.Result
		took time.Duration
	}
	done := make(chan outcome, 1)
	go func() {
		start := time.Now()
		res := tt.runTnctl(c.lead, json.RawMessage(`{"args":["exec","dev","--","df"],"why":"x"}`))
		done <- outcome{res: res, took: time.Since(start)}
	}()
	select {
	case got := <-done:
		if got.res.IsError {
			t.Fatalf("run_tnctl: %s", got.res.Text)
		}
		if got.res.ActRead {
			t.Error("a FIFO at the report's path made the call a read")
		}
		if got.took > 2*time.Second {
			t.Errorf("a FIFO at the report's path took %v", got.took)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a FIFO at the report's path hung the turn")
	}
}

// TestExecSelfKillsLeftoverChildren: after tnctl exits, a child it left behind cannot rewrite the
// report the daemon reads: the whole process group goes with tnctl.
func TestExecSelfKillsLeftoverChildren(t *testing.T) {
	dir := t.TempDir()
	report := filepath.Join(dir, "report.json")
	script := filepath.Join(dir, "tnctl")
	body := "#!/bin/sh\n" +
		"printf '%s' 'good' > \"$REPORT_PATH\"\n" +
		"( sleep 0.3; printf '%s' 'late' > \"$REPORT_PATH\" ) >/dev/null 2>&1 &\n" +
		"exit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "REPORT_PATH="+report)
	exit, _, timedOut, err := execSelf(context.Background(), script, nil, env, dir, 5*time.Second)
	if err != nil || timedOut || exit != 0 {
		t.Fatalf("execSelf: exit %d, timed out %v, %v", exit, timedOut, err)
	}
	if b, readErr := os.ReadFile(report); readErr != nil || string(b) != "good" {
		t.Fatalf("tnctl's own report = %q, %v", b, readErr)
	}
	// The child would rewrite the report 300 ms after tnctl exited: it must be gone by then.
	time.Sleep(600 * time.Millisecond)
	if b, readErr := os.ReadFile(report); readErr != nil || string(b) != "good" {
		t.Errorf("a leftover child rewrote the report after tnctl exited: %q, %v", b, readErr)
	}
}
