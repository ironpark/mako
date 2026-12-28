package plugin

import (
	"bytes"
	"context"
	"math"
	"testing"
	"time"

	wt "github.com/ironpark/wasmtime-pure-go"
)

// spinComponent counts n down, or runs on for ever from 0.
const spinComponent = `(component
  (core module $m
    (func (export "spin") (param i64)
      (loop $l
        (local.set 0 (i64.sub (local.get 0) (i64.const 1)))
        (br_if $l (i64.ne (local.get 0) (i64.const 0))))))
  (core instance $i (instantiate $m))
  (func (export "spin") (param "n" s64) (canon lift (core func $i "spin"))))`

// spinner readies spinComponent on the shared engine, its store looking at
// the context getCtx gives.
func spinner(t *testing.T, getCtx func() context.Context) (*wt.Engine, *wt.Store, func(n int64) error) {
	t.Helper()
	engine, err := sharedWasmEngine()
	if err != nil {
		t.Fatal(err)
	}
	bin, err := wt.Wat2Wasm(spinComponent)
	if err != nil {
		t.Fatal(err)
	}
	comp, err := wt.NewComponent(engine, bin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(comp.Close)
	store := newSandboxedWasmStore(engine, DefaultLimits, getCtx)
	t.Cleanup(store.Close)
	linker := wt.NewComponentLinker(engine)
	t.Cleanup(linker.Close)
	inst, err := linker.Instantiate(store, comp)
	if err != nil {
		t.Fatal(err)
	}
	index := inst.GetExportIndex(store, nil, "spin")
	if index == nil {
		t.Fatal("no export spin")
	}
	defer index.Close()
	fn := inst.GetFunc(store, index)
	return engine, store, func(n int64) error {
		_, err := fn.Call(store, []wt.ComponentVal{{Kind: wt.ComponentValKindS64, Int: n}}, 0)
		return err
	}
}

func TestWasmCallStopsWithItsBudget(t *testing.T) {
	b := newBudget(t.Context(), 20*time.Millisecond, time.Minute)
	defer b.release()
	engine, store, spin := spinner(t, func() context.Context { return b })
	disarm := armWasmBudget(b, engine, store)
	defer disarm()
	if _, ok := classifyWasmErr(b, spin(0)).(*limitError); !ok {
		t.Fatal("the call did not end for its time")
	}
}

// The epoch stands still while calls are within their time: nothing wakes for
// a plugin that is asleep.
func TestWasmEpochStandsStillWithinBudget(t *testing.T) {
	looked := 0
	engine, store, spin := spinner(t, func() context.Context { looked++; return nil })
	disarm := armWasmBudget(t.Context(), engine, store)
	defer disarm()
	start := time.Now()
	for time.Since(start) < 5*wasmEpochTick {
		if err := spin(1 << 20); err != nil {
			t.Fatal(err)
		}
	}
	if looked > 1 { // once for a call before this one, stopped late
		t.Fatalf("the epoch advanced %d times with no call to stop", looked)
	}
}

// lateContext is done, and its epoch has come, just after a store looked at it.
type lateContext struct {
	context.Context
	cancel context.CancelFunc
	looked bool
}

func (c *lateContext) Err() error {
	if c.looked {
		return c.Context.Err()
	}
	c.looked = true
	c.cancel()
	time.Sleep(5 * time.Millisecond) // for the epoch to advance; if it is late, the call stops the sooner
	return nil
}

func TestWasmCallStopsWhenItsEpochWasMissed(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	late := &lateContext{Context: ctx, cancel: cancel}
	engine, store, spin := spinner(t, func() context.Context { return late })
	disarm := armWasmBudget(ctx, engine, store)
	defer disarm()
	engine.IncrementEpoch() // another call is stopped, and this one looks
	if err := spin(1 << 33); err == nil {
		t.Fatal("the call ran on after its context was done")
	}
}

func TestComponentBytes(t *testing.T) {
	for _, want := range [][]byte{nil, {0, 1, 0x7f, 0x80, 0xff}, bytes.Repeat([]byte{0xa5}, 64<<10)} {
		v := componentBytes(want)
		got, err := bytesOfComponent(v)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%d bytes came back as %d, %v", len(want), len(got), err)
		}
	}
	v := componentBytes([]byte{1, 2})
	v.Elems[1].Kind = wt.ComponentValKindS8
	if _, err := bytesOfComponent(v); err == nil {
		t.Fatal("read a list of other than bytes")
	}
	// A data file read may bring 2 MiB: its list is made once, not grown.
	b := make([]byte, 64<<10)
	fewest := math.Inf(1)
	for range 20 { // what other tests left running allocates at times too
		fewest = min(fewest, testing.AllocsPerRun(10, func() { componentBytes(b) }))
	}
	if fewest > 1 {
		t.Fatalf("made a list in %v allocations, want 1", fewest)
	}
}
