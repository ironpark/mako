package gui

import (
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

const defaultTab = 4

// codeLineRange is the byte range [start, end) of one line inside expanded src.
type codeLineRange struct {
	start, end int
}

// codeLine is one line of highlighted code: its byte offset in src, its text
// (excluding the line break), and the normalized style spans overlapping it.
type codeLine struct {
	start  int
	text   string
	styles []styleSpan
}

// Each block has its own parser and notification signal. Both live as long
// as the keyed chat row, even when a new token rebuilds its Markdown.
type codeBlocks map[int]*codeSyntax

type codeSyntax struct {
	*docSyntax
	ready *ggui.StateValue[int]
	gen   int
}

func (blocks codeBlocks) syntax(n int, m *model, l language) *codeSyntax {
	if prev := blocks[n]; prev != nil && prev.lang.Key == l.Key && prev.gen == m.ext.langGen {
		return prev
	}
	hl := &codeSyntax{docSyntax: m.syntaxFor(l), ready: ggui.State(0), gen: m.ext.langGen}
	hl.wake = func() {
		if post := m.post; post != nil {
			post(func() { signal.Set(hl.ready, signal.Peek(hl.ready)+1) })
		}
	}
	if blocks != nil {
		blocks[n] = hl
	}
	return hl
}

// codeText is src as selectable, virtualized lines of code, highlighted in l
// when has is true, its tabs stopping as in the editor.
func codeText(m *model, src string, l language, has bool, size float64) *widget.LinesWidget[codeLine, int] {
	return codeBlocks(nil).text(0, m, src, l, has, size)
}

func (blocks codeBlocks) text(n int, m *model, src string, l language, has bool, size float64) *widget.LinesWidget[codeLine, int] {
	tab := defaultTab
	var hl *codeSyntax
	if has && m != nil {
		hl = blocks.syntax(n, m, l)
		tab = pick(l.TabSize > 0, l.TabSize, tab)
	}
	src = strings.TrimSuffix(expandTabs(src, tab), "\n")
	ranges := splitCodeRanges(src)
	var lines ggui.Readable[[]codeLine]
	if hl == nil {
		lines = ggui.Const(splitCodeLines(src, ranges, nil))
	} else {
		lines = ggui.Derived(func(read ggui.Read) []codeLine {
			read.Get(hl.ready)
			return splitCodeLines(src, ranges, hl.colors(src, m.themePalette()))
		})
	}
	lineHeight := 1.2
	if m != nil && m.Prefs != nil {
		lineHeight = max(signal.Peek(m.Prefs).LineHeight, 1.2)
	}
	return widget.Lines(lines, codeLineSpans).Style(ggui.TextStyle{
		Font:       ggui.DefaultMonoFont(),
		Size:       size,
		LineHeight: lineHeight,
	})
}

// splitCodeRanges returns the byte range [start, end) of each '\n'-separated
// line in src.
func splitCodeRanges(src string) []codeLineRange {
	out := make([]codeLineRange, 0, strings.Count(src, "\n")+1)
	start := 0
	for i := 0; i < len(src); i++ {
		if src[i] == '\n' {
			out = append(out, codeLineRange{start: start, end: i})
			start = i + 1
		}
	}
	out = append(out, codeLineRange{start: start, end: len(src)})
	return out
}

// normalizeStyleSpans clips or drops overlapping spans so the result is
// strictly disjoint and ordered by both Start and End, matching colorSpans.
// When styles are already disjoint it returns styles without allocating.
func normalizeStyleSpans(styles []styleSpan) []styleSpan {
	at := 0
	clean := true
	for _, s := range styles {
		if s.Start < at || s.Start >= s.End {
			clean = false
			break
		}
		at = s.End
	}
	if clean {
		return styles
	}
	out := make([]styleSpan, 0, len(styles))
	at = 0
	for _, s := range styles {
		start, end := max(s.Start, at), s.End
		if start >= end {
			continue
		}
		out = append(out, styleSpan{Start: start, End: end, Color: s.Color})
		at = end
	}
	return out
}

// splitCodeLines attaches each line's overlapping sub-slice of styles in a
// single linear pass, supporting multi-line spans without allocating per line.
func splitCodeLines(src string, ranges []codeLineRange, styles []styleSpan) []codeLine {
	styles = normalizeStyleSpans(styles)
	out := make([]codeLine, len(ranges))
	lo := 0
	for i, r := range ranges {
		for lo < len(styles) && styles[lo].End <= r.start {
			lo++
		}
		hi := lo
		for hi < len(styles) && styles[hi].Start < r.end {
			hi++
		}
		var lineStyles []styleSpan
		if lo < hi {
			lineStyles = styles[lo:hi]
		}
		out[i] = codeLine{
			start:  r.start,
			text:   src[r.start:r.end],
			styles: lineStyles,
		}
	}
	return out
}

// codeLineSpans renders one codeLine as colored TextSpans, clipping multi-line
// style spans to the line's bounds.
func codeLineSpans(ln codeLine) []widget.TextSpan {
	if len(ln.styles) == 0 || len(ln.text) == 0 {
		return []widget.TextSpan{widget.Span(ln.text)}
	}
	var out []widget.TextSpan
	at := 0
	endOfLine := len(ln.text)
	for _, s := range ln.styles {
		start := max(s.Start-ln.start, at)
		end := min(s.End-ln.start, endOfLine)
		if start >= end {
			continue
		}
		if start > at {
			out = append(out, widget.Span(ln.text[at:start]))
		}
		out = append(out, widget.Span(ln.text[start:end]).Color(s.Color))
		at = end
	}
	if at < endOfLine {
		out = append(out, widget.Span(ln.text[at:]))
	}
	if len(out) == 0 {
		return []widget.TextSpan{widget.Span(ln.text)}
	}
	return out
}

// expandTabs puts spaces in place of tabs, stopping every tab columns.
func expandTabs(s string, tab int) string {
	if !strings.Contains(s, "\t") {
		return s
	}
	var b strings.Builder
	col := 0
	for _, r := range s {
		switch r {
		case '\t':
			n := tab - col%tab
			b.WriteString(strings.Repeat(" ", n))
			col += n
		case '\n':
			b.WriteRune(r)
			col = 0
		default:
			b.WriteRune(r)
			col += runeCells(r)
		}
	}
	return b.String()
}
