package daemon

import "github.com/ironpark/mako/internal/mesh/daemonlock"

// DirLock holds an exclusive OS file lock on a daemon configuration directory.
type DirLock = daemonlock.DirLock

// LockDir acquires a non-blocking exclusive lock on dir/makod.lock.
func LockDir(dir string) (*DirLock, error) { return daemonlock.LockDir(dir) }

// DirLockHeld reports whether another process holds dir/makod.lock.
func DirLockHeld(dir string) bool { return daemonlock.DirLockHeld(dir) }

// LockPID returns the PID written to dir/makod.lock while held by another process.
func LockPID(dir string) (int, bool) { return daemonlock.LockPID(dir) }
