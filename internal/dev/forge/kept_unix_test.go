//go:build unix

package forge

import (
	"os"
	"syscall"
	"testing"
)

// fifo is a named pipe at path, open at both ends so that writing to it does
// not wait for a reader.
func fifo(t *testing.T, path string) *os.File {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}
