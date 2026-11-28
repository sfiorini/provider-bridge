//go:build e2e && !windows

package acpqualification_test

import (
	"os/exec"
	"syscall"
	"testing"
)

// configureProcessGroup puts the agent in its own process group so the harness
// can reap it and its private server child together.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessGroup SIGKILLs the agent's whole process group. It is a no-op once
// the group is empty.
func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

// survivingProcesses reports live members of the agent's process group. After
// a clean stop the group must be empty: no orphaned private server, no stuck
// terminal child.
func survivingProcesses(t *testing.T, pid int) []string {
	t.Helper()
	if pid <= 0 {
		return nil
	}
	if err := syscall.Kill(-pid, 0); err == nil {
		return []string{"process group " + itoa(pid) + " still has live members"}
	}
	return nil
}
