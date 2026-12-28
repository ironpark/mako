package plugin

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The host's time is not counted: a budget paused while the host works
// runs out only on the time it ran.
func TestBudgetCountsOnlyItsOwnTime(t *testing.T) {
	t.Parallel()
	b := newBudget(context.Background(), 100*time.Millisecond, time.Minute)
	defer b.release()
	b.pause()
	time.Sleep(300 * time.Millisecond)
	if b.Err() != nil {
		t.Fatal("the budget ran out while paused")
	}
	b.resume()
	select {
	case <-b.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the budget never ran out")
	}
	if !errors.Is(b.exceeded(), errCPU) {
		t.Fatalf("ran out for %v", b.exceeded())
	}
	// The wall time is counted, paused or not.
	w := newBudget(context.Background(), time.Minute, 100*time.Millisecond)
	defer w.release()
	w.pause()
	select {
	case <-w.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the wall time never ran out")
	}
	if !errors.Is(w.exceeded(), errWall) {
		t.Fatalf("ran out for %v", w.exceeded())
	}
}

// A runtime's making is the host's time: on a slow machine, it may take
// longer than a call may, and the plugin is not stopped for it.
func TestStartingARuntimeIsTheHostsTime(t *testing.T) {
	hostDelay = func() { time.Sleep(300 * time.Millisecond) }
	defer func() { hostDelay = nil }()
	v := &version{man: &Manifest{Entry: "main.js"}, src: map[string]string{"main.js": `export default { activate() {} }`}, order: []string{"main.js"}}
	b := newBudget(context.Background(), 100*time.Millisecond, time.Minute)
	defer b.release()
	rt, err := startRuntime(b, v, DefaultLimits, nil)
	if err != nil {
		t.Fatalf("the host's time was counted: %v", err)
	}
	rt.close()
}

func TestBudgetReleaseCancelsDetachedContext(t *testing.T) {
	t.Parallel()
	for _, cause := range []error{nil, errCPU, errWall} {
		b := newBudget(t.Context(), time.Hour, time.Hour)
		ctx, cancel := context.WithCancel(b)
		if cause != nil {
			b.end(cause)
		}
		b.release()
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			cancel()
			t.Fatal("detached call remained live after release")
		}
		cancel()
		if b.exceeded() != cause {
			t.Fatalf("budget cause %v, want %v", b.exceeded(), cause)
		}
		if cause == nil && ctx.Err() != context.Canceled {
			t.Fatalf("detached call ended with %v", ctx.Err())
		}
	}
}

func TestBudgetDeadlineAndClampCallTimeout(t *testing.T) {
	t.Parallel()
	b := newBudget(t.Context(), 5*time.Second, 30*time.Second)
	defer b.release()

	dl, ok := b.Deadline()
	if !ok || dl.IsZero() {
		t.Fatalf("budget.Deadline() = (%v, %v), want non-zero wall deadline", dl, ok)
	}
	if left := time.Until(dl); left < 25*time.Second || left > 31*time.Second {
		t.Fatalf("budget deadline remaining = %v, want ~30s", left)
	}

	// budgetOf locates *budget even through derived contexts.
	type testCtxKey struct{}
	wrapped := context.WithValue(b, testCtxKey{}, "x")
	if got := budgetOf(wrapped); got != b {
		t.Fatalf("budgetOf(wrapped) = %v, want %v", got, b)
	}

	// Production budget (30s) reserves 2s headroom.
	if got, ok := b.clampCallTimeout(20 * time.Second); !ok || got != 20*time.Second {
		t.Fatalf("clampCallTimeout(20s) = (%v, %v), want (20s, true)", got, ok)
	}
	if got, ok := b.clampCallTimeout(60 * time.Second); !ok || got > 28*time.Second+50*time.Millisecond {
		t.Fatalf("clampCallTimeout(60s) = (%v, %v), want <=28s", got, ok)
	}

	// Once remaining wall time falls inside the safety headroom, withBudgetCallTimeout
	// fails fast with context.DeadlineExceeded instead of risking errWall.
	short := newBudget(t.Context(), 5*time.Second, 400*time.Millisecond)
	defer short.release()
	short.wallDeadline = time.Now().Add(50 * time.Millisecond) // below 100ms (400ms/4) headroom
	if _, _, err := withBudgetCallTimeout(short, 10*time.Second); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("withBudgetCallTimeout inside headroom err = %v, want DeadlineExceeded", err)
	}
	if over := short.exceeded(); over != nil {
		t.Fatalf("short budget should not have tripped errWall: %v", over)
	}
}
