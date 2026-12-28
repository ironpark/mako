package codesearch

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/ggrep"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"main.go":            "package main\n\n// TODO: wire cached grep\nfunc HelloWorld() string {\n\treturn \"hello world\"\n}\n",
		"pkg/util.go":        "package pkg\n\nfunc Helper() int {\n\t// hello helper\n\treturn 42\n}\n",
		"pkg/util_test.go":   "package pkg\n\nfunc TestHelper() {\n\t_ = Helper()\n}\n",
		"web/app.ts":         "export const greeting = \"HELLO_TS\";\nexport function hello() { return greeting; }\n",
		"README.md":          "# Demo\n\nhello markdown\n",
		".hidden/secret.txt": "hello hidden secret\n",
		".gitignore":         "ignored.txt\nbuild/\n",
		"ignored.txt":        "hello ignored file\n",
		"build/out.txt":      "hello build output\n",
	}
	for rel, body := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := exec.LookPath("git"); err == nil {
		cmd := exec.Command("git", "-C", root, "init", "-q", "-b", "main")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
		// Seed a sentinel inside .git/config to guarantee .git is never searched.
		gitCfg := filepath.Join(root, ".git", "config")
		f, err := os.OpenFile(gitCfg, os.O_APPEND|os.O_WRONLY, 0o644)
		if err == nil {
			_, _ = f.WriteString("\n# hello GIT_INTERNAL_SENTINEL\n")
			_ = f.Close()
		}
	}
	return root
}

func TestPoolCachedSearchIncrementalRefreshAndFilters(t *testing.T) {
	root := initTestRepo(t)
	cacheDir := filepath.Join(t.TempDir(), "ggrep-cache")
	pool := NewPool(PoolConfig{CacheDir: cacheDir})
	defer pool.Close()

	ctx := t.Context()

	// 1. Default search builds and uses the persistent mmap trigram index.
	res, err := pool.Search(ctx, root, Request{Pattern: "hello"})
	if err != nil {
		t.Fatalf("Search(hello): %v", err)
	}
	if !res.Cached {
		t.Fatal("expected Cached=true for default repo search")
	}
	if slices.Contains(res.Files, "ignored.txt") || slices.Contains(res.Files, "build/out.txt") || slices.Contains(res.Files, ".hidden/secret.txt") {
		t.Fatalf("ignored or hidden file leaked into default search: %v", res.Files)
	}
	for _, want := range []string{"README.md", "main.go", "pkg/util.go", "web/app.ts"} {
		if !slices.Contains(res.Files, want) {
			t.Fatalf("missing expected file %q in %v", want, res.Files)
		}
	}
	// Verify persistent .idx file was written to cacheDir.
	ents, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatalf("ReadDir(cacheDir): %v", err)
	}
	hasIdx := false
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".idx") {
			hasIdx = true
		}
	}
	if !hasIdx {
		t.Fatalf("expected .idx file in %s, got %v", cacheDir, ents)
	}

	// 2. Smart-case default: uppercase pattern matches case-sensitively.
	upper, err := pool.Search(ctx, root, Request{Pattern: "HELLO_TS"})
	if err != nil {
		t.Fatalf("Search(HELLO_TS): %v", err)
	}
	if !upper.Cached || !slices.Equal(upper.Files, []string{"web/app.ts"}) || upper.Count != 1 {
		t.Fatalf("smart-case uppercase = %+v, want 1 hit in web/app.ts", upper)
	}

	// 3. Types, negative globs, and subpaths stay on the cached trigram index.
	goOnly, err := pool.Search(ctx, root, Request{
		Pattern: "Helper",
		Types:   []string{"go"},
		Globs:   []string{"!*_test.go"},
		Paths:   []string{"pkg"},
	})
	if err != nil {
		t.Fatalf("Search(goOnly): %v", err)
	}
	if !goOnly.Cached || !slices.Equal(goOnly.Files, []string{"pkg/util.go"}) {
		t.Fatalf("goOnly = %+v, want cached pkg/util.go only", goOnly)
	}

	// Exact file subpath works too.
	singleFile, err := pool.Search(ctx, root, Request{
		Pattern: "TODO",
		Paths:   []string{"main.go"},
	})
	if err != nil {
		t.Fatalf("Search(singleFile): %v", err)
	}
	if !singleFile.Cached || singleFile.Count != 1 || singleFile.Matches[0].Path != "main.go" || singleFile.Matches[0].Line != 3 {
		t.Fatalf("singleFile = %+v", singleFile)
	}

	// 4. Incremental refresh (RefreshStrict) immediately reflects edits, additions, and deletions.
	newFile := filepath.Join(root, "pkg", "added.go")
	if err := os.WriteFile(newFile, []byte("package pkg\nconst UniqueNewToken = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	addedRes, err := pool.Search(ctx, root, Request{Pattern: "UniqueNewToken", Types: []string{"go"}})
	if err != nil {
		t.Fatalf("Search(UniqueNewToken): %v", err)
	}
	if !addedRes.Cached || addedRes.Count != 1 || addedRes.Matches[0].Path != "pkg/added.go" {
		t.Fatalf("addedRes = %+v", addedRes)
	}
	if err := os.Remove(newFile); err != nil {
		t.Fatal(err)
	}
	afterDel, err := pool.Search(ctx, root, Request{Pattern: "UniqueNewToken", Types: []string{"go"}})
	if err != nil {
		t.Fatalf("Search(afterDel): %v", err)
	}
	if !afterDel.Cached || afterDel.Count != 0 || len(afterDel.Matches) != 0 || len(afterDel.Files) != 0 {
		t.Fatalf("afterDel = %+v, want 0 matches", afterDel)
	}
}

func TestPoolScopeFallbackAndGitExclusion(t *testing.T) {
	root := initTestRepo(t)
	pool := NewPool(PoolConfig{CacheDir: filepath.Join(t.TempDir(), "cache")})
	defer pool.Close()

	ctx := t.Context()

	// Positive glob falls back transparently (Cached=false) with clean relative paths.
	posGlob, err := pool.Search(ctx, root, Request{
		Pattern: "hello",
		Globs:   []string{"*.ts"},
	})
	if err != nil {
		t.Fatalf("positive glob Search: %v", err)
	}
	if posGlob.Cached {
		t.Fatal("expected Cached=false when positive glob triggers scope fallback")
	}
	if !slices.Equal(posGlob.Files, []string{"web/app.ts"}) {
		t.Fatalf("positive glob files = %v, want [web/app.ts]", posGlob.Files)
	}

	// Hidden + NoIgnore finds hidden & ignored files, yet NEVER leaks .git internals.
	wide, err := pool.Search(ctx, root, Request{
		Pattern:  "hello",
		Hidden:   true,
		NoIgnore: true,
	})
	if err != nil {
		t.Fatalf("wide Search: %v", err)
	}
	if wide.Cached {
		t.Fatal("expected Cached=false for hidden/no_ignore search")
	}
	if !slices.Contains(wide.Files, ".hidden/secret.txt") || !slices.Contains(wide.Files, "ignored.txt") {
		t.Fatalf("wide search missing hidden/ignored files: %v", wide.Files)
	}
	for _, f := range wide.Files {
		if strings.HasPrefix(f, ".git/") || f == ".git" {
			t.Fatalf(".git path leaked into wide search: %q", f)
		}
	}
	gitLeak, err := pool.Search(ctx, root, Request{
		Pattern:  "GIT_INTERNAL_SENTINEL",
		Hidden:   true,
		NoIgnore: true,
	})
	if err != nil {
		t.Fatalf("gitLeak Search: %v", err)
	}
	if gitLeak.Count != 0 {
		t.Fatalf(".git/config leaked into search: %+v", gitLeak)
	}
}

func TestPoolSandboxPathValidation(t *testing.T) {
	root := initTestRepo(t)
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(outsideFile, filepath.Join(root, "escape_link.txt")); err != nil {
			t.Fatal(err)
		}
	}

	pool := NewPool(PoolConfig{CacheDir: filepath.Join(t.TempDir(), "cache")})
	defer pool.Close()

	badPaths := []string{
		"../etc/passwd",
		"pkg/../../outside",
		outsideFile,
		filepath.Join(outside, "does-not-exist.txt"),
		".git",
		".git/config",
	}
	if runtime.GOOS != "windows" {
		badPaths = append(badPaths, "escape_link.txt")
	}
	for _, p := range badPaths {
		_, err := pool.Search(t.Context(), root, Request{Pattern: "secret", Paths: []string{p}})
		if !errors.Is(err, ErrPathDenied) {
			t.Errorf("Search(path=%q) err = %v, want ErrPathDenied", p, err)
		}
	}
}

