package gui

import (
	"cmp"
	"context"
	"image/color"
	"maps"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// moveSession moves session id to section g: the same session and its
// conversation, its agent now working in g's folder. One at work moves once
// it is done; dropped back where it is, it stays after all. A shell, which
// has no conversation to take along, and a session of another host start
// again there instead, and the old one stays.
func (m *model) moveSession(id string, g sessionGroup) {
	s, ok := m.session(id)
	if !ok {
		return
	}
	m.cancelMove(id) // for this one
	if slices.ContainsFunc(g.Sessions, func(o *protocol.SessionInfo) bool { return o.GetId() == id }) {
		return // where it already is
	}
	dir := g.Project
	if dir == "" {
		dir = s.GetProject()
	}
	windowID := m.windowOwnerForSession(id)
	set := m.spacesNow()
	o := origin{window: m.dialogOwnerForSpace(windowID), shown: set.spaceID(set.Space)}
	o.space = cmp.Or(o.window, o.shown)
	if o.space == allSpaceID { // which keeps none: it goes where g is
		home, _ := set.placeOf(g.Key, groupOwners(g))
		o.space = set.spaceID(home)
	}
	if s.GetNodeId() == g.NodeID && s.GetProject() == dir {
		m.moveTo(o.space, nil, []*protocol.SessionInfo{s}) // from another space
		return
	}
	if s.GetNodeId() != g.NodeID || s.GetAgent() == agentspec.ShellName {
		m.startSessionFrom(o, newSession{Agent: agentspec.Target(s.GetAgent(), s.GetProfile()), NodeID: g.NodeID, Project: dir}, outgoing{})
		return
	}
	mv := &folderMove{id: id, dir: dir, name: groupName(g), owner: g.Owner, remote: g.Remote, space: o.space, window: windowID}
	if i := slices.IndexFunc(g.Sessions, func(o *protocol.SessionInfo) bool { return o.GetNodeId() == g.NodeID && o.GetProject() == dir }); i >= 0 {
		mv.repo, mv.owner, mv.remote = g.Sessions[i].GetRepo(), g.Sessions[i].GetOwner(), g.Sessions[i].GetRemote()
	}
	if why := m.cannotMove(s); why != "" {
		m.moveFailed(mv, s, why)
		return
	}
	if why := m.atWork(s); why != "" {
		m.waitToMove(mv)
		m.toastIn(windowID, ui.Toast(Tf("Moves to %s once it is done", mv.name), why).
			Action(T("Cancel"), signal.Action(func() { m.dropMove(mv) })))
		return
	}
	m.sendMove(mv, s)
}

// folderMove is a move of a session to another folder of its node.
type folderMove struct {
	id   string
	dir  string
	name string // of the project it goes to
	// The repository dir is in, as far as known before the daemon says.
	repo, owner, remote string
	space               string    // the ID of the space it goes to
	window              string    // the window that hears of it
	rested              time.Time // since when nothing keeps it from moving, zero while something does
	// refused is whether the daemon refused it once for work the window does
	// not see: it is shown moved only once it has, not to go back and forth.
	refused bool
	done    time.Time // when the daemon had moved it, zero before
}

const (
	// moveSettle is how long a session has to be at rest before it moves by
	// itself: between two turns it may look done for a moment.
	moveSettle = 2 * time.Second
	// moveRetry is when a move is tried again that the daemon refused for
	// work the window does not see, as a subagent's.
	moveRetry = 5 * time.Second
)

// sendMove moves session s now, and shows it there at once: its agent takes a
// while to start again. If that fails it goes back, and if it turns out to be
// at work after all, it waits like any other.
func (m *model) sendMove(mv *folderMove, s *protocol.SessionInfo) {
	was := m.whereabouts()
	from := was.set.spaceID(was.of(s))
	m.sessions.moving[mv.id] = mv
	if !mv.refused {
		m.showMoved(mv.id, mv.space, func() {
			m.editSession(mv.id, func(dst *protocol.SessionInfo) {
				dst.Project, dst.Worktree, dst.Branch = mv.dir, nil, ""
				dst.Repo, dst.Owner, dst.Remote = mv.repo, mv.owner, mv.remote
			})
		})
	}
	back := func() {
		if m.sessions.moving[mv.id] != mv {
			return
		}
		delete(m.sessions.moving, mv.id)
		m.showMoved(mv.id, from, func() {
			m.editSession(mv.id, func(dst *protocol.SessionInfo) {
				dst.Project, dst.Worktree, dst.Branch = s.GetProject(), s.GetWorktree(), s.GetBranch()
				dst.Repo, dst.Owner, dst.Remote = s.GetRepo(), s.GetOwner(), s.GetRemote()
			})
		})
	}
	req := &protocol.SwitchSessionAgent{
		NodeId:    m.remoteID(s.GetNodeId()),
		SessionId: mv.id,
		Agent:     s.GetAgent(),
		Profile:   s.GetProfile(),
		Project:   mv.dir,
	}
	signal.Async(func() (*protocol.SwitchSessionAgentResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		return c.SwitchSessionAgent(ctx, req)
	}, func(res *protocol.SwitchSessionAgentResult, err error) {
		if err != nil {
			back()
		}
		if protocol.HasCode(err, protocol.CodeBusy) {
			if _, newer := signal.Peek(m.sessions.Moves)[mv.id]; !newer {
				mv.rested, mv.refused = time.Time{}, true
				m.waitToMove(mv)
				m.checkMovesIn(moveRetry)
			}
			return
		}
		if err != nil {
			m.moveFailed(mv, s, nodeErr(err))
			return
		}
		mv.done = time.Now() // a poll begun before still has it where it was
		m.showMoved(mv.id, mv.space, func() { m.showSwitchedSession(mv.id, res) })
		detail := ""
		if h := res.GetHandoff(); h != nil {
			detail = handoffDetail(h)
		}
		m.toastIn(mv.window, ui.Toast(Tf("Moved to %s", mv.name), detail))
	})
}

// showMoved makes edit, which puts session id in another folder, and moves it
// to the space of ID space, its tab with it.
func (m *model) showMoved(id, space string, edit func()) {
	s, ok := m.session(id)
	if !ok {
		return
	}
	was := m.whereabouts()
	from := was.set.spaceID(was.of(s))
	edit()
	now, ok := m.session(id)
	if !ok {
		return
	}
	m.moveTo(space, nil, []*protocol.SessionInfo{now})
	cur := m.whereabouts()
	m.moveSessionTab(now, from, cur.set.spaceID(cur.of(now)))
}

// keepMoving puts the sessions on the move in sessions, those of a poll begun
// at start, as the window shows them: until the daemon has moved one, it lists
// it where it was, stopped, or not at all.
func (m *model) keepMoving(sessions []*protocol.SessionInfo, start time.Time) []*protocol.SessionInfo {
	for id, mv := range m.sessions.moving {
		shown, ok := m.session(id)
		if _, killed := m.sessions.killed[id]; killed || !ok || !mv.done.IsZero() && start.After(mv.done) {
			delete(m.sessions.moving, id)
			continue
		}
		if i := slices.IndexFunc(sessions, func(s *protocol.SessionInfo) bool { return s.GetId() == id }); i >= 0 {
			sessions[i] = shown
		} else {
			sessions = append(sessions, shown)
		}
	}
	return sessions
}

func (m *model) moveFailed(mv *folderMove, s *protocol.SessionInfo, why string) {
	m.toastIn(mv.window, ui.Toast(Tf("Could not move %s", sessionLabel(s)), why).Destructive())
}

// waitToMove keeps mv until its session is done, in place of any other move
// of that session.
func (m *model) waitToMove(mv *folderMove) {
	signal.Update(m.sessions.Moves, func(moves map[string]*folderMove) map[string]*folderMove {
		moves = maps.Clone(moves)
		if moves == nil {
			moves = map[string]*folderMove{}
		}
		moves[mv.id] = mv
		return moves
	})
}

// cancelMove leaves session id where it is, if it was waiting to move.
func (m *model) cancelMove(id string) {
	if mv, ok := signal.Peek(m.sessions.Moves)[id]; ok {
		m.dropMove(mv)
	}
}

// dropMove takes mv off those waiting, but not a later one of its session.
func (m *model) dropMove(mv *folderMove) {
	if signal.Peek(m.sessions.Moves)[mv.id] != mv {
		return
	}
	signal.Update(m.sessions.Moves, func(moves map[string]*folderMove) map[string]*folderMove {
		moves = maps.Clone(moves)
		delete(moves, mv.id)
		return moves
	})
}

// checkMovesIn is checkMoves after d.
func (m *model) checkMovesIn(d time.Duration) {
	post := m.post
	if post == nil {
		return
	}
	time.AfterFunc(d, func() { post(func() { m.checkMoves(time.Now()) }) })
}

// checkMoves moves the sessions waiting to that have been done for
// moveSettle, and forgets those that are gone.
func (m *model) checkMoves(now time.Time) {
	for id, mv := range signal.Peek(m.sessions.Moves) {
		s, ok := m.session(id)
		if !ok || s.GetProject() == mv.dir {
			m.dropMove(mv)
			continue
		}
		if m.atWork(s) != "" {
			mv.rested = time.Time{}
			continue
		}
		if mv.rested.IsZero() {
			mv.rested = now
			m.checkMovesIn(moveSettle)
			continue
		}
		if now.Sub(mv.rested) < moveSettle {
			continue
		}
		m.dropMove(mv)
		if why := m.cannotMove(s); why != "" {
			m.moveFailed(mv, s, why)
			continue
		}
		m.sendMove(mv, s)
	}
}

// cannotMove is why s can never move to another folder, "" if it can.
func (m *model) cannotMove(s *protocol.SessionInfo) string {
	switch {
	case config.IsSSHNodeID(s.GetNodeId()):
		return T("Sessions over direct SSH cannot be moved.")
	case !m.nodeHas(s.GetId(), protocol.RevisionMoveSession):
		return T("Update this node's daemon to move sessions.")
	case m.sessionConfiguredSandboxed(s):
		return T("Sandboxed sessions cannot be moved.")
	}
	return ""
}

// atWork is what a move of s, which starts its agent again, would cut off
// now, "" for nothing.
func (m *model) atWork(s *protocol.SessionInfo) string {
	working := func(s *protocol.SessionInfo) bool {
		return s.GetState() == protocol.StateRunning && (protocol.AtWork(s.GetStatus()) || s.GetBusy())
	}
	mv := m.sessions.moving[s.GetId()]
	switch {
	case mv != nil && mv.done.IsZero():
		return T("It is still moving.")
	case s.GetState() != protocol.StateRunning:
		return ""
	case s.GetApproval() != nil || s.GetDialog() != nil || s.GetStatus() == protocol.AgentWaiting:
		return T("It is waiting for you.")
	case working(s):
		return T("It is working.")
	case slices.ContainsFunc(s.GetTasks(), (*protocol.BackgroundTask).GetRunning):
		return T("A command it started is still running.")
	case slices.ContainsFunc(m.sessions.peekList(), func(o *protocol.SessionInfo) bool {
		return o.GetParentSessionId() == s.GetId() && working(o)
	}):
		return T("An agent it started is still working.")
	}
	return ""
}

// moveMark says in an agent's row that it is waiting to move, and where to.
func moveMark(m *model, id string) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		mv, ok := signal.Get(m.sessions.Moves)[id]
		if !ok {
			return widget.EmptyBox()
		}
		return ui.Tooltip(icon("square-arrow-right").Size(12).Color(skin.Muted), Tf("Moves to %s once it is done", mv.name))
	})
}

// agentGroupDrop moves an agent dropped anywhere on w, the group of project
// g in the agents list, to g. The group's own agents only reorder.
func agentGroupDrop(m *model, w ggui.Widget, g sessionGroup) ggui.Widget {
	over := ggui.State(false)
	return widget.DropZone(surface.Widget(&dropOutline{child: w, over: over}), func(d widget.Dropped[tabDrag]) {
		signal.Set(over, false)
		m.endDrag()
		m.moveSession(d.Value.ID, g)
	}).Accept(func(d tabDrag) bool {
		_, ok := m.session(d.ID)
		return ok && !slices.ContainsFunc(g.Sessions, func(s *protocol.SessionInfo) bool { return s.GetId() == d.ID })
	}).OnHover(signal.Setter(over))
}

// dropOutline outlines its child while a drag is over it, taking no room.
type dropOutline struct {
	child ggui.Widget
	over  *ggui.StateValue[bool]
	line  color.Color
}

func (w *dropOutline) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w.line = ggui.ResolveColor(skin.AccentBright, env)
	return ggui.MeasureWidget(w.child, c, env)
}

func (w *dropOutline) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(w.child, r)
	if signal.Get(w.over) {
		dst.StrokeRoundRect(r, 8, 1, w.line)
	}
}
