package gui

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	shared "github.com/ironpark/mako/internal/wire/workspace"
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
	if mv := m.moveOf("bee000000"); mv == nil || mv.dir != "/w/dest" {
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
			// The terminal reader can still wake the probe during cleanup.
			// Post ignores calls after Close, so leave it in place.
			m.post = p.Post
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

			to := sidebarRowAt(t, p, "cat").Add(ggui.Pt(0, -20)) // on its middle it would join cat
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
	waiting := func() bool { mv := m.moveOf("bee"); return mv != nil && mv.state == moveWaiting }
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
	// Polls that find it at rest do not have it tried before its time.
	early := m.moveOf("bee").notBefore.Add(-time.Millisecond)
	for i := range 3 {
		m.checkMoves(early.Add(time.Duration(i-3) * moveSettle))
	}
	m.checkMoves(early)
	if !waiting() || early.Before(time.Now()) {
		t.Fatal("tried again too early")
	}
	check(moveRetry)
	check(moveSettle)
	sent()
	probeUntil(t, p, "the move", func() bool { s, _ := m.session("bee"); return s.GetProject() == "/w/dest" })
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
	home.Key, home.Project, home.Sessions = "from", "/w/from", m.sessions.peekList()
	m.moveSession("bee", home)
	if waiting() {
		t.Fatal("dropped back where it is, it still waits")
	}
	m.moveSession("bee", dest)
	set(protocol.AgentIdle)
	signal.Update(m.sessions.Sessions, func(l []*protocol.SessionInfo) []*protocol.SessionInfo {
		s := proto.CloneOf(l[0])
		s.State = protocol.StateExited
		return []*protocol.SessionInfo{s}
	})
	check(time.Minute)
	check(moveSettle)
	if waiting() || len(asked) != 0 {
		t.Fatal("one that ended is started again to move")
	}
	set(protocol.AgentWorking)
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
			if got := shownIn(m, "ant"); got != "/w/dest" {
				t.Fatalf("shown in %q before the daemon answers", got)
			}
			if got := poll(time.Now()); got != "/w/from old" || shownIn(m, "ant") != "/w/dest" {
				t.Fatalf("a poll without it has it in %q, shown in %q", got, shownIn(m, "ant"))
			}
			// Dropped somewhere else meanwhile, it waits for this move.
			m.moveSession("ant", sessionGroup{Key: "other", NodeID: "local", Project: "/w/other"})
			if mv := m.moveOf("ant").ahead(); mv == nil || mv.dir != "/w/other" {
				t.Fatalf("a second move waits as %+v", mv)
			}
			m.dropMove(m.moveOf("ant").next)
			close(answer)
			want := pick(fails, "/w/from old", "/w/dest main")
			for end := time.Now().Add(5 * time.Second); ; p.Frame() {
				if s, _ := m.session("ant"); s.GetProject()+" "+s.GetBranch() == want && (m.moveOf("ant") == nil || m.moveOf("ant").state != moveSending) {
					break
				}
				if time.Now().After(end) {
					s, _ := m.session("ant")
					t.Fatalf("ends up in %q on %q, want %q", s.GetProject(), s.GetBranch(), want)
				}
				time.Sleep(5 * time.Millisecond)
			}
			if got := poll(before, old()); got != want || shownIn(m, "ant") != strings.Fields(want)[0] {
				t.Fatalf("a poll begun before put it in %q, shown in %q", got, shownIn(m, "ant"))
			}
			moved := old()
			moved.Project, moved.Branch = "/w/dest", "later"
			if got := poll(time.Now().Add(time.Second), moved); got != "/w/dest later" {
				t.Fatalf("a later poll is not taken: %q", got)
			}
		})
	}
}

// shownIn is the folder the sidebar lists session id in.
func shownIn(m *model, id string) string {
	for _, g := range m.spaceSections(newSidebarState(m), m.spacesNow().Space) {
		if s, ok := sessionIn(g.Sessions, id); ok {
			return s.GetProject()
		}
	}
	return ""
}

