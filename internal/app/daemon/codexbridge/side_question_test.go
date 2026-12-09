package codexbridge

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/codex/appserver"
)

func TestCodexBridgeSideForkRefCountBalanced(t *testing.T) {
	b := NewBridge(t.Context(), "codex-fork-ref", nil, nil, nil, nil)
	t.Cleanup(b.Close)

	// Overlapping callers: caller A calls finishLocked() then deferred finish().
	// Caller B's in-flight fork must stay counted and waitSideFork must stay blocked.
	finishA, finishLockedA, err := b.beginSideFork()
	if err != nil {
		t.Fatalf("beginSideFork A: %v", err)
	}
	finishB, _, err := b.beginSideFork()
	if err != nil {
		t.Fatalf("beginSideFork B: %v", err)
	}

	b.mu.Lock()
	finishLockedA()
	countAfterLocked := b.sideForking
	b.mu.Unlock()
	if countAfterLocked != 1 {
		t.Fatalf("sideForking after A.finishLocked = %d, want 1", countAfterLocked)
	}

	// Simulate defer finishA() firing after finishLockedA() already ran.
	finishA()
	finishA()

	b.mu.Lock()
	countAfterDefer := b.sideForking
	doneOpen := b.sideForkDone != nil
	epoch := b.epoch
	b.mu.Unlock()
	if countAfterDefer != 1 || !doneOpen {
		t.Fatalf("double decrement detected: sideForking=%d doneOpen=%v, want 1/true", countAfterDefer, doneOpen)
	}

	waited := make(chan struct{})
	go func() {
		b.waitSideFork(epoch)
		close(waited)
	}()
	select {
	case <-waited:
		t.Fatal("waitSideFork returned while caller B was still forking")
	case <-time.After(30 * time.Millisecond):
	}

	finishB()
	select {
	case <-waited:
	case <-time.After(time.Second):
		t.Fatal("waitSideFork did not unblock after caller B finished")
	}

	// Concurrent stress check: sideForking never goes negative and ends at 0.
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			fin, finLocked, err := b.beginSideFork()
			if err != nil {
				return
			}
			defer fin()
			b.mu.Lock()
			if b.sideForking < 0 {
				t.Errorf("sideForking went negative: %d", b.sideForking)
			}
			finLocked()
			finLocked()
			b.mu.Unlock()
		})
	}
	wg.Wait()

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sideForking != 0 || b.sideForkDone != nil {
		t.Fatalf("unbalanced sideForking after concurrent stress: sideForking=%d done=%v", b.sideForking, b.sideForkDone)
	}
}

func TestCodexBridgeLateServerRequestDeniedDuringCleanup(t *testing.T) {
	// Proves b.sideWaiters[sideTID] stays registered until AFTER TurnInterrupt
	// and ThreadUnsubscribe complete, so late approval ServerRequests arriving
	// during teardown are still actively denied with JSON-RPC error -32000.
	denied := make(chan int, 1)
	mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		if method == "" && string(id) == "88" {
			return
		}
		switch method {
		case "thread/fork":
			reply(map[string]any{
				"id": id,
				"result": map[string]any{
					"thread": map[string]any{"id": "thread-side-cleanup", "ephemeral": true},
				},
			})
		case "turn/start":
			reply(map[string]any{
				"id": id,
				"result": map[string]any{
					"turn": map[string]any{"id": "side-turn-cleanup", "status": "inProgress"},
				},
			})
		case "turn/interrupt":
			reply(map[string]any{
				"jsonrpc": "2.0",
				"id":      88,
				"method":  "item/commandExecution/requestApproval",
				"params":  map[string]any{"threadId": "thread-side-cleanup"},
			})
			time.Sleep(40 * time.Millisecond)
			reply(map[string]any{"id": id, "result": map[string]any{}})
		case "thread/unsubscribe":
			reply(map[string]any{"id": id, "result": map[string]any{}})
		}
	})

	wsClient, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	b := NewBridge(t.Context(), "codex-late-req", wsClient, nil, nil, nil)
	b.SetThread("thread-main", true)
	t.Cleanup(b.Close)

	b.AttachSideRequestHandler(wsClient)
	wsClient.SetServerRequestHandler(func(reqID json.RawMessage, method string, params json.RawMessage) (bool, any, *appserver.RPCError) {
		tid := ExtractThreadID(params)
		w := b.sideWaiter(tid)
		if w == nil {
			return false, nil, nil
		}
		select {
		case denied <- -32000:
		default:
		}
		return true, nil, &appserver.RPCError{Code: -32000, Message: "denied"}
	})

	cctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	_, err = b.AskSideQuestion(cctx, "slow question")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	select {
	case code := <-denied:
		if code != -32000 {
			t.Fatalf("unexpected deny code %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("late ServerRequest during TurnInterrupt/ThreadUnsubscribe was NOT denied (sideWaiters cleared too early)")
	}
	waitForWithin(t, 2*time.Second, "sideWaiters entry deleted after cleanup completed", func() bool {
		return b.sideWaiter("thread-side-cleanup") == nil
	})
}
