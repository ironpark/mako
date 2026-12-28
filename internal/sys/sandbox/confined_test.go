package sandbox

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestOpenConfinedDirCatchesTOCTOUSymlinkSwapToGit(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "a", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}

	swapped := false
	hook := func(seg string) {
		if seg != "a" || swapped {
			return
		}
		swapped = true
		// Move the real directory "a" aside and swap a symlink a -> .git
		// directly between cur.Lstat("a") and cur.OpenRoot("a").
		if err := os.Rename(filepath.Join(base, "a"), filepath.Join(base, "a.orig")); err != nil {
			t.Errorf("rename a: %v", err)
			return
		}
		if err := os.Symlink(".git", filepath.Join(base, "a")); err != nil {
			t.Errorf("symlink a -> .git: %v", err)
		}
	}
	beforeOpenRootHook.Store(&hook)
	t.Cleanup(func() { beforeOpenRootHook.Store(nil) })

	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	err = WriteConfinedFile(root, "a/hooks/pre-commit", []byte("#!/bin/sh\necho pwned\n"), ConfinedWriteOptions{
		CreateDirs:    true,
		DenyProtected: true,
	})
	if !swapped {
		t.Fatal("expected TOCTOU hook to fire")
	}
	if err == nil {
		t.Fatal("WriteConfinedFile succeeded across TOCTOU symlink swap")
	}
	if !errors.Is(err, ErrSymlink) {
		t.Fatalf("err = %v, want errors.Is(_, ErrSymlink)", err)
	}
	if _, statErr := os.Lstat(filepath.Join(base, ".git", "hooks", "pre-commit")); !os.IsNotExist(statErr) {
		t.Fatalf(".git/hooks/pre-commit was created despite TOCTOU symlink swap (err=%v)", statErr)
	}
}

func TestOpenConfinedDirCatchesTOCTOUSymlinkSwapWhenUnprotected(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "other"), 0o755); err != nil {
		t.Fatal(err)
	}

	swapped := false
	hook := func(seg string) {
		if seg != "a" || swapped {
			return
		}
		swapped = true
		_ = os.Rename(filepath.Join(base, "a"), filepath.Join(base, "a.orig"))
		_ = os.Symlink("other", filepath.Join(base, "a"))
	}
	beforeOpenRootHook.Store(&hook)
	t.Cleanup(func() { beforeOpenRootHook.Store(nil) })

	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	dir, err := OpenConfinedDir(root, "a", ConfinedDirOptions{})
	if !swapped {
		t.Fatal("expected TOCTOU hook to fire")
	}
	if err == nil {
		_ = dir.Close()
		t.Fatal("OpenConfinedDir succeeded across TOCTOU symlink swap")
	}
	if !errors.Is(err, ErrSymlink) {
		t.Fatalf("err = %v, want ErrSymlink", err)
	}
}

