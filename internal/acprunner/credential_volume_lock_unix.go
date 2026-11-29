//go:build unix

package acprunner

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// credentialVolumeLockFile names the strict cross-process lock inside the
// credential volume. The lock file itself never carries credentials.
const credentialVolumeLockFile = "store.lock"

// lockCredentialVolumeFile takes the strict exclusive lock on one credential
// directory: an independent runner process pointed at the same volume must
// fail closed instead of concurrently mutating secrets and manifests. The
// kernel releases the flock when the holding process dies, so a crashed
// runner never wedges the volume.
func lockCredentialVolumeFile(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, credentialVolumeLockFile), os.O_CREATE|os.O_RDWR, credentialFilePerm)
	if err != nil {
		return nil, fmt.Errorf("%w: open credential volume lock: %v", ErrCredentialStore, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %v", ErrCredentialStoreHeld, err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// directoryOwnershipCheckable reports whether this platform can verify the
// credential directory's owner at startup.
const directoryOwnershipCheckable = true

// verifyCredentialVolumeOwner fails closed when the credential directory
// belongs to another user: the runner must never serve - or overwrite - a
// volume another account owns. Tests may replace the variable to simulate a
// foreign owner.
var verifyCredentialVolumeOwner = platformVerifyCredentialVolumeOwner

func platformVerifyCredentialVolumeOwner(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("%w: stat credential directory: %v", ErrCredentialStore, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: cannot inspect the credential directory owner", ErrCredentialStore)
	}
	if st.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("%w: the credential directory is owned by uid %d but the runner runs as uid %d; refuse to serve another owner's volume", ErrCredentialStoreOwner, st.Uid, os.Getuid())
	}
	return nil
}
