package qnggcache

import (
	"os"
	"path/filepath"
	"testing"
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
}
