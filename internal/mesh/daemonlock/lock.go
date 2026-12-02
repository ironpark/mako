// Package daemonlock manages the exclusive OS file lock on MAKO_HOME/makod.lock
// without pulling in the full daemon implementation, so thin clients (mako,
// mako-gui) and daemonctl can inspect lock ownership and PIDs cleanly.
package daemonlock

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// ErrInUse indicates another daemon already holds the configuration directory lock.
var ErrInUse = protocol.ErrDaemonInUse

// DirLock holds an exclusive OS file lock on a daemon configuration directory
// so two makod processes cannot serve the same MAKO_HOME concurrently.
type DirLock struct {
	dir  string // cleaned directory the lock belongs to
	file *os.File
	once sync.Once
}

// LockDir acquires a non-blocking exclusive lock on dir/makod.lock (using
// makoenv.Dir() when dir is empty). If another daemon already holds the lock,
// LockDir returns an error wrapping ErrInUse (shared with transport.ErrInUse).
func LockDir(dir string) (*DirLock, error) {
	if dir == "" {
		var err error
		if dir, err = makoenv.Dir(); err != nil {
			return nil, err
		}
	}
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(dir, "makod.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	locked, err := tryLockFile(f)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock %s: %w", lockPath, err)
	}
	if !locked {
		_ = f.Close()
		return nil, fmt.Errorf("%s: %w", lockPath, ErrInUse)
	}
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
	return &DirLock{dir: dir, file: f}, nil
}

// Dir is the cleaned directory the lock was taken on.
func (l *DirLock) Dir() string {
	if l == nil {
		return ""
	}
	return l.dir
}

// DirLockHeld reports whether another process holds dir/makod.lock (using
// makoenv.Dir() when dir is empty), as a daemon does from before it reads the
// login shell's environment until it exits. It takes the lock for an instant
// to find out, and writes nothing to the file.
func DirLockHeld(dir string) bool {
	if dir == "" {
		var err error
		if dir, err = makoenv.Dir(); err != nil {
			return false
		}
	}
	f, err := os.OpenFile(filepath.Join(dir, "makod.lock"), os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	locked, err := tryLockFile(f)
	if err != nil {
		return false
	}
	if locked {
		unlockFile(f)
		return false
	}
	return true
}

// LockPID returns the PID written to dir/makod.lock (using makoenv.Dir() when
// dir is empty) if and only if another process currently holds the lock.
func LockPID(dir string) (int, bool) {
	if dir == "" {
		var err error
		if dir, err = makoenv.Dir(); err != nil {
			return 0, false
		}
	}
	if !DirLockHeld(dir) {
		return 0, false
	}
	raw, err := os.ReadFile(filepath.Join(dir, "makod.lock"))
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// Release unlocks and closes the lock file while leaving makod.lock in place
// so concurrent contenders always lock the same inode.
func (l *DirLock) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		unlockFile(l.file)
		_ = l.file.Close()
	})
}
