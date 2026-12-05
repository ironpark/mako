package daemon

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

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
