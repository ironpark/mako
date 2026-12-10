package gui

import (
	"cmp"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/app/gui/skin"
)

func keyedDialog(open ggui.Binding[bool], content ggui.Widget) *ui.DialogWidget {
	return ui.Dialog(open, skin.ScrollControls(content))
}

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
	dlg := ui.AlertDialog(a.Open, a.Title, a.Body).
		Confirm(cmp.Or(a.Action, T("Continue")), a.Confirm).
		Cancel(cmp.Or(a.Cancel, T("Cancel"))).
		OnCancel(a.OnCancel)
	if a.Destructive {
		dlg.Destructive()
	}
	if a.SecondaryAction != "" {
		dlg.Secondary(a.SecondaryAction, a.SecondaryRun)
		dlg.Dialog().Width(640)
	}
	return dlg
}
