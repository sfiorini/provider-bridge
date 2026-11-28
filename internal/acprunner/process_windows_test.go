//go:build windows

package acprunner

import (
	"testing"
	"time"
)

// processAlive is not observable on Windows without extra APIs; tests that
// depend on reaping descendants are skipped there instead.
func processAlive(pid int) bool { return false }

func waitProcessGone(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	_ = pid
	_ = timeout
}
