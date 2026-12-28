package gui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"image/color"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	shared "github.com/ironpark/mako/internal/wire/workspace"
)

// moveSession moves session id to section g: the same session and its
// conversation, its agent now working in g's folder. One at work is listed
// there at once and moves when it is done (moveNow does not wait for that),
// and one on its way already goes on from there; dropped back where it is, it
// stays after all. A shell, which has no conversation to take
// along, and a session of another host start again there instead, and the old
// one stays. A new session not started yet is to start there.
func (m *model) moveSession(id string, g sessionGroup) {
	if isLaunchTab(id) {
		m.moveLaunch(id, g)
		return
	}
	s, ok := m.session(id)
	if !ok {
		return
	}
	dir := cmp.Or(g.Project, s.GetProject())
	under := m.moveOf(id)
	home := g.Key == sectionID(m.projectsNow(), s)
	listed := slices.ContainsFunc(g.Sessions, func(o *protocol.SessionInfo) bool { return o.GetId() == id })
	var before folderMove // the one waiting, or through, that this one takes the place of
	back := false
	switch {
	case under == nil || under.state == moveSettled:
		if listed {
			return // where it already is
		}
	case under.state == moveWaiting:
		back = home || g.NodeID == s.GetNodeId() && dir == s.GetProject()
		if listed && !back {
			return // where it is to go already
		}
		if back {
			dir = s.GetProject()
		}
	case home && dir != under.dir:
		dir = s.GetProject() // back to the very folder it leaves
	}
	if under != nil && under.state != moveSending {
		before = *under
		if under.state == moveSettled && before.begunSince(s) { // it has its note
			before.turnStop = turnStop{}
		}
		m.dropMove(under)
		under = nil
	}
	window := m.moveWindow(id)
	set := m.spacesNow()
	o := origin{window: m.dialogOwnerForSpace(m.windowOwnerForSession(id)), shown: set.spaceID(set.Space)}
	o.space = cmp.Or(o.window, o.shown)
	if back {
		m.toastStopped(&before, s) // and goes to another space at most
	}
	if back && (o.space == allSpaceID || o.space == m.spaceOfSession(s)) {
		return
	}
	if o.space == allSpaceID { // which keeps none: it goes where g is
		home, _ := set.placeOf(g.Key, groupOwners(g))
		if g.None { // which is no space's: it stays where it is
			home = m.whereabouts().of(s)
		}
		o.space = set.spaceID(home)
	}
	if s.GetNodeId() != g.NodeID || s.GetAgent() == agentspec.ShellName && s.GetProject() != dir {
		if !back {
			m.toastStopped(&before, s) // which stays, and is not told to carry on
		}
		m.startSessionFrom(o, newSession{Agent: agentspec.Target(s.GetAgent(), s.GetProfile()), NodeID: g.NodeID, Project: dir}, outgoing{})
		return
	}
	mv := &folderMove{id: id, dir: dir, name: groupName(g), none: g.None, owner: g.Owner, remote: g.Remote, space: o.space, from: m.spaceOfSession(s), window: window, moved: before.moved, turnStop: before.turnStop}
	if at, _ := set.placeOf(g.Key, groupOwners(g)); !g.None && set.spaceID(at) == o.space {
		mv.section, mv.owners = g.Key, groupOwners(g)
	}
	if i := slices.IndexFunc(g.Sessions, func(o *protocol.SessionInfo) bool { return o.GetNodeId() == g.NodeID && o.GetProject() == dir }); i >= 0 {
		mv.repo, mv.owner, mv.remote = g.Sessions[i].GetRepo(), g.Sessions[i].GetOwner(), g.Sessions[i].GetRemote()
	}
	if under != nil {
		m.redirectMove(under, mv)
		return
	}
	if s.GetProject() == dir {
		m.moveTo(o.space, nil, []*protocol.SessionInfo{s}) // from another space
		return
	}
	if why := m.cannotMove(s); why != "" {
		m.moveFailed(mv, s, why)
		return
	}
	if why := m.atWork(s); why != "" {
		m.setMove(id, mv)
		m.toastWaiting(mv, why)
		return
	}
	m.sendMove(mv, s)
}

