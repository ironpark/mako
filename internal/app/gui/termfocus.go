package gui

import (
	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/termview"
)

// followWindowFocus tells every terminal when the window gains or loses
// the keyboard, and exits any active modal key mode or pending key sequence on
// window blur so key capture is never stuck when returning.
func followWindowFocus(m *model) {
	if m.window == nil {
		return
	}
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		termview.SetWindowFocus(read.Get(m.window.Focused()))
		signal.UntrackDo(m.syncClientActionsState)
		return nil
	})
	m.watchWindowKeymapFocus("", m.window.Focused())
}
