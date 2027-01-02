// Package codeedit provides a monospaced, rope-backed code editor widget.
package codeedit

import (
	"image/color"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/ggui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"
	"golang.org/x/text/width"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/pkg/rope"
)

// codeEditor edits a file's text in a grid of monospaced cells: lines that
// do not wrap, numbered in a gutter, coloured by the spans its colors
// function gives, scrolling both ways.
//
// The text lives in a hidden TextInput, which does the editing: typing and
// the platform IME, deletes, word motion, the clipboard and undo. The
// editor draws it, places the caret from the pointer, and adds what a code
// editor does beyond a text field: Up and Down by column across tabs and
// wide characters, Page Up and Down, Enter keeping the line's indent, and
// Tab indenting the lines of a selection.
type Style struct {
	FontSize     float64
	LineHeight   float64
	CursorBlink  bool
	YieldChord   func(ev ggui.KeyEvent) bool
	InterceptKey func(ev ggui.KeyEvent) bool
	SuppressIME  func() bool
	SuppressText func() bool
	RouteText    func(text string, commit func(string)) bool
}

// Editor edits a file's text in a grid of monospaced cells.
type Editor struct {
	text        *ggui.StateValue[string]
	input       *widget.TextInputWidget
	readOnly    bool
	colors      ColorFunc // may be nil
	autoFocus   bool
	pendingLine int
	tabSize     int
	comment     string // the line comment ⌘/ toggles, as "// "
	style       func() Style
	// Caret is where the caret is, for a status bar: set after each key,
	// click and IME step that may have moved it.
	Caret *ggui.StateValue[CaretPos]

	focused          bool
	winBlurred       bool // tracks OS window blur to restart caret blink on focus return
	scrollX, scrollY float64
	// lastText and lastCaret are what the view was last scrolled to show,
	// so it follows the caret only when an edit or a motion moved it.
	lastText   string
	lastCaret  int
	goalCol    int // the column Up and Down keep to, or -1
	clicks     int
	lastClick  time.Time
	lastPos    ggui.Point
	dragFrom   int       // the selection's anchor while dragging, or -1
	blinkFrom  time.Time // the caret stays lit from here, after a key or a click
	caretLayer uint64    // the compositor's layer for the caret's blink, once asked

	rope      *rope.Rope
	linesText string
	widest    int // the longest line's length in bytes, which bounds its cells

	// In-file find state (byte ranges in st.Text, sorted top-to-bottom).
	findNeedle    string
	findMatches   [][2]int
	findCur       int // index into findMatches, or -1
	findText      string
	revealPending bool

	// From the last paint, in logical pixels.
	pal          skin.Palette
	ground       color.Color // the fill under the text, as termview's
	rect         ggui.Rect
	textX        float64 // where column 0 is, before scrolling
	cellW, lineH float64
	fontSize     float64
}

// CaretPos is the caret's line and column, from 1 and counted in
// characters, how many characters are selected, and how many lines the
// text has.
type CaretPos struct{ Line, Col, Selected, Lines int }

// styleSpan colours the bytes [Start, End) of a text.
type StyleSpan struct {
	Start, End int
	Color      color.Color
}

// ColorFunc is the spans that colour text under a palette, in order and
// apart. The bytes [from, to) are what shows: a span outside them may be
// left out.
type ColorFunc func(text string, from, to int, pal skin.Palette) []StyleSpan

const (
	editorPad         = 8  // above the first line and left of the text
	gutterGap         = 16 // between the line numbers and the text
	defaultTab        = 4
	wheelLines        = 3
	cursorRate        = 530 * time.Millisecond
	caretBlinkTimeout = 10 * time.Second
)

func New(text *ggui.StateValue[string], style func() Style) *Editor {
	e := &Editor{
		text:  text,
		input: widget.TextInput(text).NoWrap(),
		style: style, tabSize: defaultTab, goalCol: -1, dragFrom: -1, findCur: -1, pal: skin.Dark,
		Caret: ggui.State(CaretPos{Line: 1, Col: 1, Lines: 1}),
	}
	// A file opens at its start, where a text field would put the caret
	// at the end.
	e.input.Select(0, 0)
	return e
}

func (e *Editor) Widget() ggui.Widget {
	return ggui.Component(func(b ggui.Build) ggui.Widget {
		// Follow external text updates after TextInput's own observer syncs them,
		// applying any deferred GoToLine jump once the new text is active.
		b.Watch(e.text, func(_ ggui.UI, v string) ggui.Cleanup {
			if e.pendingLine > 0 && e.input.EditingState().Text == v {
				e.applyLine(e.pendingLine)
				return nil
			}
			e.Publish()
			return nil
		})
		return ggui.FromFuncs(e.Layout, e.Paint)
	})
}

// GoToLine puts the caret at the start of a line, from 1; the view
// follows it there. If text was updated in the bound signal but not yet
// observed by the underlying TextInput, the jump is deferred until it syncs.
func (e *Editor) GoToLine(line int) {
	if line <= 0 {
		return
	}
	if e.text != nil && e.input.EditingState().Text != signal.Peek(e.text) {
		e.pendingLine = line
		e.autoFocus = true
		return
	}
	e.applyLine(line)
}

// FindQuery starts or updates an incremental in-file search for needle,
// picking the first match at or after the start of the current selection
// (wrapping to the top if none follows) so incremental typing ("h" -> "ha" ->
// "hay") stays anchored on the current match. Returns 1-based match index and
// total match count, or (0, 0) when cleared or not found.
func (e *Editor) FindQuery(needle string) (at, count int) {
	if needle == "" {
		e.clearFind()
		return 0, 0
	}
	st := e.input.EditingState()
	e.findNeedle = needle
	e.findMatches = computeFindMatches(st.Text, needle)
	e.findText = st.Text
	if len(e.findMatches) == 0 {
		e.findCur = -1
		e.revealPending = false
		e.Publish()
		ggui.RepaintAll()
		return 0, 0
	}
	anchor := min(st.Anchor, st.Caret)
	idx := sort.Search(len(e.findMatches), func(i int) bool { return e.findMatches[i][0] >= anchor })
	if idx >= len(e.findMatches) {
		idx = 0
	}
	e.findCur = idx
	e.selectFindMatch(idx)
	return e.findCur + 1, len(e.findMatches)
}

