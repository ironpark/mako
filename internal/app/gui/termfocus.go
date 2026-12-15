package gui

import (
	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/termview"
)

// followWindowFocus tells every terminal when the window gains or loses
// the keyboard.
func followWindowFocus(m *model) {
	if m.window == nil {
		return
	}
	ggui.Effect(func() ggui.Cleanup {
		termview.SetWindowFocus(m.window.Focused().Get())
		ggui.UntrackDo(m.syncClientActionsState)
		return nil
	})
}
