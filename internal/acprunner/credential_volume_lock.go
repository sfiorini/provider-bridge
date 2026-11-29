package acprunner

import "sync"

// volumeLocks keeps one strict cross-process lock per credential directory
// for the lifetime of this process. Reopening the same directory inside one
// process (restart simulations in tests, a server handing over to a fresh
// store) shares the held lock instead of failing; a second PROCESS still
// fails closed at the platform lock.
var volumeLocks struct {
	sync.Mutex
	held map[string]*volumeLockEntry
}

type volumeLockEntry struct {
	refs    int
	release func()
}

// lockCredentialVolume acquires the process-wide reference to one credential
// directory's exclusive lock, taking the platform lock when this process
// does not hold it yet.
func lockCredentialVolume(dir string) (func(), error) {
	volumeLocks.Lock()
	defer volumeLocks.Unlock()
	if volumeLocks.held == nil {
		volumeLocks.held = map[string]*volumeLockEntry{}
	}
	entry := volumeLocks.held[dir]
	if entry == nil {
		release, err := lockCredentialVolumeFile(dir)
		if err != nil {
			return nil, err
		}
		volumeLocks.held[dir] = &volumeLockEntry{refs: 1, release: release}
		return func() { unlockCredentialVolume(dir) }, nil
	}
	entry.refs++
	return func() { unlockCredentialVolume(dir) }, nil
}

func unlockCredentialVolume(dir string) {
	volumeLocks.Lock()
	defer volumeLocks.Unlock()
	entry := volumeLocks.held[dir]
	if entry == nil {
		return
	}
	entry.refs--
	if entry.refs <= 0 {
		delete(volumeLocks.held, dir)
		entry.release()
	}
}
