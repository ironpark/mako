package jsrt

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/qngg"

	"github.com/ironpark/mako/internal/sys/qnggcache"
)

// longJoin stays in one of QuickJS's own functions for longer than any test.
const longJoin = `Array.prototype.join.call({length: 2 ** 53 - 1}, "")`

func testRuntime(t *testing.T, cfg Config) *qngg.Runtime {
	t.Helper()
	cfg.Memory, cfg.Stack = 16<<20, 1<<20
	rt, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return rt
}

// evalStopped runs src until ctx, already short, ends it. A runtime that does
// not stop is left behind: nothing can close it.
func evalStopped(t *testing.T, rt *qngg.Runtime, src string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	res := make(chan error, 1)
	go func() {
		_, err := rt.Eval(ctx, src)
		res <- err
	}()
	select {
	case err := <-res:
		if !errors.Is(err, qngg.ErrInterrupted) {
			t.Fatalf("Eval = %v, want ErrInterrupted", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the runtime ran on after its context was done")
	}
}

func TestStopsInsideABuiltin(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "_qngg")
	t.Cleanup(func() { qnggcache.Evict(cacheDir) })
	for name, cfg := range map[string]Config{
		"compiled":    {},
		"interpreted": {NoAOT: true},
		"cached":      {CacheDir: cacheDir},
		"cached anew": {CacheDir: cacheDir},
	} {
		t.Run(name, func(t *testing.T) {
			rt := testRuntime(t, cfg)
			evalStopped(t, rt, longJoin)
			if _, err := rt.Eval(context.Background(), "1"); !errors.Is(err, qngg.ErrInterrupted) {
				t.Fatalf("Eval on a stopped runtime = %v, want ErrInterrupted", err)
			}
			rt.Close()
		})
	}
}

// Runtimes share an engine, and with it the epoch a stopped one advances.
func TestStoppingOneLeavesTheOthers(t *testing.T) {
	rt := testRuntime(t, Config{})
	defer rt.Close()
	if err := rt.Set("stopAnother", func() {
		other := testRuntime(t, Config{})
		defer other.Close()
		evalStopped(t, other, "for (;;) {}")
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v, err := rt.Eval(ctx, `let n = 0; for (let i = 0; i < 3; i++) { stopAnother(); for (let j = 0; j < 1000; j++) n++; } n`)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Free()
	if got := v.String(); got != "3000" {
		t.Fatalf("n = %s, want 3000", got)
	}
}
