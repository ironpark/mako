//go:build !windows

package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestCheckConfinedLeafRejectsFIFO(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(base, "afifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	if _, err := CheckConfinedLeaf(root, "afifo", true, true); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("afifo: err=%v, want not a regular file", err)
	}
}
