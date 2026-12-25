package gui

import (
	"cmp"
	"math"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
)

// lookUps ties the force clicks the platform reports to the presses ggui
// routes. The two come by different queues, in either order, so neither
// waits for the other: each notes which press it was, and the frame that
// paints the text pressed, after its input is routed, puts them together.
// Only the monitor touches downs outside the UI thread.
type lookUps struct {
	downs atomic.Uint64 // left presses the platform has seen, in any window

	press  lookUpPress // the latest press to reach text that can be looked up
	forced forceClick  // the latest force click
	taken  uint64      // the press that looked a word up, and is over for the text
}

type lookUpPress struct {
	down   uint64 // which of downs it is
	window *ggui.Window
	field  any // the HitID of the editor it is headed for, nil in a lookUpArea
	pos    ggui.Point
}

// forceClick is a press that went on to be a force click.
type forceClick struct {
	down uint64
	// Where the press began, as a fraction of its window from the top left.
	at ggui.Point
	// show shows the definition of word, painted at box in a window of size.
	show func(word string, box ggui.Rect, size ggui.Size)
}

// force looks up the word under f's press, once that press reaches a text.
func (l *lookUps) force(f forceClick) {
	l.forced = f
	if l.press.down == f.down && l.press.window != nil {
		l.press.window.Repaint()
	}
}

// note keeps ev, a press headed for text in window, and reports whether its
// force click came first.
func (l *lookUps) note(ev ggui.PointerEvent, window *ggui.Window, field any) bool {
	l.press = lookUpPress{}
	l.taken = 0
	if ev.Button != ggui.MouseButtonLeft {
		return false
	}
	l.press = lookUpPress{down: l.downs.Load(), window: window, field: field, pos: ev.Pos}
	return l.forced.down == l.press.down
}

// holds reports whether the latest press is one on the text painted at r,
// and still held. One let go is forgotten.
func (l *lookUps) holds(dst *ggui.Canvas, r ggui.Rect, window *ggui.Window, field any) bool {
	p := l.press
	if p.down == 0 || p.window != window || p.field != field || !r.Contains(p.pos) {
		return false
	}
	if !dst.PointerPressed() || p.down != l.downs.Load() {
		l.press = lookUpPress{}
		if l.taken == p.down {
			l.taken = 0
		}
		return false
	}
	return true
}

// claim hands over the force click of the press held, in a window of size,
// unless the platform saw it begin elsewhere.
func (l *lookUps) claim(size ggui.Size) (forceClick, bool) {
	f, pos := l.forced, l.press.pos
	l.forced = forceClick{}
	return f, math.Hypot(f.at.X*size.W-pos.X, f.at.Y*size.H-pos.Y) <= lookUpSlop
}

// lookUpArea is selectable text whose words can be looked up: a force
// click on one selects it and shows what macOS knows of it, as in any
// native text.
type lookUpArea struct {
	m      *model
	window *ggui.Window // nil under a Probe
	area   *widget.SelectionAreaWidget
	keys   []ggui.KeyHandler // what the last whole frame painted in the area
}

func newLookUpArea(m *model, area *widget.SelectionAreaWidget) *lookUpArea {
	return &lookUpArea{m: m, window: ggui.CurrentWindow(), area: area}
}

func (a *lookUpArea) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	return ggui.MeasureWidget(a.area, c, env)
}

func (a *lookUpArea) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if !dst.TakesInput() {
		dst.Paint(a.area, r)
		return
	}
	dst.HitWithin(r, a)
	if a.lookUp(dst, r) {
		// The press is over for the text. With no region of its own left to
		// go to, the pointer neither drags the selection nor taps the link
		// it is on when it is let go.
		dst.Inert().Paint(a.area, r)
		if h := dst.Focused(); h != nil && slices.Contains(a.keys, h) {
			dst.HitKey(r, h)
		}
		a.repaint() // until it is let go, which reaches nothing here
		return
	}
	mark := dst.HitMark()
	dst.Paint(a.area, r)
	clear(a.keys)
	a.keys = dst.KeysSince(mark, a.keys[:0])
}

func (a *lookUpArea) repaint() {
	if a.window != nil {
		a.window.Repaint()
	}
}

// HandlePointerWithin notes each press headed for the area. One on a
// dialog over it is not, so what the dialog hides is never looked up.
func (a *lookUpArea) HandlePointerWithin(ev ggui.PointerEvent) bool {
	if ev.Kind != ggui.PointerDown {
		return false
	}
	if a.m.lookUps.note(ev, a.window, nil) {
		a.repaint()
	}
	return false
}

// lookUp looks up the word under a force click still held in the area, and
// reports whether the press held has looked one up.
func (a *lookUpArea) lookUp(dst *ggui.Canvas, r ggui.Rect) bool {
	l := &a.m.lookUps
	if !l.holds(dst, r, a.window, nil) {
		return false
	}
	p := l.press
	if l.taken == p.down {
		return true
	}
	if l.forced.down != p.down {
		return false
	}
	if len(a.keys) == 0 {
		a.repaint() // rebuilt under the press, and yet to be painted
		return false
	}
	size := dst.Size()
	f, ok := l.claim(size)
	if !ok {
		return false
	}
	word, box, ok := a.pressedWord(dst.Focused(), p.pos)
	if !ok {
		return false
	}
	l.taken = p.down
	a.m.post(func() { f.show(word, box, size) })
	return true
}

// lookUpSlop is how far apart two points of one press may be.
const lookUpSlop = 4