// Find searches for needle top-to-bottom. When needle differs from the active
// query it behaves like FindQuery; when needle matches the active query it
// steps to the next (forward == true) or previous (forward == false) match
// with wrap-around. Returns 1-based match index and total match count.
func (e *Editor) Find(needle string, forward bool) (at, count int) {
	if needle == "" {
		e.clearFind()
		return 0, 0
	}
	if needle != e.findNeedle {
		return e.FindQuery(needle)
	}
	st := e.input.EditingState()
	e.syncFindMatches(st.Text)
	if len(e.findMatches) == 0 {
		e.findCur = -1
		e.revealPending = false
		e.Publish()
		ggui.RepaintAll()
		return 0, 0
	}
	if e.findCur < 0 || e.findCur >= len(e.findMatches) {
		if forward {
			e.findCur = 0
		} else {
			e.findCur = len(e.findMatches) - 1
		}
	} else if forward {
		e.findCur = (e.findCur + 1) % len(e.findMatches)
	} else {
		e.findCur = (e.findCur - 1 + len(e.findMatches)) % len(e.findMatches)
	}
	e.selectFindMatch(e.findCur)
	return e.findCur + 1, len(e.findMatches)
}

// FindRefresh recomputes matches for the active query after buffer edits
// without stealing focus or moving the user's caret.
func (e *Editor) FindRefresh() (at, count int) {
	if e.findNeedle == "" {
		return 0, 0
	}
	st := e.input.EditingState()
	e.syncFindMatches(st.Text)
	ggui.RepaintAll()
	if len(e.findMatches) == 0 || e.findCur < 0 {
		return 0, 0
	}
	return e.findCur + 1, len(e.findMatches)
}

// EndFind clears active find highlights while leaving the caret/selection at
// the last visited match so the user can edit immediately.
func (e *Editor) EndFind() {
	e.clearFind()
}

func (e *Editor) clearFind() {
	e.findNeedle = ""
	e.findMatches = nil
	e.findCur = -1
	e.findText = ""
	e.revealPending = false
	e.Publish()
	ggui.RepaintAll()
}

func (e *Editor) selectFindMatch(idx int) {
	m := e.findMatches[idx]
	e.input.Select(m[0], m[1])
	if e.rect.Size.H > 0 && e.cellW > 0 && e.lineH > 0 {
		st := e.input.EditingState()
		rpe := e.ensureRope(st.Text)
		numLines := rpe.Lines()
		digits := max(len(strconv.Itoa(numLines)), 3)
		gutterW := editorPad + float64(digits)*e.cellW + gutterGap
		view := ggui.Sz(e.rect.Size.W-gutterW-editorPad, e.rect.Size.H-editorPad)
		startLine := rpe.LineOf(m[0])
		startLS, startLE := lineSpan(rpe, st.Text, startLine)
		startCol := e.column(st.Text[startLS:startLE], m[0]-startLS)
		endLine := rpe.LineOf(m[1])
		endLS, endLE := lineSpan(rpe, st.Text, endLine)
		endCol := e.column(st.Text[endLS:endLE], m[1]-endLS)
		e.reveal(startLine, startCol, view)
		e.reveal(endLine, endCol, view)
		e.clampScroll(numLines, endCol, view)
	}
	e.revealPending = true
	e.Publish()
	ggui.RepaintAll()
}

func (e *Editor) syncFindMatches(text string) {
	if e.findNeedle == "" {
		e.findMatches = nil
		e.findCur = -1
		e.findText = ""
		return
	}
	if e.findText == text {
		return
	}
	prevLo := -1
	if e.findCur >= 0 && e.findCur < len(e.findMatches) {
		prevLo = e.findMatches[e.findCur][0]
	}
	e.findMatches = computeFindMatches(text, e.findNeedle)
	e.findText = text
	if len(e.findMatches) == 0 {
		e.findCur = -1
		return
	}
	anchor := prevLo
	if anchor < 0 {
		st := e.input.EditingState()
		anchor = min(st.Anchor, st.Caret)
	}
	idx := sort.Search(len(e.findMatches), func(i int) bool { return e.findMatches[i][0] >= anchor })
	if idx >= len(e.findMatches) {
		idx = len(e.findMatches) - 1
	}
	e.findCur = idx
}

func computeFindMatches(text, needle string) [][2]int {
	if needle == "" || text == "" {
		return nil
	}
	fm := gitref.NewFoldMatcher(needle)
	var out [][2]int
	for from := 0; from < len(text); {
		lo, hi := fm.Index(text, from)
		if lo < 0 || hi <= lo {
			break
		}
		out = append(out, [2]int{lo, hi})
		from = hi
	}
	return out
}

func (e *Editor) paintRangeBg(body *ggui.Canvas, line string, start, end, mLo, mHi int, colX func(int) float64, y float64, bg color.Color) {
	if mLo <= end && mHi > start && (mLo < end || mHi > end) {
		a := e.column(line, max(mLo, start)-start)
		b := e.column(line, min(mHi, end)-start)
		if mHi > end {
			b++
		}
		if b > a {
			body.FillRect(ggui.Rct(ggui.Pt(colX(a), y), ggui.Sz(float64(b-a)*e.cellW, e.lineH)), bg)
		}
	}
}

func findHighlightColors(pal skin.Palette) (passive, active color.RGBA) {
	base := pal.Surface0
	tint := pal.DotWaiting
	if base.A == 0 {
		if pal.Dark {
			base = skin.Dark.Surface0
		} else {
			base = skin.Light.Surface0
		}
	}
	if tint.A == 0 {
		if pal.Dark {
			tint = skin.Dark.DotWaiting
		} else {
			tint = skin.Light.DotWaiting
		}
	}
	if pal.Dark {
		return lerpRGBA(base, tint, 0.24), lerpRGBA(base, tint, 0.50)
	}
	return lerpRGBA(base, tint, 0.26), lerpRGBA(base, tint, 0.54)
}