// moveRig is a window whose daemon answers each move with answers' next: nil
// moves the session, and another is what it is refused with.
func moveRig(t *testing.T, sessions ...*protocol.SessionInfo) (m *model, p *ggui.Probe, asked chan string, answers chan error) {
	t.Helper()
	useEnglish(t)
	asked, answers = make(chan string, 64), make(chan error, 64)
	m, _ = fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeSwitchSessionAgent {
			return false
		}
		req, _ := protocol.Body[*protocol.SwitchSessionAgent](env)
		go func() {
			asked <- req.GetProject()
			if err := <-answers; err != nil {
				e := &protocol.Error{Message: err.Error()}
				if protocol.HasCode(err, protocol.CodeBusy) {
					e.Code = protocol.CodeBusy
				}
				_ = s.Send(protocol.TypeError, env.GetId(), e)
				return
			}
			_ = s.Send(protocol.TypeSwitchSessionAgentResult, env.GetId(), &protocol.SwitchSessionAgentResult{
				Session: &protocol.SessionInfo{Id: req.GetSessionId(), NodeId: "local", Agent: req.GetAgent(), Project: req.GetProject(), State: protocol.StateRunning, Status: protocol.AgentIdle},
			})
		}()
		return true
	})
	signal.Set(m.sessions.Sessions, sessions)
	p = newShortcutsProbe(t, m)
	m.post = p.Post
	return m, p, asked, answers
}

func idleIn(id, project string) *protocol.SessionInfo {
	return &protocol.SessionInfo{Id: id, Name: id, NodeId: "local", Agent: "claude", Project: project, State: protocol.StateRunning, Status: protocol.AgentIdle}
}

var errMoveBusy = &protocol.CodedError{Code: protocol.CodeBusy, Message: "a subagent is at work"}

// A move taken back while the daemon is at it is not tried again once it is
// refused, however it was taken back, and one whose session was closed, or
// whose daemon the window left, comes to nothing.
func TestMoveTakenBackOnItsWay(t *testing.T) {
	dest := sessionGroup{Key: dirKey("local", "/w/dest"), NodeID: "local", Project: "/w/dest"}
	home := sessionGroup{Key: dirKey("local", "/w/from"), NodeID: "local", Project: "/w/from"}
	for name, back := range map[string]func(m *model){
		"menu":  func(m *model) { m.cancelMove("ant") },
		"drop":  func(m *model) { m.moveSession("ant", home) },
		"close": func(m *model) { m.kill("ant") },
		"leave": func(m *model) { m.leaveWorkspace() },
	} {
		t.Run(name, func(t *testing.T) {
			m, p, asked, answers := moveRig(t, idleIn("ant", "/w/from"))
			m.moveSession("ant", dest)
			probeUntil(t, p, "the request", func() bool { return len(asked) == 1 })
			back(m)
			if got := shownIn(m, "ant"); got == "/w/dest" {
				t.Fatal("still shown moved")
			}
			answers <- errMoveBusy
			probeUntil(t, p, "the answer", func() bool { return m.moveOf("ant") == nil })
			for i := range 4 {
				m.checkMoves(time.Now().Add(time.Duration(i+1) * time.Hour))
				p.Frame()
			}
			if m.moveOf("ant") != nil || len(asked) != 1 {
				t.Fatalf("%d moves asked for, %+v left", len(asked), m.moveOf("ant"))
			}
		})
	}
}

// Dropped back home while the daemon moves it, a session goes back once it
// has been moved.
func TestMoveDroppedBackOnItsWayReturns(t *testing.T) {
	m, p, asked, answers := moveRig(t, idleIn("ant", "/w/from"))
	m.moveSession("ant", sessionGroup{Key: dirKey("local", "/w/dest"), NodeID: "local", Project: "/w/dest"})
	m.moveSession("ant", sessionGroup{Key: dirKey("local", "/w/from"), NodeID: "local", Project: "/w/from"})
	answers <- nil
	probeUntil(t, p, "the first move", func() bool { s, _ := m.session("ant"); return s.GetProject() == "/w/dest" })
	answers <- nil
	m.checkMoves(time.Now().Add(time.Hour))
	m.checkMoves(time.Now().Add(2 * time.Hour))
	probeUntil(t, p, "the way back", func() bool { s, _ := m.session("ant"); return s.GetProject() == "/w/from" })
	if got := []string{<-asked, <-asked}; !slices.Equal(got, []string{"/w/dest", "/w/from"}) {
		t.Fatalf("asked for %q", got)
	}
}

