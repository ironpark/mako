package metaprompt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReadSandboxedFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()

	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "nested.txt"), []byte("nested"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "sub", "nested.txt"), filepath.Join(root, "in-link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(root, "escape-link.txt")); err != nil {
		t.Fatal(err)
	}

	// Normal read.
	got, err := ReadSandboxedFile(root, "hello.txt", 0)
	if err != nil || got != "0123456789abcdef" {
		t.Fatalf("normal read = (%q, %v)", got, err)
	}

	// Capped read.
	got, err = ReadSandboxedFile(root, "hello.txt", 6)
	if err != nil || got != "012345" {
		t.Fatalf("capped read = (%q, %v)", got, err)
	}

	// Symlink staying inside root is allowed.
	got, err = ReadSandboxedFile(root, "in-link.txt", 0)
	if err != nil || got != "nested" {
		t.Fatalf("in-root symlink = (%q, %v)", got, err)
	}

	// Rejections.
	badPaths := []string{
		"",
		"bad\x00name",
		"/etc/passwd",
		"../secret.txt",
		"sub/../../secret.txt",
		"sub",
		"escape-link.txt",
		"does-not-exist.txt",
	}
	for _, p := range badPaths {
		if _, err := ReadSandboxedFile(root, p, 0); err == nil {
			t.Errorf("ReadSandboxedFile(%q) unexpectedly succeeded", p)
		}
	}
}

