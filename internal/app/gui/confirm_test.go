package gui

import "github.com/ironpark/mako/internal/app/gui/signal"

// answerConfirm presses the confirmation dialog's button: it closes, and
// what it asked about is done.
func answerConfirm(m *model) {
	c := signal.Peek(m.overlays.Confirmation)
	signal.Set(m.overlays.Confirmation, confirmation{})
	if c.Run != nil {
		c.Run()
	}
}
