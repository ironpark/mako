package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestListDirPutsDirectoriesFirst(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"b.txt", "A.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "z"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "z"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	got, err := listDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range got.GetEntries() {
		names = append(names, e.GetName())
	}
	if strings.Join(names, ",") != "link,z,A.txt,b.txt" || !got.GetEntries()[0].GetLink() || !got.GetEntries()[0].GetDir() {
		t.Fatalf("entries = %+v", got.GetEntries())
	}
	if _, err := listDir("relative"); err == nil {
		t.Fatal("a relative path was listed")
	}
}

func TestReadFileTellsTextFromBinary(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	text := write("t.txt", []byte("한글 text\n"))
	if f, err := readFile(text, 0); err != nil || f.GetBinary() || string(f.GetData()) != "한글 text\n" || f.GetTruncated() {
		t.Fatalf("text = %+v, %v", f, err)
	}
	// Cut inside a rune, it is still text.
	if f, err := readFile(text, 2); err != nil || f.GetBinary() || !f.GetTruncated() {
		t.Fatalf("cut text = %+v, %v", f, err)
	}
	if f, err := readFile(write("b.bin", []byte{1, 0, 2}), 0); err != nil || !f.GetBinary() || f.GetData() != nil {
		t.Fatalf("binary = %+v, %v", f, err)
	}
	if _, err := readFile(dir, 0); err == nil {
		t.Fatal("a directory was read")
	}
}

func TestListDirMarksWhatGitIgnores(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	for name, body := range map[string]string{".gitignore": "build/\n*.log\n", "main.go": "x", "run.log": "x", "build/out": "x"} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := listDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	ignored := map[string]bool{}
	for _, e := range got.GetEntries() {
		ignored[e.GetName()] = e.GetIgnored()
	}
	want := map[string]bool{".git": false, ".gitignore": false, "build": true, "main.go": false, "run.log": true}
	for name, w := range want {
		if ignored[name] != w {
			t.Errorf("%s ignored %v, want %v", name, ignored[name], w)
		}
	}
	// Outside a repository nothing is.
	plain := t.TempDir()
	if err := os.WriteFile(filepath.Join(plain, "run.log"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := listDir(plain); got.GetEntries()[0].GetIgnored() {
		t.Error("a file outside a repository is ignored")
	}
}

func TestWriteFileKeepsModeAndRefusesAStaleWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "run.sh")
	if err := os.WriteFile(path, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	read, err := readFile(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	f, err := writeFile(path, []byte("new"), protocol.TimeOf(read.GetModTime()))
	if err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if got, _ := os.ReadFile(path); string(got) != "new" || info.Mode().Perm() != 0o755 || f.GetSize() != 3 {
		t.Fatalf("after write: %q, mode %v, reply %+v", got, info.Mode(), f)
	}
	// Written with the time from before the last write, it is refused.
	if _, err := writeFile(path, []byte("stale"), protocol.TimeOf(read.GetModTime()).Add(-time.Second)); !protocol.HasCode(err, protocol.CodeChanged) {
		t.Fatalf("stale write: %v, want CodeChanged", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "new" {
		t.Fatalf("a refused write changed the file to %q", got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("left behind: %v", entries)
	}
	// A new file is created.
	if _, err := writeFile(filepath.Join(dir, "fresh.txt"), []byte("x"), time.Time{}); err != nil {
		t.Fatal(err)
	}
}

func TestFileOpNeverReplaces(t *testing.T) {
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	op := func(kind, path, to string) error {
		_, err := fileOp(&protocol.FileOp{Op: kind, Path: path, To: to})
		return err
	}
	if err := op(protocol.FileCreate, at("a.txt"), ""); err != nil {
		t.Fatal(err)
	}
	if err := op(protocol.FileCreate, at("a.txt"), ""); err == nil {
		t.Fatal("created over a file")
	}
	if err := op(protocol.FileMkdir, at("sub"), ""); err != nil {
		t.Fatal(err)
	}
	if err := op(protocol.FileCreate, at("sub/b.txt"), ""); err != nil {
		t.Fatal(err)
	}
	if err := op(protocol.FileRename, at("a.txt"), at("sub/b.txt")); err == nil {
		t.Fatal("renamed over a file")
	}
	if err := op(protocol.FileRename, at("a.txt"), at("c.txt")); err != nil {
		t.Fatal(err)
	}
	if err := op(protocol.FileDelete, at("sub"), ""); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "c.txt" {
		t.Fatalf("left %v", entries)
	}
	for _, bad := range []*protocol.FileOp{{Op: protocol.FileDelete, Path: "/"}, {Op: protocol.FileDelete, Path: "relative"}, {Op: "chmod", Path: at("c.txt")}} {
		if _, err := fileOp(bad); err == nil {
			t.Errorf("%+v allowed", bad)
		}
	}
}

// A copy takes a folder and all it holds, and replaces nothing.
func TestCopyAFolder(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "a.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(dir, "copy")
	if _, err := fileOp(&protocol.FileOp{Op: protocol.FileCopy, Path: src, To: to}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(to, "sub", "a.txt")); err != nil || string(b) != "hello" {
		t.Fatalf("copied: %q, %v", b, err)
	}
	if _, err := fileOp(&protocol.FileOp{Op: protocol.FileCopy, Path: src, To: to}); err == nil {
		t.Fatal("a copy replaced a folder")
	}
	if _, err := fileOp(&protocol.FileOp{Op: protocol.FileCopy, Path: src, To: filepath.Join(src, "sub", "in")}); err == nil {
		t.Fatal("a folder was copied into itself")
	}
}

func TestFileOpRenameReplaceOverwritesFileAtomically(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "dst.txt")
	tmp := filepath.Join(dir, ".mako-cp-test.tmp")
	subDir := filepath.Join(dir, "subdir")

	if err := os.WriteFile(dst, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp, []byte("updated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Without Replace, overwriting fails and leaves dst untouched.
	if _, err := fileOp(&protocol.FileOp{Op: protocol.FileRename, Path: tmp, To: dst}); err == nil {
		t.Fatal("expected rename without Replace to fail when destination exists")
	}
	if got, _ := os.ReadFile(dst); string(got) != "original" {
		t.Fatalf("dst mutated on refused rename: %q", got)
	}

	// Replacing a directory with a file (or a file with a directory) is always refused.
	if _, err := fileOp(&protocol.FileOp{Op: protocol.FileRename, Path: tmp, To: subDir, Replace: true}); err == nil {
		t.Fatal("expected rename replace onto directory to fail")
	}
	if _, err := fileOp(&protocol.FileOp{Op: protocol.FileRename, Path: subDir, To: dst, Replace: true}); err == nil {
		t.Fatal("expected rename replace of directory onto file to fail")
	}

	// With Replace, tmp atomically replaces dst.
	if _, err := fileOp(&protocol.FileOp{Op: protocol.FileRename, Path: tmp, To: dst, Replace: true}); err != nil {
		t.Fatalf("rename with Replace failed: %v", err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "updated" {
		t.Fatalf("dst = %q, %v; want %q", got, err, "updated")
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("tmp still exists: %v", err)
	}
}
