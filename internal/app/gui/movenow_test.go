package gui

import (
	"bytes"
	"errors"
	"log"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	shared "github.com/ironpark/mako/internal/wire/workspace"
)

// stopRig is a window whose daemon answers each stop of a turn with stopped's
// next, and each move with answers' next: nil for done.
type stopRig struct {
	m       *model
	p       *ggui.Probe
	stops   chan string
	sent    chan *protocol.Send
	stopped chan error
	late    chan chan error // what the next stop is answered with instead
	asked   chan *protocol.SwitchSessionAgent
	answers chan error
	now     time.Time
}

// errHangUp has the daemon hang up in place of an answer.
var errHangUp = errors.New("hangs up")

func newStopRig(t *testing.T, sessions ...*protocol.SessionInfo) *stopRig {
	t.Helper()
	useEnglish(t)
	r := &stopRig{stops: make(chan string, 16), sent: make(chan *protocol.Send, 16), stopped: make(chan error, 16), late: make(chan chan error, 1), asked: make(chan *protocol.SwitchSessionAgent, 16), answers: make(chan error, 16), now: time.Now().Add(time.Hour)}
	reply := func(s *transport.Stream, id string, err error, ok func()) {
		if err == nil {
			ok()
			return
		}
		if err == errHangUp {
			_ = s.Close()
			return
		}
		e := &protocol.Error{Message: err.Error()}
		for _, code := range []string{protocol.CodeBusy, protocol.CodeConflict, protocol.CodeDeliveryUncertain} {
			if protocol.HasCode(err, code) {
				e.Code = code
			}
		}
		_ = s.Send(protocol.TypeError, id, e)
	}
	r.m, _ = fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		switch env.Type() {
		case protocol.TypeSend, protocol.TypeOMPAction:
			go func() {
				if req, err := protocol.Body[*protocol.Send](env); err == nil {
					r.sent <- req
				}
				stopped := r.stopped
				select {
				case stopped = <-r.late:
				default:
				}
				r.stops <- string(env.Type())
				reply(s, env.GetId(), <-stopped, func() { _ = s.Send(protocol.TypeSessionInfo, env.GetId(), idleIn("bee", "/w/from")) })
			}()
		case protocol.TypeSwitchSessionAgent:
			req, _ := protocol.Body[*protocol.SwitchSessionAgent](env)
			go func() {
				r.asked <- req
				reply(s, env.GetId(), <-r.answers, func() {
					_ = s.Send(protocol.TypeSwitchSessionAgentResult, env.GetId(), &protocol.SwitchSessionAgentResult{Session: idleIn(req.GetSessionId(), req.GetProject())})
				})
			}()
		default:
			return false
		}
		return true
	})
	signal.Set(r.m.sessions.Sessions, sessions)
	signal.Set(r.m.sessions.Logged, loggedAll(sessions))
	r.p = newShortcutsProbe(t, r.m)
	r.m.post = r.p.Post
	t.Cleanup(func() { r.m.post = nil })
	probeUntil(t, r.p, "the daemon", r.m.link.isLinked)
	return r
}

// loggedAll has the conversations of sessions written down.
func loggedAll(sessions []*protocol.SessionInfo) map[string]bool {
	logged := map[string]bool{}
	for _, s := range sessions {
		logged[s.GetId()] = true
	}
	return logged
}

func (r *stopRig) status(st protocol.AgentStatus) {
	r.m.editSession("bee", func(s *protocol.SessionInfo) {
		s.Status, s.StatusAt, s.Turn = st, protocol.Time(time.Now()), 0
		if protocol.AtWork(st) {
			s.Turn = 1
		}
	})
}

func (r *stopRig) check() { r.now = r.now.Add(2 * time.Minute); r.m.checkMoves(r.now); r.p.Frame() }

func (r *stopRig) settle() {
	for range 40 {
		r.p.Frame()
		time.Sleep(5 * time.Millisecond)
	}
}

func (r *stopRig) request(t *testing.T) *protocol.SwitchSessionAgent {
	t.Helper()
	probeUntil(t, r.p, "a request", func() bool { return len(r.asked) > 0 })
	return <-r.asked
}

func folder(path string) sessionGroup {
	return sessionGroup{Key: dirKey("local", path), NodeID: "local", Project: path}
}

func workingBee() *protocol.SessionInfo {
	bee := idleIn("bee", "/w/from")
	bee.Status, bee.Turn = protocol.AgentWorking, 1
	return bee
}