func lerpRGBA(a, b color.RGBA, t float64) color.RGBA {
	mix := func(x, y uint8) uint8 {
		return uint8(math.Round(float64(x) + (float64(y)-float64(x))*t))
	}
	return color.RGBA{
		R: mix(a.R, b.R),
		G: mix(a.G, b.G),
		B: mix(a.B, b.B),
		A: 0xff,
	}
}

func (e *Editor) applyLine(line int) {
	e.pendingLine = 0
	r := e.ensureRope(e.input.EditingState().Text)
	at := r.LineStart(min(max(line-1, 0), r.Lines()-1))
	e.input.Select(at, at)
	e.autoFocus = true
	e.Publish()
}

// lineHeight is how far apart the editor's lines are.
func lineHeight(p Style) float64 { return math.Ceil(p.FontSize * max(p.LineHeight, 1.2)) }

// publish sets Caret from the editing state.
func (e *Editor) Publish() {
	st := e.input.EditingState()
	r := e.ensureRope(st.Text)
	caret := min(st.Caret, len(st.Text))
	li := r.LineOf(caret)
	lineStart := r.LineStart(li)
	lo, hi := min(st.Anchor, caret), max(st.Anchor, caret)
	signal.Set(e.Caret, CaretPos{
		Line:     li + 1,
		Col:      utf8.RuneCountInString(st.Text[lineStart:caret]) + 1,
		Selected: utf8.RuneCountInString(st.Text[min(lo, len(st.Text)):min(hi, len(st.Text))]),
		Lines:    r.Lines(),
	})
}

// ReadOnly shows the text without taking edits; it still selects and
// copies.
func (e *Editor) ReadOnly(v bool) *Editor { e.readOnly = v; return e }

// Colors sets what colours the text.
func (e *Editor) Colors(fn ColorFunc) *Editor {
	e.colors = fn
	return e
}

// Comment sets the line comment ⌘/ puts before lines and takes away.
func (e *Editor) Comment(prefix string) *Editor { e.comment = prefix; return e }

// TabSize sets how many cells apart tab stops are.
func (e *Editor) TabSize(n int) *Editor {
	if n > 0 {
		e.tabSize = n
	}
	return e
}

// OnChange runs fn with the text after every edit.
func (e *Editor) OnChange(fn func(string)) *Editor { e.input.OnChange(fn); return e }

// AutoFocus takes the keyboard on the first paint.
func (e *Editor) AutoFocus(v bool) *Editor { e.autoFocus = v; return e }

func (e *Editor) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	if e.pendingLine > 0 && (e.text == nil || e.input.EditingState().Text == signal.Peek(e.text)) {
		e.applyLine(e.pendingLine)
	}
	if p, ok := uitheme.Of(env).Get(skin.Key); ok {
		e.pal = p
	}
	e.ground = ggui.ResolveColor(skin.Surface0, env)
	e.input.Style(ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: e.style().FontSize})
	// Painted only through PaintCustom, which wants it laid out first.
	e.input.Layout(ggui.Loose(c.Max()), env)
	return c.Max()
}

// ensureRope maintains a balanced SumTree rope of text using incremental
// structural edits, avoiding O(N) rebuilds on every keystroke or frame.
func (e *Editor) ensureRope(s string) *rope.Rope {
	if e.rope != nil && s == e.linesText {
		return e.rope
	}
	prev := e.linesText
	if e.rope == nil {
		e.rope = rope.New(s)
	} else {
		pre, suf := ropeEditBounds(prev, s)
		if pre == 0 && suf == 0 {
			e.rope = rope.New(s)
		} else {
			e.rope = e.rope.Replace(pre, len(prev)-suf, s[pre:len(s)-suf])
		}
	}
	e.linesText = s
	e.widest = e.rope.LongestLine()
	return e.rope
}

// lineSpan is the byte range of line i of text without its line break. The
// rope ends a line at its "\n", so where lines end in CR LF the "\r" before
// it belongs to the break and not to the line.
func lineSpan(r *rope.Rope, text string, i int) (start, end int) {
	start, end = r.LineStart(i), r.LineEnd(i)
	if end > start && end < len(text) && text[end-1] == '\r' {
		end--
	}
	return start, end
}

// lineBreak is what ends line i of text, and so what a break put in it is:
// the last line, which nothing ends, has the break of the one before it.
func lineBreak(r *rope.Rope, text string, i int) string {
	if i > 0 && i == r.Lines()-1 {
		i--
	}
	if _, end := lineSpan(r, text, i); end < len(text) && text[end] == '\r' {
		return "\r\n"
	}
	return "\n"
}

// ropeEditBounds finds non-overlapping common prefix and suffix byte lengths of
// prev and next aligned to valid UTF-8 rune boundaries.
func ropeEditBounds(prev, next string) (pre, suf int) {
	limit := min(len(prev), len(next))
	for pre < limit && prev[pre] == next[pre] {
		pre++
	}
	for pre > 0 && ((pre < len(prev) && !utf8.RuneStart(prev[pre])) || (pre < len(next) && !utf8.RuneStart(next[pre]))) {
		pre--
	}
	maxSuf := limit - pre
	for suf < maxSuf && prev[len(prev)-1-suf] == next[len(next)-1-suf] {
		suf++
	}
	for suf > 0 && (!utf8.RuneStart(prev[len(prev)-suf]) || !utf8.RuneStart(next[len(next)-suf])) {
		suf--
	}
	return pre, suf
}

// runeCells is how many cells r takes: two for a wide character, none for
// a combining mark.
func RuneCells(r rune) int {
	switch {
	case r < 0x300:
		return 1
	case unicode.Is(unicode.Mn, r) || r == 0x200d || (r >= 0xfe00 && r <= 0xfe0f):
		return 0
	}
	switch width.LookupRune(r).Kind() {
	case width.EastAsianWide, width.EastAsianFullwidth:
		return 2
	}
	if r >= 0x1f300 && r <= 0x1faff {
		return 2 // emoji
	}
	return 1
}

// column is the cell line[:at] ends at, tabs stopping every tabSize.
func (e *Editor) column(line string, at int) int {
	col := 0
	for _, r := range line[:min(at, len(line))] {
		if r == '\t' {
			col += e.tabSize - col%e.tabSize
			continue
		}
		col += RuneCells(r)
	}
	return col
}