func TestPoolOptionsContextFilesOnlyTruncationAndClipping(t *testing.T) {
	root := t.TempDir()
	var lines strings.Builder
	for i := range 15 {
		lines.WriteString("line ")
		lines.WriteString(strings.Repeat("x", i))
		lines.WriteString(" NEEDLE\n")
	}
	longLine := "PREFIX " + strings.Repeat("한", 300) + " NEEDLE\n"
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte(lines.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("before1\nNEEDLE\nafter1\nafter2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "long.txt"), []byte(longLine), 0o644); err != nil {
		t.Fatal(err)
	}

	pool := NewPool(PoolConfig{CacheDir: filepath.Join(t.TempDir(), "cache")})
	defer pool.Close()

	// Exact MaxMatches boundary: 1 hit in b.txt -> Truncated=false.
	exact, err := pool.Search(t.Context(), root, Request{
		Pattern:    "NEEDLE",
		Paths:      []string{"b.txt"},
		Before:     1,
		After:      2,
		MaxMatches: 1,
	})
	if err != nil {
		t.Fatalf("exact Search: %v", err)
	}
	if exact.Truncated || exact.Count != 1 || len(exact.Matches[0].Before) != 1 || len(exact.Matches[0].After) != 2 {
		t.Fatalf("exact = %+v", exact)
	}

	// Truncation when more matches exist than MaxMatches.
	trunc, err := pool.Search(t.Context(), root, Request{
		Pattern:    "NEEDLE",
		MaxMatches: 5,
	})
	if err != nil {
		t.Fatalf("trunc Search: %v", err)
	}
	if !trunc.Truncated || trunc.Count != 5 {
		t.Fatalf("trunc = %+v, want Truncated=true Count=5", trunc)
	}

	// FilesOnly returns deduplicated files with empty Matches array.
	fo, err := pool.Search(t.Context(), root, Request{
		Pattern:   "NEEDLE",
		FilesOnly: true,
	})
	if err != nil {
		t.Fatalf("filesOnly Search: %v", err)
	}
	if fo.Count != 3 || len(fo.Matches) != 0 || !slices.Equal(fo.Files, []string{"a.txt", "b.txt", "long.txt"}) {
		t.Fatalf("filesOnly = %+v", fo)
	}

	// Long UTF-8 line is clipped cleanly on a valid UTF-8 rune boundary.
	clipped, err := pool.Search(t.Context(), root, Request{
		Pattern: "PREFIX",
		Paths:   []string{"long.txt"},
	})
	if err != nil {
		t.Fatalf("clipped Search: %v", err)
	}
	if clipped.Count != 1 || !utf8.ValidString(clipped.Matches[0].Text) || !strings.HasSuffix(clipped.Matches[0].Text, "…") {
		t.Fatalf("clipped = %+v", clipped)
	}
}

func TestPoolConcurrencyLRUEvictionAndClearCache(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "cache")
	pool := NewPool(PoolConfig{CacheDir: cacheDir, MaxOpen: 2})
	defer pool.Close()

	roots := make([]string, 3)
	for i := range roots {
		r := t.TempDir()
		if err := os.WriteFile(filepath.Join(r, "f.go"), []byte("package p\nconst Token = 1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		roots[i] = r
	}

	// Concurrent cold opens + searches on the same and different repos.
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			r := roots[i%len(roots)]
			res, err := pool.Search(t.Context(), r, Request{Pattern: "Token"})
			if err != nil {
				t.Errorf("concurrent Search[%d]: %v", i, err)
				return
			}
			if res.Count != 1 || !res.Cached {
				t.Errorf("concurrent Search[%d] = %+v", i, res)
			}
		})
	}
	wg.Wait()

	pool.mu.Lock()
	openCount := len(pool.entries)
	pool.mu.Unlock()
	if openCount > 2 {
		t.Fatalf("LRU openCount = %d, want <= 2", openCount)
	}

	removed, _, err := pool.ClearCache()
	if err != nil {
		t.Fatalf("ClearCache: %v", err)
	}
	if removed == 0 {
		t.Fatal("ClearCache removed 0 files, want >= 1")
	}

	// Pool remains usable after ClearCache and rebuilds cleanly.
	res, err := pool.Search(t.Context(), roots[0], Request{Pattern: "Token"})
	if err != nil || !res.Cached || res.Count != 1 {
		t.Fatalf("Search after ClearCache = (%+v, %v)", res, err)
	}
}