// A menu left open offers Move now for the move it was opened on: once that is
// gone, or another has taken its place, it stops nothing.
func TestMoveNowInAnOpenMenu(t *testing.T) {
	for name, since := range map[string]func(m *model){
		"cancelled": func(m *model) { m.cancelMove("bee") },
		"replaced":  func(m *model) { m.moveSession("bee", folder("/w/other")) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newStopRig(t, workingBee())
			r.stopped <- nil
			r.m.moveSession("bee", folder("/w/dest"))
			menu := ggui.ProbeBuilder(func() ggui.Widget { return sessionMenu(r.m, widget.Text("bee"), "bee", "bee", false) }, ggui.Sz(500, 600))
			defer menu.Close()
			menu.Frame()
			menu.ClickButton(ggui.Pt(10, 10), ggui.MouseButtonRight)
			for range 3 {
				menu.Frame()
			}
			item, ok := menu.Semantics().Find(ggui.RoleMenuItem, "Move now")
			if !ok {
				t.Fatalf("no Move now:\n%s", menu.Semantics())
			}
			since(r.m)
			menu.Click(item.Rect.Center())
			menu.Frame()
			r.settle()
			if len(r.stops) != 0 {
				t.Fatal("stopped the turn")
			}
		})
	}
}

// An agent whose turn Move now did not stop is not told that it did.
func TestMoveNowThatDidNotStop(t *testing.T) {
	for _, tt := range []struct {
		name         string
		redrop, ends bool
		omp          bool
	}{
		{name: "dropped elsewhere meanwhile", redrop: true},
		{name: "done by itself meanwhile", ends: true},
		{name: "OMP", omp: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bee := workingBee()
			if tt.omp {
				bee.Agent, bee.Caps = "omp", protocol.CapOMPRPC
			}
			r := newStopRig(t, bee)
			if tt.omp {
				r.m.sessions.setConnected(&protocol.Node{Id: "local", Source: "self", Revision: protocol.Revision})
				if !r.m.ompRPCControls("bee") {
					t.Fatal("not controlled over RPC")
				}
			}
			r.m.moveSession("bee", folder("/w/dest"))
			r.m.moveNow(r.m.moveOf("bee"))
			probeUntil(t, r.p, "the stop", func() bool { return len(r.stops) == 1 })
			if tt.redrop {
				r.m.moveSession("bee", folder("/w/other"))
			}
			if tt.ends {
				r.status(protocol.AgentIdle)
				r.check()
			}
			r.stopped <- errors.New("not connected")
			r.settle()
			r.status(protocol.AgentIdle)
			r.check()
			r.check()
			if req := r.request(t); req.GetNote() != "" {
				t.Fatalf("never stopped, it is told %q", req.GetNote())
			}
		})
	}
}

// Dropped elsewhere while the daemon moves it, a stopped agent is told to carry
// on by its next move, whatever came of the first: moved again at once, it may
// not have been told yet.
func TestCarryOnNoteOutlivesARedirect(t *testing.T) {
	for name, answer := range map[string]error{"busy": errMoveBusy, "failed": errors.New("no such folder"), "moved": nil} {
		t.Run(name, func(t *testing.T) {
			r := newStopRig(t, workingBee())
			r.m.moveSession("bee", folder("/w/dest"))
			r.stopped <- nil
			r.m.moveNow(r.m.moveOf("bee"))
			r.status(protocol.AgentIdle)
			r.check()
			r.check()
			if r.request(t).GetNote() == "" {
				t.Fatal("no note at first")
			}
			r.m.moveSession("bee", folder("/w/other"))
			r.answers <- answer
			probeUntil(t, r.p, "the answer", func() bool { return r.m.moveOf("bee").dir == "/w/other" })
			r.check()
			r.check()
			if req := r.request(t); req.GetProject() != "/w/other" || req.GetNote() == "" {
				t.Fatalf("moved to %q with note %q", req.GetProject(), req.GetNote())
			}
		})
	}
}

// One that has begun a turn since it moved was told, and is not told again.
func TestCarryOnNoteIsSentOnce(t *testing.T) {
	for name, polled := range map[string]bool{"on that turn still": false, "done with it": true} {
		t.Run(name, func(t *testing.T) {
			r := newStopRig(t, workingBee())
			r.m.moveSession("bee", folder("/w/dest"))
			r.stopped <- nil
			r.m.moveNow(r.m.moveOf("bee"))
			r.status(protocol.AgentIdle)
			r.check()
			r.check()
			if r.request(t).GetNote() == "" {
				t.Fatal("no note at first")
			}
			r.answers <- nil
			probeUntil(t, r.p, "the move", func() bool { mv := r.m.moveOf("bee"); return mv != nil && mv.state == moveSettled })
			r.status(protocol.AgentWorking)
			if polled {
				r.check()
				r.status(protocol.AgentIdle)
			}
			r.m.moveSession("bee", folder("/w/other"))
			r.status(protocol.AgentIdle)
			if !polled {
				r.check()
				r.check()
			}
			if req := r.request(t); req.GetProject() != "/w/other" || req.GetNote() != "" {
				t.Fatalf("moved to %q with note %q", req.GetProject(), req.GetNote())
			}
		})
	}
}

