package blockview

import (
	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/surface"
)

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

// ZoomsOnWheel is child, which zooms on the wheel while the pointer is over
// it. state tells it from the window's other blocks, and outlives it.
func ZoomsOnWheel(state any, child ggui.Widget) ggui.Widget {
	return surface.Widget(&wheelZoomer{state: state, child: child})
}

type wheelZoomer struct {
	state any
	child ggui.Widget
	env   ggui.Env
}

func (z *wheelZoomer) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	z.env = env
	return ggui.MeasureWidget(z.child, c, env)
}

func (z *wheelZoomer) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.HitPointer(r, z)
	dst.Paint(z.child, r)
}

func (z *wheelZoomer) HandlePointer(ev ggui.PointerEvent) bool {
	noteWheelZoom(z.env, ev, z.state, true)
	return ev.Kind == ggui.PointerMove
}