// offsetAtColumn is the byte offset in line nearest the cell boundary
// col, which a character takes only before or after itself, and a mark
// joined to one never apart from it.
func (e *Editor) offsetAtColumn(line string, col int) int {
	c := 0
	for i, r := range line {
		w := RuneCells(r)
		if r == '\t' {
			w = e.tabSize - c%e.tabSize
		}
		if w == 0 {
			continue
		}
		if col <= c+w/2 {
			return i
		}
		c += w
	}
	return len(line)
}

func (e *Editor) Paint(dst *ggui.Canvas, r ggui.Rect) {
	p := e.style()
	e.rect = r
	fillGround(dst, r, e.ground)
	dst.HitKey(r, e)
	dst.HitPointer(r, e)
	dst.HitCursor(r, ggui.CursorShapeText)
	if e.autoFocus {
		e.autoFocus = false
		dst.RequestFocus(e)
	}
	font := ggui.DefaultMonoFont()
	e.fontSize = p.FontSize
	e.cellW = cellWidth(dst.TextWidth("M", font, p.FontSize), dst.Scale())
	e.lineH = lineHeight(p)
	if e.cellW <= 0 {
		return
	}
	st := e.input.EditingState()
	text := st.Text
	e.syncFindMatches(text)
	rpe := e.ensureRope(text)
	numLines := rpe.Lines()
	digits := max(len(strconv.Itoa(numLines)), 3)
	gutterW := editorPad + float64(digits)*e.cellW + gutterGap
	e.textX = r.Origin.X + gutterW
	view := ggui.Sz(r.Size.W-gutterW-editorPad, r.Size.H-editorPad)

	caretLine := rpe.LineOf(st.Caret)
	caretLineStart, caretLineEnd := lineSpan(rpe, text, caretLine)
	caretCol := e.column(text[caretLineStart:caretLineEnd], st.Caret-caretLineStart)
	if st.Caret != e.lastCaret || text != e.lastText || e.revealPending {
		e.reveal(caretLine, caretCol, view)
		e.lastCaret, e.lastText = st.Caret, text
		e.revealPending = false
	}
	e.clampScroll(numLines, caretCol, view)

	first := int(e.scrollY / e.lineH)
	last := min(int((e.scrollY+view.H)/e.lineH)+1, numLines-1)
	y0 := r.Origin.Y + editorPad - e.scrollY
	lineY := func(i int) float64 { return y0 + float64(i)*e.lineH }
	textTop := (e.lineH - p.FontSize*1.2) / 2 // the glyphs centred in the line

	clip := dst.Clip(r)
	body := clip.Clip(ggui.Rct(ggui.Pt(e.textX, r.Origin.Y), ggui.Sz(r.Size.W-gutterW, r.Size.H)))
	x0 := e.textX - e.scrollX
	colX := func(c int) float64 { return x0 + float64(c)*e.cellW }

	lo, hi := min(st.Anchor, st.Caret), max(st.Anchor, st.Caret)
	if st.Composing {
		lo, hi = st.Caret, st.Caret
	}
	if e.focused && lo == hi {
		body.FillRect(ggui.Rct(ggui.Pt(e.textX, lineY(caretLine)), ggui.Sz(r.Size.W, e.lineH)), e.pal.Surface1)
	}
	var spans []StyleSpan
	if e.colors != nil {
		_, to := lineSpan(rpe, text, last)
		spans = e.colors(text, rpe.LineStart(max(first, 0)), to, e.pal)
	}
	passiveBg, activeBg := findHighlightColors(e.pal)
	mi := 0
	if len(e.findMatches) > 0 && first >= 0 && first < numLines {
		firstStart := rpe.LineStart(first)
		mi = sort.Search(len(e.findMatches), func(k int) bool { return e.findMatches[k][1] > firstStart })
	}
	for i := max(first, 0); i <= last; i++ {
		start, end := lineSpan(rpe, text, i)
		line := text[start:end]
		y := lineY(i)
		// Passive find matches behind selection and text, even when unfocused.
		for mi < len(e.findMatches) && e.findMatches[mi][1] <= start {
			mi++
		}
		activeOnLine := false
		for k := mi; k < len(e.findMatches); k++ {
			m := e.findMatches[k]
			if m[0] > end {
				break
			}
			if k == e.findCur {
				activeOnLine = true
				continue
			}
			e.paintRangeBg(body, line, start, end, m[0], m[1], colX, y, passiveBg)
		}
		// The selection, running past the line's end when it goes on.
		if lo < hi && lo <= end && hi >= start {
			a := e.column(line, max(lo, start)-start)
			b := e.column(line, min(hi, end)-start)
			if hi > end {
				b++
			}
			body.FillRect(ggui.Rct(ggui.Pt(colX(a), y), ggui.Sz(float64(b-a)*e.cellW, e.lineH)), e.pal.Selection)
		}
		// Active find match on top of selection so it stays distinct even when unfocused.
		if activeOnLine && e.findCur >= 0 && e.findCur < len(e.findMatches) {
			m := e.findMatches[e.findCur]
			e.paintRangeBg(body, line, start, end, m[0], m[1], colX, y, activeBg)
		}
		e.paintLine(body, line, start, spans, x0, y+textTop)
		num := strconv.Itoa(i + 1)
		fg := e.pal.ExtraMuted
		if i == caretLine {
			fg = e.pal.Muted
		}
		clip.DrawTextCells(num, ggui.TextStyle{Font: font, Size: p.FontSize, Color: fg},
			ggui.Pt(e.textX-gutterGap-float64(len(num))*e.cellW, y+textTop), e.cellW)
	}
	caret := ggui.Rct(ggui.Pt(colX(caretCol), lineY(caretLine)), ggui.Sz(2, e.lineH))
	if st.Composing && st.CompStart >= caretLineStart {
		// The composition, which is in the text shown, is underlined.
		line := text[caretLineStart:caretLineEnd]
		a := e.column(line, st.CompStart-caretLineStart)
		b := e.column(line, st.CompEnd-caretLineStart)
		body.FillRect(ggui.Rct(ggui.Pt(colX(a), lineY(caretLine)+e.lineH-2), ggui.Sz(float64(b-a)*e.cellW, 1)), e.pal.Fg)
	}
	if e.focused && !e.readOnly {
		e.paintCaret(body, caret, p.CursorBlink)
	}
	e.input.PaintCustom(clip, r, func(*ggui.Canvas, ggui.Rect, widget.TextInputState) ggui.Rect { return caret })
}