// A move that comes to nothing leaves the spaces and tabs as they are, and
// one that goes through takes the tab to its project's, and out of the old
// one's, but leaves a session put in another space meanwhile in that.
func TestMoveKeepsPlaces(t *testing.T) {
	from, dest := dirKey("local", "/w/from"), dirKey("local", "/w/dest")
	for _, tt := range []struct {
		name      string
		answer    error
		elsewhere bool
		tabs      []string
	}{
		{"moved", nil, false, []string{layoutKey("one", projectContext(dest))}},
		{"moved, in another space", nil, true, []string{layoutKey("two", projectContext(dest))}},
		{"refused", errMoveBusy, false, []string{layoutKey("one", projectContext(from))}},
		{"failed, in another space", errors.New("no such folder"), true, []string{layoutKey("two", projectContext(from))}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sub := idleIn("sub", "/w/from")
			sub.ParentSessionId, sub.ParentNodeId = "lead", "local"
			m, p, _, answers := moveRig(t, idleIn("lead", "/w/from"), sub, idleIn("cat", "/w/dest"))
			// The subagent is kept where it would be without, which moving it
			// and back would let go of.
			signal.Set(m.Spaces, spaceList{NoAll: true, Spaces: []space{{ID: "one", Projects: []string{from, dest}, Sessions: []string{shared.SessionKey("local", "sub")}}, {ID: "two"}}})
			m.setSpace(1)
			m.selectSession("sub")
			was := signal.Peek(m.Spaces).Spaces
			m.moveSession("sub", sessionGroup{Key: dest, NodeID: "local", Project: "/w/dest"})
			if got := signal.Peek(m.Spaces).Spaces; !reflect.DeepEqual(got, was) || shownIn(m, "sub") != "/w/dest" {
				t.Fatalf("on its way the spaces are %+v, and it shows in %q", got, shownIn(m, "sub"))
			}
			if tt.elsewhere {
				s, _ := m.session("sub")
				m.moveTo("two", nil, []*protocol.SessionInfo{s})
				was = signal.Peek(m.Spaces).Spaces
			}
			answers <- tt.answer
			probeUntil(t, p, "the answer", func() bool { mv := m.moveOf("sub"); return mv == nil || mv.state != moveSending })
			if tt.answer != nil {
				if got := signal.Peek(m.Spaces).Spaces; !reflect.DeepEqual(got, was) {
					t.Fatalf("the spaces are %+v, were %+v", got, was)
				}
			}
			var tabs []string
			for _, sp := range []string{"one", "two"} {
				tabs = append(tabs, m.layoutsOfTab(sp, "sub")...)
			}
			if !slices.Equal(tabs, tt.tabs) {
				t.Fatalf("its tab is in %q, want %q", tabs, tt.tabs)
			}
			if got := m.layout.peekActiveTab(); !tt.elsewhere && got != "sub" {
				t.Fatalf("the window that showed it shows %q", got)
			}
		})
	}
}