// Move now is not offered while it stops the turn: a second stop could reach
// the agent when it is back at its prompt, and mean something else there.
func TestMoveNowStopsOnce(t *testing.T) {
	r := newStopRig(t, workingBee())
	r.m.moveSession("bee", folder("/w/dest"))
	r.stopped <- errors.New("not connected")
	r.stopped <- nil
	r.m.moveNow(r.m.moveOf("bee"))
	offered := r.m.canMoveNow("bee")
	r.m.moveNow(r.m.moveOf("bee"))
	r.settle()
	if len(r.stops) != 1 || offered {
		t.Fatalf("stopped %d times, offered again %v", len(r.stops), offered)
	}
	if !r.m.canMoveNow("bee") {
		t.Fatal("not offered again though the stop failed")
	}
}

// Move now moves the session as soon as its turn is over, though the daemon has
// refused the move before: the agent stands still until then.
func TestMoveNowDoesNotWaitOutARefusal(t *testing.T) {
	r := newStopRig(t, idleIn("bee", "/w/from"))
	r.m.moveSession("bee", folder("/w/dest"))
	r.request(t)
	r.answers <- errMoveBusy
	probeUntil(t, r.p, "the refusal", func() bool { return r.m.moveOf("bee").refusals == 1 })
	r.status(protocol.AgentWorking)
	r.stopped <- nil
	r.m.moveNow(r.m.moveOf("bee"))
	r.status(protocol.AgentIdle)
	now := time.Now()
	r.m.checkMoves(now)
	r.m.checkMoves(now.Add(moveSettle))
	if mv := r.m.moveOf("bee"); mv.state != moveSending {
		t.Fatalf("waits until %v more", mv.notBefore.Sub(now))
	}
	if r.request(t).GetNote() == "" {
		t.Fatal("no note")
	}
	r.answers <- nil
}

// A session set to be sandboxed while it waits cannot move any more, so its
// turn is not stopped for that.
func TestMoveNowIsNotOfferedOnceItCannotMove(t *testing.T) {
	r := newStopRig(t, workingBee())
	r.m.moveSession("bee", folder("/w/dest"))
	if !r.m.canMoveNow("bee") {
		t.Fatal("not offered at first")
	}
	if r.m.cfg == nil {
		r.m.cfg = &config.Config{}
	}
	r.m.cfg.Agents = map[string]agentspec.Agent{"claude": {Sandbox: agentspec.SandboxWorkspace}}
	if s, _ := r.m.session("bee"); r.m.cannotMove(s) == "" {
		t.Fatal("it can move still")
	}
	if r.m.canMoveNow("bee") {
		t.Fatal("offers to stop its turn")
	}
}

// A session waiting to move starts again on the host it is dropped on, though
// its folder has the same path there.
func TestDroppedOnTheSamePathOfAnotherHost(t *testing.T) {
	for _, waiting := range []bool{false, true} {
		m, opened := fakeDaemonModel(t, nil)
		signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "local", Source: "self"}, {Id: "far", Name: "far"}})
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{workingBee()})
		p := newShortcutsProbe(t, m)
		m.post = p.Post
		probeUntil(t, p, "the daemon", m.link.isLinked)
		if waiting {
			m.moveSession("bee", folder("/w/dest"))
		}
		m.moveSession("bee", sessionGroup{Key: dirKey("far", "/w/from"), NodeID: "far", Project: "/w/from"})
		for end := time.Now().Add(3 * time.Second); len(opened) == 0 && time.Now().Before(end); p.Frame() {
			time.Sleep(5 * time.Millisecond)
		}
		m.post = nil
		if len(opened) == 0 {
			t.Errorf("waiting %v: nothing started on the other host", waiting)
		}
	}
}

