package devin

import (
	"errors"
	"os"
	"runtime"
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
		f, err := openLock(path, true)
		if err == nil {
			// A killed hook cannot release the lock. Let the next hook
			// verify its owner is gone instead of racing the stale timeout.
			_, _ = f.WriteString(strconv.Itoa(os.Getpid()))
			return func() {
				removeLock(path, f, true)
				_ = f.Close()
			}, true
		}
		if !errors.Is(err, os.ErrExist) && !errors.Is(err, os.ErrPermission) { // Windows: being removed
			break
		}
		if reclaimLock(path) {
			continue
		}
		if !time.Now().Before(deadline) {
			break
		}
	}
	return func() {}, false
}

func reclaimLock(path string) bool {
	f, err := openLock(path, false)
	if err != nil {
		return false
	}
	defer f.Close()
	return removeLock(path, f, false)
}

// All removers, including the owner, serialize on the same open file.
// Its inode cannot be reused until the descriptor closes. A contender
// waiting on an old file must never remove its successor.
func removeLock(path string, f *os.File, owner bool) bool {
	if !lockRemoval(f, owner) {
		return false
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if !owner && time.Since(info.ModTime()) <= lockStale && !lockOwnerExited(f, info) {
		return false
	}
	current, err := os.Lstat(path)
	// On Windows the exclusive handle already excludes other removers.
	// SameFile may fail there because it tries to open a second handle.
	return err == nil && (runtime.GOOS == osWindows || os.SameFile(info, current)) && os.Remove(path) == nil
}

// A missing or ambiguous process ID still needs the ordinary timeout.
func lockOwnerExited(f *os.File, info os.FileInfo) bool {
	if info.Size() < 1 || info.Size() > 10 {
		return false
	}
	data := make([]byte, info.Size())
	if _, err := f.ReadAt(data, 0); err != nil {
		return false
	}
	pid, err := strconv.Atoi(string(data))
	return err == nil && processExited(pid)
}

// On Unix, FindProcess alone succeeds even if the process has exited.
// On Windows it normally fails for a missing PID. Never treat a permission
// denial as proof that a caller has gone away.
func processExited(pid int) bool {
	if pid <= 1 || pid > 1<<31-1 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return runtime.GOOS == osWindows && !errors.Is(err, os.ErrPermission)
	}
	exited := errors.Is(p.Signal(syscall.Signal(0)), os.ErrProcessDone)
	_ = p.Release()
	return exited
}