// pressedWord selects the word painted at press and returns it, with where
// it is painted. focused is what the press gave the focus: the text it is
// on, or the link in it.
func (a *lookUpArea) pressedWord(focused ggui.KeyHandler, press ggui.Point) (word string, box ggui.Rect, ok bool) {
	i := slices.Index(a.keys, focused)
	if focused == nil || i < 0 {
		return "", ggui.Rect{}, false
	}
	var text *widget.RichTextWidget
	ev := ggui.PointerEvent{Kind: ggui.PointerDrag, Button: ggui.MouseButtonLeft, Pos: press}
	if t, isText := focused.(*widget.RichTextWidget); isText {
		text = t
	} else {
		// The links in a text come after it. The press went to the link, so
		// the text has yet to hear of it; Shift keeps it from counting as a
		// click of a double click.
		ev.Kind, ev.Mods.Shift = ggui.PointerDown, true
		for ; i >= 0 && text == nil; i-- {
			text, _ = a.keys[i].(*widget.RichTextWidget)
		}
	}
	if text == nil {
		return "", ggui.Rect{}, false
	}
	// One end of the selection is now the offset nearest the press.
	text.HandlePointer(ev)
	from, to := text.Selection()
	last := -1
	for _, at := range []int{from, to} {
		for _, near := range wordsBeside(text.Text(), at) {
			if near.lo == last {
				continue
			}
			last = near.lo
			if box, ok := a.find(text, near); ok && box.Contains(press) {
				return text.Text()[near.lo:near.hi], box, true
			}
		}
	}
	a.area.HandlePointer(ggui.PointerEvent{Kind: ggui.PointerDown, Button: ggui.MouseButtonLeft, Pos: press})
	return "", ggui.Rect{}, false
}

// find selects the word w of text and returns where it is painted. The
// area finds by content, the n-th match from the top, and passes over those
// inside other words, so the matches before w are counted. A formula or
// another widget in a text matches by what it stands for, which is not
// counted: then w is searched for among the matches, which come in the
// order of the texts and of the offsets in each.
func (a *lookUpArea) find(text *widget.RichTextWidget, w textWord) (ggui.Rect, bool) {
	needle, order := text.Text()[w.lo:w.hi], slices.Index(a.keys, ggui.KeyHandler(text))
	var box ggui.Rect
	// compare is where match n is, before w, at it or after it.
	compare := func(n int) int {
		var ok bool
		if box, ok = a.area.Find(needle, math.Inf(-1), n); !ok {
			return 1
		}
		for i, h := range a.keys {
			if t, isText := h.(*widget.RichTextWidget); isText {
				if lo, hi := t.Selection(); lo < hi {
					return cmp.Or(cmp.Compare(i, order), cmp.Compare(lo, w.lo))
				}
			}
		}
		return 1
	}
	folded, before := strings.ToLower(needle), 0
	for i, h := range a.keys[:order+1] {
		if t, isText := h.(*widget.RichTextWidget); isText {
			said := t.Text()
			if i == order {
				said = said[:w.lo]
			}
			before += strings.Count(strings.ToLower(said), folded)
		}
	}
	if compare(before) == 0 {
		return box, true
	}
	beyond := 1
	for compare(beyond-1) < 0 {
		beyond *= 2
	}
	n, ok := sort.Find(beyond, func(n int) int { return -compare(n) })
	return box, ok && compare(n) == 0
}

// textWord is where a word is in a text.
type textWord struct{ lo, hi int }

// wordsBeside are the words of text that at is in or at an end of, those
// that hold a letter: none, one, or two that meet there.
func wordsBeside(text string, at int) []textWord {
	var words []textWord
	add := func(lo, hi int) {
		lo, hi = wordAround(text, lo, hi)
		if lo < hi && (len(words) == 0 || words[0].lo != lo) {
			words = append(words, textWord{lo, hi})
		}
	}
	if r, n := utf8.DecodeLastRuneInString(text[:at]); !notInWord(r) {
		add(at-n, at)
	}
	if r, n := utf8.DecodeRuneInString(text[at:]); !notInWord(r) {
		add(at, at+n)
	}
	return words
}

// wordAround is where the word text[lo:hi] is in, empty when that holds no
// letter. A dictionary's words keep the apostrophe inside them: "don't" is
// one.
func wordAround(text string, lo, hi int) (int, int) {
	for {
		lo = strings.LastIndexFunc(text[:lo], notInWord)
		if lo < 0 {
			lo = 0
			break
		}
		r, n := utf8.DecodeRuneInString(text[lo:])
		before, _ := utf8.DecodeLastRuneInString(text[:lo])
		after, _ := utf8.DecodeRuneInString(text[lo+n:])
		if !isApostrophe(r) || !unicode.IsLetter(before) || !unicode.IsLetter(after) {
			lo += n
			break
		}
	}
	for {
		end := strings.IndexFunc(text[hi:], notInWord)
		if end < 0 {
			hi = len(text)
			break
		}
		hi += end
		r, n := utf8.DecodeRuneInString(text[hi:])
		before, _ := utf8.DecodeLastRuneInString(text[:hi])
		after, _ := utf8.DecodeRuneInString(text[hi+n:])
		if !isApostrophe(r) || !unicode.IsLetter(before) || !unicode.IsLetter(after) {
			break
		}
		hi += n
	}
	if strings.IndexFunc(text[lo:hi], unicode.IsLetter) < 0 {
		return lo, lo
	}
	return lo, hi
}

func isApostrophe(r rune) bool { return r == '\'' || r == '’' }

// notInWord reports whether r ends a word, as a double click has it.
func notInWord(r rune) bool {
	return r == utf8.RuneError || !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsDigit(r) && r != '_'
}
