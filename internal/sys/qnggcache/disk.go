package qnggcache

import (
	"os"
	"path/filepath"
)

// Dir locates the shared runtime cache alongside per-plugin compiled files.
func Dir(compiledRoot string) string {
	if compiledRoot == "" {
		return ""
	}
	return filepath.Join(compiledRoot, "_qngg")
}

// Clear serializes handle eviction and deletion with Get, including when
// only part of the cache can be removed.
func Clear(dir string) (int64, error) {
	if dir == "" {
		return 0, nil
	}
	dir = filepath.Clean(dir)
	mu.Lock()
	defer mu.Unlock()
	if c, ok := caches[dir]; ok {
		delete(caches, dir)
		c.close()
	}
	size, err := Size(dir)
	if err != nil {
		return 0, err
	}
	if err := os.RemoveAll(dir); err != nil {
		return 0, err
	}
	return size, nil
}

// Size counts cached artifacts and their key. Entries may disappear while
// the runtime is updating them.
func Size(dir string) (int64, error) {
	if dir == "" {
		return 0, nil
	}
	var total int64
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}