// redirectMove has the session of mv, which the daemon is moving, go on to
// where next goes once that is through, or not at all if next is mv again.
func (m *model) redirectMove(mv, next *folderMove) {
	mv.cancelled, mv.next = false, nil
	if next.dir != mv.dir {
		mv.next = next
		m.toastWaiting(next, T("It is still moving."))
	} else {
		mv.space, mv.section, mv.owners = next.space, next.section, next.owners
	}
	m.setMove(mv.id, mv)
}

func (m *model) toastWaiting(mv *folderMove, why string) {
	toast := ui.Toast(Tf("Moves to %s once it is done", mv.name), why)
	if m.canMoveNow(mv.id) {
		toast = toast.Action(T("Move now"), signal.Action(func() { m.moveNow(mv) }))
	} else {
		toast = toast.Action(T("Cancel"), signal.Action(func() { m.takeBack(mv) }))
	}
	m.toastIn(mv.window, toast)
}

// canMoveNow reports whether session id waits to move for nothing but the
// turn its agent is on, which moveNow can stop and is not stopping yet. One
// that cannot move after all is not to be stopped for it, nor one whose agent
// has yet to write down something it was told: started again before, it would
// know nothing of it. A daemon that does not tell of that may lose it. One whose
// subagents alone still work has no turn to stop.
func (m *model) canMoveNow(id string) bool {
	mv := m.moveOf(id)
	s, ok := m.session(id)
	return ok && mv != nil && mv.state == moveWaiting && !mv.stopping && signal.Get(m.sessions.Logged)[id] &&
		nodeSupportsRevision(signal.Get(m.sessions.Conn), signal.Get(m.sessions.Nodes), s.GetNodeId(), protocol.RevisionUnlogged) &&
		m.cannotMove(s) == "" && !waitsForUser(s) && onTurn(s) && s.GetTurn() != 0 && m.leftRunning(s) == ""
}

// moveNow stops the turn the session of mv is on, so that it moves without
// being done. It is told to carry on once it has moved. A mv that is not the
// session's move any more, as from a menu left open, stops nothing, and the
// daemon, which knows better than the window, none whose log lacks something.
func (m *model) moveNow(mv *folderMove) {
	if mv == nil || m.moveOf(mv.id) != mv || !m.canMoveNow(mv.id) {
		return
	}
	s, _ := m.session(mv.id)
	stop := new(int)
	mv.turnStop, mv.notBefore, mv.refusals = turnStop{stopping: true, stop: stop}, time.Time{}, 0
	m.setMove(mv.id, mv)
	m.interruptTurn(mv.id, s.GetTurn(), func(err error, unsure bool) {
		cur := m.moveOf(mv.id) // which may have taken the place of mv
		if unsure || cur == nil || cur.stop != stop {
			return
		}
		cur.turnStop = turnStop{}
		m.setMove(cur.id, cur)
		unlogged := protocol.HasCode(err, protocol.CodeBusy)
		if unlogged || protocol.HasCode(err, protocol.CodeConflict) {
			signal.Update(m.sessions.Logged, func(logged map[string]bool) map[string]bool {
				logged = maps.Clone(logged)
				delete(logged, cur.id)
				return logged
			})
			if unlogged && cur.state == moveWaiting {
				m.toastWaiting(cur, T("The agent has yet to write down its last message, which would be lost."))
			}
		}
	})
}

// carryOnNote is what an agent stopped by moveNow is told in folder to.
func carryOnNote(from, to string) string {
	return fmt.Sprintf("Go on now with the last request, in %s. You were interrupted before you finished it, because the user moved this session there from %s: %s is the working directory now, and nothing in %s was moved or changed. "+
		"Before you run a command again that was cut off, check whether it has finished or is still running. Only if the request turns out to be done already, say so and leave it at that.", to, from, to, from)
}

// moveWindow is the window that hears of a move of session id: the one the
// user is in, a detached pane's as well, or else the one that has it.
func (m *model) moveWindow(id string) string {
	return cmp.Or(m.focusedWindow(), m.windowOwnerForSession(id))
}

// moveState is how far a move has come.
type moveState int

const (
	moveWaiting moveState = iota // for its session to be done
	moveSending                  // the daemon has been asked
	moveSettled                  // moved, until a poll begun since has the session there
)