func FuzzClipLineAndMatchPath(f *testing.F) {
	f.Add("normal line", "/repo", "/repo/sub/file.go")
	f.Add(strings.Repeat("한글😀", 200), "/repo", "../escape.go")
	f.Add("trailing\r", "/repo", ".git/config")
	f.Add("", "/repo", "./pkg/a.go")

	f.Fuzz(func(t *testing.T, line, root, rawPath string) {
		clipped, kept := clipLine(line)
		if kept < 0 || kept > len(line) {
			t.Fatalf("invalid kept=%d for len=%d", kept, len(line))
		}
		if utf8.ValidString(line) && !utf8.ValidString(clipped) {
			t.Fatalf("clipLine broke valid UTF-8: %q -> %q", line, clipped)
		}
		if norm, ok := normalizeMatchPath(root, rawPath); ok {
			if norm == "" || norm == "." || norm == ".." || strings.HasPrefix(norm, "../") {
				t.Fatalf("normalizeMatchPath returned unsafe path %q", norm)
			}
		}
	})
}

// An index in use is not closed for another to be opened in its place, only once
// the last search that uses it is through.
func TestAnIndexInUseOutlivesItsEviction(t *testing.T) {
	pool := NewPool(PoolConfig{CacheDir: filepath.Join(t.TempDir(), "cache"), MaxOpen: 1})
	defer pool.Close()
	open := func() *poolEntry {
		t.Helper()
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "f.go"), []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		real, err := resolveRoot(root)
		if err != nil {
			t.Fatal(err)
		}
		e, err := pool.acquire(t.Context(), real)
		if err != nil || e == nil {
			t.Fatalf("open: %v, %v", e, err)
		}
		return e
	}
	search := func(e *poolEntry) error {
		_, err := e.idx.Search(t.Context(), "package")
		return err
	}
	first := open()
	pool.release(open())
	if !first.evicted {
		t.Fatal("the first was not evicted")
	}
	if err := search(first); err != nil {
		t.Fatalf("evicted while in use: %v", err)
	}
	pool.release(first)
	if err := search(first); !errors.Is(err, ggrep.ErrIndexClosed) {
		t.Fatalf("left open once it was given back: %v", err)
	}
}