// paintCaret draws the caret while the editor has focus, blinking until
// caretBlinkTimeout elapses without input or the OS window loses focus,
// after which it rests solid visible without scheduling further wakes.
func (e *Editor) paintCaret(dst *ggui.Canvas, caret ggui.Rect, blink bool) {
	now := ggui.FrameTime()
	if !ggui.WindowFocused() {
		e.winBlurred = true
		dst.FillRect(caret, e.pal.Fg)
		return
	}
	if e.winBlurred {
		e.winBlurred = false
		e.blinkFrom = now
	}
	if e.blinkFrom.IsZero() || now.Before(e.blinkFrom) {
		e.blinkFrom = now
	}
	if !blink || now.Sub(e.blinkFrom) >= caretBlinkTimeout {
		dst.FillRect(caret, e.pal.Fg)
		return
	}
	if dst.SupportsOffload() {
		if e.caretLayer == 0 {
			e.caretLayer = ggui.NextNativeLoopID()
		}
		// The compositor blinks it while the window draws nothing.
		if dst.Offload(caret, ggui.OffloadSpec{
			ID:     e.caretLayer,
			Layers: []ggui.MotionLayer{ggui.BlinkLayer(e.caretLayer, e.pal.Fg, e.blinkFrom, cursorRate, caretBlinkTimeout)},
		}) {
			return
		}
	}
	phase := now.Sub(e.blinkFrom) / cursorRate
	if phase%2 == 0 {
		dst.FillRect(caret, e.pal.Fg)
	}
	ggui.WakeAt(e.blinkFrom.Add((phase + 1) * cursorRate))
}

// paintLine draws one line from its text's offset start: runs of plain
// ASCII in one style together, and anything else a cell, or two, of its
// own, so wide characters and fallback fonts keep to the grid. Runs are
// clamped to the horizontal viewport [e.textX, e.rect.Origin.X+e.rect.Size.W]
// so long lines (e.g. minified files) never shape off-screen glyphs.
func (e *Editor) paintLine(dst *ggui.Canvas, line string, start int, spans []StyleSpan, x0, y float64) {
	font := ggui.DefaultMonoFont()
	left := e.textX
	right := e.rect.Origin.X + e.rect.Size.W
	visitVisibleLineRuns(line, start, spans, x0, left, right, e.cellW, e.tabSize, e.pal.Fg, func(run string, x float64, fg color.Color, ascii bool) {
		if ascii {
			dst.DrawTextCells(run, ggui.TextStyle{Font: font, Size: e.fontSize, Color: fg}, ggui.Pt(x, y), e.cellW)
		} else {
			dst.DrawTextStyle(run, ggui.TextStyle{Font: font, Size: e.fontSize, Color: fg}, ggui.Pt(x, y))
		}
	})
}

func visitVisibleLineRuns(
	line string,
	start int,
	spans []StyleSpan,
	x0, left, right, cellW float64,
	tabSize int,
	defaultColor color.Color,
	emit func(run string, x float64, fg color.Color, ascii bool),
) {
	if cellW <= 0 || right <= left || len(line) == 0 {
		return
	}
	if tabSize <= 0 {
		tabSize = 4
	}
	si := sort.Search(len(spans), func(i int) bool { return spans[i].End > start })
	colorAt := func(at int) color.Color {
		for si < len(spans) && spans[si].End <= at {
			si++
		}
		if si < len(spans) && spans[si].Start <= at {
			return spans[si].Color
		}
		return defaultColor
	}
	// nextChange is the first offset after at where the colour may change.
	nextChange := func(at int) int {
		if si < len(spans) && spans[si].Start <= at {
			return spans[si].End
		}
		if si < len(spans) {
			return spans[si].Start
		}
		return math.MaxInt
	}
	col := 0
	for i := 0; i < len(line); {
		x := x0 + float64(col)*cellW
		if x > right {
			return
		}
		c := line[i]
		switch {
		case c == '\t':
			col += tabSize - col%tabSize
			i++
		case c == ' ':
			col++
			i++
		case c < utf8.RuneSelf:
			fg := colorAt(start + i)
			stop := min(len(line), nextChange(start+i)-start)
			maxCols := int(math.Ceil((right-x)/cellW)) + 1
			scanStop := min(stop, i+maxCols)
			j := i
			for j < scanStop && line[j] < utf8.RuneSelf && line[j] != '\t' {
				j++
			}
			runI := i
			if x < left {
				skip := int(math.Floor((left - x) / cellW))
				if skip > 1 {
					skip--
					if skip >= j-runI {
						col += j - i
						i = j
						continue
					}
					runI += skip
				}
			}
			runX := x0 + float64(col+(runI-i))*cellW
			if runI < j {
				emit(line[runI:j], runX, fg, true)
			}
			if j == i+maxCols {
				return
			}
			col += j - i
			i = j
		default:
			r, n := utf8.DecodeRuneInString(line[i:])
			j := i + n
			// Marks that join it go with it.
			for j < len(line) {
				r2, n2 := utf8.DecodeRuneInString(line[j:])
				if RuneCells(r2) != 0 {
					break
				}
				j += n2
			}
			w := max(RuneCells(r), 1)
			if x+float64(w)*cellW >= left-cellW {
				emit(line[i:j], x, colorAt(start+i), false)
			}
			col += w
			i = j
		}
	}
}

