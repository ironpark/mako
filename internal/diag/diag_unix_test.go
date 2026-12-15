//go:build unix

package diag_test

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ironpark/mako/internal/diag"
)

func TestBuildBundleSkipsFIFOsWithoutBlocking(t *testing.T) {
	makoDir := t.TempDir()
	_ = os.Chmod(makoDir, 0o700)
	t.Setenv("MAKO_HOME", makoDir)
	t.Setenv("MAKO_KEYCHAIN", "file")

	if err := syscall.Mkfifo(filepath.Join(makoDir, "makod.log"), 0o600); err != nil {
		t.Skipf("mkfifo unsupported: %v", err)
	}
	metaDir := filepath.Join(makoDir, "meta-prompts")
	_ = os.MkdirAll(metaDir, 0o700)
	_ = syscall.Mkfifo(filepath.Join(metaDir, "pipe.md"), 0o600)

	res, err := diag.BuildBundle(context.Background(), diag.Options{
		MakoDir: makoDir,
	})
	if err != nil {
		t.Fatalf("BuildBundle with FIFOs failed: %v", err)
	}
	if len(res.Archive) == 0 {
		t.Fatal("expected non-empty archive")
	}
}
