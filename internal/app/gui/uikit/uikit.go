// Package uikit provides shared, theme-aware UI primitives used by both native
// GUI panels and plugin/agent blockview renderers.
package uikit

import (
	"image/color"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/iconset"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// WashedSurface fills behind Child with a soft wash of Color in the active
// theme, rounded to Radius (or a pill when Radius <= 0).
type WashedSurface struct {
	Child  ggui.Widget
	Color  color.Color
	Radius float64
	tint   color.Color
}

// Tint returns the last resolved wash color from Layout.
func (w *WashedSurface) Tint() color.Color { return w.tint }

func (w *WashedSurface) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w.tint = color.Transparent
	if col := ggui.ResolveColor(w.Color, env); col != nil {
		w.tint = uitheme.Fade(col, float64(0x2B)/255)
	}
	return ggui.MeasureWidget(w.Child, c, env)
}

func (w *WashedSurface) Paint(dst *ggui.Canvas, r ggui.Rect) {
	rad := w.Radius
	if rad <= 0 {
		rad = r.Size.H / 2
	}
	dst.FillRoundRect(r, rad, w.tint)
	dst.Paint(w.Child, r)
}

// Washed wraps child in a theme-aware soft colour wash surface.
func Washed(child ggui.Widget, c color.Color, radius float64) ggui.Widget {
	return surface.Widget(&WashedSurface{Child: child, Color: c, Radius: radius})
}

// Pill renders label in colour c over a soft wash pill of c.
func Pill(label string, c color.Color) ggui.Widget {
	return Washed(
		widget.Box(widget.Text(label).Size(10.5).Weight(ggui.WeightMedium).Color(c).NoWrap()).Pad(2, 7),
		c, 0,
	)
}

// Chip renders a monospace machine identifier (commit hash, branch, item ID).
func Chip(text string) ggui.Widget {
	return widget.Box(widget.Text(text).Size(10.5).Font(ggui.DefaultMonoFont()).Color(skin.Muted).NoWrap().Ellipsis()).
		Pad(1, 5).Radius(4).Fill(skin.Surface2).MaxWidth(140)
}

// ListRow renders an interactive panel list row with ghost hover highlight.
func ListRow(content ggui.Widget, name string, onTap func()) ggui.Widget {
	return widget.Box(ui.ButtonWith(content, signal.Action(onTap)).Ghost().Pad(6, 8).Radius(8).Name(name)).Pad(1, 6)
}

// EmptyNote renders a centered empty-state message with an optional icon glyph.
func EmptyNote(glyph, text string) ggui.Widget {
	rows := []ggui.Widget{widget.Text(text).Size(12.5).Color(skin.Muted)}
	if glyph != "" {
		rows = append([]ggui.Widget{iconset.Icon(glyph).Size(22).Color(skin.ExtraMuted)}, rows...)
	}
	return widget.Center(widget.Column(rows...).Gap(8).Align(widget.AlignCenter))
}
