package acpbridge

import (
	"context"
	"testing"
	"time"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
)

// TestACPv1DispatchPromptCloseAfterClaimReturnsUncertain verifies that when an
// ACP v1 bridge closes before q.dispatched arrives:
//  1. A prompt still in acpPromptQueued returns DeliveryUnsentError.
//  2. A prompt already claimed by executeV1Turn (acpPromptDispatching) fails
//     closed as DeliveryUncertain on both b.ctx.Done() and ctxDone->b.ctx.Done().
func TestACPv1DispatchPromptCloseAfterClaimReturnsUncertain(t *testing.T) {
	newV1Bridge := func() (*Bridge, context.CancelFunc) {
		bctx, bcancel := context.WithCancel(t.Context())
		return &Bridge{
			ctx:          bctx,
			protoVersion: "v1",
			v1Sess:       &acp1.ClientSession{},
			v1Queue:      make(chan acpQueuedPrompt, 1),
		}, bcancel
	}

	// Case 1: b.ctx cancels while still queued -> DeliveryUnsentError.
	b1, cancel1 := newV1Bridge()
	done1 := make(chan bridgehost.DeliveryStatus, 1)
	go func() {
		st, _ := b1.dispatchPromptStatus(t.Context(), "queued prompt", false)
		done1 <- st
	}()
	deadline := time.Now().Add(2 * time.Second)
	for b1.QueuedV1Prompts() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for prompt to enqueue")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel1()
	if st := <-done1; st != bridgehost.DeliveryUnsentError {
		t.Fatalf("closed while queued = %v, want DeliveryUnsentError", st)
	}

	// Case 2: executeV1Turn already won CAS(queued -> dispatching), then b.ctx cancels -> DeliveryUncertain.
	b2, cancel2 := newV1Bridge()
	done2 := make(chan bridgehost.DeliveryStatus, 1)
	go func() {
		st, _ := b2.dispatchPromptStatus(t.Context(), "in-flight prompt", false)
		done2 <- st
	}()
	q2 := <-b2.v1Queue
	if !q2.state.CompareAndSwap(acpPromptQueued, acpPromptDispatching) {
		t.Fatal("failed to claim queued prompt")
	}
	cancel2()
	if st := <-done2; st != bridgehost.DeliveryUncertain {
		t.Fatalf("closed while dispatching = %v, want DeliveryUncertain", st)
	}

	// Case 3: caller ctx cancels after executeV1Turn won CAS, then b.ctx cancels -> DeliveryUncertain.
	b3, cancel3 := newV1Bridge()
	callerCtx, callerCancel := context.WithCancel(t.Context())
	done3 := make(chan bridgehost.DeliveryStatus, 1)
	go func() {
		st, _ := b3.dispatchPromptStatus(callerCtx, "caller-cancel prompt", false)
		done3 <- st
	}()
	q3 := <-b3.v1Queue
	if !q3.state.CompareAndSwap(acpPromptQueued, acpPromptDispatching) {
		t.Fatal("failed to claim queued prompt")
	}
	callerCancel()
	time.Sleep(15 * time.Millisecond)
	cancel3()
	if st := <-done3; st != bridgehost.DeliveryUncertain {
		t.Fatalf("caller cancel then bridge close while dispatching = %v, want DeliveryUncertain", st)
	}
}