// With the agents grouped by project, one waiting to move that is dropped on
// its own group stays there.
func TestMoveDroppedOnItsOwnGroupStays(t *testing.T) {
	bee := idleIn("bee000000", "/w/from")
	bee.Name, bee.Status = "bee", protocol.AgentWorking
	ant, cat := idleIn("ant000000", "/w/from"), idleIn("cat000000", "/w/dest")
	ant.Name, cat.Name = "ant", "cat"
	m, p, asked, _ := moveRig(t, cat, ant, bee)
	m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup = agentSortName, agentGroupFolder })
	for range 3 {
		p.Frame()
	}
	dragRow(t, p, sidebarRowAt(t, p, "bee"), sidebarRowAt(t, p, "cat").Add(ggui.Pt(0, -20)))
	if mv := m.moveOf(bee.GetId()); mv == nil || mv.dir != "/w/dest" {
		t.Fatalf("bee waits for %+v", mv)
	}
	for _, onHeading := range []bool{false, true} {
		m.moveSession(bee.GetId(), sessionGroup{Key: dirKey("local", "/w/dest"), NodeID: "local", Project: "/w/dest"})
		p.Frame()
		to := sidebarRowAt(t, p, "ant")
		if onHeading { // ant is alone in it while bee waits
			to.Y -= 30
		} else {
			to.Y += 20
		}
		dragRow(t, p, sidebarRowAt(t, p, "bee"), to)
		if mv := m.moveOf(bee.GetId()); mv != nil || len(asked) != 0 {
			t.Fatalf("dropped on its own group (heading %v) it still waits for %+v", onHeading, mv)
		}
	}
}

// Whatever the user, the polls and the daemon do in turn, there is one
// request at a time, each session has one tab, and once all is quiet no move
// is left and the sidebar shows the session where it is.
func TestMovesSettle(t *testing.T) {
	for seed := range uint64(12) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r := rand.New(rand.NewPCG(seed, 1))
			m, p, asked, answers := moveRig(t, idleIn("ant", "/w/a"))
			m.selectSession("ant")
			now, at, out := time.Now().Add(time.Hour), "/w/a", 0
			answer := func(err error) {
				dir := <-asked
				out--
				if err == nil {
					at = dir
				}
				mv := m.moveOf("ant")
				answers <- err
				probeUntil(t, p, "the answer", func() bool { return mv == nil || m.moveOf("ant") != mv || mv.state != moveSending })
			}
			sent := func() {
				if mv := m.moveOf("ant"); mv != nil && mv.state == moveSending && out == 0 {
					probeUntil(t, p, "the request", func() bool { return len(asked) > 0 })
					out++
				}
			}
			poll := func() {
				s, _ := m.session("ant")
				s = proto.CloneOf(s)
				s.Project = at
				signal.Set(m.sessions.Sessions, m.keepMoving([]*protocol.SessionInfo{s}, time.Now()))
				now = now.Add(2 * time.Minute)
				m.checkMoves(now)
			}
			for range 40 {
				switch r.IntN(6) {
				case 0, 1:
					dir := []string{"/w/a", "/w/b", "/w/c"}[r.IntN(3)]
					m.moveSession("ant", sessionGroup{Key: dirKey("local", dir), NodeID: "local", Project: dir})
				case 2:
					m.editSession("ant", func(s *protocol.SessionInfo) {
						s.Status = pick(r.IntN(2) == 0, protocol.AgentIdle, protocol.AgentWorking)
					})
				case 3:
					m.cancelMove("ant")
				case 4:
					poll()
				case 5:
					if out > 0 {
						answer([]error{nil, errMoveBusy, errors.New("failed")}[r.IntN(3)])
					}
				}
				p.Frame()
				sent()
				if len(asked) > 1 {
					t.Fatal("two requests at once")
				}
			}
			for range 8 {
				m.editSession("ant", func(s *protocol.SessionInfo) { s.Status = protocol.AgentIdle })
				poll()
				if sent(); out > 0 {
					answer(nil)
				}
			}
			s, _ := m.session("ant")
			if mv := m.moveOf("ant"); mv != nil || s.GetProject() != at || shownIn(m, "ant") != at {
				t.Fatalf("it is in %q, listed in %q and shown in %q, with %+v left", at, s.GetProject(), shownIn(m, "ant"), mv)
			}
			tabs := 0
			for key := range m.ws.layouts {
				if m.peekLayoutForKey(key).groupOf("ant") != nil {
					tabs++
				}
			}
			if m.layout.peekTree().groupOf("ant") != nil {
				tabs++
			}
			if tabs != 1 {
				t.Fatalf("%d tabs of it", tabs)
			}
		})
	}
}

