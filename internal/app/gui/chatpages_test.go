package gui

import (
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// Pages joined read as one read would: a result the newer page begins with
// goes on the call in the older one, which is left as it was.
func TestJoinChatPutsResultsOnTheirCalls(t *testing.T) {
	call := &protocol.ChatMessage{Role: "tool", Id: "t1", Tool: "Bash", Pending: true, At: 1000}
	older := []*protocol.ChatMessage{{Role: "user", Text: "hi"}, call}
	newer := []*protocol.ChatMessage{
		{Role: "tool", Id: "t1", Text: "ok", Output: true, ExitCode: new(int32(2)), At: 2500},
		{Role: "assistant", Text: "done"},
	}
	got := joinChat(older, newer)
	if len(got) != 3 || got[1].GetResult() != "ok" || got[1].GetPending() || got[2].GetText() != "done" {
		t.Fatalf("joined %v", got)
	}
	if got[1].ExitCode == nil || got[1].GetExitCode() != 2 || got[1].GetTook() != 1500 {
		t.Fatalf("the call ended %v after %dms, want exit 2 after 1500ms", got[1].ExitCode, got[1].GetTook())
	}
	if call.GetResult() != "" || !call.GetPending() {
		t.Fatal("changed the older page's call")
	}
}
