package blockview

import (
	"image/color"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/ui/icons"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/iconset"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
)

// T is s in the window's language; see package i18n.
func T(s string) string { return i18n.T(s) }

// Tf is fmt.Sprintf with the format translated.
func Tf(format string, args ...any) string { return i18n.Tf(format, args...) }

func icon(name string) *icons.Widget { return iconset.Icon(name) }

func muted(t *widget.TextWidget) *widget.TextWidget { return t.Color(skin.Muted) }

func hline() ggui.Widget { return ui.Divider() }

func pick[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}

// washed puts a soft wash of its colour behind its child, in the theme in
// force. radius is the corner radius; 0 rounds the ends into a pill.
type washed struct {
	child  ggui.Widget
	color  color.Color
	radius float64
	tint   color.Color // the wash, under the theme it was laid out in
}

func (w *washed) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	if col := ggui.ResolveColor(w.color, env); col != nil {
		w.tint = uitheme.Fade(col, float64(0x2B)/255)
	} else {
		w.tint = color.Transparent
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

// listRow is a row of a panel's list that does something when tapped: lit
// rounded under the pointer, inset from the panel's edges.
func listRow(content ggui.Widget, name string, onTap func()) ggui.Widget {
	return widget.Box(ui.ButtonWith(content, signal.Action(onTap)).Ghost().Pad(6, 8).Radius(8).Name(name)).Pad(1, 6)
}
