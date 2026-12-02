package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/transport"
)

// The lock must leave makod.lock readable: what finds the daemon's pid in
// it, as a test's cleanup does, reads it while the daemon holds the lock.
func TestDirLockLeavesPIDReadableAndReportsHeld(t *testing.T) {
	dir := t.TempDir()
	if DirLockHeld(dir) {
		t.Fatal("DirLockHeld on a directory with no lock file")
	}
	lock, err := LockDir(dir)
	if err != nil {
		t.Fatalf("LockDir: %v", err)
	}
	if lock.Dir() != filepath.Clean(dir) {
		t.Fatalf("lock.Dir() = %q, want %q", lock.Dir(), filepath.Clean(dir))
	}
	raw, err := os.ReadFile(filepath.Join(dir, "makod.lock"))
	if err != nil {
		t.Fatalf("read makod.lock while locked: %v", err)
	}
	if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err != nil || pid != os.Getpid() {
		t.Fatalf("makod.lock = %q, want this pid %d", raw, os.Getpid())
	}
	if !DirLockHeld(dir) {
		t.Fatal("DirLockHeld = false while the lock is held")
	}
	if _, err := LockDir(dir); !errors.Is(err, transport.ErrInUse) {
		t.Fatalf("second LockDir = %v, want transport.ErrInUse", err)
	}
	lock.Release()
	if DirLockHeld(dir) {
		t.Fatal("DirLockHeld = true after Release")
	}
	// Probing took the lock for an instant and must have given it back.
	again, err := LockDir(dir)
	if err != nil {
		t.Fatalf("LockDir after release and probes: %v", err)
	}
	again.Release()
}

// A lock taken before the login shell's environment was read can be on
// another directory than the one the daemon then serves: Run must lock the
// served one and free the other.
func TestRunLocksServedDirWhenHeldLockIsOnAnother(t *testing.T) {
	early, served := t.TempDir(), t.TempDir()
	lock, err := LockDir(early)
	if err != nil {
		t.Fatalf("LockDir: %v", err)
	}
	cfg := config.Default()
	cfg.NodeID = "relock-node"
	cfg.P2P.Disabled = true
	d := New(cfg, nil)
	d.dir = served
	d.HoldLock(lock)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	select {
	case <-d.Ready():
	case err := <-done:
		t.Fatalf("Run exited before ready: %v", err)
	}
	if !DirLockHeld(served) {
		t.Error("the served directory is not locked while the daemon runs")
	}
	if DirLockHeld(early) {
		t.Error("the directory locked before the environment was read is still locked")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run exit: %v", err)
	}
	if DirLockHeld(served) {
		t.Error("the served directory is still locked after Run returned")
	}
}
