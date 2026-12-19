package plugin

import (
	"context"
	"errors"
	"sync"
	"time"
)

// A call into a plugin may run its JavaScript for so long, its CPU time,
// and no more; the time it waits on the host, for an HTTP response say,
// is not counted, though the whole call is bounded too. budget is the
// context such a call runs under: done once the JavaScript has run its
// time, or the call its wall time, which interrupts the runtime (qngg
// checks the context as the code runs).

var (
	errCPU  = errors.New("the plugin's JavaScript ran longer than a call may")
	errWall = errors.New("the plugin's call took longer than a call may")
)

type budgetContextKey struct{}

type budget struct {
	parent context.Context
	done   chan struct{}

	mu           sync.Mutex
	err          error
	left         time.Duration // the CPU time left, when paused
	started      time.Time     // when the clock last ran on
	wallTotal    time.Duration // the call's configured wall limit
	wallDeadline time.Time     // when the wall timer expires
	paused       int           // the host calls under way
	timer        *time.Timer
	wall         *time.Timer
	stop         func() bool
}

// newBudget is a context done after cpu of the JavaScript's time, or wall
// of any, or when parent is.
func newBudget(parent context.Context, cpu, wall time.Duration) *budget {
	now := time.Now()
	b := &budget{parent: parent, done: make(chan struct{}), left: cpu, started: now, wallTotal: wall, wallDeadline: now.Add(wall)}
	b.timer = time.AfterFunc(cpu, func() { b.end(errCPU) })
	b.wall = time.AfterFunc(wall, func() { b.end(errWall) })
	b.stop = context.AfterFunc(parent, func() { b.end(parent.Err()) })
	return b
}

// budgetOf extracts the enclosing *budget from ctx, even if wrapped.
func budgetOf(ctx context.Context) *budget {
	if ctx == nil {
		return nil
	}
	if b, ok := ctx.(*budget); ok {
		return b
	}
	if b, ok := ctx.Value(budgetContextKey{}).(*budget); ok {
		return b
	}
	return nil
}

// wallLeft reports how much of the call's wall budget remains.
func (b *budget) wallLeft() time.Duration {
	return time.Until(b.wallDeadline)
}

// wallHeadroom returns the tail reserve kept inside b's wall limit so a slow
// external host I/O call times out cleanly with context.DeadlineExceeded
// BEFORE errWall fires, leaving room for JS promise settlement and host
// applyEffects.
func (b *budget) wallHeadroom() time.Duration {
	return min(2*time.Second, max(b.wallTotal/4, 50*time.Millisecond))
}

// clampCallTimeout bounds want so a host call finishes strictly inside b's
// wall limit with wallHeadroom left over. It returns (0, false) once remaining
// wall time is already inside the safety headroom so callers fail fast instead
// of starting new external I/O that would trip errWall and kill the plugin.
func (b *budget) clampCallTimeout(want time.Duration) (time.Duration, bool) {
	avail := b.wallLeft() - b.wallHeadroom()
	if avail <= 0 {
		return 0, false
	}
	if want <= 0 || avail < want {
		return avail, true
	}
	return want, true
}

// withBudgetCallTimeout derives a child context bounded by want AND strictly
// inside any enclosing plugin wall budget's safe headroom.
func withBudgetCallTimeout(ctx context.Context, want time.Duration) (context.Context, context.CancelFunc, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if b := budgetOf(ctx); b != nil {
		clamped, ok := b.clampCallTimeout(want)
		if !ok {
			return nil, nil, context.DeadlineExceeded
		}
		want = clamped
	}
	if want <= 0 {
		return ctx, func() {}, nil
	}
	cctx, cancel := context.WithTimeout(ctx, want)
	return cctx, cancel, nil
}

func (b *budget) end(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return
	}
	b.err = err
	close(b.done)
}

// pause stops the CPU clock while the host works for the call; resume
// starts it again. Calls nest.
func (b *budget) pause() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.paused++
	if b.paused == 1 && b.err == nil {
		b.timer.Stop()
		b.left -= time.Since(b.started)
	}
}

func (b *budget) resume() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.paused--
	if b.paused > 0 || b.err != nil {
		return
	}
	b.started = time.Now()
	if b.left <= 0 {
		b.err = errCPU
		close(b.done)
		return
	}
	b.timer.Reset(b.left)
}

// release lets the budget's timers go once the call is over.
func (b *budget) release() {
	b.end(context.Canceled)
	b.timer.Stop()
	b.wall.Stop()
	b.stop()
}

// exceeded says the call ran out of time, and which.
func (b *budget) exceeded() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if errors.Is(b.err, errCPU) || errors.Is(b.err, errWall) {
		return b.err
	}
	return nil
}

func (b *budget) Deadline() (time.Time, bool) {
	pd, pok := b.parent.Deadline()
	if b.wallDeadline.IsZero() {
		return pd, pok
	}
	if pok && pd.Before(b.wallDeadline) {
		return pd, true
	}
	return b.wallDeadline, true
}
func (b *budget) Done() <-chan struct{} { return b.done }
func (b *budget) Value(key any) any {
	if key == (budgetContextKey{}) {
		return b
	}
	return b.parent.Value(key)
}

func (b *budget) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err == nil {
		return nil
	}
	if errors.Is(b.err, errCPU) || errors.Is(b.err, errWall) {
		return context.DeadlineExceeded
	}
	return b.err
}

// takeWithRetry uses the same sliding window as take. A denial expires
// strictly after the oldest admission's window. Recheck capacity if another
// caller advanced the window between the denial and the retry calculation.
func (r *rateLimit) takeWithRetry() (ok bool, retryAfter time.Duration) {
	for !r.take() {
		r.mu.Lock()
		if r.n <= 0 {
			r.mu.Unlock()
			return false, 0
		}
		var retry time.Duration
		if len(r.times) >= r.n {
			retry = r.times[0].Add(r.window).Sub(r.now()) + time.Nanosecond
		}
		r.mu.Unlock()
		if retry > 0 {
			return false, retry
		}
	}
	return true, 0
}
