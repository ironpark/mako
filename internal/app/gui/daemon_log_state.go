package gui

import (
	"slices"
	"sync"
	"sync/atomic"
)

// daemonLogState is the Settings ▸ This computer log tail. The UI goroutine counts
// the views that show it; the poll goroutine, and a worker started as a view
// mounts, read makod.log while any does.
//
// Thread ownership: every field is safe across goroutines. viewers is
// atomic, and mu serializes tails and guards init and last. It holds no UI
// signal: the lines a tail reports reach the UI goroutine through
// model.post, posted under mu so that tails publish in the order they read.
type daemonLogState struct {
	viewers atomic.Int32 // Settings ▸ This computer log views mounted

	mu   sync.Mutex // serializes tails; guards init and last
	init bool       // a tail has read the log since the window started
	last []string   // the lines last read
}

// watch counts a mounted log view, reporting whether it is the only one.
func (d *daemonLogState) watch() (first bool) { return d.viewers.Add(1) == 1 }

// unwatch uncounts a log view that unmounted.
func (d *daemonLogState) unwatch() { d.viewers.Add(-1) }

// watched reports whether any log view is mounted.
func (d *daemonLogState) watched() bool { return d.viewers.Load() > 0 }

// tail reads the log through read while a view still shows it, one tail at
// a time, and hands publish the lines when they differ from those last read.
// A first read that finds nothing is remembered without being published:
// the view starts empty. publish runs under the tail's lock.
func (d *daemonLogState) tail(read func() []string, publish func([]string)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.watched() {
		return
	}
	logs := read()
	if d.init && slices.Equal(d.last, logs) {
		return
	}
	if !d.init && len(logs) == 0 {
		d.init, d.last = true, nil
		return
	}
	d.init, d.last = true, logs
	publish(logs)
}
