package gui

import (
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

// drawer is a side panel that slides open and closed: it takes from none
// to all of width as open turns true, and back, and follows width as it
// changes. The panel keeps its width
// and is clipped as it moves, so its contents slide rather than reflow,
// and while closed it is not painted. A vertical drawer does the same
// along its height, in a column.
type drawer struct {
	child    ggui.Widget
	open     ggui.Readable[bool]
	width    ggui.Readable[float64]
	right    bool // on the window's right edge, sliding in from it; at the bottom, for a vertical one
	vertical bool
	shown    *ggui.TweenValue[float64]

	full, w float64 // the width, and the share of it shown, as last laid out
}

const drawerDuration = 220 * time.Millisecond

func newDrawer(child ggui.Widget, open ggui.Readable[bool], width ggui.Readable[float64], right bool) *drawer {
	share := ggui.Map(open, func(o bool) float64 {
		if o {
			return 1
		}
		return 0
	})
	return &drawer{
		child: child, open: open, width: width, right: right,
		shown: ggui.TweenOf(share, drawerDuration).Easing(ggui.EaseOut),
	}
}

func (d *drawer) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	f := signal.Get(d.shown)
	if env.ReducedMotion() {
		f = 0
		if signal.Get(d.open) {
			f = 1
		}
	}
	d.full = signal.Get(d.width)
	d.w = d.full * f
	if d.vertical {
		if d.w >= 0.5 {
			ggui.MeasureWidget(d.child, ggui.Tight(ggui.Sz(c.MaxW, d.full)), env)
		}
		return c.Constrain(ggui.Sz(c.MaxW, d.w))
	}
	if d.w >= 0.5 { // closed, it is not painted, so needs no layout
		ggui.MeasureWidget(d.child, ggui.Tight(ggui.Sz(d.full, c.MaxH)), env)
	}
	return c.Constrain(ggui.Sz(d.w, c.MaxH))
}

func (d *drawer) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if d.w < 0.5 {
		return
	}
	// The panel's inner edge follows the workspace: a left one shows its
	// right part first, a right one its left part.
	at := r.Origin
	if d.vertical {
		if !d.right {
			at.Y += d.w - d.full
		}
		dst.Clip(ggui.Rect{Origin: r.Origin, Size: ggui.Sz(r.Size.W, d.w)}).
			Paint(d.child, ggui.Rect{Origin: at, Size: ggui.Sz(r.Size.W, d.full)})
		return
	}
	if !d.right {
		at.X += d.w - d.full
	}
	dst.Clip(ggui.Rect{Origin: r.Origin, Size: ggui.Sz(d.w, r.Size.H)}).
		Paint(d.child, ggui.Rect{Origin: at, Size: ggui.Sz(d.full, r.Size.H)})
}