// reveal scrolls the least that brings the caret into view.
func (e *Editor) reveal(line, col int, view ggui.Size) {
	y := float64(line) * e.lineH
	switch {
	case y < e.scrollY:
		e.scrollY = y
	case y+e.lineH > e.scrollY+view.H:
		e.scrollY = y + e.lineH - view.H
	}
	x := float64(col) * e.cellW
	margin := 4 * e.cellW
	switch {
	case x < e.scrollX+margin:
		e.scrollX = max(x-margin, 0)
	case x > e.scrollX+view.W-margin:
		e.scrollX = x - view.W + margin
	}
}

// clampScroll keeps the view on the text: the last line can scroll up to
// the top, as editors let it, and sideways to the widest line, or the
// caret where tabs put it further.
func (e *Editor) clampScroll(lines, caretCol int, view ggui.Size) {
	e.scrollY = min(max(e.scrollY, 0), max(float64(lines-1)*e.lineH, 0))
	right := float64(max(e.widest+e.tabSize, caretCol+4))*e.cellW - view.W
	e.scrollX = min(max(e.scrollX, 0), max(right, 0))
}

// Keyboard ----------------------------------------------------------------------

// HandleKey implements ggui.KeyHandler.
func (e *Editor) HandleKey(ev ggui.KeyEvent) {
	defer e.Publish()
	switch ev.Kind {
	case ggui.KeyFocus, ggui.KeyBlur:
		e.focused = ev.Kind == ggui.KeyFocus
		e.blinkFrom = time.Time{}
		e.input.HandleKey(ev)
	case ggui.KeyText:
		if e.readOnly || e.shouldSuppressText() {
			return
		}
		if e.routeText(ev.Text, e.commitDirectText) {
			return
		}
		// While native IME is suppressed, TextInputWidget.HandleKey(KeyText)
		// delegates to nativeIME.Typed which is a no-op when appRunning == true;
		// insert directly via Replace instead.
		if e.shouldSuppressIME() {
			e.commitDirectText(ev.Text)
			return
		}
		e.blinkFrom = time.Time{}
		e.input.HandleKey(ev)
	case ggui.KeyPress:
		e.blinkFrom = time.Time{}
		if e.style != nil {
			if st := e.style(); st.InterceptKey != nil && st.InterceptKey(ev) {
				return
			}
		}
		if e.input.EditingState().Composing {
			e.input.HandleKey(ev)
			return
		}
		vertical := ev.Key == ggui.KeyArrowUp || ev.Key == ggui.KeyArrowDown || ev.Key == ggui.KeyPageUp || ev.Key == ggui.KeyPageDown
		if !vertical {
			e.goalCol = -1
		}
		if e.command(ev) {
			return
		}
		if e.readOnly && !readOnlyKey(ev) {
			return
		}
		e.input.HandleKey(ev)
	}
}

// readOnlyKey reports whether a key only moves, selects or copies, which a
// read-only editor still does.
func readOnlyKey(ev ggui.KeyEvent) bool {
	switch ev.Key {
	case ggui.KeyArrowLeft, ggui.KeyArrowRight, ggui.KeyArrowUp, ggui.KeyArrowDown, ggui.KeyHome, ggui.KeyEnd, ggui.KeyEscape:
		return true
	case ggui.KeyA, ggui.KeyC:
		return ev.Mods.Cmd()
	}
	return false
}

// command handles the keys the editor does itself, and reports whether
// it did.
func (e *Editor) command(ev ggui.KeyEvent) bool {
	m := ev.Mods
	switch ev.Key {
	case ggui.KeyArrowUp, ggui.KeyArrowDown:
		if m.Meta || m.Alt || m.Ctrl {
			return false // the ends of the text, as the field has it
		}
		e.moveLines(pick(ev.Key == ggui.KeyArrowUp, -1, 1), m.Shift)
		return true
	case ggui.KeyPageUp, ggui.KeyPageDown:
		rows := max(int((e.rect.Size.H-editorPad)/max(e.lineH, 1))-1, 1)
		e.scrollY += float64(pick(ev.Key == ggui.KeyPageUp, -rows, rows)) * e.lineH
		e.moveLines(pick(ev.Key == ggui.KeyPageUp, -rows, rows), m.Shift)
		return true
	case ggui.KeyEnter, ggui.KeyNumpadEnter:
		if e.readOnly || m.Cmd() {
			return e.readOnly
		}
		st := e.input.EditingState()
		rpe := e.ensureRope(st.Text)
		lo := min(st.Anchor, st.Caret)
		li := rpe.LineOf(lo)
		e.input.Replace(lineBreak(rpe, st.Text, li) + leadingSpace(st.Text[rpe.LineStart(li):lo]))
		return true
	case ggui.KeyV:
		if !m.Cmd() || e.readOnly {
			return false
		}
		return e.pasteCRLF()
	case ggui.KeyTab:
		if e.readOnly || m.Cmd() || m.Ctrl || m.Alt {
			return e.readOnly
		}
		e.indent(m.Shift)
		return true
	case ggui.KeySlash:
		if !m.Cmd() || e.readOnly || e.comment == "" {
			return false
		}
		e.toggleComment()
		return true
	}
	return false
}

// toggleComment is ⌘/: the lines of the selection, or the caret's, are
// commented out, unless every one with text already is, when they are
// uncommented. The comment goes after the indent the lines share.
func (e *Editor) toggleComment() {
	st := e.input.EditingState()
	text := st.Text
	rpe := e.ensureRope(text)
	lo, hi := min(st.Anchor, st.Caret), max(st.Anchor, st.Caret)
	first, last := rpe.LineOf(lo), rpe.LineOf(hi)
	if last > first && hi == rpe.LineStart(last) {
		last--
	}
	mark := strings.TrimRight(e.comment, " ")
	lines := make([]string, 0, last-first+1)
	commented, indent := true, -1
	for i := first; i <= last; i++ {
		start, end := lineSpan(rpe, text, i)
		line := text[start:end]
		lines = append(lines, line)
		body := strings.TrimLeft(line, " \t")
		if body == "" {
			continue
		}
		if !strings.HasPrefix(body, mark) {
			commented = false
		}
		if n := len(line) - len(body); indent < 0 || n < indent {
			indent = n
		}
	}
	if indent < 0 {
		return // only blank lines
	}
	var b strings.Builder
	for i, line := range lines {
		body := strings.TrimLeft(line, " \t")
		switch {
		case body == "":
		case commented:
			at := len(line) - len(body)
			rest := strings.TrimPrefix(body, mark)
			if strings.HasPrefix(rest, " ") && strings.HasSuffix(e.comment, " ") {
				rest = rest[1:]
			}
			line = line[:at] + rest
		default:
			line = line[:indent] + e.comment + line[indent:]
		}
		b.WriteString(line)
		if i < len(lines)-1 {
			b.WriteString(lineBreak(rpe, text, first+i))
		}
	}
	from := rpe.LineStart(first)
	_, to := lineSpan(rpe, text, last)
	joined := b.String()
	e.input.Select(from, to)
	e.input.Replace(joined)
	if lo == hi {
		// The caret stays on its line, after the same text.
		at := min(max(lo+len(joined)-(to-from), from), from+len(joined))
		e.input.Select(at, at)
	} else {
		e.input.Select(from, from+len(joined))
	}
}

