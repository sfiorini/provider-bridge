//go:build windows

package acprunner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWindowsCredentialVolumeLockReusesAbandonedMarker(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, credentialVolumeLockFile)
	// A freshly abandoned marker from an older runner must not delay startup.
	if err := os.WriteFile(path, nil, credentialFilePerm); err != nil {
		t.Fatal(err)
	}
	release, err := lockCredentialVolumeFile(dir)
	if err != nil {
		t.Fatalf("lock with an abandoned marker: %v", err)
	}
	release()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("release did not preserve the lock file: %v", err)
	}
}
