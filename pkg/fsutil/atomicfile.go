// Package fsutil holds file helpers. Write replaces a file whole: whoever
// reads it, a crash included, finds the old file or the new, never half of one.
package fsutil

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"syscall"
)

var syncOff atomic.Bool

// DisableSync has Sync do nothing from then on, for tests: only a crash of the
// whole machine tells the difference, and on macOS each takes milliseconds.
func DisableSync() { syncOff.Store(true) }

// Sync has what was written to f outlive a crash of the machine. f is an
// *os.File, also of a package that keeps the real os where this one is given a
// simulated disk (make test-homun-inject).
func Sync(f interface{ Sync() error }) error {
	if syncOff.Load() {
		return nil
	}
	return f.Sync()
}

// Write replaces the file at path with data, through a file of its own
// beside it (mode 0600) renamed over path once written and synced.
func Write(path string, data []byte) error {
	return WriteMode(path, data, 0o600)
}

// WriteMode replaces the file at path with data atomically and sets its mode
// to perm via Chmod before renaming, so the mode applies regardless of umask
// or any pre-existing file's permissions.
func WriteMode(path string, data []byte, perm fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	renamed := false
	closed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if !renamed {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if perm != 0o600 {
		if err := tmp.Chmod(perm); err != nil {
			return err
		}
	}
	if err := Sync(tmp); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	closed = true
	if err := ReplaceFile(tmpName, path); err != nil {
		return err
	}
	renamed = true
	return syncDirDurable(filepath.Dir(path))
}

// ReplaceFile renames from over to, clearing a read-only destination attribute
// on Windows before retrying when replacing an existing non-directory file.
func ReplaceFile(from, to string) error {
	err := os.Rename(from, to)
	if err != nil && runtime.GOOS == "windows" {
		if info, serr := os.Lstat(to); serr == nil && !info.IsDir() {
			_ = os.Chmod(to, 0o600)
			err = os.Rename(from, to)
		}
	}
	return err
}

// Remove deletes path if it exists and syncs its parent directory so a
// completed deletion cannot resurrect across a power loss.
func Remove(path string) error {
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return syncDirDurable(filepath.Dir(path))
}

// SyncDir performs a best-effort fsync on dir where supported by the OS.
func SyncDir(dir string) {
	_ = syncDirDurable(dir)
}

func syncDirDurable(dir string) error {
	if runtime.GOOS == "windows" || dir == "" {
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	serr := Sync(f)
	cerr := f.Close()
	if serr != nil {
		if errors.Is(serr, syscall.EINVAL) || errors.Is(serr, syscall.EBADF) || errors.Is(serr, syscall.ENOSYS) || errors.Is(serr, syscall.ENOTSUP) {
			return nil
		}
		return serr
	}
	return cerr
}
