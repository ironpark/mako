package qnggcache

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ironpark/qngg"
)

func TestGetEmptyDir(t *testing.T) {
	c, err := Get("")
	if err != nil {
		t.Fatalf("Get(\"\") unexpected error: %v", err)
	}
	if c != nil {
		t.Fatalf("Get(\"\") = %v, want nil", c)
	}
}

func TestGetSingletonAndHMACKeyPersistence(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "_qngg")

	c1, err := Get(dir)
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	if c1 == nil {
		t.Fatal("first Get returned nil cache")
	}
	// Normalized path with trailing separator should return the same handle.
	c2, err := Get(dir + string(filepath.Separator))
	if err != nil {
		t.Fatalf("second Get: %v", err)
	}
	if c1 != c2 {
		t.Fatal("Get did not return shared singleton cache for equivalent path")
	}

	keyPath := filepath.Join(dir, ".hmac-key")
	key1, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read .hmac-key: %v", err)
	}
	if len(key1) != hmacKeyLen {
		t.Fatalf("len(.hmac-key) = %d, want %d", len(key1), hmacKeyLen)
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat .hmac-key: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf(".hmac-key perm = %o, want 0600", perm)
	}

	// Reloading key on disk must reuse the exact same key bytes.
	key2 := loadOrCreateHMACKey(dir)
	if !bytes.Equal(key1, key2) {
		t.Fatal("loadOrCreateHMACKey did not reuse persisted key")
	}
}

func TestGetConcurrentSameDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "_qngg_concurrent")
	const workers = 16
	results := make([]qngg.Cache, workers)
	errs := make([]error, workers)

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = Get(dir)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d error: %v", i, err)
		}
		if results[i] == nil {
			t.Fatalf("worker %d returned nil cache", i)
		}
		if results[i] != results[0] {
			t.Fatalf("worker %d got distinct cache instance", i)
		}
	}
}
