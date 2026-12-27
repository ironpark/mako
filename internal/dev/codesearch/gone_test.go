package codesearch

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// searched makes a folder at root and searches it with p, for p to keep an
// index of it.
func searched(t *testing.T, p *Pool, root string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "f.go"), []byte("package p\nconst Token = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, err := p.Search(t.Context(), root, Request{Pattern: "Token"}); err != nil || res.Count != 1 || !res.Cached {
		t.Fatalf("search of %s: %+v, %v", root, res, err)
	}
}

// kept are the files in dir.
func kept(t *testing.T, dir string) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
}

// The index of a worktree goes once the worktree has, as the next one is
// opened, be it by the pool that made it or by that of a later daemon. Nothing
// else in the folder does.
func TestTheIndexOfARemovedRootGoes(t *testing.T) {
	base, cache := t.TempDir(), filepath.Join(t.TempDir(), "cache")
	at := func(name string) string { return filepath.Join(base, name) }
	open := func() *Pool {
		p := NewPool(PoolConfig{CacheDir: cache})
		t.Cleanup(func() { _ = p.Close() })
		return p
	}
	p := open()
	searched(t, p, at("stays"))
	// One without a note of its root, as an earlier mako left them, and what
	// is no index at all.
	strangers := []string{"0123456789abcdef.idx", "notes.txt"}
	for _, name := range strangers {
		if err := os.WriteFile(filepath.Join(cache, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want := kept(t, cache)

	searched(t, p, at("gone"))
	if len(kept(t, cache)) <= len(want) {
		t.Fatal("no index was kept to be removed")
	}
	remove(t, at("gone"))
	searched(t, p, at("next"))
	remove(t, at("next"))
	_ = p.Close()

	p = open()
	searched(t, p, at("last"))
	last := slices.DeleteFunc(kept(t, cache), func(name string) bool { return slices.Contains(want, name) })
	for _, name := range last {
		root, err := os.ReadFile(filepath.Join(cache, strings.SplitN(name, ".", 2)[0]+rootExt))
		if err != nil || !strings.HasSuffix(string(root), "last") {
			t.Errorf("%s is left, of %q (%v)", name, root, err)
		}
	}
	for _, name := range want {
		if !slices.Contains(kept(t, cache), name) {
			t.Errorf("%s was removed", name)
		}
	}
}

// A root that is missing with the folder it was in may be on a drive that is
// not mounted, and its index stays.
func TestTheIndexOfAnUnmountedRootStays(t *testing.T) {
	base, cache := t.TempDir(), filepath.Join(t.TempDir(), "cache")
	p := NewPool(PoolConfig{CacheDir: cache})
	defer p.Close()
	searched(t, p, filepath.Join(base, "drive", "repo"))
	want := kept(t, cache)
	if err := os.Rename(filepath.Join(base, "drive"), filepath.Join(base, "unmounted")); err != nil {
		t.Fatal(err)
	}
	searched(t, p, filepath.Join(base, "other"))
	for _, name := range want {
		if !slices.Contains(kept(t, cache), name) {
			t.Errorf("%s was removed", name)
		}
	}
}

// ClearCache leaves nothing of an index behind.
func TestClearCacheLeavesNothing(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "cache")
	p := NewPool(PoolConfig{CacheDir: cache})
	defer p.Close()
	searched(t, p, filepath.Join(t.TempDir(), "repo"))
	if _, _, err := p.ClearCache(); err != nil {
		t.Fatal(err)
	}
	if left := kept(t, cache); len(left) != 0 {
		t.Errorf("left %q", left)
	}
}
