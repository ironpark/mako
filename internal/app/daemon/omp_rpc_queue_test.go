package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/ompview"
)

func TestOMPQueueEditsOnlyFirstMatchingPendingMessage(t *testing.T) {
	view := ompview.QueueView{
		Revision:    17,
		Steering:    []string{"same", "same", "same", "other"},
		FollowUp:    []string{"", "same", "same"},
		LiveSteered: 1,
	}
	for _, tt := range []struct {
		name     string
		revision uint64
		queue    ompview.QueueKind
		position int
		want     string
		editable bool
	}{
		{name: "live steering is not pending", revision: 17, queue: ompview.QueueSteering, position: 1},
		{name: "first pending ignores the identical live steer", revision: 17, queue: ompview.QueueSteering, position: 2, want: "same", editable: true},
		{name: "later duplicate cannot remove its predecessor", revision: 17, queue: ompview.QueueSteering, position: 3},
		{name: "independent steering text", revision: 17, queue: ompview.QueueSteering, position: 4, want: "other", editable: true},
		{name: "image-only follow-up has empty text", revision: 17, queue: ompview.QueueFollowUp, position: 1, editable: true},
		{name: "follow-up matching ignores steering", revision: 17, queue: ompview.QueueFollowUp, position: 2, want: "same", editable: true},
		{name: "later duplicate cannot promote its predecessor", revision: 17, queue: ompview.QueueFollowUp, position: 3},
		{name: "stale row cannot edit a replacement", revision: 16, queue: ompview.QueueFollowUp, position: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text, editable := ompQueueEditableMessage(view, ompview.QueueEditRequest{Revision: tt.revision, Queue: tt.queue, Position: tt.position})
			if text != tt.want || editable != tt.editable {
				t.Fatalf("edit target = %q, %t; want %q, %t", text, editable, tt.want, tt.editable)
			}
		})
	}
}

type ompQueueTransportFunc func(context.Context, string, any, time.Duration) (json.RawMessage, error)

func (f ompQueueTransportFunc) Call(ctx context.Context, command string, params any, timeout time.Duration) (json.RawMessage, error) {
	return f(ctx, command, params, timeout)
}

func TestOMPQueueRejectsRepeatedEditBeforeNativeSnapshotArrives(t *testing.T) {
	calls := 0
	b := &ompRPCBridge{
		commands: omprpc.Commands{Transport: ompQueueTransportFunc(func(_ context.Context, command string, params any, _ time.Duration) (json.RawMessage, error) {
			calls++
			if req, ok := params.(omprpc.RemoveQueuedMessageCommand); command != "remove_queued_message" || !ok ||
				req.Queue != omprpc.QueuedMessageQueueFollowUp || req.Message != "same" {
				t.Fatalf("unexpected queue command %q: %#v", command, params)
			}
			return json.RawMessage(`{"removed":true}`), nil
		})},
		queue: ompRPCQueueState{view: ompview.QueueView{Revision: 17, FollowUp: []string{"same", "same"}}},
	}
	req := ompview.QueueEditRequest{Revision: 17, Queue: ompview.QueueFollowUp, Position: 1}
	if r, err := b.editOMPQueue(t.Context(), false, req); err != nil || !r.Applied {
		t.Fatalf("first removal = %+v, %v", r, err)
	}
	if r, err := b.editOMPQueue(t.Context(), false, req); err != nil || r.Applied {
		t.Fatalf("repeated removal on stale snapshot = %+v, %v", r, err)
	}
	if calls != 1 {
		t.Fatalf("stale removal reached OMP, sent %d commands", calls)
	}
	b.queue.view.Revision = 18
	b.queue.view.FollowUp = []string{"same"}
	req.Revision = 18
	if r, err := b.editOMPQueue(t.Context(), false, req); err != nil || !r.Applied {
		t.Fatalf("removal of remaining duplicate after authoritative snapshot = %+v, %v", r, err)
	}
}

