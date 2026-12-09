//go:build windows

package logutil

import (
	"os"

	"golang.org/x/sys/windows"
)

// lockLogFile takes the rotation lock that serializes size checks and renames
// across processes. Windows has no flock: LockFileEx on the same byte range is
// the equivalent kernel arbiter, and it blocks like flock(LOCK_EX) does.
func lockLogFile(file *os.File) error {
	var overlapped windows.Overlapped
	return windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &overlapped)
}

func unlockLogFile(file *os.File) {
	var overlapped windows.Overlapped
	_ = windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &overlapped)
}
