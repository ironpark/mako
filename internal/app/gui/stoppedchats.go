package gui

import (
	"context"
	"time"

	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A lead can close a chat the user put in its team. Its daemon keeps the chat
// to reopen, and counts it on its node until a window has asked for it, which
// then says so: once, in the first window to ask, however long after.

// tellStoppedChats asks each of nodes that counts chats closed so for them, and
// says which they were.
func (m *model) tellStoppedChats(nodes []*protocol.Node) {
	for _, n := range nodes {
		id := n.GetId()
		if n.GetStoppedChats() == 0 || m.sessions.takingStopped[id] ||
			!nodeSupportsRevision(signal.Peek(m.sessions.Conn), nodes, id, protocol.RevisionSessionParent) {
			continue
		}
		m.sessions.takingStopped[id] = true
		remote := m.remoteID(id)
		fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.StoppedChats, error) {
			return c.TakeStoppedChats(ctx, remote)
		}, func(took *protocol.StoppedChats, err error) {
			delete(m.sessions.takingStopped, id)
			if err != nil {
				return // asked again at the next poll, while the node counts them
			}
			for _, chat := range took.GetChats() {
				m.toastStoppedChat(chat)
			}
		})
	}
}

// toastStoppedChat says that a lead closed chat, until the user has seen it, and
// offers to reopen it.
func (m *model) toastStoppedChat(chat *protocol.StoppedChat) {
	s, lead, window := chat.GetSession(), chat.GetLead(), m.focusedWindow()
	c := &closedSession{info: s, settled: true}
	m.toastIn(window, ui.Toast(
		Tf("%s closed the chat %s", sessionTitle(lead, lead.GetTitle()), sessionTitle(s, s.GetTitle())),
		T("You had put it in that agent's team. Reopened, it goes on with its conversation, in no team."),
	).Duration(0).Action(T("Reopen"), signal.Action(func() { m.bringBackClosed(c, window) })))
}
