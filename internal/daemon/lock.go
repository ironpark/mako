package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/transport"
)

// DirLock holds an exclusive OS file lock on a daemon configuration directory
// so two makod processes cannot serve the same MAKO_HOME concurrently.
type DirLock struct {
	file *os.File
	once sync.Once
}

// LockDir acquires a non-blocking exclusive lock on dir/makod.lock (using
// config.Dir() when dir is empty). If another daemon already holds the lock,
// LockDir returns an error wrapping transport.ErrInUse.
func LockDir(dir string) (*DirLock, error) {
	if dir == "" {
		var err error
		if dir, err = config.Dir(); err != nil {
			return nil, err
		}
	}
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
		return nil, fmt.Errorf("%s: %w", lockPath, transport.ErrInUse)
	}
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
	return &DirLock{file: f}, nil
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
