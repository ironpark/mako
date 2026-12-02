//go:build windows

package secretref

import (
	"os"

	"golang.org/x/sys/windows"
)

// lockFile holds f's exclusive lock until unlockFile: one byte of the
// lock file, which holds nothing else.
func lockFile(f *os.File) error {
	ol := windows.Overlapped{}
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &ol)
}

func unlockFile(f *os.File) {
	ol := windows.Overlapped{}
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}
