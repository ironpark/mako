package daemonlock

import (
	"errors"
	"testing"

	"github.com/ironpark/mako/internal/protocol"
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
