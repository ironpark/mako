package gui

import (
	"image/color"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
)

// Numbered lines keep their numbers in a column of their own, outside the
// scroll the lines take sideways: a long line scrolled to its end still
// says which line it is.

// gutterWidth is how wide the column of numbers is, its gap included.
const gutterWidth = 44

// pinnedLines is body, lines of style, beside nums, a number a line in the
// same style: the numbers stay put while body scrolls sideways.
func pinnedLines(nums []string, style ggui.TextStyle, body ggui.Widget) ggui.Widget {
	gutter := widget.Box(widget.Text(strings.Join(nums, "\n")).Style(style).Color(skin.ExtraMuted).Align(1)).
		Width(gutterWidth).Pad(0, 10, 0, 0)
	return widget.Row(gutter, widget.Expanded(skin.Scroll(body).Horizontal())).Align(widget.AlignStart).Stretch()
}

// pinnedRow is a row of pinnedRows: its number, "" for none, what it
// shows, how tall it is, its fill, and what a tap on it does.
type pinnedRow struct {
	num  string
	body ggui.Widget
	h    float64
	fill color.Color
	tap  func()
}

// pinnedRows lays rows out a row a line, their numbers in a column that
// stays put while the rest scroll sideways together. Each row is as tall
// as it says, the number beside it as tall, so the two columns keep line.
func pinnedRows(rows []pinnedRow, style ggui.TextStyle) ggui.Widget {
	nums := make([]ggui.Widget, len(rows))
	bodies := make([]ggui.Widget, len(rows))
	for i, r := range rows {
		num := widget.Box(widget.Text(r.num).Style(style).Color(skin.ExtraMuted).NoWrap().Align(1)).
			Width(gutterWidth).Height(r.h).Pad(0, 10, 0, 0)
		body := widget.Box(r.body).Height(r.h)
		if r.fill != nil {
			num, body = num.Fill(r.fill), body.Fill(r.fill)
		}
		var n, b ggui.Widget = num, body
		if r.tap != nil {
			n = widget.Tap(num, signal.Action(r.tap)).Cursor(ggui.CursorShapePointer)
			b = widget.Tap(body, signal.Action(r.tap)).Cursor(ggui.CursorShapePointer)
		}
		nums[i], bodies[i] = n, b
	}
	return widget.Row(
		widget.Column(nums...),
		widget.Expanded(skin.Scroll(widget.Column(bodies...).Stretch()).Horizontal()),
	).Align(widget.AlignStart).Stretch()
}
