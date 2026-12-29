// Package uikit provides shared, theme-aware UI primitives used by both native
// GUI panels and plugin/agent blockview renderers.
package uikit

import (
	"image/color"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/iconset"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
)

// Washed wraps child in a theme-aware soft colour wash surface.
func Washed(child ggui.Widget, c color.Color, radius float64) *ui.WashedWidget {
	return ui.Washed(child, c, radius)
}

// Pill renders label in colour c over a soft wash pill of c.
func Pill(label string, c color.Color) ggui.Widget {
	return ui.Pill(label, c)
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