// Either project of a move put in another space meanwhile, the session is
// listed with its new one, and stays with it once it has moved.
func TestAMoveFollowsItsProjectsSpace(t *testing.T) {
	from, dest := dirKey("local", "/w/from"), dirKey("local", "/w/dest")
	for _, moved := range []string{from, dest} {
		t.Run(moved, func(t *testing.T) {
			m, p, _, answers := moveRig(t, workingBee(), idleIn("ant", "/w/from"), idleIn("cat", "/w/dest"))
			signal.Set(m.Spaces, spaceList{NoAll: true, Spaces: []space{{ID: "one", Projects: []string{from, dest}}, {ID: "two"}}})
			m.setSpace(1)
			m.moveSession("bee", folder("/w/dest"))
			in := func(id string) int {
				for i := 1; i <= 2; i++ {
					for _, g := range m.spaceSections(newSidebarState(m), i) {
						if _, ok := sessionIn(g.Sessions, id); ok {
							return i
						}
					}
				}
				return 0
			}
			for _, g := range m.spaceSections(newSidebarState(m), 1) {
				if g.Key == moved {
					m.moveGroupsTo(1, "it", g)
				}
			}
			if in("bee") != in("cat") {
				t.Errorf("waiting, it is in space %d, its new project in %d", in("bee"), in("cat"))
			}
			m.editSession("bee", func(s *protocol.SessionInfo) { s.Status = protocol.AgentIdle })
			now := time.Now().Add(time.Hour)
			m.checkMoves(now)
			m.checkMoves(now.Add(moveSettle))
			answers <- nil
			probeUntil(t, p, "the move", func() bool { s, _ := m.session("bee"); return s.GetProject() == "/w/dest" })
			if in("bee") != in("cat") {
				t.Errorf("moved, it is in space %d, its project in %d", in("bee"), in("cat"))
			}
		})
	}
}

// menuOf is what a context menu of entries reads as, opened.
func menuOf(t *testing.T, entries func() []ui.MenuEntry) string {
	t.Helper()
	p := ggui.ProbeBuilder(func() ggui.Widget { return ui.ContextMenuFunc(widget.Text("it"), entries) }, ggui.Sz(500, 600))
	defer p.Close()
	p.Frame()
	p.ClickButton(ggui.Pt(10, 10), ggui.MouseButtonRight)
	for range 3 {
		p.Frame()
	}
	return p.Semantics().String()
}

// What takes a project or an owner off the sidebar, or ends its sessions, goes
// by where they work, not by where they are listed while they wait to move.
func TestRemovalGoesByWhereSessionsWork(t *testing.T) {
	from, dest := dirKey("local", "/w/from"), dirKey("local", "/w/dest")
	const remove, end = "Remove from sidebar", "End all sessions…"
	r := newStopRig(t, workingBee())
	signal.Update(r.m.Prefs, func(p prefs) prefs {
		p.Projects = []keptProject{{fileRoot: fileRoot{Node: "local", Path: "/w/from"}}, {fileRoot: fileRoot{Node: "local", Path: "/w/dest"}}}
		return p
	})
	menus := func(key string) (project, owner string) {
		t.Helper()
		for _, g := range r.m.spaceSections(newSidebarState(r.m), 0) {
			if g.Key == key {
				return menuOf(t, func() []ui.MenuEntry { return projectMenu(r.m, g, "it") }),
					menuOf(t, func() []ui.MenuEntry { return ownerMenu(r.m, ownerSection{Groups: []sessionGroup{g}}, "it") })
			}
		}
		t.Fatalf("no section %s", key)
		return "", ""
	}
	if project, owner := menus(dest); !strings.Contains(project, remove) || !strings.Contains(owner, remove) {
		t.Fatalf("an empty project cannot be removed:\n%s\n%s", project, owner)
	}
	r.m.moveSession("bee", folder("/w/dest"))
	for _, key := range []string{from, dest} {
		project, owner := menus(key)
		if strings.Contains(project, remove) || strings.Contains(owner, remove) {
			t.Errorf("%s can be removed while bee waits to move:\n%s\n%s", key, project, owner)
		}
		if strings.Contains(owner, end) {
			t.Errorf("%s offers to end bee:\n%s", key, owner)
		}
	}
	r.m.cancelMove("bee")
	if _, owner := menus(from); !strings.Contains(owner, remove) || !strings.Contains(owner, end) {
		t.Errorf("staying, bee cannot be ended with its owner:\n%s", owner)
	}
}