// Redirected moves preserve an explicit user space change made before either
// reply, replacement moves inherit the prior move's settled timestamp against
// stale polls, and detached panes keep their tab when a session changes folder.
func TestMoveEdgeCases(t *testing.T) {
	t.Run("redirect keeps later user space change", func(t *testing.T) {
		m, p, asked, answers := moveRig(t, idleIn("ant", "/w/a"))
		dirA, dirB, dirC := dirKey("local", "/w/a"), dirKey("local", "/w/b"), dirKey("local", "/w/c")
		signal.Set(m.Spaces, spaceList{
			NoAll: true,
			Spaces: []space{
				{ID: "one", Projects: []string{dirA, dirB, dirC}},
				{ID: "two"},
			},
		})
		m.setSpace(1)
		m.moveSession("ant", sessionGroup{Key: dirB, NodeID: "local", Project: "/w/b"})
		probeUntil(t, p, "first move sent", func() bool { return len(asked) == 1 })
		<-asked
		// Redirect to C, then explicitly move the session to space two before either reply.
		m.moveSession("ant", sessionGroup{Key: dirC, NodeID: "local", Project: "/w/c"})
		s, _ := m.session("ant")
		m.moveTo("two", nil, []*protocol.SessionInfo{s})

		answers <- nil
		probeUntil(t, p, "second move sent", func() bool { return len(asked) == 1 })
		if got := <-asked; got != "/w/c" {
			t.Fatalf("second move dir = %q, want /w/c", got)
		}
		answers <- nil
		probeUntil(t, p, "second move landed", func() bool {
			s, _ := m.session("ant")
			return s.GetProject() == "/w/c" && m.moveOf("ant").state == moveSettled
		})
		s, _ = m.session("ant")
		if got := m.spaceOfSession(s); got != "two" {
			t.Fatalf("session ended in space %q, want two", got)
		}
	})

	t.Run("replacement move keeps moved timestamp against stale poll", func(t *testing.T) {
		m, p, asked, answers := moveRig(t, idleIn("ant", "/w/a"))
		pollStart := time.Now()
		m.moveSession("ant", sessionGroup{Key: dirKey("local", "/w/b"), NodeID: "local", Project: "/w/b"})
		probeUntil(t, p, "first move sent", func() bool { return len(asked) == 1 })
		<-asked
		answers <- nil
		probeUntil(t, p, "first move landed", func() bool {
			s, _ := m.session("ant")
			return s.GetProject() == "/w/b" && m.moveOf("ant").state == moveSettled
		})
		// Session becomes busy and user queues move to C; a stale poll begun before B landed arrives without ant.
		m.editSession("ant", func(s *protocol.SessionInfo) { s.Status = protocol.AgentWorking })
		m.moveSession("ant", sessionGroup{Key: dirKey("local", "/w/c"), NodeID: "local", Project: "/w/c"})
		kept := m.keepMoving(nil, pollStart)
		if len(kept) != 1 || kept[0].GetId() != "ant" || kept[0].GetProject() != "/w/b" {
			t.Fatalf("stale poll dropped or reverted ant: %+v", kept)
		}
	})

	t.Run("detached pane keeps tab across project move", func(t *testing.T) {
		m, p, asked, answers := moveRig(t, idleIn("ant", "/w/a"), idleIn("bee", "/w/a"))
		keyA := layoutKey(allSpaceID, projectContext(dirKey("local", "/w/a")))
		m.showLayout(keyA)
		m.showTab("bee")
		m.editLayoutForKey(keyA, func(root *layoutNode) int {
			root.split("ant", root.groups()[0].ID, dropRight)
			return 0
		})
		g := m.layout.peekTree().groupOf("ant")
		if g == nil || g.ID == m.layout.peekTree().groupOf("bee").ID {
			t.Fatalf("missing separate detached group for ant: %+v", g)
		}
		ref := paneRef{Key: keyA, GroupID: g.ID}
		signal.Set(m.layout.DetachedPanes, map[paneRef]bool{ref: true})

		m.moveSession("ant", sessionGroup{Key: dirKey("local", "/w/b"), NodeID: "local", Project: "/w/b"})
		probeUntil(t, p, "move sent", func() bool { return len(asked) == 1 })
		<-asked
		answers <- nil
		probeUntil(t, p, "move landed", func() bool {
			s, _ := m.session("ant")
			return s.GetProject() == "/w/b"
		})
		if got := m.peekLayoutForKey(keyA).group(ref.GroupID); got == nil || got.Active != "ant" {
			t.Fatalf("detached pane lost ant after project move: %+v", got)
		}
	})
}