// folderMove is a move of a session to another folder of its node. There is
// one of a session at a time, in sessionViewState.Moves. Until the daemon has
// moved the session, which may be long if it is at work, only the sidebar
// shows it there (previewMoves): its place in the spaces and its tabs change
// once it has (landMove).
type folderMove struct {
	id    string
	state moveState
	dir   string
	name  string // of the project it goes to
	none  bool   // target is the no-project home section
	// The repository dir is in, as far as known before the daemon says.
	repo, owner, remote string
	space               string // the ID of the space it goes to
	// The section it goes to and its owners, if it is to be in the space of
	// that, wherever that is put meanwhile; "" for one kept apart from it.
	section string
	owners  []string
	from    string // that of the space it was in; moved out of it since, it stays where the user put it
	window  string // the window that hears of it

	rested    time.Time // since when nothing keeps it from moving, zero while something does
	notBefore time.Time // when it may be tried again, once refused
	// refusals counts how often the daemon refused it for work the window does
	// not see.
	refusals int

	turnStop

	cancelled bool        // taken back while the daemon was at it
	undone    string      // the title of the notice once it has moved, for one whose team was undone meanwhile; "" for the usual
	next      *folderMove // where the user has it go after that
	moved     time.Time   // when the daemon last moved the session, zero for never
}

// turnStop is how far moveNow has come with the turn a move waits for.
type turnStop struct {
	stop     *int // the request to stop it, told apart by its address
	stopping bool // it is being stopped
	stopped  bool // it has ended, and no other has begun since
	// The status of the session as it ended: since when, and the turns ended.
	at    time.Time
	turns uint64
}

// ended has the turn that was being stopped over, as s says.
func (t *turnStop) ended(s *protocol.SessionInfo) {
	t.stopped, t.at, t.turns = true, protocol.TimeOf(s.GetStatusAt()), s.GetTurns()
	if waitsForUser(s) {
		t.turns++ // the one it is still on
	}
}

// begunSince reports whether the agent of s began another turn since the one
// stopped ended. That its terminal shows it busy does not say so, nor does a
// status from before: either may come in late.
func (t *turnStop) begunSince(s *protocol.SessionInfo) bool {
	return t.stopped && (protocol.AtWork(s.GetStatus()) && protocol.TimeOf(s.GetStatusAt()).After(t.at) || s.GetTurns() > t.turns)
}

const (
	// moveSettle is how long a session has to be at rest before it moves by
	// itself: between two turns it may look done for a moment.
	moveSettle = 2 * time.Second
	// moveRetry is when a move is tried again that the daemon refused for
	// work the window does not see, as a subagent's. It doubles with each
	// refusal, up to moveRetryMax.
	moveRetry    = 5 * time.Second
	moveRetryMax = time.Minute
)

// shown is the move that says where the sidebar lists the session of mv, nil
// for where it is.
func (mv *folderMove) shown() *folderMove {
	if mv == nil || mv.state == moveSettled || mv.cancelled {
		return nil
	}
	return cmp.Or(mv.next, mv)
}

// ahead is the move mv is marked as waiting for, nil for none.
func (mv *folderMove) ahead() *folderMove {
	to := mv.shown()
	if to != nil && to.state == moveSending && to.refusals == 0 {
		return nil // under way
	}
	return to
}

// moveOf is the move of session id, nil for none.
func (m *model) moveOf(id string) *folderMove { return signal.Peek(m.sessions.Moves)[id] }

// setMove makes mv the move of session id, nil for none, and shows it.
func (m *model) setMove(id string, mv *folderMove) {
	signal.Update(m.sessions.Moves, func(moves map[string]*folderMove) map[string]*folderMove {
		moves = maps.Clone(moves)
		if mv == nil {
			delete(moves, id)
		} else {
			moves[id] = mv
		}
		return moves
	})
}

// canCancelMove reports whether session id has a move to take back.
func (m *model) canCancelMove(id string) bool {
	mv := m.moveOf(id)
	return mv != nil && mv.state != moveSettled && !mv.cancelled
}

// cancelMove leaves session id where it is, or where the daemon is moving it
// if that is not refused.
func (m *model) cancelMove(id string) {
	if mv := m.moveOf(id); mv != nil {
		m.takeBack(mv)
	}
}

// takeBack is dropMove of a mv the user takes back, whose session stays where
// it is.
func (m *model) takeBack(mv *folderMove) {
	s, ok := m.session(mv.id)
	if waits := ok && m.moveOf(mv.id) == mv && mv.state == moveWaiting; waits {
		m.toastStopped(mv, s)
	}
	m.dropMove(mv)
}