// What a space lists of a project, put in another space, has a session waiting
// to move to the project go there too, but leaves it where it is until then.
func TestMovingAProjectLeavesASessionYetToCome(t *testing.T) {
	from, dest := dirKey("local", "/w/from"), dirKey("local", "/w/dest")
	for name, shown := range map[string]int{"with its project": 2, "kept apart from it": 3} {
		t.Run(name, func(t *testing.T) {
			r := newStopRig(t, workingBee(), idleIn("cat", "/w/dest"))
			m := r.m
			signal.Set(m.Spaces, spaceList{NoAll: true, Spaces: []space{
				{ID: "one", Projects: []string{from}}, {ID: "two", Projects: []string{dest}},
				{ID: "three", Sessions: []string{shared.SessionKey("local", "bee")}}, {ID: "four"},
			}})
			listed := func() int {
				for i := 1; i <= 4; i++ {
					for _, g := range m.spaceSections(newSidebarState(m), i) {
						if _, ok := sessionIn(g.Sessions, "bee"); ok {
							return i
						}
					}
				}
				return 0
			}
			bee, _ := m.session("bee")
			m.setSpace(shown)
			m.moveSession("bee", folder("/w/dest"))
			if listed() != shown {
				t.Fatalf("waiting, it is listed in space %d, want %d", listed(), shown)
			}
			before := signal.Peek(m.Spaces).Spaces
			for _, g := range m.spaceSections(newSidebarState(m), shown) {
				if g.Key == dest {
					m.moveGroupsTo(3, "it", g)
				}
			}
			if at := m.spaceOfSession(bee); listed() != 4 || at != "three" {
				t.Errorf("listed in space %d, want 4, and put in %s already", listed(), at)
			}
			if kept := signal.Peek(m.Spaces).Spaces[2].Sessions; !slices.Equal(kept, before[2].Sessions) {
				t.Errorf("space three keeps %q", kept)
			}
			m.cancelMove("bee")
			if listed() != 3 {
				t.Errorf("staying, it is listed in space %d, want 3", listed())
			}
		})
	}
}

// Undoing that has the session go where it was to go before.
func TestUndoneMoveOfAProjectTakesASessionYetToComeBack(t *testing.T) {
	r := newStopRig(t, workingBee(), idleIn("cat", "/w/dest"))
	m := r.m
	signal.Set(m.Spaces, spaceList{NoAll: true, Spaces: []space{{ID: "one", Projects: []string{dirKey("local", "/w/from"), dirKey("local", "/w/dest")}}, {ID: "two"}, {ID: "three"}}})
	m.setSpace(2)
	m.moveSession("bee", folder("/w/dest"))
	bee, _ := m.session("bee")
	m.moveGroupsTo(2, "it", m.spaceSections(newSidebarState(m), 2)...)
	if got := m.moveOf("bee").spaceAhead(m.whereabouts(), bee); got != "three" {
		t.Fatalf("goes to %s, want three", got)
	}
	r.p.Frame()
	undo, ok := r.p.Semantics().Find(ggui.RoleButton, "Undo")
	if !ok {
		t.Fatalf("no Undo:\n%s", r.p.Semantics())
	}
	r.p.Click(undo.Rect.Center())
	r.p.Frame()
	if got := m.moveOf("bee").spaceAhead(m.whereabouts(), bee); got != "two" {
		t.Errorf("undone, it goes to %s, want two", got)
	}
}

// Picking a project opens none of its archived chats, and one archived while it
// waits to move is listed in neither project, and moves in the archive.
func TestAnArchivedChatDoesNotOpenWithItsProject(t *testing.T) {
	r := newStopRig(t, idleIn("old", "/w/from"), workingBee(), idleIn("cat", "/w/dest"))
	m := r.m
	from, dest := scopeKey{Section: dirKey("local", "/w/from")}, scopeKey{Section: dirKey("local", "/w/dest")}
	old, _ := m.session("old")
	if !m.opensIn(from, nil, old) {
		t.Fatal("old does not open in its project")
	}
	m.selectSession("cat")
	m.setArchived(true, []string{"old"}, nil)
	if m.opensIn(from, nil, old) {
		t.Fatal("archived, it opens in its project")
	}
	m.setScope(from)
	if got := m.layout.peekActiveTab(); got != "bee" {
		t.Fatalf("picking the project shows %q, want bee", got)
	}
	m.selectSession("cat")
	m.moveSession("bee", folder("/w/dest"))
	// Archived while it waits to move, it is listed in neither project, and
	// moved, in the new one's archive.
	m.setArchived(true, []string{"bee"}, nil)
	for _, g := range m.spaceSections(newSidebarState(m), 0) {
		if _, ok := sessionIn(g.Sessions, "bee"); ok {
			t.Errorf("archived, it is listed in %s", g.Key)
		}
	}
	r.status(protocol.AgentIdle)
	r.check()
	r.check()
	r.request(t)
	r.answers <- nil
	probeUntil(t, r.p, "the move", func() bool { s, _ := m.session("bee"); return s.GetProject() == "/w/dest" })
	s, _ := m.session("bee")
	if m.opensIn(dest, nil, s) || !m.archived("bee") {
		t.Error("moved, it left the archive")
	}
}

