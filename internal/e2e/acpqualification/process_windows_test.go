//go:build e2e && windows

package acpqualification_test

import (
	"os/exec"
	"testing"
)

// The qualification target is Linux/darwin; Windows has no pinned artifact and
// no process-group reaping evidence. The harness refuses to claim qualification
// here instead of silently passing.
func configureProcessGroup(cmd *exec.Cmd) {}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func survivingProcesses(t *testing.T, pid int) []string {
	t.Helper()
	t.Fatalf("process-group qualification is not implemented on windows")
	return nil
}