func newTestOMPQueueSession(t *testing.T, onChange func()) *session.Session {
	t.Helper()
	s, err := session.StartHeadless(session.Spec{ID: "omp-queue-test", OnChange: onChange})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	t.Cleanup(func() { s.ExitHeadless(0) })
	return s
}

func TestOMPQueueEditUnblocksOnNotAppliedAndCommandError(t *testing.T) {
	tests := []struct {
		name      string
		promote   bool
		firstResp json.RawMessage
		firstErr  error
		wantErr   bool
	}{
		{
			name:      "remove returns applied=false",
			promote:   false,
			firstResp: json.RawMessage(`{"removed":false}`),
		},
		{
			name:      "promote returns applied=false",
			promote:   true,
			firstResp: json.RawMessage(`{"promoted":false}`),
		},
		{
			name:     "remove returns CommandError",
			promote:  false,
			firstErr: &omprpc.CommandError{Command: "remove_queued_message", Message: "queue busy"},
			wantErr:  true,
		},
		{
			name:     "wrapped CommandError",
			promote:  true,
			firstErr: fmt.Errorf("omp rejected: %w", &omprpc.CommandError{Command: "promote_queued_message", Message: "rejected"}),
			wantErr:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var editCalls, getStateCalls int
			b := &ompRPCBridge{
				ctx: t.Context(),
				commands: omprpc.Commands{Transport: ompQueueTransportFunc(func(_ context.Context, command string, _ any, _ time.Duration) (json.RawMessage, error) {
					if command == "get_state" {
						getStateCalls++
						t.Fatalf("unexpected get_state call for confirmed non-application")
					}
					editCalls++
					if editCalls == 1 {
						return tc.firstResp, tc.firstErr
					}
					if tc.promote {
						return json.RawMessage(`{"promoted":true}`), nil
					}
					return json.RawMessage(`{"removed":true}`), nil
				})},
				queue: ompRPCQueueState{view: ompview.QueueView{Revision: 17, FollowUp: []string{"msg"}}},
			}

			req := ompview.QueueEditRequest{Revision: 17, Queue: ompview.QueueFollowUp, Position: 1}
			res, err := b.editOMPQueue(t.Context(), tc.promote, req)
			if tc.wantErr && err == nil {
				t.Fatalf("first edit succeeded; want error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("first edit failed: %v", err)
			}
			if res.Applied {
				t.Fatalf("first edit applied = true; want false")
			}
			if getStateCalls != 0 {
				t.Fatalf("get_state calls = %d; want 0", getStateCalls)
			}

			// Because the edit was confirmed NOT applied, retrying immediately on
			// the same revision must be allowed.
			res, err = b.editOMPQueue(t.Context(), tc.promote, req)
			if err != nil || !res.Applied {
				t.Fatalf("retry after non-applied edit = %+v, %v; want Applied=true, nil", res, err)
			}
			if editCalls != 2 {
				t.Fatalf("edit RPC calls = %d; want 2", editCalls)
			}
		})
	}
}

