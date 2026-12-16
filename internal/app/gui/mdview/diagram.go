package mdview

import (
	"math"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/iconset"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// DiagramView keeps the viewport of one code block independent of other
// blocks displaying the same cached image. Offsets are fractions of the image.
type DiagramView struct {
	steps int
	width bool
	x, y  float64
}

type diagramViewHost interface {
	DiagramView(n int) *ggui.StateValue[DiagramView]
}

// diagramCodeVisible reports whether a diagram with image state v and code
// toggle showCode currently renders its source code block instead of a spinner
// or rendered diagram image.
func diagramCodeVisible(v Image, showCode bool) bool {
	if v.Loading {
		return false
	}
	return !v.Ready() || showCode
}

// diagram is a diagram block: img, as the host draws it, or block, its
// code.
func (r *mdRenderer) diagram(index int, img *ggui.StateValue[Image], block func(withCopy bool) ggui.Widget, src string, selectable bool, lang string) ggui.Widget {
	code := r.fold(false)
	var view *ggui.StateValue[DiagramView]
	if host, ok := r.host.(diagramViewHost); ok {
		view = host.DiagramView(index)
	} else {
		view = ggui.State(DiagramView{})
	}
	r.noteVisDep(func() bool {
		return diagramCodeVisible(signal.Get(img), signal.Get(code))
	})
	r.withVisible(func() bool {
		return diagramCodeVisible(signal.Peek(img), signal.Peek(code))
	}, func() {
		r.noteText(src, selectable)
	})
	return ggui.View(img, func(v Image) ggui.Widget {
		switch {
		case v.Loading:
			return widget.Box(ui.Spinner()).Pad(8)
		case !v.Ready():
			if v.Err == "" {
				return block(true)
			}
			why := widget.Text(v.Err).Size(12).Color(skin.DiffRemoved).Selectable()
			return widget.Column(block(true), why).Gap(6).Stretch()
		}
		return ggui.View(code, func(showCode bool) ggui.Widget {
			label := i18n.T("Code")
			if showCode {
				label = i18n.T("Diagram")
			}
			toggle := ui.Button(label, func(turn ggui.UI) { turn.Set(code, !showCode) }).Ghost()
			copyButton := diagramButton("copy", i18n.T("Copy code"), func() { ggui.CurrentClipboard().Write(src) })
			bar := func(buttons ...ggui.Widget) ggui.Widget {
				return widget.Row(append([]ggui.Widget{toggle, widget.Expanded(widget.EmptyBox())}, buttons...)...).Gap(6).Align(widget.AlignCenter)
			}
			if showCode {
				return widget.Column(bar(copyButton), block(false)).Gap(4).Stretch()
			}
			width := diagramButton("move-horizontal", i18n.T("Fit to width"), func() { signal.Set(view, DiagramView{width: true}) })
			body := ggui.View(view, func(state DiagramView) ggui.Widget {
				canvas := &diagramCanvas{pic: fit(v, ggui.Size{}, lang), view: state}
				pic := widget.Tap(surface.Widget(canvas), func(turn ggui.UI) {
					if state == (DiagramView{}) {
						turn.Set(view, DiagramView{steps: 3})
					} else {
						turn.Set(view, DiagramView{})
					}
				})
				return widget.Row(widget.Expanded(pic), canvas.pad(view)).Gap(8).Align(widget.AlignCenter)
			})
			return widget.Column(bar(width, copyButton), body).Gap(20).Stretch()
		})
	})
}

func diagramButton(icon, label string, click func()) ggui.Widget {
	b := ui.ButtonWith(iconset.Icon(icon).Size(16).Color(skin.Fg), signal.Action(click)).Outline().Pad(8).Radius(6).Name(label)
	return ui.Tooltip(b, label)
}

func (d *diagramCanvas) pad(view *ggui.StateValue[DiagramView]) ggui.Widget {
	pan := func(dx, dy float64) func() {
		return func() {
			v := signal.Peek(view)
			v.x = max(-.5, min(.5, v.x+dx*min(.1, .25*d.viewport.W/max(1, d.drawn.W))))
			v.y = max(-.5, min(.5, v.y+dy*min(.1, .25*d.viewport.H/max(1, d.drawn.H))))
			signal.Set(view, v)
		}
	}
	zoom := func(delta int) func() {
		return func() {
			v := signal.Peek(view)
			v.steps = max(-5, min(12, v.steps+delta))
			signal.Set(view, v)
		}
	}
	row := func(items ...ggui.Widget) ggui.Widget { return widget.Row(items...).Gap(3) }
	return widget.Column(
		row(
			diagramButton("chevron-up", i18n.T("Pan up"), pan(0, -1)),
			diagramButton("zoom-in", i18n.T("Zoom in"), zoom(1)),
		),
		row(
			diagramButton("chevron-left", i18n.T("Pan left"), pan(-1, 0)),
			diagramButton("refresh-cw", i18n.T("Reset view"), func() { signal.Set(view, DiagramView{}) }),
			diagramButton("chevron-right", i18n.T("Pan right"), pan(1, 0)),
		),
		row(
			diagramButton("chevron-down", i18n.T("Pan down"), pan(0, 1)),
			diagramButton("zoom-out", i18n.T("Zoom out"), zoom(-1)),
		),
	).Gap(3).Align(widget.AlignEnd)
}

// Keep the viewport stable while zooming. Lay out SVG labels at the same
// scale as the image and clip both to the diagram's part of the page.
type diagramCanvas struct {
	pic             *fitImage
	child           ggui.Widget
	view            DiagramView
	drawn, viewport ggui.Size
}

func (d *diagramCanvas) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	s := d.pic.size
	w := c.MaxW
	if math.IsInf(w, 1) {
		w = s.W
	}
	fitWidth := w / max(1, s.W)
	scale := min(1, fitWidth, 540/max(1, s.H))

	if d.view.width {
		scale = fitWidth
	}
	d.viewport = c.Constrain(ggui.Sz(w, max(108, min(540, s.H*scale))))
	scale *= math.Pow(1.25, float64(d.view.steps))
	d.pic.want = ggui.Sz(s.W*scale, s.H*scale)
	d.child = surface.Widget(d.pic)
	d.drawn = ggui.MeasureWidget(d.child, ggui.Loose(d.pic.want), env)
	return d.viewport
}

func (d *diagramCanvas) Paint(dst *ggui.Canvas, r ggui.Rect) {
	center := r.Center()
	origin := ggui.Pt(center.X-(.5+d.view.x)*d.drawn.W, center.Y-(.5+d.view.y)*d.drawn.H)
	dst.Clip(r).Paint(d.child, ggui.Rct(origin, d.drawn))
}
