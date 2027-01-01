package devin

import (
	"errors"
	"os"
	"time"
)

// lockExt marks a session whose files are being changed.
const lockExt = ".lock"

const (
	// lockWait is how long a hook waits for its turn. After that it goes on
	// without: a rare lost line is better than a lost turn. It removes nothing
	// then.
	lockWait = 5 * time.Second
	// A hook can be killed or suspended while it holds the lock.
	lockStale = 15 * time.Second
)

// lockSession keeps other hooks of the same session out until unlock is called.
// Devin runs tools side by side, and Entire's hooks can be installed twice, by a
// plugin and in the repository. locked is false if another hook still had the
// lock after wait.
func lockSession(sessionRef string, wait time.Duration) (unlock func(), locked bool) {
	path := sibling(sessionRef, lockExt)
	for deadline := time.Now().Add(wait); ; time.Sleep(5 * time.Millisecond) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			// Keep the descriptor until release so a replacement cannot
			// reuse this lock's inode while a suspended hook wakes up.
			return func() {
				owner, err := f.Stat()
				_ = f.Close()
				if err == nil {
					removeSameLock(path, owner)
				}
			}, true
		}
		if !errors.Is(err, os.ErrExist) && !errors.Is(err, os.ErrPermission) { // Windows: being removed
			break
		}
		if !time.Now().Before(deadline) {
			break
		}
		if info, err := os.Lstat(path); err == nil && time.Since(info.ModTime()) > lockStale {
			removeSameLock(path, info)
		}
	}
	return func() {}, false
}

func removeSameLock(path string, owner os.FileInfo) {
	if current, err := os.Lstat(path); err == nil && os.SameFile(owner, current) {
		_ = os.Remove(path)
	}
}
