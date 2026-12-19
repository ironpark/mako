// Package qnggcache provides a process-wide shared on-disk cache registry for
// qngg's compiled QuickJS WebAssembly artifacts, authenticated with a per-dir
// 32-byte HMAC key.
package qnggcache

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"sync"

	"github.com/ironpark/qngg"
)

const hmacKeyLen = 32

var (
	mu     sync.Mutex
	caches = map[string]qngg.Cache{}
)

// Get returns the shared qngg.Cache backed by dir, creating dir and its
// 32-byte .hmac-key file on first use. An empty dir returns (nil, nil).
func Get(dir string) (qngg.Cache, error) {
	if dir == "" {
		return nil, nil
	}
	dir = filepath.Clean(dir)

	mu.Lock()
	defer mu.Unlock()
	if c, ok := caches[dir]; ok {
		return c, nil
	}
	c, err := qngg.NewDirCache(dir, qngg.WithHMACKey(loadOrCreateHMACKey(dir)))
	if err != nil {
		return nil, err
	}
	caches[dir] = c
	return c, nil
}

// Evict drops the in-memory cache handle for dir without deleting files on disk.
func Evict(dir string) {
	if dir == "" {
		return
	}
	dir = filepath.Clean(dir)
	mu.Lock()
	delete(caches, dir)
	mu.Unlock()
}

// Clear evicts the in-memory cache handle for dir and removes all cached
// compiled QuickJS artifacts inside dir (including its .hmac-key so future
// writes start with a fresh key). Returns the total bytes removed.
func Clear(dir string) (int64, error) {
	if dir == "" {
		return 0, nil
	}
	dir = filepath.Clean(dir)
	mu.Lock()
	delete(caches, dir)
	mu.Unlock()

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

func loadOrCreateHMACKey(dir string) []byte {
	keyPath := filepath.Join(dir, ".hmac-key")
	if b, err := os.ReadFile(keyPath); err == nil && len(b) == hmacKeyLen {
		return b
	}
	key := make([]byte, hmacKeyLen)
	_, _ = rand.Read(key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return key
	}
	f, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		_, werr := f.Write(key)
		cerr := f.Close()
		if werr == nil && cerr == nil {
			return key
		}
		_ = os.Remove(keyPath)
	}
	if b, err := os.ReadFile(keyPath); err == nil && len(b) == hmacKeyLen {
		return b
	}
	return key
}
