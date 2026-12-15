package gui

import (
	"cmp"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// alertAsk configures a confirmation dialog with an optional secondary action.
type alertAsk struct {
	Open            ggui.Binding[bool]
	Title           string
	Body            string
	Action          string // confirm button label; defaults to T("Continue")
	Cancel          string // cancel button label; defaults to T("Cancel")
	Destructive     bool
	Confirm         func()
	SecondaryAction string
	SecondaryRun    func()
	OnCancel        func()
}

// alertDialog builds a modal confirmation dialog with an optional secondary
// action button.
func alertDialog(a alertAsk) ggui.Widget {
	dlg := ui.AlertDialog(a.Title, a.Body).
		Confirm(cmp.Or(a.Action, T("Continue")), signal.Action(a.Confirm)).
		Cancel(cmp.Or(a.Cancel, T("Cancel"))).
		OnCancel(signal.Action(a.OnCancel))
	if a.Destructive {
		dlg = dlg.Destructive()
	}
	if a.SecondaryAction != "" {
		dlg = dlg.Secondary(a.SecondaryAction, signal.Action(a.SecondaryRun))
		dlg = dlg.Width(640)
	}
	return surface.Present(a.Open, dlg)
}
