//go:build windows

package acprunner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/windows"
)

// credentialVolumeLockFile names the strict cross-process lock inside the
// credential volume. The lock file itself never carries credentials.
const credentialVolumeLockFile = "store.lock"

// lockCredentialVolumeFile holds an exclusive byte-range lock on a persistent
// file. Windows releases it when the handle closes or its process dies.
func lockCredentialVolumeFile(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, credentialVolumeLockFile), os.O_CREATE|os.O_WRONLY, credentialFilePerm)
	if err != nil {
		return nil, fmt.Errorf("%w: open credential volume lock: %v", ErrCredentialStore, err)
	}
	handle := windows.Handle(f.Fd())
	var offset windows.Overlapped
	if err := windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &offset); err != nil {
		_ = f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, fmt.Errorf("%w: %v", ErrCredentialStoreHeld, err)
		}
		return nil, fmt.Errorf("%w: lock credential volume: %v", ErrCredentialStore, err)
	}

	var release sync.Once
	return func() {
		release.Do(func() {
			var offset windows.Overlapped
			_ = windows.UnlockFileEx(handle, 0, 1, 0, &offset)
			_ = f.Close()
		})
	}, nil
}

// directoryOwnershipCheckable reports whether this platform can verify the
// credential directory's owner at startup. Windows ACL inspection is not
// implemented; exclusivity relies on the lock file.
const directoryOwnershipCheckable = false

// verifyCredentialVolumeOwner is a no-op on Windows (documented limit).
var verifyCredentialVolumeOwner = platformVerifyCredentialVolumeOwner

func platformVerifyCredentialVolumeOwner(string) error { return nil }
