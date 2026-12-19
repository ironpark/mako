// Package disk manages compiled JS cache files without linking the JS runtime.
// The daemon evicts its in-memory handle when the cache revision changes.
package disk

import (
	"os"
	"path/filepath"
)

// Clear removes the cached artifacts and key and reports the bytes removed.
func Clear(dir string) (int64, error) {
	if dir == "" {
		return 0, nil
	}
	dir = filepath.Clean(dir)

	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	var freed int64
	var firstErr error
	for _, entry := range entries {
		p := filepath.Join(dir, entry.Name())
		freed += dirSize(p)
		if err := os.RemoveAll(p); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return freed, firstErr
}

// Size reports the total bytes currently stored in dir (0 if missing).
func Size(dir string) int64 {
	if dir == "" {
		return 0
	}
	return dirSize(filepath.Clean(dir))
}

func dirSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}