// pasteCRLF pastes the clipboard's text where lines end in CR LF, and
// reports whether they do and there was text: the input pastes every line
// break as "\n".
func (e *Editor) pasteCRLF() bool {
	st := e.input.EditingState()
	rpe := e.ensureRope(st.Text)
	br := lineBreak(rpe, st.Text, rpe.LineOf(min(st.Anchor, st.Caret)))
	if br == "\n" {
		return false
	}
	clip := ggui.CurrentClipboard().Read()
	if clip == "" {
		return false
	}
	e.input.Replace(strings.NewReplacer("\r\n", br, "\r", br, "\n", br).Replace(clip))
	return true
}

func pick[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}

// leadingSpace is the run of spaces and tabs s starts with.
func leadingSpace(s string) string {
	return s[:len(s)-len(strings.TrimLeft(s, " \t"))]
}

// indentUnit is what Tab inserts: a tab where the text indents with tabs,
// else spaces to the next stop.
func (e *Editor) indentUnit(text string, col int) string {
	if strings.Contains(text, "\n\t") || strings.HasPrefix(text, "\t") {
		return "\t"
	}
	return strings.Repeat(" ", e.tabSize-col%e.tabSize)
}

// indent is Tab: in a selection over more than one line it indents each,
// or with Shift takes an indent off each; otherwise it inserts an indent,
// or with Shift takes one off the caret's line.
func (e *Editor) indent(out bool) {
	st := e.input.EditingState()
	text := st.Text
	rpe := e.ensureRope(text)
	lo, hi := min(st.Anchor, st.Caret), max(st.Anchor, st.Caret)
	first, last := rpe.LineOf(lo), rpe.LineOf(hi)
	if last > first && hi == rpe.LineStart(last) {
		last-- // a selection ending at a line's start leaves that line be
	}
	if !out && first == last && (lo == hi || lo > rpe.LineStart(first)) {
		start, end := lineSpan(rpe, text, first)
		e.input.Replace(e.indentUnit(text, e.column(text[start:end], lo-start)))
		return
	}
	unit := e.indentUnit(text, 0)
	var b strings.Builder
	from := rpe.LineStart(first)
	_, to := lineSpan(rpe, text, last)
	for i := first; i <= last; i++ {
		start, end := lineSpan(rpe, text, i)
		line := text[start:end]
		switch {
		case !out && line != "":
			b.WriteString(unit)
		case out && strings.HasPrefix(line, "\t"):
			line = line[1:]
		case out:
			n := len(line) - len(strings.TrimLeft(line, " "))
			line = line[min(n, e.tabSize):]
		}
		b.WriteString(line)
		if i < last {
			b.WriteString(lineBreak(rpe, text, i))
		}
	}
	if b.String() == text[from:to] {
		return
	}
	e.input.Select(from, to)
	e.input.Replace(b.String())
	e.input.Select(from, from+b.Len())
}

// moveLines moves the caret n lines up (n < 0) or down, keeping to the
// column it had when it started moving.
func (e *Editor) moveLines(n int, extend bool) {
	st := e.input.EditingState()
	text := st.Text
	rpe := e.ensureRope(text)
	li := rpe.LineOf(st.Caret)
	liStart, liEnd := lineSpan(rpe, text, li)
	if e.goalCol < 0 {
		e.goalCol = e.column(text[liStart:liEnd], st.Caret-liStart)
	}
	to := li + n
	var at int
	switch {
	case to < 0:
		at = 0
	case to >= rpe.Lines():
		at = len(text)
	default:
		toStart, toEnd := lineSpan(rpe, text, to)
		line := text[toStart:toEnd]
		at = toStart + e.offsetAtColumn(line, e.goalCol)
	}
	anchor := at
	if extend {
		anchor = st.Anchor
	}
	e.input.Select(anchor, at)
}

// ConsumesKey implements ggui.KeyConsumer: the editor keeps the keys,
// Tab among them, but lets Escape go unless the IME used it.
func (e *Editor) ConsumesKey(ev ggui.KeyEvent) bool {
	return ev.Kind == ggui.KeyPress && (ev.Key != ggui.KeyEscape || e.input.ConsumesKey(ev))
}

// ClaimsChord implements ggui.ChordClaimer.
func (e *Editor) ClaimsChord(ev ggui.KeyEvent) bool {
	if ev.Kind != ggui.KeyPress {
		return false
	}
	if e.style != nil {
		if st := e.style(); st.YieldChord != nil && st.YieldChord(ev) {
			return ev.Key == ggui.KeyTab
		}
	}
	switch ev.Key {
	case ggui.KeyArrowUp, ggui.KeyArrowDown, ggui.KeyPageUp, ggui.KeyPageDown:
		return true
	case ggui.KeyTab:
		// Tab indents rather than moving the focus on, unless read-only.
		return !e.readOnly && !ev.Mods.Ctrl && !ev.Mods.Alt && !ev.Mods.Meta
	case ggui.KeySlash:
		return ev.Mods.Cmd() && !e.readOnly && e.comment != ""
	case ggui.KeyV:
		// Only claim plain Cmd+V for paste; let Cmd+Shift+V reach window shortcuts
		// (such as Toggle Markdown preview).
		return ev.Mods.Cmd() && !ev.Mods.Shift && !ev.Mods.Alt
	}
	return e.input.ClaimsChord(ev)
}