func TestOMPQueueEditUnknownErrorResyncsViaGetState(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rpcErr    error
		cancelReq bool
	}{
		{name: "context canceled", rpcErr: context.Canceled, cancelReq: true},
		{name: "context deadline exceeded", rpcErr: context.DeadlineExceeded},
		{name: "transport error", rpcErr: errors.New("broken pipe")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var changes atomic.Int32
			s := newTestOMPQueueSession(t, func() { changes.Add(1) })
			var getStateCalls int

			b := &ompRPCBridge{
				ctx:     t.Context(),
				session: s,
				commands: omprpc.Commands{Transport: ompQueueTransportFunc(func(ctx context.Context, command string, _ any, _ time.Duration) (json.RawMessage, error) {
					switch command {
					case "remove_queued_message":
						if getStateCalls == 0 {
							return nil, tc.rpcErr
						}
						return json.RawMessage(`{"removed":true}`), nil
					case "get_state":
						if err := ctx.Err(); err != nil {
							t.Fatalf("resync get_state received canceled context: %v", err)
						}
						getStateCalls++
						return json.RawMessage(`{"sessionId":"sess-1","steeringMode":"all","followUpMode":"one-at-a-time","interruptMode":"immediate","queuedMessages":{"steering":["s1"],"followUp":["remaining"],"liveSteered":0}}`), nil
					default:
						t.Fatalf("unexpected command %q", command)
						return nil, nil
					}
				})},
				queue: ompRPCQueueState{view: ompview.QueueView{
					Revision:      17,
					FollowUp:      []string{"removed-or-not", "remaining"},
					SteeringMode:  ompview.QueueOneAtATime,
					FollowUpMode:  ompview.QueueAll,
					InterruptMode: ompview.QueueWait,
				}},
			}

			editCtx := t.Context()
			if tc.cancelReq {
				var cancel context.CancelFunc
				editCtx, cancel = context.WithCancel(editCtx)
				cancel()
			}
			req := ompview.QueueEditRequest{Revision: 17, Queue: ompview.QueueFollowUp, Position: 1}
			res, err := b.editOMPQueue(editCtx, false, req)
			if !errors.Is(err, tc.rpcErr) || res.Applied {
				t.Fatalf("editOMPQueue = %+v, %v; want Applied=false, %v", res, err, tc.rpcErr)
			}
			if getStateCalls != 1 {
				t.Fatalf("get_state calls = %d; want 1", getStateCalls)
			}

			rawView, err := b.ompQueueAction(t.Context(), "get", nil)
			if err != nil {
				t.Fatalf("queue get: %v", err)
			}
			view := rawView.(ompview.QueueView)
			if view.Revision <= 17 {
				t.Fatalf("revision = %d; want > 17", view.Revision)
			}
			if !slices.Equal(view.Steering, []string{"s1"}) || !slices.Equal(view.FollowUp, []string{"remaining"}) {
				t.Fatalf("resynced messages = steering:%v followUp:%v", view.Steering, view.FollowUp)
			}
			if view.SteeringMode != ompview.QueueAll || view.FollowUpMode != ompview.QueueOneAtATime || view.InterruptMode != ompview.QueueImmediate {
				t.Fatalf("resynced modes = (%q, %q, %q)", view.SteeringMode, view.FollowUpMode, view.InterruptMode)
			}
			if info := s.Info(); info.GetOmpQueueRevision() != view.Revision || info.GetOmpQueueCount() != 2 {
				t.Fatalf("session info queue = (rev=%d, count=%d); want (rev=%d, count=2)", info.GetOmpQueueRevision(), info.GetOmpQueueCount(), view.Revision)
			}
			if changes.Load() == 0 {
				t.Fatal("expected session OnChange notification after resync publish")
			}

			// Subsequent edit on the refreshed revision must succeed.
			nextReq := ompview.QueueEditRequest{Revision: view.Revision, Queue: ompview.QueueFollowUp, Position: 1}
			if res, err := b.editOMPQueue(t.Context(), false, nextReq); err != nil || !res.Applied {
				t.Fatalf("subsequent edit after resync = %+v, %v; want Applied=true, nil", res, err)
			}
		})
	}
}

