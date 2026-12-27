// Package jsrt makes the QuickJS runtimes Mako runs JavaScript in that it
// did not write: plugins, Code Mode scripts, meta prompts, custom actions.
package jsrt

import (
	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"

	"github.com/ironpark/mako/internal/sys/qnggcache"
)

// Config is what a runtime is bounded by, and how its code is compiled.
type Config struct {
	Memory int // bytes of heap
	Stack  int // bytes of stack
	// CacheDir holds the compiled QuickJS that runtimes share; "" for none.
	CacheDir string
	// NoAOT leaves JavaScript interpreted, for a runtime that only parses.
	NoAOT bool
}

// New makes a runtime. A call into it stops once its context is done, even
// within one of QuickJS's own functions: by default qngg looks at the context
// only between bytecodes, and a single Array.prototype.join over a long
// length would hold its goroutine, and whatever waits for that, for hours.
// A runtime stopped so runs nothing more (qngg.ErrInterrupted); close it.
func New(cfg Config, opts ...qngg.Option) (*qngg.Runtime, error) {
	all := []qngg.Option{
		qngg.WithInterruption(qngg.InterruptStrict),
		qngg.WithMemoryLimit(cfg.Memory),
		qngg.WithMaxStackSize(cfg.Stack),
	}
	cache, err := qnggcache.Get(cfg.CacheDir)
	if err != nil {
		return nil, err
	}
	if cache != nil {
		all = append(all, qngg.WithCache(cache))
	}
	if !cfg.NoAOT {
		all = append(all, aot.WithAOT())
	}
	return qngg.New(append(all, opts...)...)
}
