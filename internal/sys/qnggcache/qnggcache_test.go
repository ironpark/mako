package qnggcache

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/qngg"
)

func TestGetSizeEvictAndClear(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "_qngg")

	if got, err := Size(dir); err != nil || got != 0 {
		t.Fatalf("Size(missing) = %d, want 0", got)
	}
	c1, err := Get(dir)
	if err != nil || c1 == nil {
		t.Fatalf("Get: %v (c=%v)", err, c1)
	}
	// Write a dummy cached artifact next to .hmac-key.
	art := filepath.Join(dir, "module.aot")
	if err := os.WriteFile(art, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	if sz, err := Size(dir); err != nil || sz < 4096 {
		t.Fatalf("Size = %d, want >= 4096", sz)
	}

	// Same handle returned before Evict.
	c2, err := Get(dir)
	if err != nil || c2 != c1 {
		t.Fatalf("expected cached handle reuse")
	}

	// Evict drops handle without removing disk files.
	Evict(dir)
	if _, err := os.Stat(art); err != nil {
		t.Fatalf("Evict removed disk artifact: %v", err)
	}

	before, err := Get(dir)
	if err != nil || before == c1 {
		t.Fatal("expected a new handle after eviction")
	}
	// Clear deletes disk artifacts and reports freed bytes.
	freed, err := Clear(dir)
	if err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if freed < 4096 {
		t.Fatalf("freed = %d, want >= 4096", freed)
	}
	if sz, err := Size(dir); err != nil || sz != 0 {
		t.Fatalf("Size after Clear = %d, want 0", sz)
	}

	// Subsequent Get recreates a working cache with a fresh HMAC key.
	c3, err := Get(dir)
	if err != nil || c3 == nil || c3 == before {
		t.Fatalf("Get after Clear: %v", err)
	}
	Evict(dir)
}

type blockingCache struct {
	started chan struct{}
	release chan struct{}
	puts    int
}

func (b *blockingCache) Get(qngg.CacheKey) ([]byte, bool) { return nil, false }
func (b *blockingCache) Put(qngg.CacheKey, []byte) {
	b.puts++
	close(b.started)
	<-b.release
}

func TestEvictAndClearFenceLateAndInFlightWrites(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "_qngg")
	c, err := Get(dir)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	var key qngg.CacheKey
	key[0] = 0x42
	c.Put(key, []byte("artifact"))
	if got, ok := c.Get(key); !ok || string(got) != "artifact" {
		t.Fatalf("Get before Evict = (%q, %v), want (%q, true)", got, ok, "artifact")
	}

	Evict(dir)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("RemoveAll(%s): %v", dir, err)
	}

	// Late Put/Get through the evicted handle must be fenced without recreating dir.
	c.Put(key, []byte("stale"))
	if _, ok := c.Get(key); ok {
		t.Fatal("evicted handle unexpectedly returned a cache hit")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("late Put on evicted handle recreated %s (stat err=%v)", dir, err)
	}

	// Evict must wait for an in-flight Put to finish before returning.
	blockedDir := filepath.Join(t.TempDir(), "_qngg-inflight")
	inner := &blockingCache{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	mc := &managedCache{inner: inner}
	mu.Lock()
	caches[blockedDir] = mc
	mu.Unlock()

	putDone := make(chan struct{})
	go func() {
		defer close(putDone)
		mc.Put(key, []byte("in-flight"))
	}()
	<-inner.started

	evictDone := make(chan struct{})
	go func() {
		defer close(evictDone)
		Evict(blockedDir)
	}()
	select {
	case <-evictDone:
		t.Fatal("Evict returned while Put was still in flight")
	case <-time.After(30 * time.Millisecond):
	}

	close(inner.release)
	<-putDone
	select {
	case <-evictDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Evict did not return after in-flight Put finished")
	}
	mc.Put(key, []byte("after-evict"))
	if inner.puts != 1 {
		t.Fatalf("inner puts = %d, want 1", inner.puts)
	}
}
