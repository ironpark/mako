//go:build unix

package gui

import (
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
	shared "github.com/ironpark/mako/internal/wire/workspace"
)

// projectMessageApproval is the card of an agent of "web" that wrote to "api".
func projectMessageApproval() *protocol.Approval {
	return &protocol.Approval{
		Id: "ask", Tool: "send_message", Kind: protocol.ToolProjectMessage, Detail: "api",
		Input:   `{"project":"api","from_project":"web","messages":[{"to":"s1","name":"Backend","text":"Is /users paged?"},{"to":"s2","node":"server","text":"And /teams?"}]}`,
		Options: []*protocol.ApprovalOption{{Id: linkAllowAlways}},
	}
}

// The user reads whom an agent writes to and what before it goes, in Chat and
// in Needs You alike, and is not sent to a terminal that asks nothing.
func TestProjectMessageCardSaysWhatGoesWhere(t *testing.T) {
	m, _, _ := metaPromptOfflineModel(t)
	a := projectMessageApproval()
	if isBatchSafeApproval(a) {
		t.Error("allowed along with the rest, unread")
	}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Approval: a}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return approvalCard(m, "s") }, ggui.Sz(640, 900))
	t.Cleanup(p.Close)
	p.Frame()
	sem := p.Semantics().String()
	for _, want := range []string{
		Tf("Let this agent message project %s?", "api"), "Backend", "Is /users paged?", Tf("%s on %s", "s2", "server"), "And /teams?",
		T("Allow for this session"), T("Always allow"), T("Deny"),
	} {
		if !strings.Contains(sem, want) {
			t.Errorf("the card lacks %q:\n%s", want, sem)
		}
	}
	if strings.Contains(sem, T("In terminal")) {
		t.Errorf("the card hands its question to the terminal:\n%s", sem)
	}
}

// What the user types of a card stays as another message joins it, which gives
// the card another ID.
func TestAReasonOutlivesAnotherMessage(t *testing.T) {
	m, _, _ := metaPromptOfflineModel(t)
	a := projectMessageApproval()
	s := &protocol.SessionInfo{Id: "s", Agent: "claude", Approval: a}
	signal.Set(m.inboxDenyState("s", approvalDraft(a)), "ask me fir")
	joined := projectMessageApproval()
	joined.Id = "ask-2"
	s.Approval = joined
	m.pruneInboxDrafts([]*protocol.SessionInfo{s})
	if got := signal.Peek(m.inboxDenyState("s", approvalDraft(joined))); got != "ask me fir" {
		t.Errorf("the reason reads %q", got)
	}
	s.Approval = nil
	m.pruneInboxDrafts([]*protocol.SessionInfo{s})
	if got := signal.Peek(m.inboxDenyState("s", approvalDraft(joined))); got != "" {
		t.Errorf("a card answered leaves %q for the next", got)
	}
}

func TestSettingsListTheLinkedProjects(t *testing.T) {
	m, _, _ := metaPromptOfflineModel(t)
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Column(messageLinksCard(m), startLinksCard(m)) }, ggui.Sz(640, 400))
	t.Cleanup(p.Close)
	p.Frame()
	title := T("Projects that message each other")
	if strings.Contains(p.Semantics().String(), title) {
		t.Error("the list shows while it is empty")
	}
	at := &protocol.HLC{Logical: 1, NodeId: "n"}
	m.showAgentLinks(&protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{
		shared.MessageLink("repo:github.com/x/web", "folder:n:/home/me/api"): {AddedAt: at},
		shared.StartLink("repo:github.com/x/web", "folder:n:/home/me/docs"):  {AddedAt: at},
	}})
	p.Frame()
	if sem := p.Semantics().String(); !strings.Contains(sem, title) || !strings.Contains(sem, Tf("%s on %s", "api", "n")+" ↔ web") || !strings.Contains(sem, "web → "+Tf("%s on %s", "docs", "n")) {
		t.Errorf("the pair is not listed:\n%s", sem)
	}
	m.showAgentLinks(nil)
	p.Frame()
	if strings.Contains(p.Semantics().String(), title) {
		t.Error("the pair stays once it is taken back")
	}
}

func TestLinkedProjectNames(t *testing.T) {
	t.Parallel()
	defs := projectDefsState{projects: []project{{ID: "p1", Name: "Shop"}}}
	nodes := []*protocol.Node{{Id: "a", Name: "laptop"}, {Id: "b", Name: "server"}}
	for key, want := range map[string]string{
		"project:p1":            "Shop",
		"project:gone":          "gone",
		"repo:github.com/x/web": "web",
		"folder:a:/home/me/api": "api",
		"folder:b:/srv/api":     Tf("%s on %s", "api", "server"),
		`folder:a:C:\src\api`:   "api",
	} {
		if got := linkedProjectName(key, defs, nodes, "a"); got != want {
			t.Errorf("%s reads %q, want %q", key, got, want)
		}
	}
}
