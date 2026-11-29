//go:build windows

package acprunner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// credentialVolumeLockFile names the strict cross-process lock inside the
// credential volume. The lock file itself never carries credentials.
const credentialVolumeLockFile = "store.lock"

// credentialLockStaleAfter bounds how long an abandoned Windows lock file
// (a runner killed without cleanup) blocks a restart before takeover.
const credentialLockStaleAfter = 15 * time.Minute

// lockCredentialVolumeFile takes the strict exclusive lock on one credential
// directory using an O_EXCL marker file: an independent runner process
// pointed at the same volume must fail closed instead of concurrently
// mutating secrets and manifests. Unlike a POSIX flock the marker survives
// a killed process, so a lock older than the stale bound is taken over.
func lockCredentialVolumeFile(dir string) (func(), error) {
	path := filepath.Join(dir, credentialVolumeLockFile)
	removeStaleLock := func() {
		if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) > credentialLockStaleAfter {
			_ = os.Remove(path)
		}
	}
	removeStaleLock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, credentialFilePerm)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCredentialStoreHeld, err)
	}
	_ = f.Close()
	return func() { _ = os.Remove(path) }, nil
}

// directoryOwnershipCheckable reports whether this platform can verify the
// credential directory's owner at startup. Windows ACL inspection is not
// implemented; exclusivity relies on the lock file.
const directoryOwnershipCheckable = false

// verifyCredentialVolumeOwner is a no-op on Windows (documented limit).
var verifyCredentialVolumeOwner = platformVerifyCredentialVolumeOwner

func platformVerifyCredentialVolumeOwner(string) error { return nil }

var _ = errors.New // keep errors imported for future platform diagnostics