// A session at work is listed where it goes as soon as it is dropped there,
// and stays listed there while the daemon refuses it, but its folder and tabs
// are the old ones until it has moved.
func TestMoveAtWorkShowsAtOnce(t *testing.T) {
	from, dest := dirKey("local", "/w/from"), dirKey("local", "/w/dest")
	bee := idleIn("bee", "/w/from")
	bee.Status = protocol.AgentWorking
	m, p, asked, answers := moveRig(t, bee, idleIn("ant", "/w/from"), idleIn("cat", "/w/dest"))
	signal.Set(m.Spaces, spaceList{NoAll: true, Spaces: []space{{ID: "one", Projects: []string{from}}, {ID: "two", Projects: []string{dest}}}})
	m.setSpace(1)
	m.selectSession("bee")
	was := signal.Peek(m.Spaces).Spaces
	in := func(space int) string {
		for _, g := range m.spaceSections(newSidebarState(m), space) {
			if s, ok := sessionIn(g.Sessions, "bee"); ok {
				return s.GetProject()
			}
		}
		return ""
	}
	m.setSpace(2)
	m.moveSession("bee", sessionGroup{Key: dest, NodeID: "local", Project: "/w/dest"})
	check := func(when string) {
		t.Helper()
		if in(1) != "" || in(2) != "/w/dest" {
			t.Fatalf("%s it is listed in %q and %q", when, in(1), in(2))
		}
		if s, _ := m.session("bee"); s.GetProject() != "/w/from" || !reflect.DeepEqual(signal.Peek(m.Spaces).Spaces, was) {
			t.Fatalf("%s it is in %q already, with spaces %+v", when, s.GetProject(), signal.Peek(m.Spaces).Spaces)
		}
		if mv := m.moveOf("bee").ahead(); mv == nil || mv.dir != "/w/dest" {
			t.Fatalf("%s it is not marked as waiting: %+v", when, mv)
		}
	}
	check("at work")
	if len(asked) != 0 {
		t.Fatal("moved while at work")
	}

	// Its tab opens with its new project picked, which stays picked.
	m.setScope(scopeKey{Section: dest})
	m.selectSession("bee")
	if got := m.scopeIn(2); got.Section != dest {
		t.Fatalf("picked, the sidebar goes to %+v", got)
	}

	now := time.Now().Add(time.Hour)
	m.editSession("bee", func(s *protocol.SessionInfo) { s.Status = protocol.AgentIdle })
	m.checkMoves(now)
	m.checkMoves(now.Add(moveSettle))
	probeUntil(t, p, "the request", func() bool { return len(asked) == 1 })
	answers <- errMoveBusy
	probeUntil(t, p, "the refusal", func() bool { return m.moveOf("bee").state == moveWaiting })
	check("refused")

	// Dropped on where it is listed, it still goes there; dropped back, not.
	shown := sessionGroup{Key: dest, NodeID: "local", Project: "/w/dest", Sessions: []*protocol.SessionInfo{bee}}
	m.moveSession("bee", shown)
	check("dropped on its new group")
	m.setSpace(1)
	m.moveSession("bee", sessionGroup{Key: from, NodeID: "local", Project: "/w/from"})
	if m.moveOf("bee") != nil || in(1) != "/w/from" || in(2) != "" || !reflect.DeepEqual(signal.Peek(m.Spaces).Spaces, was) {
		t.Fatalf("dropped back it is listed in %q and %q, with %+v left", in(1), in(2), m.moveOf("bee"))
	}
}

