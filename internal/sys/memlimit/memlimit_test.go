package memlimit

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

const floor = 192 << 20

func TestTheLimitKeepsClearOfTheLiveHeap(t *testing.T) {
	if got := limitFor(floor, 60<<20, 0); got != floor {
		t.Errorf("a small live heap: limit %d MB; want %d", got>>20, floor>>20)
	}
	if got := limitFor(floor, 150<<20, 0); got != 289<<20 {
		t.Errorf("a live heap of 150 MB: limit %d MB; want 289", got>>20)
	}
}

// After the live heap fell from 1150 MB to 515, the runtime still held
// 1145 MB it could not return; the limit must keep above that, or the
// collector runs back to back.
func TestTheLimitKeepsClearOfWhatTheRuntimeCannotReturn(t *testing.T) {
	const mb = 1 << 20
	total, released, free, objects := uint64(2043*mb), uint64(898*mb), uint64(169*mb), uint64(590*mb)
	other := besidesHeap(total, released, free, objects)
	if other != 386*mb {
		t.Fatalf("held besides the heap: %d MB; want 386", other/mb)
	}
	held := int64(total - released)
	if got := limitFor(floor, 590*mb, other); got <= held {
		t.Errorf("limit %d MB is under the %d MB the runtime holds", got/mb, held/mb)
	}
}

func TestBesidesHeapNeverUnderflows(t *testing.T) {
	if got := besidesHeap(100, 50, 40, 30); got != 0 {
		t.Errorf("got %d; want 0", got)
	}
}

func TestFitLimitLoopExitsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var fitCalls atomic.Int32
	fitDone := make(chan struct{})
	go func() {
		defer close(fitDone)
		fitLoop(ctx, 5*time.Millisecond, func() {
			if fitCalls.Add(1) >= 3 {
				cancel()
			}
		})
	}()
	select {
	case <-fitDone:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("fitLoop did not stop on cancel")
	}
	if fitCalls.Load() < 3 {
		t.Fatalf("fitCalls = %d, want >= 3", fitCalls.Load())
	}

}