// On its first turn a session offers Move now once its conversation is
// written down, and as an ordinary move waits until then: its agent, stopped
// before, would start again without the task.
func TestMoveNowWaitsForTheTaskToBeWritten(t *testing.T) {
	r := newStopRig(t, workingBee())
	signal.Set(r.m.sessions.Logged, nil)
	r.m.moveSession("bee", folder("/w/dest"))
	r.p.Frame()
	mv := r.m.moveOf("bee")
	r.m.moveNow(mv)
	r.settle()
	if _, ok := r.p.FindRole(ggui.RoleButton, "Move now"); ok || r.m.canMoveNow("bee") || mv.stopping || len(r.stops) != 0 {
		t.Fatalf("offered %v, stopping %v, %d stops", r.m.canMoveNow("bee"), mv.stopping, len(r.stops))
	}
	if mv.state != moveWaiting {
		t.Fatal("does not wait")
	}
	signal.Set(r.m.sessions.Logged, map[string]bool{"bee": true})
	if !r.m.canMoveNow("bee") {
		t.Fatal("not offered with the conversation written")
	}
}

// The daemon knows better what is written down, and is asked to stop the turn
// only then. If it does not, the move goes on waiting, and is offered again once
// the window hears that all is.
func TestMoveNowRefusedForAnUnwrittenMessage(t *testing.T) {
	r := newStopRig(t, workingBee())
	r.m.moveSession("bee", folder("/w/dest"))
	mv := r.m.moveOf("bee")
	r.stopped <- &protocol.CodedError{Code: protocol.CodeBusy, Message: "the agent has yet to write down what it was told"}
	r.m.moveNow(mv)
	if req := <-r.sent; !req.GetIfLogged() || req.GetTurn() != 1 || len(req.GetKeys()) == 0 {
		t.Fatalf("asked with %v", req)
	}
	probeUntil(t, r.p, "the refusal", func() bool { return !mv.stopping })
	r.check()
	if r.m.moveOf("bee") != mv || mv.state != moveWaiting || mv.stopped || r.m.canMoveNow("bee") || len(r.asked) != 0 {
		t.Fatalf("after the refusal: %+v, offered %v", mv, r.m.canMoveNow("bee"))
	}
	signal.Set(r.m.sessions.Logged, map[string]bool{"bee": true})
	if !r.m.canMoveNow("bee") {
		t.Fatal("not offered again")
	}
	// An older daemon stops it at any time.
	signal.Update(r.m.sessions.Conn, func(c connState) connState {
		c.Self = proto.CloneOf(c.Self)
		c.Self.Revision = protocol.RevisionUnlogged - 1
		return c
	})
	if r.m.canMoveNow("bee") {
		t.Fatal("offered by a daemon that does not look")
	}
}

// A poll says which conversations are written down, which the list of sessions
// leaves out.
func TestPollTellsTheConversationsWritten(t *testing.T) {
	bee, ant, cat := workingBee(), idleIn("ant", "/w/from"), idleIn("cat", "/w/from")
	bee.LastMessage = protocol.Time(time.Now())
	cat.LastMessage, cat.Unlogged = protocol.Time(time.Now()), true
	m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		switch env.Type() {
		case protocol.TypeHello:
			return false
		case protocol.TypeListNodes:
			return s.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{}) == nil
		case protocol.TypeListSess:
			return s.Send(protocol.TypeSessions, env.GetId(), &protocol.Sessions{Sessions: []*protocol.SessionInfo{bee, ant, cat}}) == nil
		}
		return s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "not asked of this daemon"}) == nil
	})
	p := newShortcutsProbe(t, m)
	m.post = p.Post
	t.Cleanup(func() { m.post = nil })
	probeUntil(t, p, "the daemon", m.link.isLinked)
	m.poll(t.Context())
	probeUntil(t, p, "the sessions", func() bool { _, ok := m.session("ant"); return ok })
	if got := signal.Peek(m.sessions.Logged); !got["bee"] || got["ant"] || got["cat"] {
		t.Fatalf("written down: %v", got)
	}
}

// A stopped agent has its note though the window hears late that it was busy,
// before or after it hears that the turn is over. One the user has told
// something since has not, on that turn still or done with it unseen.
func TestCarryOnNoteAndALateUpdate(t *testing.T) {
	const idle, working = protocol.AgentIdle, protocol.AgentWorking
	type update struct {
		status protocol.AgentStatus
		busy   bool
		at     int // when its status began: 0 as it was stopped, 1 as that ended
		turns  uint64
	}
	done := update{status: idle, at: 1, turns: 1}
	for name, tt := range map[string]struct {
		updates []update
		note    bool
	}{
		"busy, then done":                {[]update{{status: working, busy: true}, done}, true},
		"done, then busy":                {[]update{done, {status: idle, busy: true, at: 1, turns: 1}, done}, true},
		"done, then its status before":   {[]update{done, {status: working, busy: true}, done}, true},
		"told something else":            {[]update{done, {status: working, at: 2, turns: 1}, {status: idle, at: 3, turns: 2}}, false},
		"told something else, unseen":    {[]update{done, {status: idle, at: 3, turns: 2}}, false},
		"busy late, told something else": {[]update{done, {status: idle, busy: true, at: 1, turns: 1}, {status: working, at: 2, turns: 1}, {status: idle, at: 3, turns: 2}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newStopRig(t, workingBee())
			began := time.Now()
			apply := func(u update) {
				r.m.editSession("bee", func(s *protocol.SessionInfo) {
					s.Status, s.Busy, s.Turns, s.StatusAt = u.status, u.busy, u.turns, protocol.Time(began.Add(time.Duration(u.at)*time.Second))
				})
				r.now = r.now.Add(time.Second)
				r.m.checkMoves(r.now)
			}
			apply(update{status: working})
			r.m.moveSession("bee", folder("/w/dest"))
			r.stopped <- nil
			r.m.moveNow(r.m.moveOf("bee"))
			probeUntil(t, r.p, "the stop", func() bool { return len(r.stops) == 1 })
			r.settle()
			for _, u := range tt.updates {
				apply(u)
			}
			r.check()
			r.check()
			if got := r.request(t).GetNote() != ""; got != tt.note {
				t.Fatalf("told to carry on: %v, want %v", got, tt.note)
			}
		})
	}
}