func (e *Editor) shouldSuppressIME() bool {
	if e.style != nil {
		if st := e.style(); st.SuppressIME != nil && st.SuppressIME() {
			return true
		}
	}
	return false
}

func (e *Editor) shouldSuppressText() bool {
	if e.style != nil {
		if st := e.style(); st.SuppressText != nil && st.SuppressText() {
			return true
		}
	}
	return false
}

func (e *Editor) routeText(text string, commit func(string)) bool {
	if e.style != nil {
		if st := e.style(); st.RouteText != nil {
			return st.RouteText(text, commit)
		}
	}
	return false
}

func (e *Editor) commitDirectText(text string) {
	if e.readOnly || text == "" {
		return
	}
	e.blinkFrom = time.Time{}
	e.input.Replace(text)
	e.Publish()
}

// HandleTick implements ggui.TickHandler: it runs the platform IME while
// focused.
func (e *Editor) HandleTick() bool {
	if e.readOnly {
		return false
	}
	if e.shouldSuppressIME() {
		if e.input.EditingState().Composing {
			e.input.HandleKey(ggui.KeyEvent{Kind: ggui.KeyPress, Key: ggui.KeyEscape})
		}
		return false
	}
	before := e.input.EditingState()
	more := e.input.HandleTick()
	after := e.input.EditingState()
	changed := after != before
	if changed || (more && !after.Composing) {
		e.blinkFrom = time.Time{}
	}
	if changed {
		e.Publish()
		ggui.RepaintAll()
	}
	return more
}

// Pointer -------------------------------------------------------------------------

// offsetAt is the text offset nearest a point.
func (e *Editor) offsetAt(p ggui.Point) int {
	text := e.input.EditingState().Text
	rpe := e.ensureRope(text)
	numLines := rpe.Lines()
	li := int(math.Floor((p.Y - e.rect.Origin.Y - editorPad + e.scrollY) / max(e.lineH, 1)))
	switch {
	case li < 0:
		return 0
	case li >= numLines:
		return len(text)
	}
	col := int(math.Round((p.X - e.textX + e.scrollX) / max(e.cellW, 1)))
	start, end := lineSpan(rpe, text, li)
	line := text[start:end]
	return start + e.offsetAtColumn(line, max(col, 0))
}

// HandlePointer implements ggui.PointerHandler: a click places the caret,
// a second selects a word and a third the line, a drag selects, Shift
// extends, and the wheel scrolls.
func (e *Editor) HandlePointer(ev ggui.PointerEvent) bool {
	if ev.Kind == ggui.PointerDown || ev.Kind == ggui.PointerDrag {
		defer e.Publish()
	}
	switch ev.Kind {
	case ggui.PointerDown:
		if ev.Button != ggui.MouseButtonLeft {
			return false
		}
		e.blinkFrom, e.goalCol = time.Time{}, -1
		now := ggui.FrameTime()
		if now.Sub(e.lastClick) < 400*time.Millisecond && math.Abs(ev.Pos.X-e.lastPos.X) < 4 && math.Abs(ev.Pos.Y-e.lastPos.Y) < 4 {
			e.clicks++
		} else {
			e.clicks = 1
		}
		e.lastClick, e.lastPos = now, ev.Pos
		at := e.offsetAt(ev.Pos)
		st := e.input.EditingState()
		switch {
		case ev.Mods.Shift:
			e.clicks = 1
			e.input.Select(st.Anchor, at)
			e.dragFrom = st.Anchor
		case e.clicks == 1:
			e.input.Select(at, at)
			e.dragFrom = at
		case e.clicks == 2:
			a, b := wordAt(st.Text, at)
			e.input.Select(a, b)
			e.dragFrom = -1
		default:
			rpe := e.ensureRope(st.Text)
			li := rpe.LineOf(at)
			start := rpe.LineStart(li)
			end := len(st.Text)
			if li+1 < rpe.Lines() {
				end = rpe.LineStart(li + 1)
			}
			e.input.Select(start, end)
			e.dragFrom = -1
		}
		return true
	case ggui.PointerDrag:
		if e.dragFrom >= 0 {
			e.input.Select(e.dragFrom, e.offsetAt(ev.Pos))
		}
		return true
	case ggui.PointerUp, ggui.PointerCancel:
		e.dragFrom = -1
		return true
	case ggui.PointerScroll:
		dx, dy := ev.Scroll.X, ev.Scroll.Y
		if !ev.ScrollPixels {
			dx, dy = dx*wheelLines*e.lineH, dy*wheelLines*e.lineH
		}
		if ev.Mods.Shift && dx == 0 {
			dx, dy = dy, 0
		}
		e.scrollX -= dx
		e.scrollY -= dy
		return true
	}
	return false
}

// wordAt is the word, or the run of spaces or of punctuation, around
// offset at.
func wordAt(s string, at int) (int, int) {
	class := func(r rune) int {
		switch {
		case r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r):
			return 0
		case r == ' ' || r == '\t':
			return 1
		case r == '\n' || r == '\r':
			return 3
		}
		return 2
	}
	if at >= len(s) {
		return len(s), len(s)
	}
	r, _ := utf8.DecodeRuneInString(s[at:])
	k := class(r)
	if k == 3 {
		return at, at
	}
	a, b := at, at
	for a > 0 {
		r, n := utf8.DecodeLastRuneInString(s[:a])
		if class(r) != k {
			break
		}
		a -= n
	}
	for b < len(s) {
		r, n := utf8.DecodeRuneInString(s[b:])
		if class(r) != k {
			break
		}
		b += n
	}
	return a, b
}

func fillGround(dst *ggui.Canvas, r ggui.Rect, c color.Color) {
	if c == nil {
		return
	}
	if _, _, _, a := c.RGBA(); a > 0 {
		dst.FillRect(r, c)
	}
}

func cellWidth(advance, scale float64) float64 {
	if advance <= 0 || scale <= 0 {
		return advance
	}
	return max(math.Round(advance*scale), 1) / scale
}
