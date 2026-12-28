package daemon

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
)

// A bridge reads the configuration as it ends too. That must not make the run
// folder again, which may be on its way out.
func TestReadingTheBridgeRuntimeMakesNoFolder(t *testing.T) {
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.dir = filepath.Join(t.TempDir(), "home")
	run, err := config.RunDirPath(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(run) })
	rt := d.bridgeRuntime()
	if _, err := os.Stat(run); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the run folder is there: %v", err)
	}
	if got, err := rt.GetRunDir(); err != nil || got != run {
		t.Fatalf("the run folder is %q, %v, want %q", got, err, run)
	}
	if _, err := os.Stat(run); err != nil {
		t.Fatalf("asked for, it was not made: %v", err)
	}
}
