package gui

import (
	"image/color"

	"github.com/ironpark/ggui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// What the right panel's lists share: a state said as a word on a wash of
// its colour, a name of the machine's kind, a hash or a branch, set apart
// as a chip, and a glyph over the words where a list has nothing in it.

// pill is a state in a word: label in its colour, on a faint wash of it.
func pill(label string, c color.Color) ggui.Widget {
	return surface.Widget(&washed{child: widget.Box(widget.Text(label).Size(10.5).Weight(ggui.WeightMedium).Color(c).NoWrap()).Pad(2, 7), color: c})
}

// washed fills behind its child, rounded to a pill (or radius when > 0), with its colour faint.
type washed struct {
	child  ggui.Widget
	color  color.Color
	radius float64
	tint   color.Color // the wash, under the theme it was laid out in
}

func (w *washed) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	// A colour the theme in force does not have washes nothing.
	w.tint = color.Transparent
	if col := ggui.ResolveColor(w.color, env); col != nil {
		w.tint = uitheme.Fade(col, float64(0x2B)/255)
	}
	return ggui.MeasureWidget(w.child, c, env)
}

func (w *washed) Paint(dst *ggui.Canvas, r ggui.Rect) {
	rad := w.radius
	if rad <= 0 {
		rad = r.Size.H / 2
	}
	dst.FillRoundRect(r, rad, w.tint)
	dst.Paint(w.child, r)
}

// chip sets apart a name of the machine's kind: a commit's hash, a branch,
// an item's number.
func chip(text string) ggui.Widget {
	return widget.Box(widget.Text(text).Size(10.5).Font(ggui.DefaultMonoFont()).Color(skin.Muted).NoWrap().Ellipsis()).
		Pad(1, 5).Radius(4).Fill(skin.Surface2).MaxWidth(140)
}

// emptyNote says a list has nothing in it: a quiet glyph, if one is named,
// over the words, in the middle of where the list would be.
func emptyNote(glyph, text string) ggui.Widget {
	rows := []ggui.Widget{muted(widget.Text(text).Size(12.5))}
	if glyph != "" {
		rows = append([]ggui.Widget{icon(glyph).Size(22).Color(skin.ExtraMuted)}, rows...)
	}
	return widget.Center(widget.Column(rows...).Gap(8).Align(widget.AlignCenter))
}
