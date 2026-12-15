package agent

import (
	"errors"
	"io/fs"
	"sync"

	"github.com/ironpark/mako/internal/sys/homefs"
)

const maxKeymapCacheEntries = 256

type keymapCacheEntry[T any] struct {
	missing bool
	modNano int64
	size    int64
	valid   bool
	value   T
}

// KeymapFileCache caches parsed keybinding configuration files validated by
// (path, mtime, size) via homefs.Stat so repeated lookups avoid redundant file
// reads and JSON/TOML parsing while immediately picking up edits on disk.
// Callers must treat returned T values as immutable.
type KeymapFileCache[T any] struct {
	mu      sync.RWMutex
	entries map[string]keymapCacheEntry[T]
}

// Load stats path via homefs.Stat and returns the cached parsed value when
// (mtime, size) match, otherwise reading via homefs.ReadFile and invoking parse.
// Returns (zero, false) when path is empty, missing, unreadable, or fails parse.
func (c *KeymapFileCache[T]) Load(path string, parse func([]byte) (T, bool)) (T, bool) {
	var zero T
	if path == "" {
		return zero, false
	}

	fi, err := homefs.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			c.mu.RLock()
			cached, ok := c.entries[path]
			c.mu.RUnlock()
			if !ok || !cached.missing {
				c.mu.Lock()
				c.evictIfFullLocked()
				if c.entries == nil {
					c.entries = make(map[string]keymapCacheEntry[T], 8)
				}
				c.entries[path] = keymapCacheEntry[T]{missing: true}
				c.mu.Unlock()
			}
		}
		return zero, false
	}
	if fi.IsDir() {
		return zero, false
	}

	modNano := fi.ModTime().UnixNano()
	size := fi.Size()

	c.mu.RLock()
	if cached, ok := c.entries[path]; ok && !cached.missing && cached.modNano == modNano && cached.size == size {
		c.mu.RUnlock()
		return cached.value, cached.valid
	}
	c.mu.RUnlock()

	data, err := homefs.ReadFile(path)
	if err != nil {
		return zero, false
	}
	val, ok := parse(data)

	c.mu.Lock()
	c.evictIfFullLocked()
	if c.entries == nil {
		c.entries = make(map[string]keymapCacheEntry[T], 8)
	}
	c.entries[path] = keymapCacheEntry[T]{
		modNano: modNano,
		size:    size,
		valid:   ok,
		value:   val,
	}
	c.mu.Unlock()
	if !ok {
		return zero, false
	}
	return val, true
}

func (c *KeymapFileCache[T]) evictIfFullLocked() {
	if len(c.entries) >= maxKeymapCacheEntries {
		clear(c.entries)
	}
}
