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
	// lockStale is when a lock must belong to a process that was killed.
	lockStale = 15 * time.Second
)

// lockSession keeps other hooks of the same session out until unlock is called.
// Devin runs tools side by side, and Entire's hooks can be installed twice, by a
// plugin and in the repository. locked is false if another hook still had the
// lock after wait.
func lockSession(sessionRef string, wait time.Duration) (unlock func(), locked bool) {
	return lockFile(sibling(sessionRef, lockExt), wait)
}

// The session lock can time out behind an unrelated Stop or sweep. Only
// another start for this specific ID can suppress a real prompt. The lock
// is released on return and never participates in turn lookup.
func lockStart(ref, id string) (func(), bool) {
	if id == "" {
		return func() {}, true
	}
	return lockFile(sibling(ref, "."+hashText(id)+".start"+lockExt), 0)
}

func lockFile(path string, wait time.Duration) (func(), bool) {
	for deadline := time.Now().Add(wait); ; time.Sleep(5 * time.Millisecond) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(path) }, true
		}
		if !errors.Is(err, os.ErrExist) && !errors.Is(err, os.ErrPermission) { // Windows: being removed
			break
		}
		if info, err := os.Lstat(path); err == nil && time.Since(info.ModTime()) > lockStale && os.Remove(path) == nil {
			continue
		}
		if !time.Now().Before(deadline) {
			break
		}
	}
	return func() {}, false
}
