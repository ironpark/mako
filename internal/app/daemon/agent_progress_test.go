package daemon

import (
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// An agent's progress is its own session's, is refused when it cannot be
// so, and goes with the conversation it was about.
func TestAgentsReportTheirProgress(t *testing.T) {
	d, sess := projectMCPDaemon(t)
	client := projectMCPClient(t, d, sess)
	if p := sess.Info().GetJobProgress(); p != nil {
		t.Fatalf("progress before any was told: %v", p)
	}
	callProjectTool[reportProgressResult](t, client, toolReportProgress, reportProgressArgs{Done: 2, Total: 5})
	p := sess.Info().GetJobProgress()
	if p.GetDone() != 2 || p.GetTotal() != 5 || protocol.TimeOf(p.GetAt()).IsZero() {
		t.Fatalf("progress = %v, want 2 of 5", p)
	}
	for _, bad := range []reportProgressArgs{{Done: 6, Total: 5}, {Done: -1, Total: 5}, {Done: 0, Total: 0}, {Done: 1, Total: maxProgressSteps + 1}} {
		res, err := client.CallTool(t.Context(), &sdk.CallToolParams{Name: toolReportProgress, Arguments: bad})
		if err == nil && !res.IsError {
			t.Errorf("%+v was taken", bad)
		}
	}
	if p := sess.Info().GetJobProgress(); p.GetDone() != 2 || p.GetTotal() != 5 {
		t.Fatalf("a refused report changed the progress: %v", p)
	}
	sess.SetConversation("next", "")
	sess.ReportJobProgress(1, 3, protocol.TimeOf(p.GetAt()))
	sess.SetConversation("another", "")
	if p := sess.Info().GetJobProgress(); p != nil {
		t.Fatalf("progress outlived its conversation: %v", p)
	}
}