type logged struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logged) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logged) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// The window logs that it asked for a move with a note, not what that says,
// and nothing of one without.
func TestMoveLogsItsNote(t *testing.T) {
	for _, now := range []bool{true, false} {
		r := newStopRig(t, workingBee())
		logs := &logged{}
		before := log.Writer()
		log.SetOutput(logs)
		t.Cleanup(func() { log.SetOutput(before) })
		r.m.moveSession("bee", folder("/w/dest"))
		if now {
			r.stopped <- nil
			r.m.moveNow(r.m.moveOf("bee"))
			probeUntil(t, r.p, "the stop", func() bool { return len(r.stops) == 1 })
			r.settle()
		}
		r.status(protocol.AgentIdle)
		r.check()
		r.check()
		note := r.request(t).GetNote()
		got := logs.String()
		if (note != "") != now || strings.Contains(got, "move session bee: asked for with a note") != now || now && strings.Contains(got, note) {
			t.Errorf("stopped %v, note %q, logged:\n%s", now, note, got)
		}
	}
}

// The note asks for the last request to be gone on with, in the new folder, for
// a command cut off to be looked for first, and holds with nothing left to do.
func TestCarryOnNoteSaysWhatToDo(t *testing.T) {
	note := carryOnNote("/w/from", "/w/dest")
	at := -1
	for _, part := range []string{"Go on now with the last request, in /w/dest.", "interrupted before you finished", "/w/dest is the working directory now", "Before you run a command again", "finished or is still running", "Only if the request turns out to be done already"} {
		i := strings.Index(note, part)
		if i <= at {
			t.Fatalf("%q is not in its place in %q", part, note)
		}
		at = i
	}
}

// An agent that Move now stopped and that stays after all says so, as it does
// not go on by itself.
func TestMoveNowTakenBackSaysItWasStopped(t *testing.T) {
	stopped := func(t *testing.T) *stopRig {
		r := newStopRig(t, workingBee())
		r.m.moveSession("bee", folder("/w/dest"))
		r.stopped <- nil
		r.m.moveNow(r.m.moveOf("bee"))
		r.status(protocol.AgentIdle)
		r.check()
		return r
	}
	for name, back := range map[string]func(r *stopRig){
		"cancelled":    func(r *stopRig) { r.m.cancelMove("bee") },
		"dropped back": func(r *stopRig) { r.m.moveSession("bee", folder("/w/from")) },
		"cancelled on its way, and refused": func(r *stopRig) {
			r.check()
			r.request(t)
			r.m.cancelMove("bee")
			r.answers <- errMoveBusy
		},
		"dropped back on its way, and refused": func(r *stopRig) {
			r.check()
			r.request(t)
			r.m.moveSession("bee", folder("/w/from"))
			r.answers <- errMoveBusy
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := stopped(t)
			back(r)
			probeUntil(t, r.p, "the end of the move", func() bool { return r.m.moveOf("bee") == nil })
			r.p.Frame()
			if got := r.p.Semantics().String(); !strings.Contains(got, "Its turn was stopped") {
				t.Fatalf("says:\n%s", got)
			}
		})
	}
	t.Run("dropped on another host", func(t *testing.T) {
		r := stopped(t)
		r.m.moveSession("bee", sessionGroup{Key: dirKey("far", "/w/from"), NodeID: "far", Project: "/w/from"})
		r.p.Frame()
		if got := r.p.Semantics().String(); !strings.Contains(got, "Its turn was stopped") {
			t.Fatalf("says:\n%s", got)
		}
	})
	t.Run("dropped elsewhere", func(t *testing.T) {
		r := stopped(t)
		r.m.moveSession("bee", folder("/w/other"))
		r.p.Frame()
		if got := r.p.Semantics().String(); strings.Contains(got, "Its turn was stopped") {
			t.Fatalf("still to move, it says:\n%s", got)
		}
	})
}

