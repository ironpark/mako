package gui

import (
	"slices"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// A chat in the home folder is in no project, and one in a project can be
// taken out of it: it then works in the home folder.
func TestChatWithoutProject(t *testing.T) {
	useEnglish(t)
	t.Setenv("HOME", "/home/me")
	t.Setenv("USERPROFILE", "/home/me")
	asked := make(chan *protocol.SwitchSessionAgent, 4)
	m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeSwitchSessionAgent {
			return false
		}
		req, _ := protocol.Body[*protocol.SwitchSessionAgent](env)
		asked <- req
		return s.Send(protocol.TypeSwitchSessionAgentResult, env.GetId(), &protocol.SwitchSessionAgentResult{
			Session: &protocol.SessionInfo{Id: req.GetSessionId(), NodeId: "local", Agent: "claude", Project: req.GetProject(), State: protocol.StateRunning},
		}) == nil
	})
	session := func(id, agent, project string) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: id, NodeId: "local", Agent: agent, Project: project, State: protocol.StateRunning, Status: protocol.AgentIdle}
	}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		session("in", "claude", "/w/app"), session("out", "claude", "/home/me"), session("shell", "shell", "/w/app"),
	})
	p := newShortcutsProbe(t, m)
	m.post = p.Post
	t.Cleanup(func() { m.post = nil })

	names := func() (out []string) {
		for _, g := range m.sectionsNow(m.spacesNow().spaceList, m.sessions.peekList()) {
			out = append(out, groupName(g))
		}
		slices.Sort(out)
		return out
	}
	if got := names(); !slices.Equal(got, []string{"No project", "app"}) {
		t.Fatalf("sections %q", got)
	}
	for _, id := range []string{"out", "shell"} {
		if _, ok := m.leavesProject(id); ok {
			t.Errorf("%s can be taken out of a project", id)
		}
	}
	g, ok := m.leavesProject("in")
	if !ok {
		t.Fatal("a chat cannot be taken out of its project")
	}
	m.moveSession("in", g)
	select {
	case req := <-asked:
		if req.GetSessionId() != "in" || req.GetProject() != "/home/me" {
			t.Fatalf("asked to move %+v", req)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was moved")
	}
}
