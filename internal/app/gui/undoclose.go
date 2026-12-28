package gui

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
	shared "github.com/ironpark/mako/internal/wire/workspace"
)

// Undoing a kill: ⌘Z in the main window brings back the session killed last,
// then the one before it. The session's daemon keeps what it was started with
// and starts it again under the same ID, its agent on the same conversation.
// What else the user took off the sidebar, a folder, project or space, comes
// back by it too, in its turn.

const (
	reopenSessionAction = "reopen_session"
	maxClosedSessions   = 50
)

// closedSession is a session the user killed here, or with restore something
// else they removed, which restore puts back; it reports false if nothing of
// it was left to put back.
type closedSession struct {
	restore func() bool
	info    *protocol.SessionInfo
	space   string // the ID of the space that kept it, "" for none
	settled bool   // the kill has gone through
	undone  bool   // asked back before it had
	owner   string // the window it was asked back in, "" for the main window
}

// canReopen reports whether the session's daemon can bring it back once
// closed, and the one the window talks through can ask it to.
func (m *model) canReopen(info *protocol.SessionInfo) bool {
	return nodeSupportsRevision(signal.Peek(m.sessions.Conn), signal.Peek(m.sessions.Nodes), info.GetNodeId(), protocol.RevisionReopenSession)
}

// noteClosing remembers a session as its kill starts.
func (m *model) noteClosing(info *protocol.SessionInfo) *closedSession {
	c := &closedSession{info: info}
	set := m.spacesNow()
	if i, ok := set.placement().Kept()[shared.KeyOf(info)]; ok {
		c.space = set.Spaces[i].ID
	}
	m.pushClosed(c)
	return c
}

func (m *model) pushClosed(c *closedSession) {
	m.sessions.closed = append(m.sessions.closed, c)
	if over := len(m.sessions.closed) - maxClosedSessions; over > 0 {
		m.sessions.closed = slices.Delete(m.sessions.closed, 0, over)
	}
	m.syncShortcuts()
}

// noteRemoved has the shortcut call restore in its turn, for something other
// than a session just removed. It may be long until then, so restore puts back
// that alone and leaves what changed since. The func returned does it now;
// between the two it is done once.
func (m *model) noteRemoved(restore func() bool) (undo func()) {
	c := &closedSession{restore: restore, settled: true}
	m.pushClosed(c)
	return func() {
		if m.takeClosed(c) {
			restore()
		}
	}
}

// takeClosed takes c off those to bring back, and reports whether it was
// among them still.
func (m *model) takeClosed(c *closedSession) bool {
	i := slices.Index(m.sessions.closed, c)
	if i < 0 {
		return false
	}
	m.sessions.closed = slices.Delete(m.sessions.closed, i, i+1)
	m.syncShortcuts()
	return true
}

// toastRemoved is noteRemoved with a notice that offers the undo as well, over
// the window the user is in.
func (m *model) toastRemoved(notice string, restore func() bool) (undo func()) {
	undo = m.noteRemoved(restore)
	m.toast(ui.Toast(notice, "").Action(T("Undo"), signal.Action(undo)))
	return undo
}

// settleClosing follows the kill of c going through, or failing with err. It
// reports whether c is on its way back, its row not settled yet.
func (m *model) settleClosing(c *closedSession, err error) bool {
	if err == nil {
		c.settled = true
		if c.undone {
			m.restoreClosed(c)
		}
		return c.undone
	}
	m.sessions.closed = slices.DeleteFunc(m.sessions.closed, func(o *closedSession) bool { return o == c })
	m.syncShortcuts()
	if c.undone { // it still runs, and only its tab went
		m.showTab(c.info.GetId())
	}
	return false
}

// reopenClosedSession brings back the session killed last, or what else was
// removed since, passing over what is back already. A session whose kill is
// still on its way comes back once it is done: resumed before, it would be
// found running and then killed.
func (m *model) reopenClosedSession() {
	if !m.takesUndoClose() {
		return
	}
	c := m.sessions.closed[len(m.sessions.closed)-1]
	m.takeClosed(c)
	if c.restore != nil {
		if !c.restore() {
			m.reopenClosedSession()
		}
		return
	}
	m.sessions.undoKey.reopening = true
	m.bringBackClosed(c, "")
}

// undoClosed brings back c in the window owner, unless it is back already.
func (m *model) undoClosed(c *closedSession, owner string) {
	if m.takeClosed(c) {
		m.bringBackClosed(c, owner)
	}
}

// bringBackClosed reopens the session c, taken off those to bring back, in
// the window owner, "" for the main one.
func (m *model) bringBackClosed(c *closedSession, owner string) {
	c.owner = owner
	m.foldRow(c.info, true)
	if c.settled {
		m.restoreClosed(c)
	} else {
		c.undone = true
	}
}

// canUndoClose reports whether session id, killed here, can be brought back.
func (s *sessionViewState) canUndoClose(id string) bool {
	return slices.ContainsFunc(s.closed, func(c *closedSession) bool { return c.info.GetId() == id })
}

