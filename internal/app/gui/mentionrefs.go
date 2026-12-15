package gui

import (
	"image/color"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/skin"
)

// The editor lays out short labels, while the draft used for sending and
// history contains full, quoted paths. Offsets always refer to the editor.
type mentionRef struct {
	start, end int
	path       string
}

func mentionLabel(path string) string {
	name := baseName(path)
	if strings.HasSuffix(path, "/") {
		name += "/"
	}
	return "@" + name
}

type mentionRefs struct {
	text, draft string
	ranges      []mentionRef
	pending     *mentionRef
}

func (c *mentionRefs) display(draft string) string {
	if draft == c.draft {
		return c.text
	}
	return draft
}

func (c *mentionRefs) binding(draft ggui.Binding[string], caret func() int) ggui.Binding[string] {
	return ggui.Bind(func(read ggui.Read) string {
		return c.display(read.Get(draft))
	}, func(turn ggui.UI, text string) {
		c.sync(turn.Peek(draft))
		// Expose the edit to EditingState before reading its caret so the
		// input does not interpret the previous label as a pending write.
		old := c.text
		c.text = text
		if len(c.ranges) > 0 {
			c.ranges = c.adjust(old, text, caret(), c.ranges[:0])
		}
		if c.pending != nil {
			c.add(*c.pending)
		}
		c.draft = c.expand()
		turn.Set(draft, c.draft)
	})
}

func (c *mentionRefs) add(ref mentionRef) {
	i := 0
	for i < len(c.ranges) && c.ranges[i].end <= ref.start {
		i++
	}
	c.ranges = slices.Insert(c.ranges, i, ref)
}

func (c *mentionRefs) sync(draft string) {
	if draft != c.draft {
		c.text, c.draft = draft, draft
		c.ranges = nil
	}
}

func (c *mentionRefs) expand() string {
	if len(c.ranges) == 0 {
		return c.text
	}
	var b strings.Builder
	last := 0
	for _, r := range c.ranges {
		b.WriteString(c.text[last:r.start])
		b.WriteByte('@')
		b.WriteString(shellQuote(r.path))
		last = r.end
	}
	b.WriteString(c.text[last:])
	return b.String()
}

// A completion leaves the caret after a single space. Delete that separator
// with the ref, whether the caret is inside the label or just past it.
func (c *mentionRefs) deleteAt(input *widget.TextInputWidget, ev ggui.KeyEvent) bool {
	if len(c.ranges) == 0 || !plainKey(ev) || (ev.Key != ggui.KeyBackspace && ev.Key != ggui.KeyDelete) {
		return false
	}
	st := input.EditingState()
	if st.Text != c.text || st.Composing {
		return false
	}
	lo, hi := min(st.Anchor, st.Caret), max(st.Anchor, st.Caret)
	start, end := lo, hi
	for _, r := range c.ranges {
		after := r.end
		if after < len(st.Text) && st.Text[after] == ' ' {
			after++
		}
		var hit bool
		switch {
		case lo != hi:
			hit = lo < r.end && hi > r.start
		case ev.Key == ggui.KeyBackspace:
			hit = lo > r.start && lo <= after
		default:
			hit = lo >= r.start && lo < r.end
		}
		if hit {
			start, end = min(start, r.start), max(end, after)
		}
	}
	if start == lo && end == hi {
		return false
	}
	input.Select(start, end)
	input.Replace("")
	return true
}

// Preserve the refs on either side of an edit. A change inside a label
// makes it ordinary text again.
func (c *mentionRefs) adjust(old, text string, caret int, out []mentionRef) []mentionRef {
	// Identical labels can point at different paths. The edit ends at
	// the new caret, even when a longer prefix also happens to match.
	delta := len(text) - len(old)
	limit := min(len(old), len(text), caret, caret-delta)
	i := 0
	for i < limit && old[i] == text[i] {
		i++
	}
	j := len(old)
	for j > i && j+delta > i && old[j-1] == text[j+delta-1] {
		j--
	}
	for _, r := range c.ranges {
		switch {
		case r.end <= i:
		case r.start >= j:
			r.start += delta
			r.end += delta
		default:
			continue
		}
		out = append(out, r)
	}
	return out
}

// IME preedit is shown in the editor before it is committed to the draft.
func (c *mentionRefs) colors(shown string) []widget.TextColor {
	ranges := c.ranges
	if len(ranges) == 0 {
		return nil
	}
	if shown != c.text {
		ranges = c.adjust(c.text, shown, len(shown), nil)
	}
	colors := make([]widget.TextColor, len(ranges))
	for i, r := range ranges {
		tint := skin.AccentBright
		if strings.HasSuffix(r.path, "/") {
			tint = skin.HueBlue
		}
		colors[i] = widget.TextColor{Start: r.start, End: r.end, Color: tint}
	}
	return colors
}

// A second pass in the same face adds weight without changing the editor's
// glyph advances, line breaks or caret positions.
func mentionSpans(text string, refs []widget.TextColor) []widget.TextSpan {
	var spans []widget.TextSpan
	last := 0
	for _, ref := range refs {
		if last < ref.Start {
			spans = append(spans, widget.Span(text[last:ref.Start]).Color(color.Transparent))
		}
		spans = append(spans, widget.Span(text[ref.Start:ref.End]).Color(ref.Color))
		last = ref.End
	}
	if last < len(text) {
		spans = append(spans, widget.Span(text[last:]).Color(color.Transparent))
	}
	return spans
}
