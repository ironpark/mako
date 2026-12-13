package gui

import (
	"image/color"
	"slices"
	"strings"

	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/mako/internal/app/gui/skin"
)

// Chips decorate byte ranges in the real draft. Selection, clipboard, history
// and the agent all see the original path, including shell quoting.
type mentionChips struct {
	text   string
	ranges []widget.TextColor
}

func (c *mentionChips) add(text string, start int, token string, dir bool) {
	if start > len(text) || !strings.HasPrefix(text[start:], token) {
		return
	}
	end := start + len(token)
	c.sync(text)
	c.text = text
	i := 0
	for i < len(c.ranges) && c.ranges[i].End <= start {
		i++
	}
	j := i
	for j < len(c.ranges) && c.ranges[j].Start < end {
		j++
	}
	col := skin.AccentBright
	if dir {
		col = skin.HueBlue
	}
	c.ranges = slices.Replace(c.ranges, i, j, widget.TextColor{Start: start, End: end, Color: col})
}

// Keep chips on either side of an edit. Editing a path itself turns it
// back into ordinary text, so it can be completed again.
func (c *mentionChips) sync(text string) {
	if len(c.ranges) == 0 || text == c.text {
		return
	}
	c.ranges = c.adjust(text, c.ranges[:0])
	c.text = text
	if len(c.ranges) == 0 {
		c.text = ""
	}
}

func (c *mentionChips) adjust(text string, out []widget.TextColor) []widget.TextColor {
	old := c.text
	i := 0
	for i < min(len(old), len(text)) && old[i] == text[i] {
		i++
	}
	delta := len(text) - len(old)
	j := len(old)
	for j > i && j+delta > i && old[j-1] == text[j+delta-1] {
		j--
	}
	for _, r := range c.ranges {
		switch {
		case r.End <= i:
		case r.Start >= j:
			r.Start += delta
			r.End += delta
		default:
			continue
		}
		out = append(out, r)
	}
	return out
}

// IME preedit is shown in the editor before it is committed to the draft.
func (c *mentionChips) colors(shown string) []widget.TextColor {
	if len(c.ranges) == 0 || shown == c.text {
		return c.ranges
	}
	return c.adjust(shown, nil)
}

// Only the backgrounds are painted over the native editor. Its glyphs,
// caret, selection and IME underline stay in place.
func chipSpans(text string, chips []widget.TextColor) []widget.TextSpan {
	var spans []widget.TextSpan
	last := 0
	for _, chip := range chips {
		if last < chip.Start {
			spans = append(spans, widget.Span(text[last:chip.Start]).Color(color.Transparent))
		}
		tint := skin.AccentBright
		if chip.Color == skin.HueBlue {
			tint = skin.HueBlue
		}
		spans = append(spans, widget.Span(text[chip.Start:chip.End]).Color(color.Transparent).
			Background(tint.Alpha(.15)).Border(1, tint.Alpha(.32)).Radius(5))
		last = chip.End
	}
	if last < len(text) {
		spans = append(spans, widget.Span(text[last:]).Color(color.Transparent))
	}
	return spans
}