// Move now is not offered for an agent whose own turn is over while its
// subagents work, and one whose turn ends meanwhile is not told to carry on.
func TestMoveNowIsForTheAgentsOwnTurn(t *testing.T) {
	r := newStopRig(t, workingBee())
	r.m.moveSession("bee", folder("/w/dest"))
	mv := r.m.moveOf("bee")
	r.stopped <- &protocol.CodedError{Code: protocol.CodeConflict, Message: "not on that turn"}
	r.m.moveNow(mv)
	probeUntil(t, r.p, "the refusal", func() bool { return !mv.stopping })
	r.m.editSession("bee", func(s *protocol.SessionInfo) { s.Turn = 0 })
	signal.Set(r.m.sessions.Logged, map[string]bool{"bee": true})
	if r.m.canMoveNow("bee") {
		t.Fatal("offered with only its subagents at work")
	}
	r.status(protocol.AgentIdle)
	r.check()
	r.check()
	if req := r.request(t); req.GetNote() != "" {
		t.Fatalf("told %q", req.GetNote())
	}
	r.answers <- nil
}

// A stop that the agent may have got, though its answer was lost, counts as
// one: the agent would stand still in its new folder otherwise.
func TestMoveNowThatMayHaveStopped(t *testing.T) {
	for name, answer := range map[string]error{
		"uncertain": &protocol.CodedError{Code: protocol.CodeDeliveryUncertain, Message: "no answer"},
		"cut off":   errHangUp,
	} {
		t.Run(name, func(t *testing.T) {
			r := newStopRig(t, workingBee())
			r.m.moveSession("bee", folder("/w/dest"))
			r.stopped <- answer
			r.m.moveNow(r.m.moveOf("bee"))
			r.settle()
			r.status(protocol.AgentIdle)
			r.check()
			r.check()
			if r.request(t).GetNote() == "" {
				t.Fatal("not told to carry on")
			}
			r.answers <- nil
		})
	}
}

// The late failure of a stop says nothing of a later one, asked for another move
// of the session.
func TestMoveNowFailsLate(t *testing.T) {
	r := newStopRig(t, workingBee())
	late := make(chan error)
	r.late <- late
	r.m.moveSession("bee", folder("/w/dest"))
	r.m.moveNow(r.m.moveOf("bee"))
	probeUntil(t, r.p, "the stop", func() bool { return len(r.stops) == 1 })
	r.m.cancelMove("bee")
	r.m.moveSession("bee", folder("/w/other"))
	mv := r.m.moveOf("bee")
	r.m.moveNow(mv)
	probeUntil(t, r.p, "the next stop", func() bool { return len(r.stops) == 2 })
	late <- errors.New("not connected")
	r.settle()
	if !mv.stopping {
		t.Fatal("the first stop's failure cleared the second")
	}
	r.stopped <- nil
}

// Undoing a project's move leaves a session where the user put it since, and one
// that had not moved with the project.
func TestUndoneMoveOfAProjectLeavesOthers(t *testing.T) {
	ant := workingBee()
	ant.Id = "ant"
	r := newStopRig(t, workingBee(), ant, idleIn("cat", "/w/dest"), idleIn("dog", "/w/else"))
	m := r.m
	signal.Set(m.Spaces, spaceList{NoAll: true, Spaces: []space{{ID: "one", Projects: []string{dirKey("local", "/w/from"), dirKey("local", "/w/dest"), dirKey("local", "/w/else")}}, {ID: "two"}, {ID: "three"}}})
	m.setSpace(1)
	m.moveSession("bee", folder("/w/dest"))
	m.moveSession("ant", folder("/w/else"))
	m.moveSections("two", "it", dirKey("local", "/w/dest"))
	r.p.Frame()
	undo, ok := r.p.Semantics().Find(ggui.RoleButton, "Undo")
	if !ok {
		t.Fatalf("no Undo:\n%s", r.p.Semantics())
	}
	for _, id := range []string{"ant", "bee"} {
		s, _ := m.session(id)
		m.moveTo("three", nil, []*protocol.SessionInfo{m.moveOf(id).preview(s)})
	}
	r.p.Click(undo.Rect.Center())
	r.p.Frame()
	for _, id := range []string{"ant", "bee"} {
		s, _ := m.session(id)
		if got := m.moveOf(id).spaceAhead(m.whereabouts(), s); got != "three" {
			t.Errorf("%s goes to %s, want three, where the user put it", id, got)
		}
	}
}
