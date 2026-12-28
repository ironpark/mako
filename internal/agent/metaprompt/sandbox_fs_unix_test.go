//go:build unix

package metaprompt

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// ReadSandboxedFile refuses a FIFO rather than blocking forever waiting for a writer.
func TestReadSandboxedFileRefusesFIFO(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600); err != nil {
		t.Skip("no FIFOs:", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := ReadSandboxedFile(root, "pipe", 0)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("ReadSandboxedFile unexpectedly read a FIFO")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadSandboxedFile hung on a FIFO")
	}

	// GlobSandboxed skips FIFOs cleanly.
	got, err := GlobSandboxed(t.Context(), root, "*")
	if err != nil {
		t.Fatalf("GlobSandboxed with FIFO: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("GlobSandboxed returned FIFO: %v", got)
	}
}

// openSandboxedRegular uses O_NONBLOCK on Unix so even a TOCTOU swap to a FIFO
// right after Lstat never blocks waiting for a writer.
func TestOpenSandboxedRegularNonBlockingFIFO(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600); err != nil {
		t.Skip("no FIFOs:", err)
	}
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer rootFS.Close()

	done := make(chan error, 1)
	go func() {
		f, err := openSandboxedRegular(rootFS, "pipe")
		if err != nil {
			done <- err
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			done <- err
			return
		}
		if info.Mode().IsRegular() {
			t.Errorf("FIFO unexpectedly reported as regular file")
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("openSandboxedRegular on FIFO failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("openSandboxedRegular blocked on FIFO (O_NONBLOCK missing)")
	}
}
