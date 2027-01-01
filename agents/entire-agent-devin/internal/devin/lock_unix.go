//go:build !windows

package devin

import (
	"math"
	"os"
	"syscall"
	"time"
)

func openLock(path string, create bool) (*os.File, error) {
	if create {
		return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	}
	// Linux emulates flock on NFS with a byte-range lock. LOCK_EX needs write access.
	return os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// Closing the descriptor releases the advisory lock, even after a crash.
// Only the owner waits briefly for a concurrent probe to finish. A stopped
// reclaimer must not hang a hook indefinitely.
func lockRemoval(f *os.File, owner bool) bool {
	fd := f.Fd()
	if fd > math.MaxInt {
		return false
	}
	for deadline := time.Now().Add(100 * time.Millisecond); ; time.Sleep(time.Millisecond) {
		if syscall.Flock(int(fd), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			return true
		}
		if !owner || !time.Now().Before(deadline) {
			return false
		}
	}
}
