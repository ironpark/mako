package gui

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session can be named, with its shortcut, from its tab's or its sidebar
// row's context menu, the header's menu or the palette: in its row of the
// agents list, or in a dialog where the window shows no such row. The name
// is kept by the daemon of the session's node, so every window and `mako ls`
// show it.

// renameAsk is a session being renamed; the zero value is none.
type renameAsk struct {
	ID    string
	Owner string // "" for the main window, a Space window's spaceID, or a pane window's paneWindowOwner
	From  string // the name it started with
	InRow bool   // in its row of the agents list, rather than in the dialog
	Turn  int    // tells it from the last one, whose field had the caret elsewhere
}

// inRowOf reports whether session id is renamed in its row in window owner.
func (a renameAsk) inRowOf(owner, id string) bool {
	return a.InRow && a.Owner == owner && a.ID == id
}

// askRename renames a session in the window the user is in.
func (m *model) askRename(id string) { m.askRenameIn(m.focusedWindow(), id) }

// askRenameIn is askRename in the window owner. A tab that is no session has
// no name to change, and a session already being renamed there keeps what has
// been typed.
func (m *model) askRenameIn(owner, id string) {
	s, ok := m.session(id)
	if !ok || owner == "" && !m.settings.onWorkspace() {
		return
	}
	was := signal.Peek(m.overlays.Renaming)
	ask := renameAsk{ID: id, Owner: owner, From: s.GetName(), InRow: signal.Untrack(func() bool { return m.showsAgentRow(owner, id) })}
	if was.ID == id && was.Owner == owner && was.InRow == ask.InRow {
		return
	}
	if ask.InRow {
		ask.From = sessionTitle(s, signal.Untrack(m.sessions.titles)[id])
	}
	// A pane still to be given the keyboard, as when the last rename has just
	// ended, would take it from the field.
	if m.layout.pendingPaneOwner == owner {
		m.layout.pendingPaneFocus, m.layout.pendingPaneOwner = paneRef{}, ""
	}
	m.overlays.openRename(ask)
}

// showsAgentRow reports whether window owner lists session id among its
// agents, scrolled to or not.
func (m *model) showsAgentRow(owner, id string) bool {
	if owner == "" {
		return m.sidebarShown() && slices.Contains(m.listedAgents(), id)
	}
	sw := m.layout.spaceWindow(owner)
	return sw != nil && signal.Get(sw.sidebarOpen) && slices.Contains(m.listedSpaceWindowAgents(sw), id)
}

// followRename ends a renaming whose session is gone, or whose row its
// window no longer lists, so that the field does not come back with it.
func (m *model) followRename() {
	lost := signal.Derived(func() renameAsk {
		ask := signal.Get(m.overlays.Renaming)
		if ask.ID == "" {
			return renameAsk{}
		}
		_, ok := sessionIn(m.sessions.list(), ask.ID)
		if ok && (!ask.InRow || m.showsAgentRow(ask.Owner, ask.ID)) {
			return renameAsk{}
		}
		return ask
	})
	signal.Watch(lost, func(ask renameAsk) {
		if ask.ID != "" && signal.Peek(m.overlays.Renaming) == ask {
			m.overlays.closeRename()
		}
	})
}

// sidebarShown reports whether the main window's layout has the sidebar and
// it is open.
func (m *model) sidebarShown() bool {
	doc := signal.Get(m.layout.ShownDoc)
	if doc == nil || doc.Node(layoutdoc.SidebarNode) == nil {
		return false
	}
	if standardPanels(doc.Root) {
		return m.chrome.panelVisible(false)
	}
	return signal.Get(m.chrome.SidebarOpen)
}

// submitRename names the session the dialog is over; a blank name gives
// it back its own.
func (m *model) submitRename() {
	ask := signal.Peek(m.overlays.Renaming)
	if _, ok := m.session(ask.ID); !ok {
		m.overlays.closeRename()
		return
	}
	name := strings.TrimSpace(signal.Peek(m.overlays.RenameText))
	if name == ask.From {
		m.overlays.closeRename()
		return
	}
	m.renameSession(ask.ID, name, false, func(err error, last bool) {
		switch {
		case !last || signal.Peek(m.overlays.Renaming) != ask:
		case err != nil:
			signal.Set(m.overlays.RenameErr, err.Error())
		default:
			m.overlays.closeRename()
		}
	})
}

