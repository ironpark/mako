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
	maxSize  func(reduced bool) float64 // optional cap (e.g. vertical column height budget)
	shown    *ggui.TweenValue[float64]

	full, w  float64 // the width, and the share of it shown, as last laid out
	lastFull float64 // bounded full size while open, held steady while sliding shut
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

func (d *drawer) share(reduced, peek bool) float64 {
	if reduced {
		var open bool
		if peek {
			open = signal.Peek(d.open)
		} else {
			open = signal.Get(d.open)
		}
		if open {
			return 1
		}
		return 0
	}
	if peek {
		return signal.Peek(d.shown)
	}
	return signal.Get(d.shown)
}

func (d *drawer) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	reduced := env.ReducedMotion()
	f := d.share(reduced, false)
	open := signal.Get(d.open)
	d.full = signal.Get(d.width)
	if !open {
		// Hold the bounded size from when the drawer was last open so a
		// capped vertical drawer never expands while sliding shut.
		if d.lastFull > 0 && d.full > d.lastFull {
			d.full = d.lastFull
		}
	} else {
		if d.maxSize != nil {
			if limit := d.maxSize(reduced); limit >= 0 && d.full > limit {
				d.full = limit
			}
		}
		d.lastFull = d.full
	}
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
		vis := min(d.w, r.Size.H)
		if !d.right {
			at.Y += vis - d.full
		}
		dst.Clip(ggui.Rect{Origin: r.Origin, Size: ggui.Sz(r.Size.W, vis)}).
			Paint(d.child, ggui.Rect{Origin: at, Size: ggui.Sz(r.Size.W, d.full)})
		return
	}
	vis := min(d.w, r.Size.W)
	if !d.right {
		at.X += vis - d.full
	}
	dst.Clip(ggui.Rect{Origin: r.Origin, Size: ggui.Sz(vis, r.Size.H)}).
		Paint(d.child, ggui.Rect{Origin: at, Size: ggui.Sz(d.full, r.Size.H)})
}
