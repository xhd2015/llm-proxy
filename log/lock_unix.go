//go:build !windows

package logutil

import (
	"os"

	"golang.org/x/sys/unix"
)

// lockLogFile takes the rotation lock that serializes size checks and renames
// across processes.
func lockLogFile(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_EX)
}

func unlockLogFile(file *os.File) {
	_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
}