// Picking the project a session waits to leave does not bring up that session,
// which would take the sidebar to where it goes.
func TestScopeLeavesOutSessionsMovingAway(t *testing.T) {
	from, dest := dirKey("local", "/w/from"), dirKey("local", "/w/dest")
	bee := idleIn("bee", "/w/from")
	bee.Status = protocol.AgentWorking
	m, _, _, _ := moveRig(t, bee, idleIn("ant", "/w/from"), idleIn("cat", "/w/dest"))
	m.moveSession("bee", sessionGroup{Key: dest, NodeID: "local", Project: "/w/dest"})
	for _, tt := range []struct{ section, tab string }{{from, "ant"}, {dest, "cat"}} {
		m.setScope(scopeKey{Section: tt.section})
		if got := m.layout.peekActiveTab(); got != tt.tab || m.scopeIn(m.spacesNow().Space).Section != tt.section {
			t.Fatalf("picking %s shows %q with %+v picked", tt.section, got, m.scopeIn(m.spacesNow().Space))
		}
	}
}

// Move now stops the turn a session is on, moves it once that has ended, and
// has it carry on there. It is not offered where stopping the turn would not
// be enough, and one on a turn of its own again was not stopped for the move.
func TestMoveNow(t *testing.T) {
	useEnglish(t)
	dest := sessionGroup{Key: dirKey("local", "/w/dest"), NodeID: "local", Project: "/w/dest"}
	for _, tt := range []struct {
		name          string
		again, refuse bool
		note          bool
	}{
		{name: "carries on", note: true},
		{name: "refused at first", refuse: true, note: true},
		{name: "asked something else since", again: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stops := make(chan *protocol.Send, 4)
			asked := make(chan *protocol.SwitchSessionAgent, 4)
			refuse := tt.refuse
			m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
				switch env.Type() {
				case protocol.TypeSend:
					req, _ := protocol.Body[*protocol.Send](env)
					stops <- req
					return s.Send(protocol.TypeSessionInfo, env.GetId(), idleIn(req.GetSessionId(), "/w/from")) == nil
				case protocol.TypeSwitchSessionAgent:
					req, _ := protocol.Body[*protocol.SwitchSessionAgent](env)
					defer func() { asked <- req }()
					if refuse {
						refuse = false
						return s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "busy", Code: protocol.CodeBusy}) == nil
					}
					return s.Send(protocol.TypeSwitchSessionAgentResult, env.GetId(), &protocol.SwitchSessionAgentResult{
						Session: idleIn(req.GetSessionId(), req.GetProject()),
					}) == nil
				}
				return false
			})
			bee, sub := idleIn("bee", "/w/from"), idleIn("sub", "/w/from")
			bee.Status, sub.Status = protocol.AgentWorking, protocol.AgentWorking
			bee.Turn = 1
			sub.ParentSessionId = "bee"
			signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{bee, sub})
			signal.Set(m.sessions.Logged, map[string]bool{"bee": true})
			p := newShortcutsProbe(t, m)
			m.post = p.Post
			t.Cleanup(func() { m.post = nil })
			probeUntil(t, p, "the daemon", m.link.isLinked)
			status := func(id string, st protocol.AgentStatus) {
				m.editSession(id, func(s *protocol.SessionInfo) { s.Status, s.StatusAt = st, protocol.Time(time.Now()) })
			}

			if m.canMoveNow("bee") {
				t.Fatal("offered without a move")
			}
			m.moveSession("bee", dest)
			if m.canMoveNow("bee") {
				t.Fatal("offered though an agent it started is at work too")
			}
			m.moveNow(m.moveOf("bee"))
			status("sub", protocol.AgentIdle)
			status("bee", protocol.AgentWaiting)
			if m.canMoveNow("bee") {
				t.Fatal("offered though it waits for the user")
			}
			status("bee", protocol.AgentWorking)
			if !m.canMoveNow("bee") || len(stops) != 0 {
				t.Fatalf("offered %v, stopped %d times", m.canMoveNow("bee"), len(stops))
			}
			m.moveSession("bee", dest) // again, for its notice
			p.Frame()
			button, ok := p.FindRole(ggui.RoleButton, "Move now")
			if !ok {
				t.Fatalf("no button:\n%s", p.Semantics().String())
			}
			p.Click(button.Rect.Origin.Add(ggui.Pt(button.Rect.Size.W/2, button.Rect.Size.H/2)))
			probeUntil(t, p, "the turn stopped", func() bool { return len(stops) == 1 })
			if req := <-stops; req.GetSessionId() != "bee" || len(req.GetKeys()) == 0 {
				t.Fatalf("sent %+v", req)
			}

			now := time.Now().Add(time.Hour)
			check := func() { now = now.Add(2 * time.Minute); m.checkMoves(now); p.Frame() }
			check()
			if len(asked) != 0 {
				t.Fatal("moved before the turn ended")
			}
			status("bee", protocol.AgentIdle)
			check()
			if tt.again {
				status("bee", protocol.AgentWorking)
				check()
				status("bee", protocol.AgentIdle)
				check()
			}
			check()
			probeUntil(t, p, "the request", func() bool { return len(asked) == 1 })
			if tt.refuse {
				probeUntil(t, p, "the refusal", func() bool { return m.moveOf("bee").state == moveWaiting })
				<-asked
				check()
				check()
				probeUntil(t, p, "the second request", func() bool { return len(asked) == 1 })
			}
			req := <-asked
			if want := pick(tt.note, carryOnNote("/w/from", "/w/dest"), ""); req.GetProject() != "/w/dest" || req.GetNote() != want {
				t.Fatalf("asked for %q with note %q, want %q", req.GetProject(), req.GetNote(), want)
			}
		})
	}
}

