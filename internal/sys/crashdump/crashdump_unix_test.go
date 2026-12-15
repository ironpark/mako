//go:build unix

package crashdump_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ironpark/mako/internal/sys/crashdump"
	"github.com/ironpark/mako/internal/sys/redact"
)

func TestCrashdumpIgnoresFIFOWithoutBlocking(t *testing.T) {
	makoDir := t.TempDir()
	crashesDir, err := crashdump.Dir(makoDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(crashesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fifoID := "20261215T020000.000000000Z-makod-pid8000"
	fifoPath := filepath.Join(crashesDir, fifoID+crashdump.FileExt)
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Skipf("mkfifo unsupported in this environment: %v", err)
	}

	items, err := crashdump.List(makoDir, redact.New())
	if err != nil {
		t.Fatalf("List with FIFO present failed: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected FIFO to be ignored, got %+v", items)
	}
	if _, _, err := crashdump.ReadRedacted(makoDir, fifoID, redact.New(), 0); err == nil {
		t.Fatal("expected ReadRedacted to reject FIFO non-regular file")
	}
}
