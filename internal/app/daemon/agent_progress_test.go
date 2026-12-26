package daemon

import (
	"encoding/json"
	"testing"
	"time"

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
	callProjectTool[reportProgressResult](t, client, toolReportProgress, reportProgressArgs{Done: 40, Total: 100, MinutesLeft: 2.5})
	p = sess.Info().GetJobProgress()
	if left := protocol.TimeOf(p.GetDue()).Sub(protocol.TimeOf(p.GetAt())); p.GetDone() != 40 || left != 150*time.Second {
		t.Fatalf("progress = %v, want 40 of 100 with 2.5 minutes left", p)
	}
	callProjectTool[reportProgressResult](t, client, toolReportProgress, reportProgressArgs{Done: 2, Total: 5})
	for _, bad := range []reportProgressArgs{{Done: 1, Total: 5, MinutesLeft: -1}, {Done: 1, Total: 5, MinutesLeft: maxProgressMinutes + 1}, {Done: 6, Total: 5}, {Done: -1, Total: 5}, {Done: 0, Total: 0}, {Done: 1, Total: maxProgressSteps + 1}} {
		res, err := client.CallTool(t.Context(), &sdk.CallToolParams{Name: toolReportProgress, Arguments: bad})
		if err == nil && !res.IsError {
			t.Errorf("%+v was taken", bad)
		}
	}
	// Code Mode invokes the spec directly via json.Unmarshal; missing, null,
	// or unknown fields must fail instead of silently zeroing done.
	spec, ok := agentToolByOp["agents.progress"]
	if !ok {
		t.Fatal("agents.progress tool spec not registered")
	}
	peer := d.projectAgents.peer(sess.ID())
	if peer == nil {
		t.Fatal("session peer not registered")
	}
	for _, raw := range []string{`{"total":5}`, `{"done":null,"total":5}`, `{"done":2}`, `{"done":1,"total":5,"extra":1}`} {
		if _, err := spec.Invoke(t.Context(), d, peer, json.RawMessage(raw)); err == nil {
			t.Errorf("Code Mode accepted invalid payload %s", raw)
		}
	}
	if p := sess.Info().GetJobProgress(); p.GetDone() != 2 || p.GetTotal() != 5 {
		t.Fatalf("a refused report changed the progress: %v", p)
	}
	// Explicit done=0 remains valid in Code Mode.
	if _, err := spec.Invoke(t.Context(), d, peer, json.RawMessage(`{"done":0,"total":5}`)); err != nil {
		t.Fatalf("Code Mode rejected explicit done=0: %v", err)
	}
	if p := sess.Info().GetJobProgress(); p.GetDone() != 0 || p.GetTotal() != 5 {
		t.Fatalf("progress after done=0 = %v, want 0 of 5", p)
	}
	sess.SetConversation("next", "")
	sess.ReportJobProgress(1, 3, 0, protocol.TimeOf(p.GetAt()))
	sess.SetConversation("another", "")
	if p := sess.Info().GetJobProgress(); p != nil {
		t.Fatalf("progress outlived its conversation: %v", p)
	}
}