func TestOMPQueueResyncPreventsEventInversion(t *testing.T) {
	s := newTestOMPQueueSession(t, nil)
	inGetState := make(chan struct{})
	releaseGetState := make(chan struct{})

	b := &ompRPCBridge{
		ctx:     t.Context(),
		session: s,
		commands: omprpc.Commands{Transport: ompQueueTransportFunc(func(_ context.Context, command string, _ any, _ time.Duration) (json.RawMessage, error) {
			switch command {
			case "remove_queued_message":
				return nil, errors.New("transport timeout")
			case "get_state":
				close(inGetState)
				<-releaseGetState
				return json.RawMessage(`{"sessionId":"sess-1","queuedMessages":{"steering":[],"followUp":["stale-a","stale-b"],"liveSteered":0}}`), nil
			default:
				t.Fatalf("unexpected command %q", command)
				return nil, nil
			}
		})},
		queue: ompRPCQueueState{view: ompview.QueueView{Revision: 17, FollowUp: []string{"stale-a", "stale-b"}}},
	}

	done := make(chan error, 1)
	go func() {
		_, err := b.editOMPQueue(t.Context(), false, ompview.QueueEditRequest{Revision: 17, Queue: ompview.QueueFollowUp, Position: 1})
		done <- err
	}()

	<-inGetState
	// A newer authoritative queue_update arrives while get_state is still in flight.
	b.ompQueueEvent(omprpc.RpcServerFrame{
		Value: omprpc.QueueUpdateEvent{
			Steering:    []string{"fresh-steer"},
			FollowUp:    []string{"fresh-follow"},
			LiveSteered: 1,
		},
	})
	eventRev := s.Info().GetOmpQueueRevision()
	close(releaseGetState)

	if err := <-done; err == nil {
		t.Fatal("expected original transport timeout error from editOMPQueue")
	}

	rawView, err := b.ompQueueAction(t.Context(), "get", nil)
	if err != nil {
		t.Fatalf("queue get: %v", err)
	}
	view := rawView.(ompview.QueueView)
	if !slices.Equal(view.Steering, []string{"fresh-steer"}) || !slices.Equal(view.FollowUp, []string{"fresh-follow"}) || view.LiveSteered != 1 {
		t.Fatalf("stale get_state overwrote newer queue_update: %+v", view)
	}
	if view.Revision != eventRev {
		t.Fatalf("revision = %d; want event revision %d", view.Revision, eventRev)
	}
	if b.queue.dirty || b.queue.consumed != 0 {
		t.Fatalf("unexpected queue flags after concurrent event: dirty=%t consumed=%d", b.queue.dirty, b.queue.consumed)
	}
}