// Clicked as the agent finishes, Move now stops nothing. Once a turn was
// stopped, a move that is taken back is not made, and one that fails says that
// the agent was stopped, as it does not go on by itself.
func TestMoveNowComesToNothing(t *testing.T) {
	dest := sessionGroup{Key: dirKey("local", "/w/dest"), NodeID: "local", Project: "/w/dest"}
	start := func(t *testing.T) (m *model, p *ggui.Probe, asked chan string, answers chan error, status func(protocol.AgentStatus), check func()) {
		bee := idleIn("bee", "/w/from")
		bee.Status, bee.Turn = protocol.AgentWorking, 1
		m, p, asked, answers = moveRig(t, bee)
		status = func(st protocol.AgentStatus) {
			m.editSession("bee", func(s *protocol.SessionInfo) { s.Status, s.StatusAt = st, protocol.Time(time.Now()) })
		}
		now := time.Now().Add(time.Hour)
		check = func() { now = now.Add(2 * time.Minute); m.checkMoves(now); p.Frame() }
		m.moveSession("bee", dest)
		return
	}
	t.Run("finished by itself", func(t *testing.T) {
		m, p, asked, answers, status, check := start(t)
		status(protocol.AgentIdle)
		m.moveNow(m.moveOf("bee"))
		if mv := m.moveOf("bee"); mv.stopping {
			t.Fatal("stopped an agent that was done")
		}
		check()
		check()
		answers <- nil
		probeUntil(t, p, "the move", func() bool { s, _ := m.session("bee"); return s.GetProject() == "/w/dest" })
		if len(asked) != 1 {
			t.Fatalf("%d requests", len(asked))
		}
	})
	t.Run("taken back", func(t *testing.T) {
		m, _, asked, _, status, check := start(t)
		m.moveOf("bee").stopping = true
		status(protocol.AgentIdle)
		check()
		m.cancelMove("bee")
		check()
		check()
		if m.moveOf("bee") != nil || len(asked) != 0 || shownIn(m, "bee") != "/w/from" {
			t.Fatalf("%d requests, listed in %q", len(asked), shownIn(m, "bee"))
		}
	})
	t.Run("fails", func(t *testing.T) {
		m, p, _, answers, status, check := start(t)
		m.moveOf("bee").stopping = true
		status(protocol.AgentIdle)
		check()
		check()
		answers <- errors.New("no such folder")
		probeUntil(t, p, "the failure", func() bool { return m.moveOf("bee") == nil })
		p.Frame()
		if got := p.Semantics().String(); !strings.Contains(got, "Its turn was stopped") || shownIn(m, "bee") != "/w/from" {
			t.Fatalf("listed in %q, saying:\n%s", shownIn(m, "bee"), got)
		}
	})
}
