package p2p

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const (
	netWatchDebounce = 350 * time.Millisecond
	netWatchMaxWait  = 2 * time.Second
)

// debouncedTrigger coalesces bursts of OS network notifications into a single
// sequential callback invocation (bounded by maxWait so continuous chatter
// cannot starve execution) and waits for any in-flight callback on Stop.
type debouncedTrigger struct {
	delay   time.Duration
	maxWait time.Duration
	fn      func()

	mu      sync.Mutex
	cond    *sync.Cond
	timer   *time.Timer
	firstAt time.Time
	gen     uint64
	running bool
	pending bool
	stopped bool
}

func newDebouncedTrigger(delay time.Duration, fn func()) *debouncedTrigger {
	return newDebouncedTriggerWithMax(delay, netWatchMaxWait, fn)
}

func newDebouncedTriggerWithMax(delay, maxWait time.Duration, fn func()) *debouncedTrigger {
	d := &debouncedTrigger{
		delay:   delay,
		maxWait: maxWait,
		fn:      fn,
	}
	d.cond = sync.NewCond(&d.mu)
	return d
}

func (d *debouncedTrigger) Trigger() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return
	}
	if d.running {
		d.pending = true
		return
	}
	if d.firstAt.IsZero() {
		d.firstAt = time.Now()
	}
	d.armLocked()
}

// armLocked replaces any armed debounce timer with a new generation-tagged
// AfterFunc timer so an already-fired callback goroutine can never steal a
// newly scheduled trigger or leave an orphaned timer behind.
func (d *debouncedTrigger) armLocked() {
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	wait := d.delay
	if d.maxWait > 0 && !d.firstAt.IsZero() {
		rem := d.maxWait - time.Since(d.firstAt)
		wait = min(wait, max(rem, 0))
	}
	d.gen++
	gen := d.gen
	d.timer = time.AfterFunc(wait, func() { d.fire(gen) })
}

func (d *debouncedTrigger) fire(gen uint64) {
	d.mu.Lock()
	if d.stopped || d.running || gen != d.gen {
		d.mu.Unlock()
		return
	}
	d.timer = nil
	d.firstAt = time.Time{}
	d.running = true
	d.mu.Unlock()

	defer func() {
		d.mu.Lock()
		d.running = false
		if !d.stopped && d.pending {
			d.pending = false
			d.firstAt = time.Now()
			d.armLocked()
		}
		d.cond.Broadcast()
		d.mu.Unlock()
	}()

	d.fn()
}

func (d *debouncedTrigger) Stop() {
	d.mu.Lock()
	if !d.stopped {
		d.stopped = true
		d.pending = false
		d.firstAt = time.Time{}
		d.gen++
		if d.timer != nil {
			d.timer.Stop()
			d.timer = nil
		}
	}
	for d.running {
		d.cond.Wait()
	}
	d.mu.Unlock()
}

// startOSNetWatcher registers the platform's OS interface-change monitor when
// available and invokes onChange through a debounced trigger.
func startOSNetWatcher(ctx context.Context, log *slog.Logger, onChange func()) (func(), bool) {
	if ctx != nil && ctx.Err() != nil {
		return func() {}, false
	}
	debounced := newDebouncedTrigger(netWatchDebounce, onChange)
	stopPlatform, ok := watchOSNetworkChanges(log, debounced.Trigger)
	if !ok {
		debounced.Stop()
		return func() {}, false
	}
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			stopPlatform()
			debounced.Stop()
		})
	}
	if ctx == nil {
		return cleanup, true
	}
	stopAfter := context.AfterFunc(ctx, cleanup)
	return func() {
		stopAfter()
		cleanup()
	}, true
}
