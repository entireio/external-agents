package devin

import "errors"

// lockFile is only for cloud sessions, which run on Linux.
func lockFile(string) (unlock func(), err error) {
	return nil, errors.New("cloud sessions cannot be recorded on Windows")
}
