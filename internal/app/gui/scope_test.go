package gui

import "github.com/ironpark/ggui"

// testScope owns model subscriptions for tests without a visible window.
func testScope(setup func()) func() {
	p := ggui.NewProbe(ggui.Empty(), ggui.Sz(1, 1))
	p.Setup(setup)
	p.Frame()
	return p.Close
}
