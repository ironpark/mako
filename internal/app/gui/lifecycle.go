package gui

import (
	"context"
	"slices"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// closeTabButton closes a tab from its close button: holding Ctrl skips any
// confirmation dialog and closes the tab (and kills its session) at once.
func (m *model) closeTabButton(id string) {
	if ggui.CurrentMods().Ctrl {
		m.forceCloseTab(id)
		return
	}
	m.askKill(id)
}

// forceCloseTab closes tab id immediately without asking for confirmation.
func (m *model) forceCloseTab(id string) {
	switch tabKindOf(id) {
	case tabKindDoc:
		m.closeDoc(id)
	case tabKindDiff:
		m.closeDiff(id)
	case tabKindPlugin:
		m.closePluginTab(id)
	case tabKindLaunch:
		m.closeLaunch(id)
	case tabKindWeb:
		m.closeWebTab(id)
	case tabKindSession:
		m.kill(id)
	}
}

// Killing sessions and tidying the tabs they leave.

// askKill confirms before killing a session, unless the settings say not
// to ask, its program has already exited, or it is a shell with nothing
// running. Closing a tab does this: the
// tab and its session go together, and "Detach tab" keeps one running.
// It asks in the window the user is in.
func (m *model) askKill(id string) { m.askKillIn(m.focusedWindow(), id) }

// askKillIn is askKill asking in the window owner, the one it was asked
// from: a shell is asked of its node first, and the window in focus by
// then may be another.
func (m *model) askKillIn(owner, id string) {
	switch tabKindOf(id) {
	case tabKindNone:
		return
	case tabKindDoc:
		m.askCloseDoc(id)
		return
	case tabKindDiff:
		m.closeDiff(id)
		return
	case tabKindPlugin:
		m.closePluginTab(id)
		return
	case tabKindLaunch:
		m.closeLaunch(id)
		return
	case tabKindWeb:
		m.closeWebTab(id)
		return
	}
	s, ok := m.session(id)
	if !signal.Peek(m.Prefs).ConfirmKill || (ok && (s.GetState() == protocol.StateExited || s.GetState() == protocol.StateStopped)) {
		m.kill(id)
		return
	}
	// atOnce is whether the dialog opens as the user asks, not later, when
	// what they type meanwhile could reach it.
	confirm := func(atOnce bool) {
		m.askConfirm(confirmation{
			Title:  T("Kill this session?"),
			Body:   T("The program is stopped on its node. Its output is lost."),
			Action: T("Kill session"),
			Run:    func() { m.kill(id) },
			Owner:  owner,
			// The user asked for this by closing the tab: Enter or Space ends it.
			FocusAction: atOnce,
		})
	}
	if !ok || s.GetAgent() != "shell" {
		confirm(true)
		return
	}
	// A shell at its prompt loses nothing; whether one is, is asked now
	// rather than taken from the last poll, as a command may have started
	// since.
	fetch(m, 5*time.Second, func(ctx context.Context, c *client.Client) ([]*protocol.SessionInfo, error) {
		return c.Sessions(ctx)
	}, func(list []*protocol.SessionInfo, err error) {
		if now, ok := sessionIn(list, id); err == nil && ok && now.GetIdle() {
			m.kill(id)
			return
		}
		confirm(false)
	})
}

// deleteItem is the menu item that ends session id, asked in the window owner
// gives: an agent's is a chat to delete, and a shell a program to kill.
func (m *model) deleteItem(owner func() string, id string) ui.MenuEntry {
	if s, ok := m.session(id); !ok || s.GetAgent() == agentspec.ShellName {
		return ui.MenuItem(T("Kill session"), func(ggui.UI) { m.askKillIn(owner(), id) })
	}
	return ui.MenuItem(T("Delete chat"), func(ggui.UI) { m.deleteChat(owner(), id) })
}

// deleteChat takes an agent's session off the list, with a notice that offers
// to bring it back, in the window owner. It asks first only where that would
// lose something: the agent is in the middle of something, agents it started
// go with it, or its node cannot bring it back.
func (m *model) deleteChat(owner, id string) {
	s, ok := m.session(id)
	if !ok {
		m.askKillIn(owner, id)
		return
	}
	loss := ""
	switch {
	case !m.canReopen(s):
		loss = T("The machine it is on cannot bring it back: this cannot be undone.")
	case m.hasChildren(s):
		loss = T("The agents it started are deleted with it, and Undo does not bring those back.")
	case signal.Peek(m.Prefs).ConfirmKill && midway(s):
		loss = T("It is in the middle of something, which stops. Undo brings back the chat, not that.")
	}
	if loss == "" {
		m.deleteNow(owner, id)
		return
	}
	m.askConfirm(confirmation{
		Title: T("Delete this chat?"), Body: loss, Action: T("Delete chat"), Owner: owner,
		Run: func() { m.deleteNow(owner, id) },
	})
}

// midway reports whether closing s now would cut something off: a turn, a
// question to the user, or a command left running.
func midway(s *protocol.SessionInfo) bool {
	return s.GetState() == protocol.StateRunning &&
		(protocol.AtWork(s.GetStatus()) || s.GetBusy() ||
			s.GetApproval() != nil || s.GetDialog() != nil || s.GetStatus() == protocol.AgentWaiting ||
			slices.ContainsFunc(s.GetTasks(), (*protocol.BackgroundTask).GetRunning))
}

// hasChildren reports whether s started sessions that are still listed. They
// are closed with it, for good.
func (m *model) hasChildren(s *protocol.SessionInfo) bool {
	return slices.ContainsFunc(m.sessions.peekList(), func(o *protocol.SessionInfo) bool { return m.startedBy(o, s) })
}

// startedBy reports whether s started o, on its node or another (including
// direct-SSH children spawned from the local daemon with an implicit parent
// node), and leads it still. One the user put in its team it did not start.
func (m *model) startedBy(o, s *protocol.SessionInfo) bool {
	if o.GetParentSessionId() == "" || o.GetParentSessionId() != s.GetId() || o.GetJoined() {
		return false
	}
	parentNode := o.GetParentNodeId()
	if parentNode == "" {
		parentNode = o.GetNodeId()
		if self := m.sessions.selfID(); directSSH(o) && self != "" {
			parentNode = self
		}
	}
	return parentNode == s.GetNodeId()
}

// canGo reports whether s can be deleted as nothing is left of its work, nor
// of that of the agents that go with it, started being the sessions by the ID
// of the one that started them. Of those below, one that never told of its
// work may go too.
func (m *model) canGo(s *protocol.SessionInfo, started map[string][]*protocol.SessionInfo) bool {
	return mayGo(s, protocol.WorkDone) && !slices.ContainsFunc(m.goWith(s, started), func(o *protocol.SessionInfo) bool {
		return !mayGo(o, protocol.WorkDone, protocol.WorkUntold)
	})
}

// mayGo reports whether s, for itself, may be deleted for one of the reasons
// why: never while it is at work, or left a command running, or failed.
func mayGo(s *protocol.SessionInfo, why ...protocol.WorkReason) bool {
	return !failed(s) && !midway(s) && slices.Contains(why, protocol.WorkOf(s))
}

// goWith are the sessions deleted with s: the agents it started, and those
// they started in turn.
func (m *model) goWith(s *protocol.SessionInfo, started map[string][]*protocol.SessionInfo) []*protocol.SessionInfo {
	all := []*protocol.SessionInfo{s}
	for i := 0; i < len(all); i++ {
		for _, o := range started[all[i].GetId()] {
			if m.startedBy(o, all[i]) && !slices.Contains(all, o) {
				all = append(all, o)
			}
		}
	}
	return all[1:]
}

// deleteNow deletes chat id, and says so in the window owner once it is gone.
func (m *model) deleteNow(owner, id string) {
	s, ok := m.session(id)
	if !ok {
		return
	}
	if k := m.sessions.killing[id]; k != nil && (k.closed == nil || !k.closed.undone) {
		return // already on its way, and not asked back
	}
	name := sessionTitle(s, signal.Peek(m.sessions.Titles)[id])
	gen := m.link.generation()
	var c *closedSession
	c = m.killThen(id, killAsked, func(err error) {
		switch {
		case m.link.generation() != gen:
		case err != nil:
			m.toastIn(owner, ui.Toast(Tf("Could not delete %s", name), nodeErr(err)).Destructive())
		case c == nil:
			m.toastIn(owner, ui.Toast(Tf("Deleted %s", name), ""))
		case slices.Contains(m.sessions.closed, c): // not asked back meanwhile
			m.toastIn(owner, ui.Toast(Tf("Deleted %s", name), "").Action(T("Undo"), signal.Action(func() { m.undoClosed(c, owner) })))
		}
	})
}

// killReason is who a session is killed for.
type killReason int

const (
	killAsked   killReason = iota // the user, who may take it back
	killCleanup                   // work that goes on to remove what it ran in
)

// kill terminates a session as the user asked, and closes its tab.
func (m *model) kill(id string) { m.killThen(id, killAsked, nil) }

// killAll kills sessions without asking, and once every kill has gone
// through, or failed, calls done if it is not nil. UI goroutine.
func (m *model) killAll(ids []string, why killReason, done func()) {
	left := len(ids)
	if left == 0 && done != nil {
		done()
	}
	for _, id := range ids {
		m.killThen(id, why, func(error) {
			if left--; left == 0 && done != nil {
				done()
			}
		})
	}
}

// killing is a kill on its way to the daemon.
type killing struct {
	closed *closedSession // what brings the session back, nil for none
	then   []func(error)
}

// killThen is kill, calling then, if not nil, once it has gone through
// or failed. It returns what brings the session back, nil if nothing does.
// A session being killed already is not killed twice.
func (m *model) killThen(id string, why killReason, then func(error)) *closedSession {
	if then == nil {
		then = func(error) {}
	}
	if k := m.sessions.killing[id]; k != nil {
		k.then = append(k.then, then)
		if c := k.closed; c != nil && c.undone { // asked back, and now gone after all
			c.undone = false
			m.foldRow(c.info, false)
			m.pushClosed(c)
		}
		return k.closed
	}
	info, ok := m.session(id)
	if !ok {
		// A tab left over from a session that is gone has nothing to
		// kill, but still has to leave.
		m.sessions.clearOpened(id)
		m.closeTab(id)
		then(nil)
		return nil
	}
	m.sessions.clearOpened(id)
	m.setMove(id, nil) // brought back, it is not to move by itself
	m.closeTab(id)
	m.foldRow(info, false)
	k := &killing{then: []func(error){then}}
	if why == killAsked && m.canReopen(info) {
		k.closed = m.noteClosing(info)
	}
	m.sessions.killing[id] = k
	gen := m.link.generation()
	signal.Async(func() (struct{}, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, c.Kill(ctx, &protocol.CloseSession{SessionId: id, NodeId: info.GetNodeId(), Reopenable: k.closed != nil})
	}, func(_ struct{}, err error) {
		if m.sessions.killing[id] == k {
			delete(m.sessions.killing, id)
		}
		if m.link.generation() == gen {
			if err == nil {
				m.sessions.markKilled(id, time.Now())
			} else {
				m.foldRow(info, true)
			}
			if k.closed == nil || !m.settleClosing(k.closed, err) {
				m.settleRow(id)
			}
		}
		for _, then := range k.then {
			then(err)
		}
	})
	return k.closed
}

// killedLinger is how long a killed session is kept out of the list while
// the daemon still lists it: past it, one the kill did not end shows again.
const killedLinger = 15 * time.Second

// openedLinger is how long a session just created here via c.Open is kept in
// m.Sessions against an older in-flight poll that began before the session
// existed on the daemon.
const openedLinger = 15 * time.Second

type openedSession struct {
	info *protocol.SessionInfo
	at   time.Time
}

// noteOpenedSession records a newly opened session so an in-flight stale poll
// cannot temporarily drop it from m.sessions.Sessions (which would lose its
// project group, icon, or context) before the next poll lists it. UI goroutine.
func (m *model) noteOpenedSession(info *protocol.SessionInfo) {
	if info == nil || info.GetId() == "" {
		return
	}
	id := info.GetId()
	m.sessions.noteOpened(info, time.Now())
	if nodeID := info.GetNodeId(); nodeID != "" {
		m.layout.tabNodes[id] = nodeID
	}
	m.noteSubagentParent(info)
	m.keepProjects([]*protocol.SessionInfo{info})
}

// keepOpened preserves recently opened sessions when an older in-flight poll
// returns a snapshot that predates c.Open, and forgets each once the daemon's
// poll includes it or openedLinger elapses. UI goroutine.
func (m *model) keepOpened(sessions []*protocol.SessionInfo, now time.Time) []*protocol.SessionInfo {
	return m.keepOpenedAt(sessions, time.Time{}, now, "")
}

// keepOpenedAt preserves recently opened sessions against an older in-flight
// poll. UI goroutine.
func (m *model) keepOpenedAt(sessions []*protocol.SessionInfo, pollStart, now time.Time, selfID string) []*protocol.SessionInfo {
	return m.sessions.keepOpenedAt(sessions, pollStart, now, selfID)
}

// dropKilled leaves the sessions killed here out of sessions, a poll's,
// and forgets each once the daemon no longer lists it or killedLinger has
// passed: a poll that began before a kill went through would otherwise
// bring the session back until the next, and the list blinks.
func (m *model) dropKilled(sessions []*protocol.SessionInfo, now time.Time) []*protocol.SessionInfo {
	return m.sessions.dropKilled(sessions, now)
}

// tidyable tells whether closing a tab loses nothing, as the sessions'
// last poll has it: a file without unsaved changes, a diff, or a shell at
// its prompt or exited. Agents' and browser tabs are never tidied away.
func tidyable(id string, sessions []*protocol.SessionInfo, docs map[string]docInfo) bool {
	spec := tabSpecOf(id)
	switch tabKindOf(id) {
	case tabKindDoc:
		return spec.tidyable && !docs[id].Dirty
	case tabKindSession:
		s, ok := sessionIn(sessions, id)
		return ok && s.GetAgent() == "shell" && (s.GetIdle() || s.GetState() == protocol.StateExited || s.GetState() == protocol.StateStopped)
	default:
		return spec.tidyable
	}
}

// anyTidyable tells whether any open tab is tidyable.
func (m *model) anyTidyable() bool {
	sessions, docs := m.sessions.peekList(), signal.Peek(m.layout.Docs)
	return slices.ContainsFunc(m.layout.peekTabs(), func(id string) bool { return tidyable(id, sessions, docs) })
}

// tidyTabs closes the tabs among ids that lose nothing by closing, killing
// the shells among them. Whether a shell is at its prompt is asked now
// rather than taken from the last poll, as askKill does.
func (m *model) tidyTabs(ids []string) {
	docs := signal.Peek(m.layout.Docs)
	var shells []string
	for _, id := range ids {
		switch tabKindOf(id) {
		case tabKindDoc:
			if tidyable(id, nil, docs) {
				m.closeDoc(id)
			}
		case tabKindDiff:
			m.closeDiff(id)
		case tabKindPlugin:
			m.closePluginTab(id)
		case tabKindLaunch:
			m.closeLaunch(id)
		case tabKindSession:
			if s, ok := m.session(id); ok && s.GetAgent() == "shell" {
				shells = append(shells, id)
			}
		}
	}
	if len(shells) == 0 {
		return
	}
	fetch(m, 5*time.Second, func(ctx context.Context, c *client.Client) ([]*protocol.SessionInfo, error) {
		return c.Sessions(ctx)
	}, func(list []*protocol.SessionInfo, err error) {
		if err != nil {
			return
		}
		for _, id := range shells {
			if tidyable(id, list, nil) {
				m.kill(id)
			}
		}
	})
}
