//go:build unix

package crashdump_test

import (
	"os"
	"path/filepath"
	"strings"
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

// A MAKO_HOME the user links to where they keep it takes and gives crash dumps
// as the folder itself does; a link inside it is no part of it.
func TestALinkedHomeKeepsItsCrashes(t *testing.T) {
	base := t.TempDir()
	kept, home := filepath.Join(base, "dotfiles"), filepath.Join(base, "mako")
	if err := os.Mkdir(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dotfiles", home); err != nil {
		t.Fatal(err)
	}
	opts := crashdump.Options{MakoDir: home, Component: "makod", DisableRuntimeCrashOutput: true}
	g, err := crashdump.Install(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.RecordPanic("boom", nil); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{home, kept} {
		list, err := crashdump.List(dir, nil)
		if err != nil || len(list) != 1 {
			t.Fatalf("crashes in %s: %v, %v", dir, list, err)
		}
		if doc, _, err := crashdump.ReadRedacted(dir, list[0].ID, nil, 0); err != nil || !strings.Contains(string(doc), "panic: boom") {
			t.Fatalf("the crash in %s: %q, %v", dir, doc, err)
		}
	}

	crashes := filepath.Join(kept, crashdump.DirName)
	if err := os.Rename(crashes, filepath.Join(base, "elsewhere")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "elsewhere"), crashes); err != nil {
		t.Fatal(err)
	}
	if _, err := crashdump.Install(opts); err == nil {
		t.Fatal("a link inside the folder was followed")
	}
}