func (m *model) restoreClosed(c *closedSession) {
	req := &protocol.ResumeSession{SessionId: c.info.GetId(), NodeId: m.remoteID(c.info.GetNodeId()), Reopen: true}
	gen := m.link.generation()
	fetch(m, 30*time.Second, func(ctx context.Context, cl *client.Client) (*protocol.SessionInfo, error) {
		return cl.Resume(ctx, req)
	}, func(info *protocol.SessionInfo, err error) {
		if m.link.generation() != gen {
			return
		}
		if err != nil {
			m.foldRow(c.info, false)
			m.settleRow(c.info.GetId())
			m.requeueClosed(c, err)
			m.toastIn(c.owner, ui.Toast(T("Could not restore session"), err.Error()))
			return
		}
		m.noteOpenedSession(info)
		m.keepRowTime(info.GetId())
		m.applyResumedSession(info)
		m.settleRow(info.GetId())
		m.moveTo(c.space, nil, []*protocol.SessionInfo{info}) // another window may have let go of it
		if ref, ok := paneOfOwner(c.owner); ok {
			if m.isPaneDetached(ref) && m.peekLayoutForKey(ref.Key).group(ref.GroupID) != nil {
				m.activateTabInKey(ref.Key, ref.GroupID, info.GetId())
				m.requestPaneKeyboardFocus(c.owner, ref.Key, ref.GroupID)
				return
			}
			if sw := m.layout.spaceWindow(keySpace(ref.Key)); sw != nil {
				m.spaceWindowSelectSession(sw, info.GetId())
				return
			}
		}
		if sw := m.layout.spaceWindow(c.owner); sw != nil {
			m.spaceWindowSelectSession(sw, info.GetId())
			return
		}
		set := m.spacesNow()
		if at := m.whereabouts().of(info); set.Space != allSpace && at != allSpace && set.Space != at {
			m.setSpace(at)
		}
		m.selectSession(info.GetId())
		m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
	})
}

// requeueClosed has c, which err kept from coming back, asked for again: next
// if its daemon did not answer, and after the others if it answered that c did
// not start, which it may well do again. One no longer kept is let go of.
func (m *model) requeueClosed(c *closedSession, err error) {
	if protocol.HasCode(err, protocol.CodeNotKept) {
		return
	}
	if _, answered := errors.AsType[*protocol.CodedError](err); answered {
		m.sessions.closed = slices.Insert(m.sessions.closed, 0, c)
	} else {
		m.sessions.closed = append(m.sessions.closed, c)
	}
	m.syncShortcuts()
}

// takesUndoClose reports whether the shortcut acts now. It does only while
// there is something to bring back, and not over a web page, in a web page
// with the keyboard beside the panes, as a plugin's, or over an open image:
// their own undo would bring the session back as well.
func (m *model) takesUndoClose() bool {
	return len(m.sessions.closed) > 0 && !isWebTab(m.layout.peekActiveTab()) && !m.web.panelHasKeys() && signal.Peek(m.files.Viewer) == nil
}

const (
	// keyRepeatGap is longer than a held key takes from one repeat to the
	// next, and shorter than anyone takes to press it twice.
	keyRepeatGap = 120 * time.Millisecond
	// keyRepeatDelay is longer than a held key takes to its first repeat.
	keyRepeatDelay = 2 * time.Second
)

// heldKey tells the presses of a key from the repeats of one held down, which
// ggui reports alike.
type heldKey struct {
	last      time.Time
	n         int
	reopening bool // a session came back by these presses, each soon after the last
}

// press notes a press at now. It is a new one if fresh, a repeat if neither,
// and if maybe, a repeat if another press follows within keyRepeatGap.
func (k *heldKey) press(now time.Time) (fresh, maybe bool) {
	gap := now.Sub(k.last)
	first := k.last.IsZero()
	k.last = now
	k.n++
	return first || gap >= keyRepeatDelay, gap >= keyRepeatGap
}

// pressReopenSession is reopenClosedSession for a press of its shortcut. Held
// down, it brings back one thing and not all of them.
func (m *model) pressReopenSession() {
	key := &m.sessions.undoKey
	if !key.reopening && !m.takesUndoClose() {
		return
	}
	fresh, maybe := key.press(shortcutStateOf(m).now())
	switch n := key.n; {
	case fresh:
		key.reopening = false
		m.reopenClosedSession()
	case maybe:
		time.AfterFunc(keyRepeatGap, func() {
			m.post(func() {
				if key.n == n {
					m.reopenClosedSession()
				}
			})
		})
	}
}

// continuesUndoClose reports whether ev is not for the focused widget, being
// the shortcut pressed again soon after it brought a session back: that
// session's terminal has the keyboard by then, and where the shortcut is
// Ctrl+Z it would suspend the program just started. A folder, project or
// space that came back takes no keyboard and starts none of this. Any other
// key ends it.
func (m *model) continuesUndoClose(ev ggui.KeyEvent) bool {
	key := &m.sessions.undoKey
	if !key.reopening || ev.Kind != ggui.KeyPress || isModifierKey(ev.Key) {
		return false
	}
	chord, err := ggui.ParseChord(shortcutChordOf(signal.Peek(m.Prefs), reopenSessionAction))
	if err != nil || !ev.Is(chord) || shortcutStateOf(m).now().Sub(key.last) >= keyRepeatDelay {
		key.reopening = false
	}
	return key.reopening
}

// undoCloseFromTextInput handles ev in input if it is the shortcut, which
// input keeps for an undo of its own: input undoes what it can, and only when
// that is nothing and it is empty does the session killed last come back.
func (m *model) undoCloseFromTextInput(input *widget.TextInputWidget, ev ggui.KeyEvent) bool {
	if m.sessions.offeringKey || !m.takesUndoClose() || !input.ClaimsChord(ev) || currentKeymapOwner(m) != "" {
		return false
	}
	chord, err := ggui.ParseChord(shortcutStateOf(m).registered[reopenSessionAction])
	if err != nil || !ev.Is(chord) {
		return false
	}
	before := input.EditingState()
	m.sessions.offeringKey = true
	input.HandleKey(ev)
	m.sessions.offeringKey = false
	if after := input.EditingState(); after != before || after.Text != "" {
		m.sessions.undoKey.press(shortcutStateOf(m).now())
		m.sessions.undoKey.reopening = false
		return true
	}
	m.pressReopenSession()
	return true
}
