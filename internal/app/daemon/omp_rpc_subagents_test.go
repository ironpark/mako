package daemon

import (
	"context"
	"encoding/json"
	"testing"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/wire/ompview"
)

func TestOMPSubagentArchiveIsScopedToItsBridge(t *testing.T) {
	first, second := &ompRPCBridge{}, &ompRPCBridge{}
	start := omprpc.SubagentLifecyclePayload{
		ID:          "Worker",
		Agent:       "scout",
		Status:      omprpc.SubagentLifecycleStatusStarted,
		SessionFile: omprpc.Ptr("first/Worker.jsonl"),
	}
	event := func(b *ompRPCBridge, p omprpc.SubagentLifecyclePayload) {
		b.ompSubagentsEvent(omprpc.RpcServerFrame{Value: omprpc.SubagentLifecycleEvent{Payload: p}})
	}
	event(first, start)
	other := start
	other.SessionFile = omprpc.Ptr("second/Worker.jsonl")
	event(second, other)
	ref := first.subagents.list()[0].SubagentRef
	finished := start
	finished.Status = omprpc.SubagentLifecycleStatusCompleted
	event(first, finished)
	rows := first.subagents.list()
	if len(rows) != 1 || rows[0].Status != ompview.SubagentCompleted || !rows[0].Transcript || rows[0].SubagentRef != ref {
		t.Fatalf("completed child cannot be revisited: %+v", rows)
	}

	input, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.ompSubagentsAction(context.Background(), "messages", input); err == nil {
		t.Fatal("a different RPC session could access the same-named child's transcript")
	}
	result, err := first.ompSubagentsAction(context.Background(), "cancel", input)
	if err != nil || result != (ompview.SubagentCancelResult{}) {
		t.Fatalf("canceling a completed child returned %v, %v", result, err)
	}
}
