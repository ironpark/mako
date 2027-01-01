//go:build unix

package gui

import (
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The user reads what an agent would start in another project, where and with
// what freedom, before anything runs there.
func TestProjectStartCardSaysWhatRunsWhere(t *testing.T) {
	m, _, _ := metaPromptOfflineModel(t)
	a := &protocol.Approval{
		Id: "ask", Tool: "spawn_agent", Kind: protocol.ToolProjectStart, Detail: "api",
		Input: `{"project":"api","from_project":"web","node":"server","folder":"/src/api","agent":"claude","profile":"reviewer","model":"opus","yolo":true,"sandbox":"off","worktree":true,"branch":"paging","base":"main","name":"Pager","task":"Add a cursor to /users"}`,
	}
	if isBatchSafeApproval(a) {
		t.Error("allowed along with the rest, unread")
	}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Approval: a}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return approvalCard(m, "s") }, ggui.Sz(640, 900))
	t.Cleanup(p.Close)
	p.Frame()
	sem := p.Semantics().String()
	for _, want := range []string{
		Tf("Let this agent start another in project %s?", "api"), "claude · reviewer · opus", "/src/api", "server", "paging", Tf("from %s", "main"), "Pager", "Add a cursor to /users",
		T("Runs without asking you"), T("Allow once"), T("Allow for this session"), T("Always allow"), T("Deny"),
	} {
		if !strings.Contains(sem, want) {
			t.Errorf("the card lacks %q:\n%s", want, sem)
		}
	}
	for _, not := range []string{T("In terminal"), T("Sandboxed")} {
		if strings.Contains(sem, not) {
			t.Errorf("the card says %q:\n%s", not, sem)
		}
	}
}

// One that cannot be read can only be declined, by key as by button.
func TestAnUnreadableProjectStartIsNotAllowed(t *testing.T) {
	m, _, _ := metaPromptOfflineModel(t)
	a := &protocol.Approval{Id: "ask", Tool: "spawn_agent", Kind: protocol.ToolProjectStart, Detail: "api", Input: `{"project":"api"`}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Approval: a}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return approvalCard(m, "s") }, ggui.Sz(640, 900))
	t.Cleanup(p.Close)
	p.Frame()
	sem := p.Semantics().String()
	for _, label := range []string{T("Allow once"), T("Allow for this session"), T("Always allow")} {
		if strings.Contains(sem, label) {
			t.Errorf("the card offers %q:\n%s", label, sem)
		}
	}
	if !strings.Contains(sem, T("Deny")) {
		t.Errorf("the card cannot be declined:\n%s", sem)
	}
	// Keyboard allow in Chat mode must also refuse an unreadable start card.
	signal.Set(m.layout.Selected, "s")
	m.setChatMode("s", true)
	m.answerSelected(protocol.DecisionAllow)
	if got, _ := m.session("s"); got.GetApproval().GetId() != "ask" {
		t.Fatalf("keyboard allow cleared unreadable project start card: %+v", got.GetApproval())
	}
	// Empty JSON project name falls back to Detail, and blank required fields fail closed.
	r, ok := readProjectStart(&protocol.Approval{
		Kind: protocol.ToolProjectStart, Detail: "api",
		Input: `{"project":"","folder":"/src/api","agent":"claude","task":"do work"}`,
	})
	if !ok || r.Project != "api" {
		t.Fatalf("empty JSON project clobbered Detail: ok=%v r=%+v", ok, r)
	}
	if _, ok := readProjectStart(&protocol.Approval{
		Kind: protocol.ToolProjectStart, Detail: "api",
		Input: `{"project":"api","folder":"   ","agent":"claude","task":"do work"}`,
	}); ok {
		t.Fatal("blank folder was accepted as readable")
	}
}