func TestOpenConfinedDirProtectedSameFileIdentity(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	for _, d := range []string{".git", ".claude", ".mise", ".vscode", ".cargo", "sub/.git", "sub/.mise", "sub/.vscode"} {
		if err := os.MkdirAll(filepath.Join(base, filepath.FromSlash(d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Root-level protected dirs include ProtectedDirs and ProtectedTopDirs.
	topProtected := statProtectedDirs(root, true, true, true)
	for _, want := range []string{".git", ".claude", ".mise", ".vscode"} {
		info, err := os.Stat(filepath.Join(base, want, "."))
		if err != nil {
			t.Fatal(err)
		}
		matched, ok := matchProtectedFileInfo(info, topProtected)
		if !ok || matched != want {
			t.Errorf("root matchProtectedFileInfo(%s) = (%q, %v), want (%q, true)", want, matched, ok, want)
		}
	}

	// Non-root protected dirs include ProtectedDirs (.git) but NOT ProtectedTopDirs (.vscode).
	subRoot, err := root.OpenRoot("sub")
	if err != nil {
		t.Fatal(err)
	}
	defer subRoot.Close()
	nestedProtected := statProtectedDirs(subRoot, false, true, true)
	gitInfo, err := os.Stat(filepath.Join(base, "sub", ".git", "."))
	if err != nil {
		t.Fatal(err)
	}
	if matched, ok := matchProtectedFileInfo(gitInfo, nestedProtected); !ok || matched != ".git" {
		t.Errorf("nested .git match = (%q, %v), want (\".git\", true)", matched, ok)
	}
	miseInfo, err := os.Stat(filepath.Join(base, "sub", ".mise", "."))
	if err != nil {
		t.Fatal(err)
	}
	if matched, ok := matchProtectedFileInfo(miseInfo, nestedProtected); !ok || matched != ".mise" {
		t.Errorf("nested .mise match = (%q, %v), want (\".mise\", true)", matched, ok)
	}
	vscodeInfo, err := os.Stat(filepath.Join(base, "sub", ".vscode", "."))
	if err != nil {
		t.Fatal(err)
	}
	if matched, ok := matchProtectedFileInfo(vscodeInfo, nestedProtected); ok {
		t.Errorf("nested .vscode unexpectedly matched protected dir %q", matched)
	}

	// DenyGit-only protects .git but allows .vscode and .claude.
	gitOnly := statProtectedDirs(root, true, false, true)
	if matched, ok := matchProtectedFileInfo(vscodeInfo, gitOnly); ok {
		t.Errorf("DenyGit matched .vscode as %q", matched)
	}
	rootGitInfo, err := os.Stat(filepath.Join(base, ".git", "."))
	if err != nil {
		t.Fatal(err)
	}
	if matched, ok := matchProtectedFileInfo(rootGitInfo, gitOnly); !ok || matched != ".git" {
		t.Errorf("DenyGit .git match = (%q, %v), want (\".git\", true)", matched, ok)
	}

	// Slash-protected parent dir (.cargo): ignored when seg == ".cargo", matched when seg is an alias (e.g. "CARGO~1").
	if infos := statSlashProtectedParentDirs(root, ".cargo"); len(infos) != 0 {
		t.Errorf("statSlashProtectedParentDirs(.cargo) = %d, want 0", len(infos))
	}
	aliasInfos := statSlashProtectedParentDirs(root, "CARGO~1")
	cargoInfo, err := os.Stat(filepath.Join(base, ".cargo", "."))
	if err != nil {
		t.Fatal(err)
	}
	if matched, ok := matchProtectedFileInfo(cargoInfo, aliasInfos); !ok || matched != ".cargo" {
		t.Errorf("CARGO~1 alias match = (%q, %v), want (\".cargo\", true)", matched, ok)
	}
}

func TestCheckConfinedLeafAndHardlinkAliases(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	for _, rel := range []string{".mcp.json", ".devcontainer.json", "mise.toml", ".mise.toml", ".Rprofile", ".git", ".cargo/config.toml", ".cargo/other.txt", "sub/.Rprofile", "regular.txt"} {
		p := filepath.Join(base, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("data\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(base, "adir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink("regular.txt", filepath.Join(base, "leaf-link")); err != nil {
			t.Fatal(err)
		}
		// Hardlinks simulate same-inode aliases (as Windows 8.3 short names do).
		for src, dst := range map[string]string{
			".mcp.json":          "MCP_ALIAS",
			".devcontainer.json": "DEVCONTAINER_ALIAS",
			"mise.toml":          "MISE_ALIAS",
			".mise.toml":         "DOTMISE_ALIAS",
			".Rprofile":          "RPROF_ALIAS",
			".git":               "GIT_ALIAS",
			".cargo/config.toml": ".cargo/CONFIG_ALIAS",
		} {
			if err := os.Link(filepath.Join(base, filepath.FromSlash(src)), filepath.Join(base, filepath.FromSlash(dst))); err != nil {
				t.Fatal(err)
			}
		}
	}

	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Regular non-protected existing file succeeds and returns FileInfo.
	if info, err := CheckConfinedLeaf(root, "regular.txt", true, true); err != nil || info == nil {
		t.Fatalf("regular.txt: info=%v err=%v", info, err)
	}
	// Non-existent non-protected leaf succeeds with (nil, nil).
	if info, err := CheckConfinedLeaf(root, "brand-new.txt", true, true); err != nil || info != nil {
		t.Fatalf("brand-new.txt: info=%v err=%v", info, err)
	}
	// Directory leaf rejected.
	if _, err := CheckConfinedLeaf(root, "adir", true, true); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("adir: err=%v, want not a regular file", err)
	}
	// Lexical protected leaves rejected.
	for _, bad := range []string{".mcp.json", ".MCP.JSON", ".devcontainer.json", "mise.toml", "MISE.TOML", ".mise.toml", ".mise", ".Rprofile", ".git", ".vscode"} {
		if _, err := CheckConfinedLeaf(root, bad, true, true); !errors.Is(err, ErrProtectedPath) {
			t.Errorf("CheckConfinedLeaf(%q) = %v, want ErrProtectedPath", bad, err)
		}
	}
	// Nested .Rprofile is allowed (ProtectedTopFiles applies only atRoot).
	subRoot, err := OpenConfinedDir(root, "sub", ConfinedDirOptions{DenyProtected: true})
	if err != nil {
		t.Fatal(err)
	}
	defer subRoot.Close()
	if info, err := CheckConfinedLeaf(subRoot, ".Rprofile", false, true); err != nil || info == nil {
		t.Errorf("nested sub/.Rprofile: info=%v err=%v", info, err)
	}

	// .cargo/config.toml and .cargo/config rejected; .cargo/other.txt allowed.
	cargoRoot, err := OpenConfinedDir(root, ".cargo", ConfinedDirOptions{DenyProtected: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cargoRoot.Close()
	for _, bad := range []string{"config.toml", "CONFIG.TOML", "config"} {
		if _, err := CheckConfinedLeaf(cargoRoot, bad, false, true); !errors.Is(err, ErrProtectedPath) {
			t.Errorf(".cargo/%s: err=%v, want ErrProtectedPath", bad, err)
		}
	}
	if info, err := CheckConfinedLeaf(cargoRoot, "other.txt", false, true); err != nil || info == nil {
		t.Errorf(".cargo/other.txt: info=%v err=%v", info, err)
	}

	if runtime.GOOS != "windows" {
		// Symlink leaf rejected with ErrSymlink and "not a regular file".
		if _, err := CheckConfinedLeaf(root, "leaf-link", true, true); !errors.Is(err, ErrSymlink) || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("leaf-link: err=%v, want ErrSymlink + not a regular file", err)
		}
		// Hardlink (os.SameFile) aliases of protected leaves rejected.
		for _, alias := range []string{"MCP_ALIAS", "DEVCONTAINER_ALIAS", "MISE_ALIAS", "DOTMISE_ALIAS", "RPROF_ALIAS", "GIT_ALIAS"} {
			if _, err := CheckConfinedLeaf(root, alias, true, true); !errors.Is(err, ErrProtectedPath) {
				t.Errorf("hardlink alias %q: err=%v, want ErrProtectedPath", alias, err)
			}
		}
		if _, err := CheckConfinedLeaf(cargoRoot, "CONFIG_ALIAS", false, true); !errors.Is(err, ErrProtectedPath) {
			t.Errorf(".cargo/CONFIG_ALIAS: err=%v, want ErrProtectedPath", err)
		}
		// DenyGit-only catches hardlink to worktree .git file while allowing .mcp.json.
		if _, err := CheckConfinedLeafWithOptions(root, "GIT_ALIAS", ConfinedLeafOptions{AtRoot: true, DenyGit: true}); !errors.Is(err, ErrProtectedPath) {
			t.Errorf("DenyGit GIT_ALIAS: err=%v, want ErrProtectedPath", err)
		}
		if info, err := CheckConfinedLeafWithOptions(root, ".mcp.json", ConfinedLeafOptions{AtRoot: true, DenyGit: true}); err != nil || info == nil {
			t.Errorf("DenyGit .mcp.json: info=%v err=%v", info, err)
		}
	}
}

func TestWriteConfinedFileAndPathValidation(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Create nested file and verify atomic write + mode preservation.
	if err := WriteConfinedFile(root, "a/b/file.txt", []byte("v1\n"), ConfinedWriteOptions{
		CreateDirs:    true,
		FilePerm:      0o640,
		DenyProtected: true,
		TempPrefix:    ".mako-test-",
	}); err != nil {
		t.Fatalf("WriteConfinedFile create: %v", err)
	}
	if err := os.Chmod(filepath.Join(base, "a", "b", "file.txt"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := WriteConfinedFile(root, "a/b/file.txt", []byte("v2\n"), ConfinedWriteOptions{
		PreservePerm:  true,
		DenyProtected: true,
		TempPrefix:    ".mako-test-",
	}); err != nil {
		t.Fatalf("WriteConfinedFile overwrite: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(base, "a", "b", "file.txt")); err != nil || string(got) != "v2\n" {
		t.Fatalf("content = %q, %v", got, err)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(filepath.Join(base, "a", "b", "file.txt")); err != nil || info.Mode().Perm() != 0o640 {
			t.Fatalf("perm = %o, err=%v, want 0640", info.Mode().Perm(), err)
		}
	}

	// Trailing slash from filepath.Split works in OpenConfinedDir.
	if dir, err := OpenConfinedDir(root, "a/b/", ConfinedDirOptions{DenyProtected: true}); err != nil {
		t.Fatalf("OpenConfinedDir(a/b/): %v", err)
	} else {
		_ = dir.Close()
	}

	// Missing dir with CreateDirs=false wraps fs.ErrNotExist.
	if _, err := OpenConfinedDir(root, "missing/dir", ConfinedDirOptions{}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing dir err = %v, want fs.ErrNotExist", err)
	}

	// Rejecting .cargo/config.toml with CreateDirs=true must NOT create .cargo.
	if err := WriteConfinedFile(root, ".cargo/config.toml", []byte("bad"), ConfinedWriteOptions{
		CreateDirs:    true,
		DenyProtected: true,
	}); !errors.Is(err, ErrProtectedPath) {
		t.Fatalf(".cargo/config.toml err = %v, want ErrProtectedPath", err)
	}
	if _, err := os.Lstat(filepath.Join(base, ".cargo")); !os.IsNotExist(err) {
		t.Fatalf(".cargo directory was created despite rejection (err=%v)", err)
	}

	// Rejecting newdir/.git/config with CreateDirs=true and DenyGit=true must NOT create newdir.
	if err := WriteConfinedFile(root, "newdir/.git/config", []byte("bad"), ConfinedWriteOptions{
		CreateDirs: true,
		DenyGit:    true,
	}); !errors.Is(err, ErrProtectedPath) {
		t.Fatalf("newdir/.git/config err = %v, want ErrProtectedPath", err)
	}
	if _, err := os.Lstat(filepath.Join(base, "newdir")); !os.IsNotExist(err) {
		t.Fatalf("newdir was created despite .git rejection (err=%v)", err)
	}

	// DenyGit=true (without DenyProtected) allows .vscode/settings.json and .envrc.
	if err := WriteConfinedFile(root, ".vscode/settings.json", []byte("{}\n"), ConfinedWriteOptions{
		CreateDirs: true,
		DenyGit:    true,
	}); err != nil {
		t.Fatalf("DenyGit .vscode/settings.json: %v", err)
	}
	if err := WriteConfinedFile(root, ".envrc", []byte("export FOO=1\n"), ConfinedWriteOptions{
		DenyGit: true,
	}); err != nil {
		t.Fatalf("DenyGit .envrc: %v", err)
	}

	// Invalid paths rejected.
	for _, bad := range []string{"", ".", "..", "../x", "a/../b", "/abs", "a//b", "a\x00b", "C:foo"} {
		if _, err := OpenConfinedDir(root, bad, ConfinedDirOptions{}); bad != "" && bad != "." && err == nil {
			t.Errorf("OpenConfinedDir(%q) unexpectedly succeeded", bad)
		}
		if err := WriteConfinedFile(root, bad, []byte("x"), ConfinedWriteOptions{}); err == nil {
			t.Errorf("WriteConfinedFile(%q) unexpectedly succeeded", bad)
		}
	}
	if runtime.GOOS != "windows" {
		if _, err := OpenConfinedDir(root, `a\b`, ConfinedDirOptions{}); err == nil {
			t.Error(`OpenConfinedDir("a\b") unexpectedly succeeded on non-Windows`)
		}
	}
}

func FuzzNormalizeConfinedRel(f *testing.F) {
	for _, seed := range []string{
		"", ".", "..", "../a", "a/../b", "a/b/", "a//b", "/etc/passwd",
		`a\b`, "C:foo", "C:/foo", "a\x00b", ".git/hooks", ".cargo/config.toml",
		"src/main.go", "nested/dir/file.txt",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, rel string) {
		for _, allowDot := range []bool{false, true} {
			got, err := normalizeConfinedRel(rel, allowDot)
			if err != nil {
				continue
			}
			if got == "." {
				if !allowDot {
					t.Fatalf("normalizeConfinedRel(%q, false) returned '.'", rel)
				}
				continue
			}
			if strings.ContainsRune(got, '\x00') || strings.HasPrefix(got, "/") || strings.HasSuffix(got, "/") {
				t.Fatalf("normalizeConfinedRel(%q, %v) = %q has invalid boundary/NUL", rel, allowDot, got)
			}
			for seg := range strings.SplitSeq(got, "/") {
				if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "/\\") {
					t.Fatalf("normalizeConfinedRel(%q, %v) = %q has invalid segment %q", rel, allowDot, got, seg)
				}
			}
		}
	})
}
