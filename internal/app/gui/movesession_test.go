package gui

import (
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// An agent dragged onto another project moves there, itself: no other
// session is started. One at work stays, and so does one dropped on the
// project it is in.
func TestAgentDraggedToProjectMoves(t *testing.T) {
	useEnglish(t)
	asked := make(chan *protocol.SwitchSessionAgent, 4)
	m, opened := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeSwitchSessionAgent {
			return false
		}
		req, _ := protocol.Body[*protocol.SwitchSessionAgent](env)
		asked <- req
		return s.Send(protocol.TypeSwitchSessionAgentResult, env.GetId(), &protocol.SwitchSessionAgentResult{
			Session: &protocol.SessionInfo{Id: req.GetSessionId(), NodeId: "local", Agent: req.GetAgent(), Project: req.GetProject(), State: protocol.StateRunning},
		}) == nil
	})
	session := func(id, project string, status protocol.AgentStatus) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: id + "000000", Name: id, NodeId: "local", Agent: "claude", Project: project, State: protocol.StateRunning, Status: status}
	}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		session("ant", "/w/from", protocol.AgentIdle),
		session("bee", "/w/from", protocol.AgentWorking),
		session("cat", "/w/dest", protocol.AgentIdle),
	})
	p := newShortcutsProbe(t, m)
	m.post = p.Post
	t.Cleanup(func() { m.post = nil })
	for range 3 {
		p.Frame()
	}
	projectAt := func(name string) ggui.Point {
		row, ok := p.Semantics().Find(ggui.RoleButton, name)
		if !ok {
			t.Fatalf("no project %s:\n%s", name, p.Semantics().String())
		}
		return row.Rect.Origin.Add(ggui.Pt(row.Rect.Size.W/2, row.Rect.Size.H/2))
	}
	project := func(id string) string {
		s, _ := m.session(id + "000000")
		return s.GetProject()
	}

	dragRow(t, p, sidebarRowAt(t, p, "bee"), projectAt("dest"))
	dragRow(t, p, sidebarRowAt(t, p, "ant"), projectAt("from"))
	dragRow(t, p, sidebarRowAt(t, p, "ant"), projectAt("dest"))
	select {
	case req := <-asked:
		if req.GetSessionId() != "ant000000" || req.GetProject() != "/w/dest" || req.GetAgent() != "claude" {
			t.Fatalf("asked to move %+v", req)
		}
	case req := <-opened:
		t.Fatalf("started another session in %q", req.GetProject())
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was moved")
	}
	for end := time.Now().Add(5 * time.Second); project("ant") != "/w/dest"; p.Frame() {
		if time.Now().After(end) {
			t.Fatalf("the session shows in %q", project("ant"))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if project("bee") != "/w/from" || len(asked) != 0 || len(opened) != 0 {
		t.Fatalf("bee is in %q; %d more moves, %d sessions started", project("bee"), len(asked), len(opened))
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, "dest"); !ok {
		t.Fatal("the project left the sidebar")
	}
}

func TestMoveDividerNamesTheFolder(t *testing.T) {
	useEnglish(t)
	msg := &protocol.ChatMessage{Role: "handoff", Tool: "claude", Detail: "claude", Result: `{"turns":2,"tokens":300,"project":"/w/dest"}`}
	if got := handoffDividerText(msg); got != "Moved to /w/dest · 2 turns · ~300 tokens handed off" {
		t.Fatalf("divider = %q", got)
	}
}

// With the agents grouped by project, one dropped on another project's group,
// on its heading or its agents, moves there. One dropped in its own group is
// only put in order.
func TestAgentDraggedToProjectGroupMoves(t *testing.T) {
	for _, target := range []string{"heading", "agent"} {
		t.Run(target, func(t *testing.T) {
			useEnglish(t)
			asked := make(chan *protocol.SwitchSessionAgent, 4)
			m, opened := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
				if env.Type() != protocol.TypeSwitchSessionAgent {
					return false
				}
				req, _ := protocol.Body[*protocol.SwitchSessionAgent](env)
				asked <- req
				return s.Send(protocol.TypeSwitchSessionAgentResult, env.GetId(), &protocol.SwitchSessionAgentResult{
					Session: &protocol.SessionInfo{Id: req.GetSessionId(), NodeId: "local", Agent: req.GetAgent(), Project: req.GetProject(), State: protocol.StateRunning},
				}) == nil
			})
			session := func(id, project string) *protocol.SessionInfo {
				return &protocol.SessionInfo{Id: id + "000000", Name: id, NodeId: "local", Agent: "claude", Project: project, State: protocol.StateRunning, Status: protocol.AgentIdle}
			}
			signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
				session("cat", "/w/dest"), session("ant", "/w/from"), session("bee", "/w/from"),
			})
			m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup = agentSortName, agentGroupFolder })
			p := newShortcutsProbe(t, m)
			m.post = p.Post
			t.Cleanup(func() { m.post = nil })
			for range 3 {
				p.Frame()
			}

			dragRow(t, p, sidebarRowAt(t, p, "ant"), sidebarRowAt(t, p, "bee").Add(ggui.Pt(0, 14)))
			if got := signal.Peek(m.Prefs).AgentOrder; !slices.Equal(got, []string{"cat000000", "bee000000", "ant000000"}) {
				t.Fatalf("ant dragged under bee: %v", got)
			}
			if len(asked) != 0 {
				t.Fatal("reordering moved it to a project")
			}

			to := sidebarRowAt(t, p, "cat")
			if target == "heading" {
				row, ok := p.FindRole(ggui.RoleButton, "cat")
				if !ok {
					t.Fatal("no cat")
				}
				to = ggui.Pt(to.X, row.Rect.Origin.Y-12)
			}
			dragRow(t, p, sidebarRowAt(t, p, "ant"), to)
			select {
			case req := <-asked:
				if req.GetSessionId() != "ant000000" || req.GetProject() != "/w/dest" {
					t.Fatalf("asked to move %+v", req)
				}
			case req := <-opened:
				t.Fatalf("started another session in %q", req.GetProject())
			case <-time.After(5 * time.Second):
				t.Fatal("nothing was moved")
			}
		})
	}
}
