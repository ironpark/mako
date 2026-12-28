package plugin

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestCurrentInstallIDDuringDisown(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	m := p.m
	file := filepath.Join(m.cfg.DataDir, p.id, "install-id")
	previous := m.CurrentInstallID(p.id)
	var readers sync.WaitGroup
	for range 8 {
		readers.Go(func() {
			for range 16 {
				m.CurrentInstallID(p.id)
			}
		})
	}
	if err := p.disown(); err != nil {
		t.Fatal(err)
	}
	readers.Wait()
	// Exercise a lookup paused between capturing its ID and persisting it.
	if got := p.persistInstallID(previous); got != 0 {
		t.Fatalf("stale lookup returned %d", got)
	}
	if raw, err := os.ReadFile(file); err == nil {
		if len(raw) != 8 || binary.BigEndian.Uint64(raw) != p.currentInstallID() {
			t.Fatalf("stale install ID on disk %x", raw)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	next := m.CurrentInstallID(p.id)
	if next == 0 || next == previous || loadInstallID(m.cfg.DataDir, p.id) != next {
		t.Fatalf("failed to persist replacement %d", next)
	}
}