// toastStopped says of session s, which is not to move with mv after all, that
// moveNow stopped its turn, if it did: the agent does not go on by itself.
func (m *model) toastStopped(mv *folderMove, s *protocol.SessionInfo) {
	if mv.stopping {
		m.toastIn(mv.window, ui.Toast(sessionLabel(s), T("Its turn was stopped. Send it a message to carry on.")))
	}
}

// dropMove takes mv back, but not a later move of its session.
func (m *model) dropMove(mv *folderMove) {
	cur := m.moveOf(mv.id)
	switch {
	case cur == nil:
		return
	case cur.next == mv:
		cur.next = nil
	case cur != mv || cur.state == moveSettled:
		return
	case cur.state == moveSending:
		cur.cancelled, cur.next = true, nil
	default:
		m.settleMove(cur)
		return
	}
	m.setMove(cur.id, cur)
}

// settleMove ends mv, which holds off the polls begun before the daemon last
// moved its session until one begun after comes in.
func (m *model) settleMove(mv *folderMove) {
	if mv.moved.IsZero() {
		m.setMove(mv.id, nil)
		return
	}
	mv.state, mv.next = moveSettled, nil
	m.setMove(mv.id, mv)
}

// errLeftDaemon is what a move comes to whose daemon the window has left.
var errLeftDaemon = errors.New("the window left this daemon")

// sendMove has the daemon move session s now.
func (m *model) sendMove(mv *folderMove, s *protocol.SessionInfo) {
	mv.state = moveSending
	m.setMove(mv.id, mv)
	req := &protocol.SwitchSessionAgent{
		NodeId:    m.remoteID(s.GetNodeId()),
		SessionId: mv.id,
		Agent:     s.GetAgent(),
		Profile:   s.GetProfile(),
		Project:   mv.dir,
	}
	if mv.stopped {
		req.Note = carryOnNote(s.GetProject(), mv.dir)
		log.Printf("mako: move session %s: asked for with a note to carry on", mv.id)
	}
	gen := m.link.generation()
	signal.Async(func() (*protocol.SwitchSessionAgentResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		if m.link.generation() != gen {
			return nil, errLeftDaemon
		}
		return c.SwitchSessionAgent(ctx, req)
	}, func(res *protocol.SwitchSessionAgentResult, err error) {
		if m.link.generation() != gen || m.moveOf(mv.id) != mv {
			return // the window left the daemon, or the session was closed
		}
		m.moveAnswered(mv, res, err)
	})
}

// moveAnswered follows what the daemon made of mv.
func (m *model) moveAnswered(mv *folderMove, res *protocol.SwitchSessionAgentResult, err error) {
	s, ok := m.session(mv.id)
	if !ok {
		m.setMove(mv.id, nil)
		return
	}
	next := mv.next
	beforeSpace := m.spaceOfSession(s)
	switch {
	case err == nil:
		m.landMove(mv, res)
	case protocol.HasCode(err, protocol.CodeBusy):
		if next == nil && !mv.cancelled {
			mv.state, mv.rested = moveWaiting, time.Time{}
			wait := min(moveRetry<<min(mv.refusals, 8), moveRetryMax)
			mv.refusals++
			mv.notBefore = time.Now().Add(wait)
			m.setMove(mv.id, mv)
			m.checkMovesIn(wait)
			return
		}
		if next == nil || next.dir == s.GetProject() {
			m.toastStopped(mv, s)
		}
	default:
		m.moveFailed(mv, s, nodeErr(err))
	}
	if next == nil {
		m.settleMove(mv)
		return
	}
	// If the user explicitly moved the session to another space after queuing
	// next, carry that space choice onto next too.
	if beforeSpace != next.from && m.whereabouts().keeps(s) {
		next.space, next.section = beforeSpace, ""
	}
	if now, ok := m.session(mv.id); ok {
		next.from = m.spaceOfSession(now)
	}
	next.moved, next.turnStop = mv.moved, mv.turnStop
	m.setMove(mv.id, next)
	m.checkMoves(time.Now())
}

