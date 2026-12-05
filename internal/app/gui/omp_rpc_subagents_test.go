package gui

import (
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestOMPSubagentToolResultUpdatesTheExistingCall(t *testing.T) {
	calls := make(map[string]int)
	first := appendOMPSubagentMessages(nil, []*protocol.ChatMessage{
		{Role: "tool", Id: "call", Tool: "bash", Kind: protocol.ToolShell, Detail: "ls"},
	}, calls)
	second := appendOMPSubagentMessages(first, []*protocol.ChatMessage{
		{Role: "tool", Id: "call", Text: "permission denied\nCommand exited with code 2", Output: true, Error: true},
	}, calls)
	if len(second) != 1 || second[0].GetResult() != "permission denied" || second[0].GetExitCode() != 2 || !second[0].GetError() || second[0].GetPending() {
		t.Fatalf("result was not rendered on its original tool call: %+v", second)
	}
	if !first[0].GetPending() || first[0].GetResult() != "" {
		t.Fatalf("the previous conversation snapshot was mutated: %+v", first)
	}
}
