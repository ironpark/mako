package daemonlock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestLockDirSentinel(t *testing.T) {
	if ErrInUse != protocol.ErrDaemonInUse {
		t.Fatalf("ErrInUse pointer mismatch with protocol.ErrDaemonInUse")
	}

	dir := t.TempDir()
	l1, err := LockDir(dir)
	if err != nil {
		t.Fatalf("first LockDir: %v", err)
	}
	defer l1.Release()

	if _, err := LockDir(dir); !errors.Is(err, ErrInUse) {
		t.Fatalf("second LockDir = %v, want ErrInUse", err)
	}
}

func TestLockDirUsesMakoHomeWhenEmpty(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(makoenv.EnvHome, dir)

	l, err := LockDir("")
	if err != nil {
		t.Fatalf("LockDir(\"\"): %v", err)
	}
	defer l.Release()

	if l.Dir() != filepath.Clean(dir) {
		t.Fatalf("Dir() = %q, want %q", l.Dir(), filepath.Clean(dir))
	}
	if !DirLockHeld("") {
		t.Fatal("DirLockHeld(\"\") = false while lock held")
	}
	pid, ok := LockPID("")
	if !ok || pid != os.Getpid() {
		t.Fatalf("LockPID(\"\") = (%d, %v), want (%d, true)", pid, ok, os.Getpid())
	}
}
