// Package texmath typesets TeX mathematics. The typesetting is RaTeX's, a
// port of KaTeX to Rust run as WebAssembly, so a formula reads as it does
// on GitHub and in a browser; Layout says what to draw where, and View
// draws it on the canvas in KaTeX's fonts, as text is drawn.
package texmath

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/sys/wasmrt"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

// ratexWasm is the crate in ratex built, which its build.sh does.
//
//go:embed ratex.wasm
var ratexWasm []byte

const (
	// layoutTimeout bounds how long one formula is laid out for.
	layoutTimeout = 3 * time.Second
	// memoryLimit bounds RaTeX's memory, in bytes.
	memoryLimit = 256 << 20
	// maxSource bounds a formula's TeX, in bytes.
	maxSource = 16 << 10
)

// SyntaxError is what is wrong with a formula's TeX, as RaTeX says it.
type SyntaxError struct{ Message string }

func (e *SyntaxError) Error() string { return e.Message }

// engine is where RaTeX runs: a tick of its epoch interrupts the code in it.
// compiled makes it.
var engine *wasmtime.Engine

// compiled is RaTeX compiled, which takes a while, once.
var compiled = sync.OnceValues(func() (*wasmtime.Module, error) {
	if err := wasmrt.LoadError(); err != nil {
		return nil, err
	}
	cfg := wasmtime.NewConfig()
	cfg.SetEpochInterruption(true)
	engine = wasmtime.NewEngineWithConfig(cfg)
	return wasmtime.NewModule(engine, ratexWasm)
})

// ratex is RaTeX started: one formula at a time is laid out in it.
var ratex struct {
	sync.Mutex
	store               *wasmtime.Store
	mem                 *wasmtime.Memory
	alloc, free, layout *wasmtime.Func
}

// start is RaTeX instantiated, when it is not.
func start() error {
	if ratex.store != nil {
		return nil
	}
	mod, err := compiled()
	if err != nil {
		return err
	}
	store := wasmtime.NewStore(engine)
	store.Limiter(memoryLimit, -1, -1, -1, -1)
	// A store's deadline is the engine's epoch until it is set, which
	// interrupts the module's start at once wherever wasmtime checks it.
	store.SetEpochDeadline(1)
	inst, err := wasmtime.NewInstance(store, mod, nil)
	if err != nil {
		store.Close()
		return err
	}
	ratex.store = store
	ratex.mem = inst.GetExport(store, "memory").Memory()
	ratex.alloc = inst.GetFunc(store, "ratex_alloc")
	ratex.free = inst.GetFunc(store, "ratex_free")
	ratex.layout = inst.GetFunc(store, "ratex_layout")
	return nil
}

// stop drops an instance that trapped, whose memory is as the trap left
// it; the next formula starts another.
func stop() {
	if ratex.store != nil {
		ratex.store.Close()
		ratex.store = nil
	}
}

// Warm makes RaTeX ready, which takes the better part of a second the
// first time: the formula that would otherwise wait for it then does not.
func Warm() {
	ratex.Lock()
	defer ratex.Unlock()
	_ = start() // a failure is the first formula's to report
}

// Layout lays src out, to be drawn (View) at any size and in any colour:
// display is a formula on lines of its own, set larger than one in a line
// of text. A formula that is not TeX is a *SyntaxError.
func Layout(src string, display bool) (*List, error) {
	if len(src) > maxSource {
		return nil, &SyntaxError{"the formula is too long"}
	}
	ratex.Lock()
	defer ratex.Unlock()
	if err := start(); err != nil {
		return nil, fmt.Errorf("load RaTeX: %w", err)
	}
	out, err := call(src, display)
	if err != nil {
		stop()
		return nil, err
	}
	if out[0] != '+' {
		return nil, &SyntaxError{string(out[1:])}
	}
	l := &List{}
	if err := json.Unmarshal(out[1:], l); err != nil {
		return nil, fmt.Errorf("RaTeX's display list: %w", err)
	}
	return l, nil
}

// call is what ratex_layout answers for src: "+" and a display list, or
// "-" and what is wrong with src.
func call(src string, display bool) ([]byte, error) {
	store := ratex.store
	// A formula that is not done in time is interrupted where it is.
	store.SetEpochDeadline(1)
	timer := time.AfterFunc(layoutTimeout, engine.IncrementEpoch)
	defer timer.Stop()

	p, err := ratex.alloc.Call(store, int32(len(src)))
	if err != nil {
		return nil, err
	}
	in := uint32(p.(int32))
	copy(ratex.mem.UnsafeData(store)[in:], src)
	shown := int32(0)
	if display {
		shown = 1
	}
	res, err := ratex.layout.Call(store, int32(in), int32(len(src)), shown)
	if err != nil {
		return nil, err
	}
	if _, err := ratex.free.Call(store, int32(in), int32(len(src))); err != nil {
		return nil, err
	}
	at, n := uint32(uint64(res.(int64))>>32), uint32(uint64(res.(int64)))
	mem := ratex.mem.UnsafeData(store)
	if n == 0 || uint64(at)+uint64(n) > uint64(len(mem)) {
		return nil, errors.New("RaTeX answered nothing")
	}
	out := bytes.Clone(mem[at : at+n])
	if _, err := ratex.free.Call(store, int32(at), int32(n)); err != nil {
		return nil, err
	}
	return out, nil
}
