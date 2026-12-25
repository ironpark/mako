package blockview

import "github.com/ironpark/ggui"

// WheelZoomKey carries the WheelZoom of the window a block is in.
var WheelZoomKey = ggui.NewEnvKey[*WheelZoom]("wheel zoom")

// WheelZoom is which block of a window the pointer is over that zooms on the
// wheel with ⌘ held. It is a window's own: one closed with the pointer over
// a block says nothing of its leaving.
type WheelZoom struct {
	// over is the block's state, nil for none. It outlives the block's
	// widget, which may be made again while the pointer is over it.
	over any
}

// Zooms reports whether the pointer is over such a block, so that the wheel
// is no shortcut of the window's.
func (w *WheelZoom) Zooms() bool { return w.over != nil }

// noteWheelZoom follows the pointer onto and off the block of state.
func noteWheelZoom(env ggui.Env, ev ggui.PointerEvent, state any) {
	w, ok := env.Get(WheelZoomKey)
	switch {
	case !ok:
	case ev.Kind == ggui.PointerEnter:
		w.over = state
	case ev.Kind == ggui.PointerExit && w.over == state:
		w.over = nil
	}
}
