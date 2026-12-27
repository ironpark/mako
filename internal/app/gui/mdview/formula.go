package mdview

import (
	"bytes"
	"cmp"
	"image/color"
	"math"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"github.com/yuin/goldmark/ast"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/app/gui/texmath"
)

// mathScale is a formula's em, of the text's around it: Computer Modern
// runs smaller than the interface's font at the same size.
const mathScale = 1.12

// Formula is a formula as the host has it: laid out, or Err, why it is
// not; neither while it is Loading.
type Formula struct {
	Loading bool
	List    *texmath.List
	Err     string
}

// mathSpan is the formula n in a line of text of style: a widget the line
// sets on its baseline, in the text's colour, copied and found as it was
// written; its source while it comes,
// where it is not TeX, and where the host is no MathHost.
func (r *mdRenderer) mathSpan(n *mathInline, style mdStyle) widget.TextSpan {
	size := cmp.Or(style.size, mdBodySize)
	code := style
	code.code = true
	mh, ok := r.host.(MathHost)
	if !ok {
		return code.span(n.source)
	}
	f := mh.Math(n.tex, n.display)
	ink := color.Color(skin.Fg)
	switch {
	case style.link != "":
		ink = skin.AccentBright
	case style.text.Color != nil:
		ink = style.text.Color
	}
	return widget.WidgetSpan(ggui.View(f, func(v Formula) ggui.Widget {
		if v.List != nil {
			return surface.Widget(texmath.View(v.List, size*mathScale, ink).Named(n.tex))
		}
		src := widget.RichText(code.span(n.source)).Size(size)
		if v.Err != "" {
			return ui.Tooltip(src, v.Err)
		}
		return src
	})).Alt(n.source)
}

// math is a formula on lines of its own: centred, scrolling sideways where
// it is wider than the page, and selected, copied and found as its TeX
// between dollars, a paragraph of one widget. block, its source, shows while it is laid
// out, with what is wrong with it where it is not TeX, and alone where the
// host is no MathHost or the formula is not closed: one still being
// written is no TeX yet, and would be refused at every word.
func (r *mdRenderer) math(tex string, closed bool, block func() ggui.Widget) ggui.Widget {
	mh, ok := r.host.(MathHost)
	if !ok || !closed {
		return block()
	}
	f := mh.Math(tex, true)
	written := "$$" + tex + "$$"
	r.noteText(written, true)
	return ggui.View(f, func(v Formula) ggui.Widget {
		switch {
		case v.List != nil:
			view := texmath.View(v.List, mdBodySize*mathScale, skin.Fg).Named(tex)
			line := widget.RichText(widget.WidgetSpan(surface.Widget(view)).Alt(written)).NoWrap().Selectable()
			return surface.Widget(&centred{child: widget.Padding(line, 4, 0, 4, 0)})
		case v.Err == "":
			return block()
		}
		why := widget.Text(v.Err).Size(12).Color(skin.DiffRemoved).Selectable()
		return widget.Column(block(), why).Gap(6).Stretch()
	})
}

// fenceClosed reports whether the fenced code block n is whole, which the
// parser does not say: its closing fence follows it, or, where a quote or a
// list it is in ends without one, another block does. One that runs to the
// end of the source may still be being written.
func (r *mdRenderer) fenceClosed(n *ast.FencedCodeBlock) bool {
	lines := n.Lines()
	if lines.Len() == 0 {
		return false
	}
	for b := ast.Node(n); b != nil; b = b.Parent() {
		if b.NextSibling() != nil {
			return true
		}
	}
	return len(bytes.Trim(r.src[lines.At(lines.Len()-1).Stop:], " \t\r\n>")) > 0
}

// centred sets its child in the middle of the width there is, or, where
// the child is wider, at its start, scrolling sideways.
type centred struct {
	child  ggui.Widget
	scroll ggui.Widget // child scrolling sideways, made when it is first too wide
	shown  ggui.Widget // child or scroll, as laid out
	size   ggui.Size
	x      float64
}

func (c *centred) Layout(cs ggui.Constraints, env ggui.Env) ggui.Size {
	c.shown, c.x = c.child, 0
	c.size = ggui.MeasureWidget(c.child, ggui.Loose(ggui.Sz(math.Inf(1), cs.MaxH)), env)
	if c.size.W > cs.MaxW {
		if c.scroll == nil {
			c.scroll = skin.Scroll(c.child).Horizontal()
		}
		c.shown = c.scroll
		c.size = ggui.MeasureWidget(c.shown, ggui.Loose(ggui.Sz(cs.MaxW, cs.MaxH)), env)
	} else if !math.IsInf(cs.MaxW, 1) {
		c.x = (cs.MaxW - c.size.W) / 2
	}
	return cs.Constrain(ggui.Sz(max(c.size.W+2*c.x, cs.MinW), c.size.H))
}

func (c *centred) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(c.shown, ggui.Rct(ggui.Pt(r.Origin.X+c.x, r.Origin.Y), c.size))
}
