// Package surface hosts Mako's canvas renderers in ggui's layout and paint passes.
package surface

import "github.com/ironpark/ggui"

type Renderer interface {
	Layout(ggui.Constraints, ggui.Env) ggui.Size
	Paint(*ggui.Canvas, ggui.Rect)
}

func Widget(r Renderer) ggui.Widget {
	b, ok := r.(ggui.Baseliner)
	if !ok {
		return ggui.FromFuncs(r.Layout, r.Paint)
	}
	return ggui.Leaf(func(l *ggui.Layout, c ggui.Constraints) ggui.Size {
		sz := r.Layout(c, l.Env())
		if v, ok := r.(interface{ Vacant() bool }); !ok || !v.Vacant() {
			l.Present()
		}
		if y, valid := b.Baseline(); valid {
			l.Baseline(y)
		}
		return sz
	}, func(p *ggui.Paint) { r.Paint(p.Canvas(), p.Rect()) })
}

// Present binds an overlay to the lifetime of its place in the widget tree.
func Present(open ggui.Binding[bool], overlay ggui.Overlay) ggui.Widget {
	return ggui.Component(func(b ggui.Build) ggui.Widget { b.Present(open, overlay); return ggui.Empty() })
}