// spaceOfSession is the ID of the space that lists s.
func (m *model) spaceOfSession(s *protocol.SessionInfo) string {
	w := m.whereabouts()
	return w.set.spaceID(w.of(s))
}

// spaceAhead is the ID of the space session s goes to with mv: the one the user
// put it in itself since, or that of its new project, wherever that is by now.
func (mv *folderMove) spaceAhead(w whereabouts, s *protocol.SessionInfo) string {
	if at := w.set.spaceID(w.of(s)); at != mv.from && w.keeps(s) {
		return at
	}
	if mv.section != "" {
		at, _ := w.set.placeOf(mv.section, mv.owners)
		return w.set.spaceID(at)
	}
	return mv.space
}

// moveAhead has session s, if that is one on the move as listed where it goes
// (previewMoves), go to the space of ID to instead, with its section if that is
// among sections, and reports whether it is.
func (m *model) moveAhead(to string, sections []string, s *protocol.SessionInfo) bool {
	mv := m.moveOf(s.GetId()).shown()
	now, ok := m.session(s.GetId())
	if mv == nil || !ok || s.GetProject() == now.GetProject() {
		return false
	}
	if sec := sectionID(m.projectsNow(), s); !slices.Contains(sections, sec) {
		mv.section = ""
	} else {
		mv.section, mv.owners = sec, []string{s.GetOwner()}
	}
	mv.space, mv.from = to, m.spaceOfSession(now)
	m.setMove(s.GetId(), m.moveOf(s.GetId()))
	return true
}

// landMove shows the session of mv, now moved, where it went, its tabs with
// it, and leaves those it spawned where they are. Put in another space while
// it moved, it stays in that one.
func (m *model) landMove(mv *folderMove, res *protocol.SwitchSessionAgentResult) {
	mv.moved = time.Now()
	old, _ := m.session(mv.id)
	scope, from, to := sessionScope(m.projectsNow(), old), m.spaceOfSession(old), mv.spaceAhead(m.whereabouts(), old)
	was := m.whereabouts()
	m.showSwitchedSession(mv.id, res)
	if now, ok := m.session(mv.id); ok {
		if mv.stopped { // no turn has begun in the agent started for the move
			mv.ended(now)
		}
		m.updateSpaces(m.holdSpawned(now, was, m.moving(to, nil, []*protocol.SessionInfo{now})))
		m.moveProjectTab(now, scope, from)
	}
	detail := ""
	if h := res.GetHandoff(); h != nil {
		detail = handoffDetail(h)
	}
	if mv.cancelled {
		detail = T("It was already on its way.")
	}
	title := movedTitle(mv.name, mv.none)
	if mv.cancelled && mv.undone != "" {
		title, detail = mv.undone, staysNote(mv)
	}
	m.toastIn(mv.window, ui.Toast(title, detail))
}

// movedTitle says that a session moved to the project called name, or, with
// none, out of one.
func movedTitle(name string, none bool) string {
	if none {
		return T("Took out of project")
	}
	return Tf("Moved to %s", name)
}

// moveProjectTab moves the tabs of session s, until now of scope was in the
// space of ID from, to the tabs of the project and space it is in now.
func (m *model) moveProjectTab(s *protocol.SessionInfo, was scopeKey, from string) {
	id, to := s.GetId(), m.spaceOfSession(s)
	context := sessionScope(m.projectsNow(), s).context()
	keys := append(slices.Collect(maps.Keys(m.ws.layouts)), m.ws.layoutKey)
	slices.Sort(keys)
	for _, key := range slices.Compact(keys) {
		space, in, _ := strings.Cut(key, "|")
		if in != was.context() && (space != from || from == to) {
			continue
		}
		m.carryTab(id, key, layoutKey(pick(space == from, to, space), context))
	}
}

// carryTab moves tab id from the layout of key to that of dest, but for a
// detached pane's, which keeps its window. A window that showed it goes along,
// unless that is to another space.
func (m *model) carryTab(id, key, dest string) {
	g := m.peekLayoutForKey(key).groupOf(id)
	if g == nil || dest == key || m.isPaneDetached(paneRef{Key: key, GroupID: g.ID}) {
		return
	}
	shows := func(focus int) bool {
		g := m.peekLayoutForKey(key).group(focus)
		return g != nil && g.Active == id && keySpace(dest) == keySpace(key)
	}
	main := key == m.ws.layoutKey && shows(m.layout.peekFocusGroup())
	var windows []*spaceWindowState
	for _, sw := range m.layout.spaceWindows {
		if sw != nil && sw.peekLayoutKey() == key && shows(signal.Peek(sw.focusGroup)) {
			windows = append(windows, sw)
		}
	}
	m.addTabTo(dest, id)
	m.removeTabFrom(id, []string{key})
	if main {
		m.selectSession(id)
	}
	for _, sw := range windows {
		m.spaceWindowSelectSession(sw, id)
	}
}

