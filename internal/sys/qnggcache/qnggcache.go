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
	caches = map[string]*managedCache{}
)

// managedCache wraps a qngg.Cache so Evict and Clear can fence in-flight and
// late writes from asynchronous background compilers (such as qngg/aot's
// RegExp JIT worker pool) before callers remove the backing directory.
type managedCache struct {
	mu     sync.RWMutex
	closed bool
	inner  qngg.Cache
}

func (c *managedCache) Get(key qngg.CacheKey) ([]byte, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return nil, false
	}
	return c.inner.Get(key)
}

func (c *managedCache) Put(key qngg.CacheKey, artifact []byte) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return
	}
	c.inner.Put(key, artifact)
}

func (c *managedCache) close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
}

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
	inner, err := qngg.NewDirCache(dir, qngg.WithHMACKey(loadOrCreateHMACKey(dir)))
	if err != nil {
		return nil, err
	}
	c := &managedCache{inner: inner}
	caches[dir] = c
	return c, nil
}

// Evict drops the in-memory cache handle for dir without deleting files on
// disk, waiting for any in-flight operations on that handle to finish and
// preventing subsequent reads or writes through the evicted handle.
func Evict(dir string) {
	if dir == "" {
		return
	}
	dir = filepath.Clean(dir)
	mu.Lock()
	defer mu.Unlock()
	if c, ok := caches[dir]; ok {
		delete(caches, dir)
		c.close()
	}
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