func TestOMPQueueResyncFallbackDirtyAndGetResync(t *testing.T) {
	s := newTestOMPQueueSession(t, nil)
	var failGetState atomic.Bool
	failGetState.Store(true)
	var removeCalls, getStateCalls atomic.Int32
	gateGetState := make(chan struct{})
	var gateOnce sync.Once
	var useGate atomic.Bool

	b := &ompRPCBridge{
		ctx:     t.Context(),
		session: s,
		commands: omprpc.Commands{Transport: ompQueueTransportFunc(func(_ context.Context, command string, _ any, _ time.Duration) (json.RawMessage, error) {
			switch command {
			case "remove_queued_message":
				if removeCalls.Add(1) == 1 {
					return nil, errors.New("temporary disconnect")
				}
				return json.RawMessage(`{"removed":true}`), nil
			case "get_state":
				getStateCalls.Add(1)
				if useGate.Load() {
					<-gateGetState
				}
				if failGetState.Load() {
					return nil, errors.New("get_state failed")
				}
				return json.RawMessage(`{"sessionId":"sess-1","queuedMessages":{"steering":[],"followUp":["recovered"],"liveSteered":0}}`), nil
			default:
				t.Fatalf("unexpected command %q", command)
				return nil, nil
			}
		})},
		queue: ompRPCQueueState{view: ompview.QueueView{Revision: 17, FollowUp: []string{"old-a", "old-b"}}},
	}

	req := ompview.QueueEditRequest{Revision: 17, Queue: ompview.QueueFollowUp, Position: 1}
	if _, err := b.editOMPQueue(t.Context(), false, req); err == nil {
		t.Fatal("expected transport error from editOMPQueue")
	}
	if getStateCalls.Load() != 1 {
		t.Fatalf("get_state calls after failed edit = %d; want 1", getStateCalls.Load())
	}
	if !b.queue.dirty {
		t.Fatal("expected queue.dirty = true after failed get_state")
	}

	// While dirty, edits against the stale snapshot must not reach OMP.
	if res, err := b.editOMPQueue(t.Context(), false, req); err != nil || res.Applied {
		t.Fatalf("edit while dirty = %+v, %v; want Applied=false, nil", res, err)
	}
	if removeCalls.Load() != 1 {
		t.Fatalf("stale edit while dirty reached OMP: removeCalls=%d", removeCalls.Load())
	}

	// A "get" while get_state is still failing surfaces the error and keeps dirty=true.
	if _, err := b.ompQueueAction(t.Context(), "get", nil); err == nil {
		t.Fatal("expected error from queue get while get_state fails")
	}
	if !b.queue.dirty || getStateCalls.Load() != 2 {
		t.Fatalf("dirty=%t getStateCalls=%d; want true, 2", b.queue.dirty, getStateCalls.Load())
	}

	// Once get_state recovers, concurrent "get" actions coalesce to a single resync.
	failGetState.Store(false)
	useGate.Store(true)
	var wg sync.WaitGroup
	results := make([]ompview.QueueView, 3)
	errs := make([]error, 3)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			v, err := b.ompQueueAction(t.Context(), "get", nil)
			if err != nil {
				errs[idx] = err
				return
			}
			results[idx] = v.(ompview.QueueView)
		}(i)
	}
	// Release get_state once the first goroutine enters it.
	deadline := time.Now().Add(2 * time.Second)
	for getStateCalls.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	gateOnce.Do(func() { close(gateGetState) })
	wg.Wait()

	if getStateCalls.Load() != 3 {
		t.Fatalf("concurrent get resync calls = %d; want 3 total (1 coalesced resync)", getStateCalls.Load())
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("get[%d] failed: %v", i, err)
		}
		if !slices.Equal(results[i].FollowUp, []string{"recovered"}) || results[i].Revision <= 17 {
			t.Fatalf("get[%d] = %+v; want FollowUp=[recovered], Revision>17", i, results[i])
		}
	}
	if info := s.Info(); info.GetOmpQueueRevision() != results[0].Revision || info.GetOmpQueueCount() != 1 {
		t.Fatalf("session info after get resync = (rev=%d, count=%d); want (rev=%d, count=1)", info.GetOmpQueueRevision(), info.GetOmpQueueCount(), results[0].Revision)
	}

	// Next "get" uses cached view without another get_state RPC.
	if _, err := b.ompQueueAction(t.Context(), "get", nil); err != nil {
		t.Fatalf("cached queue get: %v", err)
	}
	if getStateCalls.Load() != 3 {
		t.Fatalf("clean queue get unexpectedly called get_state: total=%d", getStateCalls.Load())
	}

	// Edits on the resynced revision work again.
	nextReq := ompview.QueueEditRequest{Revision: results[0].Revision, Queue: ompview.QueueFollowUp, Position: 1}
	if res, err := b.editOMPQueue(t.Context(), false, nextReq); err != nil || !res.Applied {
		t.Fatalf("edit after dirty recovery = %+v, %v; want Applied=true, nil", res, err)
	}
}

