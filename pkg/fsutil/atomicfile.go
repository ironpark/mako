// Package fsutil holds file helpers. Write replaces a file whole: whoever
// reads it, a crash included, finds the old file or the new, never half of one.
package fsutil

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
)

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
	defer os.Remove(tmp.Name()) // gone once renamed; left behind on an error
	defer tmp.Close()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if perm != 0o600 {
		if err := tmp.Chmod(perm); err != nil {
			return err
		}
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return ReplaceFile(tmp.Name(), path)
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

// SyncDir performs a best-effort fsync on dir where supported by the OS.
func SyncDir(dir string) {
	if runtime.GOOS == "windows" || dir == "" {
		return
	}
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = f.Sync()
	_ = f.Close()
}