// previewMoves are sessions with those on the move, or waiting to, in the folders
// they go to, and the spaces to list those in, by SessionKey. Followed by the
// reactive context reading it.
func (m *model) previewMoves(sessions []*protocol.SessionInfo) ([]*protocol.SessionInfo, map[string]string) {
	var w whereabouts
	var spaces map[string]string
	for id, mv := range signal.Get(m.sessions.Moves) {
		to := mv.shown()
		if to == nil {
			continue
		}
		i := slices.IndexFunc(sessions, func(s *protocol.SessionInfo) bool { return s.GetId() == id })
		if i < 0 {
			continue
		}
		if spaces == nil {
			w, spaces, sessions = m.whereabouts(), map[string]string{}, slices.Clone(sessions)
		}
		s, space := to.preview(sessions[i]), to.spaceAhead(w, sessions[i])
		sessions[i], spaces[shared.KeyOf(s)] = s, space
	}
	return sessions, spaces
}

// preview is s in the folder mv takes it to.
func (mv *folderMove) preview(s *protocol.SessionInfo) *protocol.SessionInfo {
	s = proto.CloneOf(s)
	s.Project, s.Worktree, s.Branch = mv.dir, nil, ""
	s.Repo, s.Owner, s.Remote = mv.repo, mv.owner, mv.remote
	return s
}

// listedScope is the scope the sidebar lists session s in: where it goes,
// while it is on the move.
func (m *model) listedScope(defs []project, s *protocol.SessionInfo) scopeKey {
	if to := signal.Get(m.sessions.Moves)[s.GetId()].shown(); to != nil {
		s = to.preview(s)
	}
	return sessionScope(defs, s)
}

// movers are the IDs of the sessions listed in groups that still work
// elsewhere, and whether one that still works in groups is not listed there.
func (m *model) movers(groups []sessionGroup) (coming []string, leaving bool) {
	defs := m.projectsNow()
	for id, mv := range signal.Peek(m.sessions.Moves) {
		s, ok := m.session(id)
		if !ok || mv.shown() == nil {
			continue
		}
		at := sectionID(defs, s)
		works := slices.ContainsFunc(groups, func(g sessionGroup) bool { return g.Key == at })
		listed := slices.ContainsFunc(groups, func(g sessionGroup) bool {
			_, ok := sessionIn(g.Sessions, id)
			return ok
		})
		switch {
		case listed && !works:
			coming = append(coming, id)
		case works && !listed:
			leaving = true
		}
	}
	return coming, leaving
}

// keepMoving puts the sessions on the move in sessions, those of a poll begun
// at start, as the window has them: while the daemon moves one it lists it
// stopped, or not at all, and a poll begun before has it where it was.
func (m *model) keepMoving(sessions []*protocol.SessionInfo, start time.Time) []*protocol.SessionInfo {
	for id, mv := range signal.Peek(m.sessions.Moves) {
		had, ok := m.session(id)
		if !ok {
			m.setMove(id, nil)
			continue
		}
		stale := !mv.moved.IsZero() && !start.After(mv.moved)
		if mv.state != moveSending && !stale {
			if mv.state == moveSettled {
				m.setMove(id, nil)
			}
			continue
		}
		i := slices.IndexFunc(sessions, func(s *protocol.SessionInfo) bool { return s.GetId() == id })
		switch {
		case i < 0:
			sessions = append(sessions, had)
		case stale || sessions[i].GetProject() != had.GetProject() || sessions[i].GetState() != protocol.StateRunning:
			sessions[i] = had
		}
	}
	return sessions
}

