package p2p

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const netWatchDebounce = 350 * time.Millisecond

// debouncedTrigger coalesces bursts of OS network notifications into a single
// sequential callback invocation and waits for any in-flight callback on Stop.
type debouncedTrigger struct {
	delay time.Duration
	fn    func()

	mu      sync.Mutex
	cond    *sync.Cond
	timer   *time.Timer
	running bool
	pending bool
	stopped bool
}

func newDebouncedTrigger(delay time.Duration, fn func()) *debouncedTrigger {
	d := &debouncedTrigger{
		delay: delay,
		fn:    fn,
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
	if d.timer != nil {
		d.timer.Reset(d.delay)
		return
	}
	d.timer = time.AfterFunc(d.delay, d.fire)
}

func (d *debouncedTrigger) fire() {
	d.mu.Lock()
	if d.stopped || d.running {
		d.mu.Unlock()
		return
	}
	d.timer = nil
	d.running = true
	d.mu.Unlock()

	d.fn()

	d.mu.Lock()
	d.running = false
	if d.stopped {
		d.cond.Broadcast()
		d.mu.Unlock()
		return
	}
	if d.pending {
		d.pending = false
		d.timer = time.AfterFunc(d.delay, d.fire)
	}
	d.mu.Unlock()
}

func (d *debouncedTrigger) Stop() {
	d.mu.Lock()
	if !d.stopped {
		d.stopped = true
		d.pending = false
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
