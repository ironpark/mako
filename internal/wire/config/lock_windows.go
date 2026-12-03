//go:build windows

package config

import (
	"os"

	"golang.org/x/sys/windows"
)

const configLockOffset = 0x7fffffff

func flockExclusive(f *os.File) error {
	ol := windows.Overlapped{Offset: configLockOffset}
	return windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK,
		0, 1, 0, &ol,
	)
}

func flockUnlock(f *os.File) {
	ol := windows.Overlapped{Offset: configLockOffset}
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}
