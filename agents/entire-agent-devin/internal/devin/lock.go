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
	// without: a rare lost line is better than a lost turn.
	lockWait = 5 * time.Second
	// lockStale is when a lock must belong to a process that was killed.
	lockStale = 15 * time.Second
)

// lockSession keeps other hooks of the same session out until the returned
// function is called. Devin runs tools side by side, and Entire's hooks can be
// installed twice, by a plugin and in the repository.
func lockSession(sessionRef string) (unlock func()) {
	path := sibling(sessionRef, lockExt)
	for deadline := time.Now().Add(lockWait); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(path) }
		}
		if !errors.Is(err, os.ErrExist) && !errors.Is(err, os.ErrPermission) { // Windows: being removed
			break
		}
		if info, err := os.Lstat(path); err == nil && time.Since(info.ModTime()) > lockStale {
			_ = os.Remove(path)
		}
	}
	return func() {}
}
