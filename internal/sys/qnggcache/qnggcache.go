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
