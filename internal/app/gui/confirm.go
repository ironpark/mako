package gui

import (
	"strings"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

// confirmation is an operation that loses work, asking to be sure.
type confirmation struct {
	Title, Body, Action string
	Run                 func()
	SecondaryAction     string
	SecondaryRun        func()
	Safe                bool   // the action loses nothing, and is not marked as one that does
	FocusAction         bool   // the dialog opens on the action, so Enter and Space run it, rather than on Cancel
	Owner               string // "" for the main window, a Space window's spaceID, or a pane window's paneWindowOwner
}

// askConfirm asks to be sure of c, in the confirmation dialog of the
// window c.Owner names. One that names none asks in the window the user is
// in, which is where what asks was done: a dialog opened on another, the
// main window behind a Space or pane window say, would wait there unseen.
// A window since closed hands its question to the main window.
func (m *model) askConfirm(c confirmation) {
	if c.Owner == "" {
		c.Owner = m.focusedWindow()
	}
	if !m.ownerOpen(c.Owner) {
		c.Owner = ""
	}
	signal.Set(m.overlays.Confirmation, c)
}

// confirmPaste asks before pasting text whose lines would run as typed,
// one after another, the program not holding them as a paste: in the
// window pasted in, which has the keyboard.
func (m *model) confirmPaste(text string, paste func()) {
	m.confirmPasteIn(m.focusedWindow(), text, paste)
}

func (m *model) confirmPasteIn(owner, text string, paste func()) {
	lines := len(strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' }))
	m.askConfirm(confirmation{
		Title:  Tf("Paste %d lines?", max(lines, 1)),
		Body:   T("The program in the terminal does not take pastes as such: each line runs as soon as it is pasted, as if typed."),
		Action: T("Paste"),
		Run:    paste,
		Owner:  owner,
	})
}

// confirmDialog asks to be sure of what askConfirm was given in the main window.
func confirmDialog(m *model) ggui.Widget {
	return confirmDialogFor(m, "")
}

// confirmDialogFor renders the confirmation dialog only in the window matching
// owner ("" for the main window, or sw.spaceID for a Space window), preventing
// modals from duplicating across windows.
func confirmDialogFor(m *model, owner string) ggui.Widget {
	open := ggui.Bind(func(read ggui.Read) bool {
		c := read.Get(m.overlays.Confirmation)
		return c.Title != "" && c.Owner == owner
	}, func(turn ggui.UI, v bool) {
		if !v && turn.Peek(m.overlays.Confirmation).Owner == owner {
			turn.Set(m.overlays.Confirmation, confirmation{})
		}
	})
	return ggui.View(m.overlays.Confirmation, func(c confirmation) ggui.Widget {
		if c.Owner != owner {
			return alertDialog(alertAsk{Open: open})
		}
		return alertDialog(alertAsk{
			Open:            open,
			Title:           c.Title,
			Body:            c.Body,
			Action:          c.Action,
			Destructive:     !c.Safe,
			Confirm:         c.Run,
			SecondaryAction: c.SecondaryAction,
			SecondaryRun:    c.SecondaryRun,
			FocusConfirm:    c.FocusAction,
		})
	})
}
