//go:build unix

package instructions

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReadBoundedFileRejectsFIFO(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "pipe.md")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	fifoLink := filepath.Join(dir, "link-pipe.md")
	if err := os.Symlink(fifoPath, fifoLink); err != nil {
		t.Fatalf("Symlink fifo: %v", err)
	}
	targetFile := filepath.Join(t.TempDir(), "real.md")
	if err := os.WriteFile(targetFile, []byte("Symlinked instruction\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	goodLink := filepath.Join(dir, "good-link.md")
	if err := os.Symlink(targetFile, goodLink); err != nil {
		t.Fatalf("Symlink regular: %v", err)
	}

	// Must return immediately without blocking on FIFO open.
	done := make(chan struct{})
	var (
		files  []*Instruction
		broken []Broken
	)
	go func() {
		defer close(done)
		files, broken = LoadDir(dir)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("LoadDir blocked on FIFO named pipe")
	}

	if len(files) != 1 || files[0].Filename != "good-link.md" || files[0].Body != "Symlinked instruction\n" {
		t.Fatalf("expected symlinked regular file to load, got %+v", files)
	}
	if len(broken) != 2 {
		t.Fatalf("expected 2 broken entries (pipe.md and link-pipe.md), got %+v", broken)
	}
	for _, br := range broken {
		if !strings.Contains(br.Err.Error(), "not a regular file") {
			t.Errorf("broken[%s] err = %v, want not a regular file", br.Filename, br.Err)
		}
	}
}