// naming is a session's renames that its daemon has yet to answer. The last
// one asked for decides the name shown, whatever order the answers come in.
type naming struct {
	asked, waiting int    // the renames asked for, and those not answered
	answered       bool   // the last one asked for is
	shown          string // the name the window gave the session itself
	known          string // the last name its daemon is known to have for it
	knownBy        int    // the rename that known answers, 0 for none
}

// renameSession has the session's daemon name it, then calls done with why
// it was refused, if it was, and whether it was the last rename asked for.
// With ahead the session has the name at once, and the last one its daemon
// had for it again if refused. What a daemon the window has left answers is
// dropped.
func (m *model) renameSession(id, name string, ahead bool, done func(err error, last bool)) {
	s, _ := m.session(id)
	n := m.sessions.namings[id]
	if n == nil {
		n = &naming{known: s.GetName()}
		m.sessions.namings[id] = n
	}
	n.asked++
	n.waiting++
	n.answered = false
	turn := n.asked
	n.shown = s.GetName()
	if ahead {
		n.shown = name
		m.editSession(id, func(s *protocol.SessionInfo) { s.Name = name })
	}
	req := &protocol.RenameSession{SessionId: id, NodeId: s.GetNodeId(), Name: name}
	gen := m.link.generation()
	// Not signal.Async, whose answer is lost if the window that asked closes.
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.SessionInfo, error) {
		if m.link.generation() != gen {
			return nil, context.Canceled // c may be the next daemon's
		}
		return c.Rename(ctx, req)
	}, func(info *protocol.SessionInfo, err error) {
		if m.link.generation() != gen {
			return
		}
		if n.waiting--; n.waiting == 0 {
			delete(m.sessions.namings, id)
		}
		if err == nil && turn > n.knownBy {
			n.known, n.knownBy = info.GetName(), turn
		}
		last := turn == n.asked
		if n.answered = n.answered || last; n.answered {
			m.editSession(id, func(s *protocol.SessionInfo) {
				if err == nil || s.GetName() == n.shown { // else a poll has told of a newer one
					s.Name = n.known
				}
			})
			n.shown = n.known
		}
		done(err, last)
	})
}

// commitRowRename ends ask, renamed in its row, with what was typed. The row
// shows the new name at once, and the old one again if it was refused. A name
// left as it was is not set, so that an automatic title stays one.
func (m *model) commitRowRename(ask renameAsk, text string) {
	if signal.Peek(m.overlays.Renaming) != ask {
		return
	}
	m.overlays.closeRename()
	name := strings.TrimSpace(text)
	if _, ok := m.session(ask.ID); !ok || name == ask.From {
		return
	}
	m.renameSession(ask.ID, name, true, func(err error, last bool) {
		if err != nil && last {
			m.toastIn(ask.Owner, ui.Toast(T("Could not rename session"), err.Error()))
		}
	})
}

// leaveRowRename gives the keyboard back to the pane it was taken from.
func (m *model) leaveRowRename(owner string) {
	if sw := m.layout.spaceWindow(owner); sw != nil {
		m.requestPaneKeyboardFocus(owner, sw.peekLayoutKey(), signal.Peek(sw.focusGroup))
		return
	}
	m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
}

// renameField is the title of ask's row as a field, all of it selected:
// Enter or leaving it names the session, and Escape does not.
func renameField(m *model, ask renameAsk, compact bool) ggui.Widget {
	input := widget.TextInput(m.overlays.RenameText).Name(T("Session name")).Key(ask).
		Style(ggui.TextStyle{Size: pick(compact, 13.0, 13.5), Weight: pick(compact, ggui.WeightRegular, ggui.WeightMedium)})
	input.Select(0, len(signal.Peek(m.overlays.RenameText)))
	escape := func(ev ggui.KeyEvent) bool { return ev.Key == ggui.KeyEscape && plainKey(ev) }
	input = m.bindKeymapTextInput(input, escape, func(ev ggui.KeyEvent) bool {
		if ev.Kind != ggui.KeyPress || !escape(ev) {
			return false
		}
		m.overlays.closeRename()
		m.leaveRowRename(ask.Owner)
		return true
	}).
		OnSubmit(func(text string) {
			m.commitRowRename(ask, text)
			m.leaveRowRename(ask.Owner)
		}).
		OnBlur(func(text string) { m.commitRowRename(ask, text) })
	return widget.AutoFocus(input).Key(ask)
}

