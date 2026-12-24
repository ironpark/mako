package gui

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session can be named, from its tab's or its sidebar row's context
// menu, the header's menu or the palette. The name is kept by the daemon
// of the session's node, so every window and `mako ls` show it.

// askRename opens the rename dialog over a session, in the window the user
// is in.
func (m *model) askRename(id string) { m.askRenameIn(m.focusedWindow(), id) }

// askRenameIn is askRename asking in the window owner. A tab that is no
// session has no name to change, and a dialog already open there keeps what
// has been typed.
func (m *model) askRenameIn(owner, id string) {
	if signal.Peek(m.overlays.RenameOpen) && signal.Peek(m.overlays.RenameOwner) == owner {
		return
	}
	if s, ok := m.session(id); ok {
		m.overlays.openRename(owner, id, s.GetName())
	}
}

// submitRename names the session the dialog is over; a blank name gives
// it back its own.
func (m *model) submitRename() {
	id := m.overlays.renameTarget()
	s, ok := m.session(id)
	if !ok {
		m.overlays.closeRename()
		return
	}
	name := strings.TrimSpace(signal.Peek(m.overlays.RenameText))
	signal.Async(func() (*protocol.SessionInfo, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		return c.Rename(ctx, &protocol.RenameSession{SessionId: id, NodeId: s.GetNodeId(), Name: name})
	}, func(info *protocol.SessionInfo, err error) {
		if err != nil {
			signal.Set(m.overlays.RenameErr, err.Error())
			return
		}
		m.overlays.closeRename()
		m.editSession(id, func(s *protocol.SessionInfo) { s.Name = info.GetName() })
	})
}

func renameDialog(m *model) ggui.Widget { return renameDialogFor(m, "") }

// renameDialogFor is the rename dialog of the window owner, open only when
// it was asked for there.
func renameDialogFor(m *model, owner string) ggui.Widget {
	open := ggui.Bind(func(read ggui.Read) bool {
		return read.Get(m.overlays.RenameOpen) && read.Get(m.overlays.RenameOwner) == owner
	}, func(turn ggui.UI, v bool) {
		if !v && turn.Peek(m.overlays.RenameOwner) == owner {
			turn.Set(m.overlays.RenameOpen, false)
		}
	})
	return nameDialog(nameAsk{
		Open: open, Text: m.overlays.RenameText, Err: m.overlays.RenameErr,
		Title: T("Rename session"), Field: T("Session name"), Action: T("Rename"),
		Placeholder: T("Its program's title, or its agent"), Submit: m.submitRename,
	})
}

// nameAsk is a dialog asking for a name: whether it is open, the name
// typed, and why the last one was refused.
type nameAsk struct {
	Open                                    ggui.Binding[bool]
	Text, Err                               *ggui.StateValue[string]
	Title, Field, Action, Placeholder, Note string
	Label                                   string // over the field; "Name" when empty
	Submit                                  func()
}

// nameDialog asks for a name, submitting it with Enter or the action.
func nameDialog(a nameAsk) ggui.Widget {
	hasErr := ggui.Map(a.Err, func(s string) bool { return s != "" })
	field := ui.TextField(a.Text).Name(a.Field).OnSubmit(func(string) { a.Submit() })
	if a.Placeholder != "" {
		field = field.Placeholder(a.Placeholder)
	}
	rows := []ggui.Widget{ui.Field(cmp.Or(a.Label, T("Name")), field)}
	if a.Note != "" {
		rows = append(rows, muted(widget.Text(a.Note).Size(12)))
	}
	rows = append(rows,
		ggui.If(hasErr, func() ggui.Widget { return widget.TextOf(a.Err).Size(12).Color(skin.DotDown) }),
		widget.Row(
			ui.Button(T("Cancel"), func(turn ggui.UI) { turn.Set(a.Open, false) }).Outline(),
			ui.Button(a.Action, signal.Action(a.Submit)),
		).Gap(8).Justify(widget.JustifyEnd),
	)
	return surface.Present(a.Open, ui.Dialog(a.Title, skin.ScrollControls(widget.Column(rows...).Gap(16).Stretch())).Width(420))
}

// sessionMenu gives a session's tab or sidebar row a context menu; a tab's
// has Detach tab too. The rows are rebuilt whenever any session's title
// changes, so the items are made only when the menu opens.
func sessionMenu(m *model, w ggui.Widget, id, label string, isTab bool) *ui.ContextMenuWidget {
	return ui.ContextMenuFunc(w, func() []ui.MenuEntry {
		pin := T("Pin to top")
		if m.pinned(id) {
			pin = T("Unpin")
		}
		var items []ui.MenuEntry
		if s, ok := m.session(id); ok && m.canResume(id) {
			resuming := m.sessions.peekResuming(id)
			items = append(items, ui.MenuItem(resumeActionLabel(s, resuming), func(ggui.UI) { m.resumeSession(id) }).Disabled(resuming))
		}
		items = append(items, ui.MenuItem(T("Rename…"), func(ggui.UI) { m.askRename(id) }), ui.MenuItem(pin, func(ggui.UI) { m.togglePin(id) }))
		if ok, _ := m.canPromoteToWorktree(id); ok {
			items = append(items, ui.MenuItem(T("Move to worktree…"), func(ggui.UI) { m.askPromoteWorktree(id) }))
		}
		if isTab {
			items = append(items, ui.MenuItem(T("Detach tab"), func(ggui.UI) { m.closeTab(id) }))
		}
		if s, ok := m.session(id); ok && !m.onThisMachine(s.GetNodeId()) {
			node, project := s.GetNodeId(), s.GetProject()
			items = append(items,
				ui.MenuItem(T("Browse files"), func(ggui.UI) { m.openBrowser(node, cmp.Or(project, "~"), "") }),
				ui.MenuItem(T("Forward a port…"), func(ggui.UI) { m.askTunnel(node) }))
		}
		if teams := teamItems(m, id); len(teams) > 0 {
			items = append(append(items, ui.MenuSeparator()), teams...)
		}
		return append(items, ui.MenuSeparator(), ui.MenuItem(T("Kill session"), func(ggui.UI) { m.askKill(id) }))
	}).Name(Tf("%s actions", label))
}
