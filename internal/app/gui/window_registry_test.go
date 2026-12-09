package gui

import (
	"slices"
	"sync"
	"testing"

	"github.com/ironpark/ggui"
)

func TestWindowRegistryLifecycleAndNilSafety(t *testing.T) {
	var nilReg *windowRegistry
	nilReg.register(nil)
	nilReg.unregister(nil)
	nilReg.repaintAll()
	if got := nilReg.snapshot(); len(got) != 0 {
		t.Fatalf("nil snapshot = %v, want empty", got)
	}

	reg := newWindowRegistry()
	w1, w2 := new(ggui.Window), new(ggui.Window)

	reg.register(nil)
	if got := reg.snapshot(); len(got) != 0 {
		t.Fatalf("register(nil) mutated snapshot: %v", got)
	}

	reg.register(w1)
	reg.register(w2)
	reg.register(w1) // idempotent
	snap := reg.snapshot()
	if len(snap) != 2 || !slices.Contains(snap, w1) || !slices.Contains(snap, w2) {
		t.Fatalf("snapshot = %v, want {w1, w2}", snap)
	}

	reg.unregister(w1)
	reg.unregister(w1) // idempotent
	reg.unregister(nil)
	snap = reg.snapshot()
	if len(snap) != 1 || snap[0] != w2 {
		t.Fatalf("after unregister(w1): snapshot = %v, want [w2]", snap)
	}

	reg.unregister(w2)
	if got := reg.snapshot(); len(got) != 0 {
		t.Fatalf("after unregister(w2): snapshot = %v, want empty", got)
	}
}

func TestWindowRegistryConcurrentAccess(t *testing.T) {
	reg := newWindowRegistry()
	wins := make([]*ggui.Window, 16)
	for i := range wins {
		wins[i] = new(ggui.Window)
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				w := wins[(id+i)%len(wins)]
				reg.register(w)
				_ = reg.snapshot()
				reg.unregister(w)
			}
		}(g)
	}
	wg.Wait()

	for _, w := range wins {
		reg.unregister(w)
	}
	if got := reg.snapshot(); len(got) != 0 {
		t.Fatalf("after concurrent cleanup: snapshot len = %d, want 0", len(got))
	}
}
