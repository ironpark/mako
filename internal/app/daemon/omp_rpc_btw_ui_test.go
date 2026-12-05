package daemon

import (
	"encoding/json"
	"testing"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"
	"github.com/ironpark/mako/internal/wire/ompview"
)

func TestOMPBTWSnapshotStreamsOnlyCurrentTurn(t *testing.T) {
	b := &ompRPCBridge{sessionID: "conversation"}
	emit := func(event omprpc.RpcServerFrameVariant) {
		b.ompBTWEvent(omprpc.RpcServerFrame{Value: event})
	}
	snapshot := func(cursor ompview.BTWCursor) ompview.BTWSnapshot {
		t.Helper()
		input, err := json.Marshal(ompview.BTWSnapshotRequest{
			BTWSession: ompview.BTWSession{ConversationID: b.sessionID}, Cursor: cursor,
		})
		if err != nil {
			t.Fatal(err)
		}
		result, err := b.ompBTWAction(t.Context(), "snapshot", input)
		if err != nil {
			t.Fatal(err)
		}
		return result.(ompview.BTWSnapshot)
	}

	record := omprpc.BtwHistoryRecord{
		ID: "topic", Question: "First question", Answer: "First answer", Status: omprpc.BtwStatusComplete,
		FollowUps: []omprpc.BtwHistoryTurn{{Question: "Follow-up", Status: omprpc.BtwStatusRunning, CreatedAt: 20}},
	}
	emit(omprpc.BtwRecordEvent{Record: record})
	emit(omprpc.BtwDeltaEvent{RecordID: "other-topic", Delta: "Unrelated"})
	emit(omprpc.BtwDeltaEvent{RecordID: "topic", Delta: "Partial "})
	emit(omprpc.BtwDeltaEvent{RecordID: "topic", Delta: "answer"})
	live := snapshot(ompview.BTWCursor{})
	if live.Change == nil || live.Change.Index != 1 || live.Change.TopicID != "topic" ||
		live.Change.Turn.Answer != "Partial answer" || live.Change.Turn.Status != ompview.BTWRunning {
		t.Fatalf("running follow-up = %+v", live.Change)
	}
	if unchanged := snapshot(live.Cursor); unchanged.Change != nil {
		t.Fatalf("unchanged snapshot repeated a turn: %+v", unchanged.Change)
	}

	record.FollowUps[0].Answer = "Final answer.\n<inject>Fix the build first.</inject>"
	record.FollowUps[0].Status = omprpc.BtwStatusComplete
	emit(omprpc.BtwRecordEvent{Record: record, Inject: omprpc.Ptr("Fix the build first.")})
	emit(omprpc.BtwDeltaEvent{RecordID: "topic", Delta: "Stale delta"})
	final := snapshot(live.Cursor).Change
	if final == nil || final.Turn.Status != ompview.BTWComplete || final.Turn.Answer != "Final answer." ||
		final.Turn.Injection != "Fix the build first." {
		t.Fatalf("terminal follow-up = %+v", final)
	}
}

func TestOMPBTWHistoryRestoresClosedSteeringBlock(t *testing.T) {
	topic := ompBTWTopic(omprpc.BtwHistoryRecord{
		ID: "topic", Status: omprpc.BtwStatusComplete,
		Answer:    "Use <inject> for a prompt.\n<inject>First draft.</inject>\n<inject>Fix it.</inject>\nLater <inject>",
		FollowUps: []omprpc.BtwHistoryTurn{{Status: omprpc.BtwStatusCancelled, Answer: "<inject>Not complete.</inject>"}},
	})
	if first := topic.Turns[0]; first.Injection != "Fix it." ||
		first.Answer != "Use <inject> for a prompt.\n<inject>First draft.</inject>\n\nLater <inject>" {
		t.Fatalf("saved suggestion = %+v", first)
	}
	if follow := topic.Turns[1]; follow.Injection != "" || follow.Answer != "<inject>Not complete.</inject>" {
		t.Fatalf("cancelled follow-up offered a steering prompt: %+v", follow)
	}
}