func (m *model) moveFailed(mv *folderMove, s *protocol.SessionInfo, why string) {
	if mv.stopped {
		why += "\n" + T("Its turn was stopped. Send it a message to carry on.")
	}
	m.toastIn(mv.window, ui.Toast(Tf("Could not move %s", sessionLabel(s)), why).Destructive())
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
// moveSettle, and forgets those that are gone. One that ended while it
// waited is not started again for it.
func (m *model) checkMoves(now time.Time) {
	for id, mv := range signal.Peek(m.sessions.Moves) {
		s, ok := m.session(id)
		if ok && mv.begunSince(s) { // on something else by now, or on its note
			mv.turnStop = turnStop{}
		}
		if mv.state != moveWaiting {
			continue
		}
		if !ok {
			m.setMove(id, nil)
			continue
		}
		if s.GetProject() == mv.dir {
			m.settleMove(mv)
			continue
		}
		if st := s.GetState(); st == protocol.StateExited || st == protocol.StateStopped {
			m.settleMove(mv)
			m.moveFailed(mv, s, T("It ended before it could move."))
			continue
		}
		if m.atWork(s) != "" {
			mv.rested = time.Time{}
			if mv.stopping && !mv.stopped && !onTurn(s) {
				mv.ended(s)
			}
			continue
		}
		if mv.stopping && !mv.stopped {
			mv.ended(s)
		}
		if mv.rested.IsZero() {
			mv.rested = now
			m.checkMovesIn(moveSettle)
			continue
		}
		if now.Sub(mv.rested) < moveSettle || now.Before(mv.notBefore) {
			continue
		}
		if why := m.cannotMove(s); why != "" {
			m.settleMove(mv)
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
	switch {
	case s.GetState() != protocol.StateRunning:
		return ""
	case waitsForUser(s):
		return T("It is waiting for you.")
	case onTurn(s):
		return T("It is working.")
	}
	return m.leftRunning(s)
}

func waitsForUser(s *protocol.SessionInfo) bool {
	return s.GetApproval() != nil || s.GetDialog() != nil || s.GetStatus() == protocol.AgentWaiting
}

// onTurn reports whether the agent of s is on a turn.
func onTurn(s *protocol.SessionInfo) bool {
	return s.GetState() == protocol.StateRunning && (protocol.AtWork(s.GetStatus()) || s.GetBusy())
}

// leftRunning is what goes on of s without a turn of its own, "" for nothing.
func (m *model) leftRunning(s *protocol.SessionInfo) string {
	switch {
	case slices.ContainsFunc(s.GetTasks(), (*protocol.BackgroundTask).GetRunning):
		return T("A command it started is still running.")
	case slices.ContainsFunc(m.sessions.peekList(), func(o *protocol.SessionInfo) bool {
		return o.GetParentSessionId() == s.GetId() && onTurn(o)
	}):
		return T("An agent in its team is still working.")
	}
	return ""
}

// agentGroupDrop moves an agent, or a new session, dropped anywhere on w, the
// group of project g in the agents list, to g. The group's own agents only
// reorder, but one with a move to take back stays by it. One of a team's card
// in another group leaves it, as drops has it. rows are the group's rows, and
// place puts a new session dropped foot above the group's end among them.
func agentGroupDrop(m *model, w ggui.Widget, g sessionGroup, rows []string, drops *teamDrops, place func(id string, foot float64)) ggui.Widget {
	over := ggui.State(false)
	return widget.DropZone(surface.Widget(&dropOutline{child: w, over: over}), func(d widget.Dropped[tabDrag]) {
		signal.Set(over, false)
		m.endDrag()
		if isLaunchTab(d.Value.ID) {
			if m.moveLaunch(d.Value.ID, g) {
				place(d.Value.ID, d.Size.H-d.Pos.Y)
			}
			return
		}
		if !drops.here(d.Value.ID) && drops.leaves(d.Value.ID) {
			drops.leave(d.Value.ID, "", "")
			return
		}
		m.moveSession(d.Value.ID, g)
	}).Accept(func(d tabDrag) bool {
		if isLaunchTab(d.ID) {
			l := m.sessions.peekLaunch(d.ID)
			return l != nil && !signal.Peek(l.Starting) && !slices.Contains(rows, d.ID)
		}
		_, ok := m.session(d.ID)
		return ok && (m.canCancelMove(d.ID) || !slices.ContainsFunc(g.Sessions, func(s *protocol.SessionInfo) bool { return s.GetId() == d.ID }))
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
