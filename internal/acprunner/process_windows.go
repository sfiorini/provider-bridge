//go:build windows

package acprunner

import "os/exec"

// configureProcessGroup is a no-op on Windows: the platform has no process
// groups. The agent is killed directly on cleanup.
func configureProcessGroup(cmd *exec.Cmd) {}

// interruptProcessGroup terminates the agent process.
func interruptProcessGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// killProcessGroup terminates the agent process.
func killProcessGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
