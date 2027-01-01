package devin

import (
	"errors"
	"os"
	"strconv"
	"syscall"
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
			// A killed hook cannot release the lock. Let the next hook
			// verify its owner is gone instead of racing the stale timeout.
			_, _ = f.WriteString(strconv.Itoa(os.Getpid()))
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
		if info, err := os.Lstat(path); err == nil && (time.Since(info.ModTime()) > lockStale || lockOwnerExited(path, info)) && removeSameLock(path, info) {
			continue
		}
		if !time.Now().Before(deadline) {
			break
		}
	}
	return func() {}, false
}

func removeSameLock(path string, owner os.FileInfo) bool {
	if current, err := os.Lstat(path); err == nil && os.SameFile(owner, current) {
		return os.Remove(path) == nil
	}
	return false
}

// A missing or ambiguous process ID still needs the ordinary timeout.
func lockOwnerExited(path string, info os.FileInfo) bool {
	if !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > 10 {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil || pid <= 1 || pid > 1<<31-1 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	exited := errors.Is(p.Signal(syscall.Signal(0)), os.ErrProcessDone)
	_ = p.Release()
	return exited
}
