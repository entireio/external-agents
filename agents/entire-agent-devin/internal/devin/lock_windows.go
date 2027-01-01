package devin

import (
	"os"
	"syscall"
)

// Allow deletion through the pathname while holding the handle, but no
// competing reader or writer. A killed owner releases its handle on exit.
func openLock(path string, create bool) (*os.File, error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	mode, access := uint32(syscall.OPEN_EXISTING), uint32(syscall.GENERIC_READ)
	if create {
		mode, access = syscall.CREATE_NEW, syscall.GENERIC_WRITE
	}
	h, err := syscall.CreateFile(name, access, syscall.FILE_SHARE_DELETE, nil, mode, syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

// openLock takes exclusive access for the entire lifetime of the handle.
func lockRemoval(*os.File, bool) bool { return true }
