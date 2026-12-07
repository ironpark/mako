//go:build unix

package metaprompt

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// ReadSandboxedFile refuses a FIFO rather than blocking forever waiting for a writer.
func TestReadSandboxedFileRefusesFIFO(t *testing.T) {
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
	got, err := GlobSandboxed(root, "*")
	if err != nil {
		t.Fatalf("GlobSandboxed with FIFO: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("GlobSandboxed returned FIFO: %v", got)
	}
}
