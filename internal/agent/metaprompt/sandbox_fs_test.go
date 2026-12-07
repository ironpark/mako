package metaprompt

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReadSandboxedFile(t *testing.T) {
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

	got, err := GlobSandboxed(root, "**/*.go")
	if err != nil {
		t.Fatalf("GlobSandboxed(**/*.go): %v", err)
	}
	want := []string{"internal/a/b/foo2.go", "internal/a/foo1.go", "main.go"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	got2, err := GlobSandboxed(root, "internal/**/foo*.go")
	if err != nil {
		t.Fatalf("GlobSandboxed(internal/**/foo*.go): %v", err)
	}
	want2 := []string{"internal/a/b/foo2.go", "internal/a/foo1.go"}
	if !slices.Equal(got2, want2) {
		t.Fatalf("got %v, want %v", got2, want2)
	}

	// .git skipped by default.
	all, err := GlobSandboxed(root, "**")
	if err != nil {
		t.Fatalf("GlobSandboxed(**): %v", err)
	}
	for _, p := range all {
		if strings.HasPrefix(p, ".git/") {
			t.Fatalf(".git file leaked into **: %v", all)
		}
	}

	// Explicit .git pattern matches .git files.
	gitFiles, err := GlobSandboxed(root, ".git/*")
	if err != nil {
		t.Fatalf("GlobSandboxed(.git/*): %v", err)
	}
	if !slices.Equal(gitFiles, []string{".git/config"}) {
		t.Fatalf("gitFiles = %v", gitFiles)
	}

	// Invalid / escaping patterns rejected.
	for _, bad := range []string{"", "a\x00b", "/abs/*.go", "../**/*.go", "a/../b", "[unclosed"} {
		if _, err := GlobSandboxed(root, bad); err == nil {
			t.Errorf("GlobSandboxed(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestGlobSandboxedCap(t *testing.T) {
	root := t.TempDir()
	for i := range MaxFSGlobResults + 25 {
		name := fmt.Sprintf("f%04d.txt", i)
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := GlobSandboxed(root, "*.txt")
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
