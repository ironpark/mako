package blockview

import "github.com/ironpark/ggui"

// WheelZoomKey carries the WheelZoom of the window a block is in.
var WheelZoomKey = ggui.NewEnvKey[*WheelZoom]("wheel zoom")

// WheelZoom is which block of a window the pointer is over, of those that
// zoom on the wheel with ⌘ held. It is a window's own: one closed with the
// pointer over a block says nothing of its leaving.
type WheelZoom struct {
	// over is the block's state, nil for none. It outlives the block's
	// widget, which may be made again while the pointer is over it.
	over any
	// zooms is whether it zooms as it is now: a plugin may turn a canvas's
	// zoom on or off under the pointer.
	zooms bool
}

// Zooms reports whether the pointer is over a block that zooms, so that the
// wheel is no shortcut of the window's.
func (w *WheelZoom) Zooms() bool { return w.over != nil && w.zooms }

// noteWheelZoom follows the pointer onto, over and off the block of state,
// and whether the block zooms.
func noteWheelZoom(env ggui.Env, ev ggui.PointerEvent, state any, zooms bool) {
	w, ok := env.Get(WheelZoomKey)
	switch {
	case !ok:
	case ev.Kind == ggui.PointerEnter:
		w.over, w.zooms = state, zooms
	case w.over != state:
	case ev.Kind == ggui.PointerExit:
		w.over = nil
	default:
		w.zooms = zooms
	}
}