func TestOMPQueueSetModePublishesRevisionToSession(t *testing.T) {
	var changes atomic.Int32
	s := newTestOMPQueueSession(t, func() { changes.Add(1) })
	var rpcCommands []string

	b := &ompRPCBridge{
		ctx:     t.Context(),
		session: s,
		commands: omprpc.Commands{Transport: ompQueueTransportFunc(func(_ context.Context, command string, _ any, _ time.Duration) (json.RawMessage, error) {
			rpcCommands = append(rpcCommands, command)
			if command == "remove_queued_message" {
				return json.RawMessage(`{"removed":true}`), nil
			}
			return json.RawMessage(`{}`), nil
		})},
	}
	b.ompQueueInitialize(omprpc.SessionState{
		SteeringMode:  omprpc.QueueModeOneAtATime,
		FollowUpMode:  omprpc.QueueModeOneAtATime,
		InterruptMode: omprpc.InterruptModeWait,
		QueuedMessages: omprpc.QueuedMessagesState{
			Steering: []string{"s1"},
			FollowUp: []string{"f1", "f2"},
		},
	})

	prevRev := s.Info().GetOmpQueueRevision()
	if prevRev == 0 {
		t.Fatal("expected non-zero initial OMP queue revision")
	}

	for _, tc := range []struct {
		req   ompview.QueueModeRequest
		check func(ompview.QueueView) bool
	}{
		{
			req:   ompview.QueueModeRequest{Queue: ompview.QueueSteering, Mode: ompview.QueueAll},
			check: func(v ompview.QueueView) bool { return v.SteeringMode == ompview.QueueAll },
		},
		{
			req:   ompview.QueueModeRequest{Queue: ompview.QueueFollowUp, Mode: ompview.QueueAll},
			check: func(v ompview.QueueView) bool { return v.FollowUpMode == ompview.QueueAll },
		},
		{
			req:   ompview.QueueModeRequest{Queue: ompview.QueueInterrupt, Mode: ompview.QueueImmediate},
			check: func(v ompview.QueueView) bool { return v.InterruptMode == ompview.QueueImmediate },
		},
	} {
		changedCh := s.Changed()
		beforeChanges := changes.Load()
		payload, err := json.Marshal(tc.req)
		if err != nil {
			t.Fatal(err)
		}
		rawView, err := b.ompQueueAction(t.Context(), "mode", payload)
		if err != nil {
			t.Fatalf("mode action %+v failed: %v", tc.req, err)
		}
		view := rawView.(ompview.QueueView)
		if !tc.check(view) {
			t.Fatalf("mode action %+v returned unexpected view: %+v", tc.req, view)
		}
		if view.Revision <= prevRev {
			t.Fatalf("mode action %+v revision = %d; want > %d", tc.req, view.Revision, prevRev)
		}

		// Multi-window subscribers observe the bumped revision on SessionInfo and the change signal.
		select {
		case <-changedCh:
		default:
			t.Fatalf("mode action %+v did not signal session.Changed()", tc.req)
		}
		if changes.Load() <= beforeChanges {
			t.Fatalf("mode action %+v did not trigger OnChange", tc.req)
		}
		info := s.Info()
		if info.GetOmpQueueRevision() != view.Revision || info.GetOmpQueueCount() != 3 {
			t.Fatalf("SessionInfo after mode %+v = (rev=%d, count=%d); want (rev=%d, count=3)",
				tc.req, info.GetOmpQueueRevision(), info.GetOmpQueueCount(), view.Revision)
		}

		// A second window re-fetching "get" receives the updated mode and revision.
		fetchedRaw, err := b.ompQueueAction(t.Context(), "get", nil)
		if err != nil {
			t.Fatalf("second window get: %v", err)
		}
		fetched := fetchedRaw.(ompview.QueueView)
		if !tc.check(fetched) || fetched.Revision != view.Revision {
			t.Fatalf("second window fetched %+v; want mode %+v at rev %d", fetched, tc.req, view.Revision)
		}
		prevRev = view.Revision
	}

	// If an edit was just applied (consumed) before its queue_update arrives, a
	// mode toggle must still publish a newer revision without re-enabling edits
	// against the unrefreshed message snapshot.
	editReq := ompview.QueueEditRequest{Revision: prevRev, Queue: ompview.QueueFollowUp, Position: 1}
	if res, err := b.editOMPQueue(t.Context(), false, editReq); err != nil || !res.Applied {
		t.Fatalf("applied edit before mode toggle = %+v, %v", res, err)
	}
	modeView, err := b.setOMPQueueMode(t.Context(), ompview.QueueModeRequest{Queue: ompview.QueueSteering, Mode: ompview.QueueOneAtATime})
	if err != nil {
		t.Fatalf("mode toggle while edit pending snapshot: %v", err)
	}
	if modeView.Revision <= prevRev || s.Info().GetOmpQueueRevision() != modeView.Revision {
		t.Fatalf("mode toggle revision = %d (session=%d); want > %d", modeView.Revision, s.Info().GetOmpQueueRevision(), prevRev)
	}
	editReq.Revision = modeView.Revision
	if res, err := b.editOMPQueue(t.Context(), false, editReq); err != nil || res.Applied {
		t.Fatalf("duplicate edit after mode toggle before queue_update = %+v, %v; want Applied=false, nil", res, err)
	}
}
