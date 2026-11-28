//go:build unix

package acprunner

import (
	"errors"
	"syscall"
	"testing"
	"time"
)

// processAlive reports whether a pid still exists.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return !errors.Is(err, syscall.ESRCH)
}

// waitProcessGone waits until a pid disappears (empty process group).
func waitProcessGone(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process %d is still alive after %s", pid, timeout)
}
