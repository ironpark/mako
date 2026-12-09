//go:build darwin

package gitops

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCopyRegularFileAPFSCloneAndFallback(t *testing.T) {
	t.Run("invokes_fclonefileat_with_CLONE_NOOWNERCOPY_and_normalizes_mode", func(t *testing.T) {
		srcDir := t.TempDir()
		dstDir := t.TempDir()
		srcFile := filepath.Join(srcDir, "secret.env")
		if err := os.WriteFile(srcFile, []byte("TOKEN=abc\n"), 0o640); err != nil {
			t.Fatal(err)
		}
		// Set setuid bit so we verify wt.Chmod clears it after clone.
		if err := os.Chmod(srcFile, 0o640|os.ModeSetuid); err != nil {
			t.Fatal(err)
		}

		orig := fclonefileatFn
		var calls atomic.Int32
		var gotFlags atomic.Int32
		var cloneSupported atomic.Bool
		cloneSupported.Store(true)
		fclonefileatFn = func(srcFd, dstDirFd int, dst string, flags int) error {
			calls.Add(1)
			gotFlags.Store(int32(flags))
			err := orig(srcFd, dstDirFd, dst, flags)
			if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EXDEV) {
				cloneSupported.Store(false)
			}
			return err
		}
		t.Cleanup(func() { fclonefileatFn = orig })

		srcRoot, err := os.OpenRoot(srcDir)
		if err != nil {
			t.Fatal(err)
		}
		defer srcRoot.Close()
		wtRoot, err := os.OpenRoot(dstDir)
		if err != nil {
			t.Fatal(err)
		}
		defer wtRoot.Close()

		unsupported := false
		if err := copyRegularFile(srcRoot, wtRoot, "secret.env", &unsupported); err != nil {
			t.Fatalf("copyRegularFile: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("fclonefileat calls = %d, want 1", calls.Load())
		}
		if gotFlags.Load() != unix.CLONE_NOOWNERCOPY {
			t.Fatalf("flags = %#x, want CLONE_NOOWNERCOPY (%#x)", gotFlags.Load(), unix.CLONE_NOOWNERCOPY)
		}
		got, err := os.ReadFile(filepath.Join(dstDir, "secret.env"))
		if err != nil || string(got) != "TOKEN=abc\n" {
			t.Fatalf("copied content = %q, %v", got, err)
		}
		fi, err := os.Lstat(filepath.Join(dstDir, "secret.env"))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&os.ModeSetuid != 0 {
			t.Fatalf("setuid bit leaked onto cloned file: %v", fi.Mode())
		}
		if fi.Mode().Perm() != 0o640 {
			t.Fatalf("mode perm = %o, want 640", fi.Mode().Perm())
		}
		if !cloneSupported.Load() {
			t.Skip("filesystem does not support APFS clonefile; fallback verified")
		}
	})

	t.Run("fallback_latches_per_bootstrap_on_ENOTSUP", func(t *testing.T) {
		srcDir := t.TempDir()
		dstDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(srcDir, "dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
			if err := os.WriteFile(filepath.Join(srcDir, "dir", name), []byte("data-"+name), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		orig := fclonefileatFn
		var calls atomic.Int32
		fclonefileatFn = func(srcFd, dstDirFd int, dst string, flags int) error {
			calls.Add(1)
			return unix.ENOTSUP
		}
		t.Cleanup(func() { fclonefileatFn = orig })

		cfg := WorktreeConfig{CopyPaths: []string{"dir"}}
		if _, err := bootstrapPathsRecorded(srcDir, dstDir, cfg); err != nil {
			t.Fatalf("bootstrapPathsRecorded: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("fclonefileat calls = %d, want 1 (latched unsupported per bootstrap)", calls.Load())
		}
		for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
			got, err := os.ReadFile(filepath.Join(dstDir, "dir", name))
			if err != nil || string(got) != "data-"+name {
				t.Fatalf("%s = %q, %v", name, got, err)
			}
		}
	})

	t.Run("EEXIST_does_not_fall_back", func(t *testing.T) {
		srcDir := t.TempDir()
		dstDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(srcDir, "dup.txt"), []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dstDir, "dup.txt"), []byte("existing"), 0o600); err != nil {
			t.Fatal(err)
		}

		orig := fclonefileatFn
		var calls atomic.Int32
		fclonefileatFn = func(srcFd, dstDirFd int, dst string, flags int) error {
			calls.Add(1)
			return unix.EEXIST
		}
		t.Cleanup(func() { fclonefileatFn = orig })

		srcRoot, err := os.OpenRoot(srcDir)
		if err != nil {
			t.Fatal(err)
		}
		defer srcRoot.Close()
		wtRoot, err := os.OpenRoot(dstDir)
		if err != nil {
			t.Fatal(err)
		}
		defer wtRoot.Close()

		unsupported := false
		err = copyRegularFile(srcRoot, wtRoot, "dup.txt", &unsupported)
		if !errors.Is(err, unix.EEXIST) {
			t.Fatalf("err = %v, want EEXIST", err)
		}
		if unsupported {
			t.Fatal("EEXIST should not latch cloneUnsupported")
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
	})

	t.Run("restrictive_umask_matches_byte_copy_mode", func(t *testing.T) {
		srcDir := t.TempDir()
		dstCloneDir := t.TempDir()
		dstCopyDir := t.TempDir()
		srcFile := filepath.Join(srcDir, "world.txt")
		if err := os.WriteFile(srcFile, []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(srcFile, 0o644); err != nil {
			t.Fatal(err)
		}

		// Apply a restrictive process umask (0o077) for the duration of this subtest.
		oldMask := unix.Umask(0o077)
		t.Cleanup(func() { unix.Umask(oldMask) })

		srcRoot, err := os.OpenRoot(srcDir)
		if err != nil {
			t.Fatal(err)
		}
		defer srcRoot.Close()
		cloneRoot, err := os.OpenRoot(dstCloneDir)
		if err != nil {
			t.Fatal(err)
		}
		defer cloneRoot.Close()
		copyRoot, err := os.OpenRoot(dstCopyDir)
		if err != nil {
			t.Fatal(err)
		}
		defer copyRoot.Close()

		unsupportedFalse := false
		if err := copyRegularFile(srcRoot, cloneRoot, "world.txt", &unsupportedFalse); err != nil {
			t.Fatalf("clone copyRegularFile: %v", err)
		}
		unsupportedTrue := true
		if err := copyRegularFile(srcRoot, copyRoot, "world.txt", &unsupportedTrue); err != nil {
			t.Fatalf("fallback copyRegularFile: %v", err)
		}

		cloneInfo, err := os.Lstat(filepath.Join(dstCloneDir, "world.txt"))
		if err != nil {
			t.Fatal(err)
		}
		copyInfo, err := os.Lstat(filepath.Join(dstCopyDir, "world.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if cloneInfo.Mode().Perm() != 0o600 {
			t.Fatalf("cloned perm = %o, want 600 under umask 077", cloneInfo.Mode().Perm())
		}
		if cloneInfo.Mode().Perm() != copyInfo.Mode().Perm() {
			t.Fatalf("cloned perm %o != byte-copy perm %o", cloneInfo.Mode().Perm(), copyInfo.Mode().Perm())
		}
	})
}
