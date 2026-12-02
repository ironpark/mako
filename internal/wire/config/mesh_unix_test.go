//go:build unix

package config

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A FIFO named where a floodfill or certificate file belongs is refused at
// once, not left to block the daemon's start until a writer opens it.
func TestMeshFilesRefuseAFIFO(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "floodfill.dat")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	// refused reports whether the FIFO was refused rather than read.
	done := make(chan bool, 2)
	go func() {
		got, skipped, err := (Mesh{NetID: 42, Floodfills: []string{fifo}}).LoadFloodfills()
		done <- err != nil || (len(got) == 0 && len(skipped) == 1)
	}()
	go func() {
		_, err := (Mesh{NetID: 42, ReseedCerts: []string{fifo}}).LoadReseedCerts()
		done <- err != nil
	}()
	for range 2 {
		select {
		case refused := <-done:
			if !refused {
				t.Fatal("a FIFO was read as a file")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("reading a FIFO blocked")
		}
	}
}
