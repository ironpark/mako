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
	FocusConfirm    bool // open on the confirm button rather than on Cancel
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
	if a.FocusConfirm {
		return surface.Present(a.Open, focusLast{dlg})
	}
	return surface.Present(a.Open, dlg)
}

// focusLast is an overlay that opens with the keyboard on its last control,
// an alert dialog's confirm button, rather than on its first.
type focusLast struct{ ggui.Overlay }

func (f focusLast) OverlaySpec() ggui.OverlaySpec {
	spec := f.Overlay.OverlaySpec()
	build := spec.Build
	spec.Build = func(close func()) ggui.Widget {
		child, done := build(close), false
		return ggui.FromFuncs(func(c ggui.Constraints, env ggui.Env) ggui.Size {
			return ggui.MeasureWidget(child, c, env)
		}, func(dst *ggui.Canvas, r ggui.Rect) {
			mark := dst.HitMark()
			dst.Paint(child, r)
			if done || !dst.TakesInput() {
				return
			}
			if keys := dst.KeysSince(mark, nil); len(keys) > 0 {
				dst.RequestFocus(keys[len(keys)-1])
				done = true
			}
		})
	}
	return spec
}