func TestGlobSandboxed(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()

	files := []string{
		"main.go",
		"README.md",
		"internal/a/foo1.go",
		"internal/a/b/foo2.go",
		"internal/a/b/bar.txt",
		".git/config",
	}
	for _, f := range files {
		full := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "leak.go"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink escaping root (both file and directory) must never appear.
	if err := os.Symlink(filepath.Join(outside, "leak.go"), filepath.Join(root, "leak.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "outside-dir")); err != nil {
		t.Fatal(err)
	}

	got, err := GlobSandboxed(t.Context(), root, "**/*.go")
	if err != nil {
		t.Fatalf("GlobSandboxed(**/*.go): %v", err)
	}
	want := []string{"internal/a/b/foo2.go", "internal/a/foo1.go", "main.go"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	got2, err := GlobSandboxed(t.Context(), root, "internal/**/foo*.go")
	if err != nil {
		t.Fatalf("GlobSandboxed(internal/**/foo*.go): %v", err)
	}
	want2 := []string{"internal/a/b/foo2.go", "internal/a/foo1.go"}
	if !slices.Equal(got2, want2) {
		t.Fatalf("got %v, want %v", got2, want2)
	}

	// .git skipped by default.
	all, err := GlobSandboxed(t.Context(), root, "**")
	if err != nil {
		t.Fatalf("GlobSandboxed(**): %v", err)
	}
	for _, p := range all {
		if strings.HasPrefix(p, ".git/") {
			t.Fatalf(".git file leaked into **: %v", all)
		}
	}

	// Explicit .git pattern matches .git files.
	gitFiles, err := GlobSandboxed(t.Context(), root, ".git/*")
	if err != nil {
		t.Fatalf("GlobSandboxed(.git/*): %v", err)
	}
	if !slices.Equal(gitFiles, []string{".git/config"}) {
		t.Fatalf("gitFiles = %v", gitFiles)
	}

	// Invalid / escaping patterns rejected.
	for _, bad := range []string{"", "a\x00b", "/abs/*.go", "../**/*.go", "a/../b", "[unclosed"} {
		if _, err := GlobSandboxed(t.Context(), root, bad); err == nil {
			t.Errorf("GlobSandboxed(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestGlobSandboxedCap(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for i := range MaxFSGlobResults + 25 {
		name := fmt.Sprintf("f%04d.txt", i)
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := GlobSandboxed(t.Context(), root, "*.txt")
	if err != nil {
		t.Fatalf("GlobSandboxed: %v", err)
	}
	if len(got) != MaxFSGlobResults {
		t.Fatalf("len = %d, want %d", len(got), MaxFSGlobResults)
	}
	if got[0] != "f0000.txt" || got[len(got)-1] != fmt.Sprintf("f%04d.txt", MaxFSGlobResults-1) {
		t.Fatalf("unexpected bounds: first=%q last=%q", got[0], got[len(got)-1])
	}
}

func TestReadSandboxedFileBlocksGitAndSanitizesErrors(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()

	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[core]"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sub", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", ".git", "config"), []byte("[core]"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, ".git", "config"), filepath.Join(root, "git-link.txt")); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "top-secret-file.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(root, "escape-link.txt")); err != nil {
		t.Fatal(err)
	}
	danglingTarget := filepath.Join(outside, "missing-secret-target.txt")
	if err := os.Symlink(danglingTarget, filepath.Join(root, "dangling-link.txt")); err != nil {
		t.Fatal(err)
	}

	// .git direct paths and symlinks into .git are blocked.
	gitPaths := []string{".git", ".git/config", "sub/.git/config", "git-link.txt"}
	if foldCase {
		gitPaths = append(gitPaths, ".GIT/config")
	}
	for _, p := range gitPaths {
		_, err := ReadSandboxedFile(root, p, 0)
		if err == nil {
			t.Errorf("ReadSandboxedFile(%q) unexpectedly allowed .git access", p)
			continue
		}
		if strings.Contains(err.Error(), root) {
			t.Errorf("ReadSandboxedFile(%q) error leaked root path: %v", p, err)
		}
	}

	// Symlink into .git must also not leak via default GlobSandboxed(**).
	all, err := GlobSandboxed(t.Context(), root, "**")
	if err != nil {
		t.Fatalf("GlobSandboxed(**): %v", err)
	}
	if slices.Contains(all, "git-link.txt") {
		t.Fatalf("symlink targeting .git leaked into GlobSandboxed(**): %v", all)
	}

	// Errors must never leak host root or outside symlink targets.
	checkSanitized := []string{"does-not-exist.txt", "escape-link.txt", "dangling-link.txt"}
	for _, p := range checkSanitized {
		_, err := ReadSandboxedFile(root, p, 0)
		if err == nil {
			t.Fatalf("ReadSandboxedFile(%q) unexpectedly succeeded", p)
		}
		msg := err.Error()
		for _, secret := range []string{root, outside, "top-secret-file.txt", "missing-secret-target.txt"} {
			if strings.Contains(msg, secret) {
				t.Errorf("ReadSandboxedFile(%q) leaked %q in error: %s", p, secret, msg)
			}
		}
	}
}

func TestRelWithinRootCaseFolding(t *testing.T) {
	origFold := foldCase
	foldCase = true
	t.Cleanup(func() { foldCase = origFold })

	root := filepath.Join(string(filepath.Separator), "Tmp", "Repo")
	sameCase := filepath.Join(root, "sub", "file.txt")
	diffCase := filepath.Join(string(filepath.Separator), "TMP", "REPO", "sub", "file.txt")
	sibling := filepath.Join(string(filepath.Separator), "TMP", "REPO2", "file.txt")

	if rel, ok := relWithinRoot(root, sameCase); !ok || filepath.ToSlash(rel) != "sub/file.txt" {
		t.Fatalf("sameCase = (%q, %v)", rel, ok)
	}
	if rel, ok := relWithinRoot(root, diffCase); !ok || filepath.ToSlash(rel) != "sub/file.txt" {
		t.Fatalf("diffCase = (%q, %v), want (sub/file.txt, true)", rel, ok)
	}
	if rel, ok := relWithinRoot(root, sibling); ok {
		t.Fatalf("sibling unexpectedly matched root: (%q, %v)", rel, ok)
	}
}

func TestGlobSandboxedBoundedTraversalAndPruning(t *testing.T) {
	root := t.TempDir()
	// Create nested directories that should be pruned by top-level *.txt.
	for i := range 20 {
		dir := filepath.Join(root, fmt.Sprintf("dir%02d", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "nested.txt"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "top.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// With maxFSGlobEntries=25, dir00..dir19 (20 dirs) + top.txt (1 file) = 21 entries
	// because pruning skips descending into dir00..dir19 (which would add 20 more entries = 41 > 25).
	origMax := maxFSGlobEntries
	maxFSGlobEntries = 25
	t.Cleanup(func() { maxFSGlobEntries = origMax })

	got, err := GlobSandboxed(t.Context(), root, "*.txt")
	if err != nil {
		t.Fatalf("GlobSandboxed(*.txt): %v", err)
	}
	if !slices.Equal(got, []string{"top.txt"}) {
		t.Fatalf("got %v, want [top.txt]", got)
	}

	// A walk that does not reach every file says so: top.txt comes after dir00..dir19.
	for _, pattern := range []string{"**/*.txt", "**/top.txt"} {
		if got, err := GlobSandboxed(t.Context(), root, pattern); err == nil {
			t.Fatalf("GlobSandboxed(%s) cut short = %v, want an error", pattern, got)
		}
	}
	maxFSGlobEntries = 41 // all there is
	if got, err := GlobSandboxed(t.Context(), root, "**/*.txt"); err != nil || len(got) != 21 {
		t.Fatalf("GlobSandboxed(**/*.txt) = %d files, %v, want 21", len(got), err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := GlobSandboxed(ctx, root, "**/*.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("GlobSandboxed after cancel = %v, %v", got, err)
	}
}
