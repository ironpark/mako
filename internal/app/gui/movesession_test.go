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
// session is started. One at work stays until it is done, and so does one dropped on the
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
	if mv := signal.Peek(m.sessions.Moves)["bee000000"]; mv == nil || mv.dir != "/w/dest" {
		t.Fatalf("bee waits for %+v", mv)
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

// A session with something at work moves by itself once all of it has been
// done for a while, once, unless the user takes the move back.
func TestMoveWaitsForWork(t *testing.T) {
	useEnglish(t)
	asked := make(chan *protocol.SwitchSessionAgent, 4)
	refuse := false
	m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeSwitchSessionAgent {
			return false
		}
		req, _ := protocol.Body[*protocol.SwitchSessionAgent](env)
		defer func() { asked <- req }()
		if refuse {
			return s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "busy", Code: protocol.CodeBusy}) == nil
		}
		return s.Send(protocol.TypeSwitchSessionAgentResult, env.GetId(), &protocol.SwitchSessionAgentResult{
			Session: &protocol.SessionInfo{Id: req.GetSessionId(), NodeId: "local", Agent: req.GetAgent(), Project: req.GetProject(), State: protocol.StateRunning},
		}) == nil
	})
	p := newShortcutsProbe(t, m)
	m.post = p.Post
	t.Cleanup(func() { m.post = nil })
	set := func(status protocol.AgentStatus, more ...*protocol.SessionInfo) {
		signal.Set(m.sessions.Sessions, append([]*protocol.SessionInfo{
			{Id: "bee", NodeId: "local", Agent: "claude", Project: "/w/from", State: protocol.StateRunning, Status: status},
		}, more...))
	}
	dest := sessionGroup{Key: "dest", NodeID: "local", Project: "/w/dest"}
	waiting := func() bool { return signal.Peek(m.sessions.Moves)["bee"] != nil }
	sent := func() {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); len(asked) == 0; p.Frame() {
			if time.Now().After(end) {
				t.Fatal("nothing was moved")
			}
			time.Sleep(5 * time.Millisecond)
		}
		if req := <-asked; req.GetSessionId() != "bee" || req.GetProject() != "/w/dest" {
			t.Fatalf("asked to move %+v", req)
		}
	}
	// Far ahead of the clock, so that the timers the checks set are early.
	now := time.Now().Add(time.Hour)
	check := func(after time.Duration) {
		now = now.Add(after)
		m.checkMoves(now)
		p.Frame()
	}

	child := func(status protocol.AgentStatus) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: "sub", NodeId: "local", Agent: "claude", ParentSessionId: "bee", Project: "/w/from", State: protocol.StateRunning, Status: status}
	}
	set(protocol.AgentWorking, child(protocol.AgentWorking))
	m.moveSession("bee", dest)
	check(time.Minute)
	set(protocol.AgentWaiting)
	check(time.Minute)
	set(protocol.AgentIdle, child(protocol.AgentWorking))
	check(time.Minute)
	set(protocol.AgentIdle)
	check(time.Minute)
	set(protocol.AgentWorking) // it was only between two turns
	check(moveSettle)
	set(protocol.AgentIdle)
	check(time.Minute)
	if !waiting() || len(asked) != 0 {
		t.Fatalf("waiting %v, %d asked", waiting(), len(asked))
	}

	refuse = true
	check(moveSettle)
	sent()
	for end := time.Now().Add(5 * time.Second); !waiting(); p.Frame() {
		if time.Now().After(end) {
			t.Fatal("a move refused for work was given up")
		}
		time.Sleep(5 * time.Millisecond)
	}
	refuse = false
	check(moveRetry)
	check(moveSettle)
	sent()
	if waiting() {
		t.Fatal("still waiting once moved")
	}
	check(time.Minute)
	if len(asked) != 0 {
		t.Fatal("moved twice")
	}

	set(protocol.AgentWorking)
	m.moveSession("bee", dest)
	home := dest
	home.Project, home.Sessions = "/w/from", m.sessions.peekList()
	m.moveSession("bee", home)
	if waiting() {
		t.Fatal("dropped back where it is, it still waits")
	}
	m.moveSession("bee", dest)
	signal.Set(m.sessions.Sessions, nil)
	check(0)
	if waiting() {
		t.Fatal("a session that is gone still waits")
	}
}

// A moved session is shown where it goes at once, and polls that find it
// where it was, or not at all, do not bring it back. If the move fails, it is
// back where it was.
func TestMoveShowsAtOnce(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(pick(fails, "fails", "moves"), func(t *testing.T) {
			useEnglish(t)
			answer := make(chan struct{})
			m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
				if env.Type() != protocol.TypeSwitchSessionAgent {
					return false
				}
				req, _ := protocol.Body[*protocol.SwitchSessionAgent](env)
				<-answer
				if fails {
					return s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "no such folder"}) == nil
				}
				return s.Send(protocol.TypeSwitchSessionAgentResult, env.GetId(), &protocol.SwitchSessionAgentResult{
					Session: &protocol.SessionInfo{Id: req.GetSessionId(), NodeId: "local", Agent: req.GetAgent(), Project: req.GetProject(), Branch: "main", State: protocol.StateRunning},
				}) == nil
			})
			p := newShortcutsProbe(t, m)
			m.post = p.Post
			t.Cleanup(func() { m.post = nil })
			old := func() *protocol.SessionInfo {
				return &protocol.SessionInfo{Id: "ant", NodeId: "local", Agent: "claude", Project: "/w/from", Branch: "old", State: protocol.StateRunning, Status: protocol.AgentIdle}
			}
			poll := func(start time.Time, listed ...*protocol.SessionInfo) string {
				signal.Set(m.sessions.Sessions, m.keepMoving(listed, start))
				s, _ := m.session("ant")
				return s.GetProject() + " " + s.GetBranch()
			}
			signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{old()})
			before := time.Now()
			m.moveSession("ant", sessionGroup{Key: "dest", NodeID: "local", Project: "/w/dest"})
			if s, _ := m.session("ant"); s.GetProject() != "/w/dest" {
				t.Fatalf("shown in %q before the daemon answers", s.GetProject())
			}
			if got := poll(time.Now(), old()); got != "/w/dest " {
				t.Fatalf("a poll put it in %q", got)
			}
			if got := poll(time.Now()); got != "/w/dest " {
				t.Fatalf("a poll without it put it in %q", got)
			}
			// Dropped somewhere else meanwhile, it waits for this move.
			m.moveSession("ant", sessionGroup{Key: "other", NodeID: "local", Project: "/w/other"})
			if mv := signal.Peek(m.sessions.Moves)["ant"]; mv == nil || mv.dir != "/w/other" {
				t.Fatalf("a second move waits as %+v", mv)
			}
			m.cancelMove("ant")
			close(answer)
			want := pick(fails, "/w/from old", "/w/dest main")
			for end := time.Now().Add(5 * time.Second); ; p.Frame() {
				if s, _ := m.session("ant"); s.GetProject()+" "+s.GetBranch() == want {
					break
				}
				if time.Now().After(end) {
					s, _ := m.session("ant")
					t.Fatalf("ends up in %q on %q, want %q", s.GetProject(), s.GetBranch(), want)
				}
				time.Sleep(5 * time.Millisecond)
			}
			if got := poll(before, old()); got != want {
				t.Fatalf("a poll begun before put it in %q", got)
			}
			moved := old()
			moved.Project, moved.Branch = "/w/dest", "later"
			if got := poll(time.Now().Add(time.Second), moved); got != "/w/dest later" {
				t.Fatalf("a later poll is not taken: %q", got)
			}
		})
	}
}