// renamingRow is the row around a renameField, padded as the button it
// stands in for.
func renamingRow(content ggui.Widget, pad float64) ggui.Widget {
	return widget.Box(content).Pad(pad, 10).Fill(skin.SidebarSel).Radius(8)
}

// rowReveal keeps the row being renamed in sight: as it opens, and as rows
// come and go above it, but not as the user scrolls away from it.
type rowReveal struct {
	foot float64 // what covers the foot of the list
	top  float64 // where the list's rows start, scrolled as they are
	turn int     // the renaming last scrolled to
	at   float64 // and how far down the rows it was
}

// rows is w, the list's rows, inside its Scroll.
func (v *rowReveal) rows(w ggui.Widget) ggui.Widget {
	return ggui.FromFuncs(func(c ggui.Constraints, env ggui.Env) ggui.Size {
		return ggui.MeasureWidget(w, c, env)
	}, func(dst *ggui.Canvas, r ggui.Rect) {
		v.top = r.Origin.Y
		dst.Paint(w, r)
	})
}

// row is w, the row renamed in turn.
func (v *rowReveal) row(w ggui.Widget, turn int) ggui.Widget {
	return ggui.FromFuncs(func(c ggui.Constraints, env ggui.Env) ggui.Size {
		return ggui.MeasureWidget(w, c, env)
	}, func(dst *ggui.Canvas, r ggui.Rect) {
		dst.Paint(w, r)
		at := r.Origin.Y - v.top
		if v.turn == turn && math.Abs(v.at-at) < 0.5 {
			return
		}
		v.turn, v.at = turn, at
		dst.RequestReveal(ggui.Rct(r.Origin, ggui.Sz(r.Size.W, r.Size.H+v.foot)))
	})
}

func renameDialog(m *model) ggui.Widget { return renameDialogFor(m, "") }

// renameDialogFor is the rename dialog of the window owner, open only when
// it was asked for there.
func renameDialogFor(m *model, owner string) ggui.Widget {
	inDialog := func(a renameAsk) bool { return a.ID != "" && !a.InRow && a.Owner == owner }
	open := ggui.Bind(func(read ggui.Read) bool {
		return inDialog(read.Get(m.overlays.Renaming))
	}, func(turn ggui.UI, v bool) {
		if !v && inDialog(turn.Peek(m.overlays.Renaming)) {
			turn.Set(m.overlays.Renaming, renameAsk{})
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

// nameDialog asks for a name, submitting it with Enter or the action. It
// opens with the cursor at the end of the name already there.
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
	dialog := ui.Dialog(a.Title, skin.ScrollControls(widget.Column(rows...).Gap(16).Stretch())).Width(420)
	return ggui.Component(func(b ggui.Build) ggui.Widget {
		// The field is made before there is a name, and one written to it
		// later leaves the cursor at the start.
		b.Effect(func(read ggui.Read) ggui.Cleanup {
			if read.Get(a.Open) {
				end := len(signal.Peek(a.Text))
				field.Input().Select(end, end)
			}
			return nil
		})
		return surface.Present(a.Open, dialog)
	})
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
		items = append(items, archiveItem(m, id))
		if g, ok := m.leavesProject(id); ok {
			items = append(items, ui.MenuItem(T("Take out of project"), func(ggui.UI) { m.moveSession(id, g) }))
		}
		items = append(items, memberItems(m, id)...)
		if ok, _ := m.canPromoteToWorktree(id); ok {
			items = append(items, ui.MenuItem(T("Move to worktree…"), func(ggui.UI) { m.askPromoteWorktree(id) }))
		}
		if mv := m.moveOf(id); m.canMoveNow(id) {
			items = append(items, ui.MenuItem(T("Move now"), func(ggui.UI) { m.moveNow(mv) }))
		}
		if m.canCancelMove(id) {
			items = append(items, ui.MenuItem(T("Cancel move"), func(ggui.UI) { m.cancelMove(id) }))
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
		return append(items, ui.MenuSeparator(), m.deleteItem(m.focusedWindow, id))
	}).Name(Tf("%s actions", label))
}
