//go:build unix

package migrate

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestCopyFileOverwriteStreamingAndPermissions(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "large.bin")
	dstDir := filepath.Join(dir, "out")
	dst := filepath.Join(dstDir, "target.bin")

	payload := bytes.Repeat([]byte("0123456789abcdef"), 128*1024) // 2 MiB
	if err := os.WriteFile(src, payload, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := copyFileOverwrite(src, dst, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("copied %d bytes, want %d", len(got), len(payload))
	}
	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %o, want 0755", fi.Mode().Perm())
	}
	entries, err := os.ReadDir(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "target.bin" {
		t.Fatalf("unexpected temp files left in %s: %v", dstDir, entries)
	}

	// Missing src fails cleanly without leaving temp files.
	if err := copyFileOverwrite(filepath.Join(dir, "missing.bin"), dst, 0o644); err == nil {
		t.Fatal("expected error for missing source")
	}
	entries, _ = os.ReadDir(dstDir)
	if len(entries) != 1 {
		t.Fatalf("temp file leaked on failure: %v", entries)
	}
}

func TestMovePathJournaledRestoresOverwrittenFileAndSymlink(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	dstDir := filepath.Join(dir, "dst")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}

	srcFile := filepath.Join(srcDir, "log.jsonl")
	dstFile := filepath.Join(dstDir, "log.jsonl")
	if err := os.WriteFile(srcFile, []byte("SRC_FILE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dstFile, []byte("OLD_DST_FILE"), 0o640); err != nil {
		t.Fatal(err)
	}

	srcLink := filepath.Join(srcDir, "link")
	dstLink := filepath.Join(dstDir, "link")
	if err := os.Symlink("/src/target", srcLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dst/old-target", dstLink); err != nil {
		t.Fatal(err)
	}

	preExisting := filepath.Join(dstDir, "keep.txt")
	if err := os.WriteFile(preExisting, []byte("KEEP"), 0o644); err != nil {
		t.Fatal(err)
	}

	j := &journal{}
	if err := j.move(srcDir, dstDir); err != nil {
		t.Fatalf("j.move: %v", err)
	}
	if got, err := os.ReadFile(dstFile); err != nil || string(got) != "SRC_FILE" {
		t.Fatalf("dstFile after move = %q (%v)", got, err)
	}
	if target, err := os.Readlink(dstLink); err != nil || target != "/src/target" {
		t.Fatalf("dstLink after move = %q (%v)", target, err)
	}

	if err := j.rollback(); err != nil {
		t.Fatalf("j.rollback: %v", err)
	}

	if got, err := os.ReadFile(srcFile); err != nil || string(got) != "SRC_FILE" {
		t.Fatalf("srcFile after rollback = %q (%v)", got, err)
	}
	if got, err := os.ReadFile(dstFile); err != nil || string(got) != "OLD_DST_FILE" {
		t.Fatalf("dstFile after rollback = %q (%v)", got, err)
	}
	if fi, err := os.Stat(dstFile); err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("dstFile mode after rollback = %v (%v), want 0640", fi, err)
	}
	if target, err := os.Readlink(srcLink); err != nil || target != "/src/target" {
		t.Fatalf("srcLink after rollback = %q (%v)", target, err)
	}
	if target, err := os.Readlink(dstLink); err != nil || target != "/dst/old-target" {
		t.Fatalf("dstLink after rollback = %q (%v)", target, err)
	}
	if got, err := os.ReadFile(preExisting); err != nil || string(got) != "KEEP" {
		t.Fatalf("keep.txt after rollback = %q (%v)", got, err)
	}
}
