package gui

import (
	"context"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Undoing a kill: ⌘Z in the main window brings back the session killed last,
// then the one before it. The session's daemon keeps what it was started with
// and starts it again under the same ID, its agent on the same conversation.

const (
	reopenSessionAction = "reopen_session"
	maxClosedSessions   = 50
)

// closedSession is a session killed here.
type closedSession struct {
	info    *protocol.SessionInfo
	settled bool // the kill has gone through
	undone  bool // asked back before it had
}

// noteClosing remembers a session as its kill starts.
func (m *model) noteClosing(info *protocol.SessionInfo) *closedSession {
	c := &closedSession{info: info}
	m.sessions.closed = append(m.sessions.closed, c)
	if over := len(m.sessions.closed) - maxClosedSessions; over > 0 {
		m.sessions.closed = slices.Delete(m.sessions.closed, 0, over)
	}
	m.foldRow(info, false)
	m.syncShortcuts()
	return c
}

// settleClosing follows the kill of c going through, or failing with err.
func (m *model) settleClosing(c *closedSession, err error) {
	if err == nil {
		c.settled = true
		if c.undone {
			m.restoreClosed(c)
		} else {
			m.settleRow(c.info.GetId())
		}
		return
	}
	m.foldRow(c.info, true)
	m.settleRow(c.info.GetId())
	m.sessions.closed = slices.DeleteFunc(m.sessions.closed, func(o *closedSession) bool { return o == c })
	m.syncShortcuts()
	if c.undone { // it still runs, and only its tab went
		m.showTab(c.info.GetId())
	}
}

// reopenClosedSession brings back the session killed last. One whose kill is
// still on its way comes back once it is done: resumed before, it would be
// found running and then killed.
func (m *model) reopenClosedSession() {
	n := len(m.sessions.closed)
	if n == 0 {
		return
	}
	c := m.sessions.closed[n-1]
	m.sessions.closed = slices.Delete(m.sessions.closed, n-1, n)
	m.foldRow(c.info, true)
	m.syncShortcuts()
	if c.settled {
		m.restoreClosed(c)
	} else {
		c.undone = true
	}
}

func (m *model) restoreClosed(c *closedSession) {
	req := &protocol.ResumeSession{SessionId: c.info.GetId(), NodeId: m.remoteID(c.info.GetNodeId())}
	fetch(m, 30*time.Second, func(ctx context.Context, cl *client.Client) (*protocol.SessionInfo, error) {
		return cl.Resume(ctx, req)
	}, func(info *protocol.SessionInfo, err error) {
		if err != nil {
			m.foldRow(c.info, false)
			m.settleRow(c.info.GetId())
			m.toaster.Push(ui.Toast(T("Could not restore session"), err.Error()))
			return
		}
		m.noteOpenedSession(info)
		m.keepRowTime(info.GetId())
		m.applyResumedSession(info)
		m.settleRow(info.GetId())
		m.showTab(info.GetId())
		m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
	})
}

// takesUndoClose reports whether the window binds the shortcut now. It does
// only while there is a session to bring back, and not over a web page, which
// would lose its own undo to it.
func (m *model) takesUndoClose() bool {
	return len(m.sessions.closed) > 0 && !isWebTab(m.layout.peekActiveTab())
}

// undoCloseFromTextInput brings back the session killed last when ev is the
// shortcut and input, which keeps ⌘Z for its own undo, is empty.
// It reports whether it took the key.
func (m *model) undoCloseFromTextInput(input *widget.TextInputWidget, ev ggui.KeyEvent) bool {
	if !m.takesUndoClose() || !input.ClaimsChord(ev) || currentKeymapOwner(m) != "" {
		return false
	}
	chord, err := ggui.ParseChord(shortcutStateOf(m).registered[reopenSessionAction])
	if err != nil || !ev.Is(chord) {
		return false
	}
	st := input.EditingState()
	if st.Composing || st.Text != "" {
		return false
	}
	m.reopenClosedSession()
	return true
}
