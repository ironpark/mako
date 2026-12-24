package gui

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// lookUpArea is selectable text whose words can be looked up: a force
// click on one selects it and shows what macOS knows of it, as in any
// native text.
type lookUpArea struct {
	area  *widget.SelectionAreaWidget
	texts []ggui.KeyHandler // what the last whole frame painted in the area
	size  ggui.Size         // the window's, then

	press   ggui.Point // where the left button went down in the area
	pressed bool       // it did, and has not been let go
}

// lookUpWords lets the words in area be looked up, where the platform can.
func lookUpWords(m *model, area *widget.SelectionAreaWidget) ggui.Widget {
	a := &lookUpArea{area: area}
	if m.window != nil {
		signal.OnCleanup(watchLookUp(m, a))
	}
	return surface.Widget(a)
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
	mark := dst.HitMark()
	dst.Paint(a.area, r)
	clear(a.texts)
	a.texts = dst.KeysSince(mark, a.texts[:0])
	a.size = dst.Size()
}

// HandlePointerWithin notes each press headed for the area. One on a
// dialog over it is not, so what the dialog hides is never looked up.
func (a *lookUpArea) HandlePointerWithin(ev ggui.PointerEvent) bool {
	if ev.Kind == ggui.PointerDown {
		a.press, a.pressed = ev.Pos, ev.Button == ggui.MouseButtonLeft
	}
	return false
}

// pressedWord selects the word being pressed and returns it, with where it
// is painted.
func (a *lookUpArea) pressedWord() (word string, at ggui.Rect, ok bool) {
	if !a.pressed {
		return "", ggui.Rect{}, false
	}
	tried := map[string]bool{}
	for _, h := range a.texts {
		t, isText := h.(*widget.RichTextWidget)
		if !isText {
			continue
		}
		// A text the pointer is not on answers with its nearest word. Only
		// a word painted under the pointer is the one pressed.
		word := nearestWord(t, a.press)
		if word == "" || tried[word] {
			continue
		}
		tried[word] = true
		for n := 0; ; n++ {
			at, found := a.area.Find(word, a.press.Y, n)
			if !found {
				break
			}
			if at.Contains(a.press) {
				return a.area.SelectedText(), at, true
			}
		}
	}
	a.area.HandlePointer(ggui.PointerEvent{Kind: ggui.PointerDown, Button: ggui.MouseButtonLeft, Pos: a.press})
	return "", ggui.Rect{}, false
}

// nearestWord is the word of t nearest at, by the double click that selects
// it. A press elsewhere comes first, so that the clicks count from one
// whatever t was clicked before.
func nearestWord(t *widget.RichTextWidget, at ggui.Point) string {
	for _, pos := range []ggui.Point{at.Add(ggui.Pt(100, 0)), at, at} {
		t.HandlePointer(ggui.PointerEvent{Kind: ggui.PointerDown, Button: ggui.MouseButtonLeft, Pos: pos})
	}
	lo, hi := t.Selection()
	return wordAround(t.Text(), lo, hi)
}

// wordAround is the word text[lo:hi] is in, "" when it holds no letter. A
// double click stops at an apostrophe, which a dictionary's words do not:
// "don't" is one.
func wordAround(text string, lo, hi int) string {
	if strings.IndexFunc(text[lo:hi], unicode.IsLetter) < 0 {
		return ""
	}
	for {
		r, n := utf8.DecodeLastRuneInString(text[:lo])
		before, _ := utf8.DecodeLastRuneInString(text[:lo-n])
		if !isApostrophe(r) || !unicode.IsLetter(before) {
			break
		}
		lo -= n
		lo = strings.LastIndexFunc(text[:lo], notLetter)
		if lo < 0 {
			lo = 0
			break
		}
		_, n = utf8.DecodeRuneInString(text[lo:])
		lo += n
	}
	for {
		r, n := utf8.DecodeRuneInString(text[hi:])
		after, _ := utf8.DecodeRuneInString(text[hi+n:])
		if !isApostrophe(r) || !unicode.IsLetter(after) {
			break
		}
		hi += n
		end := strings.IndexFunc(text[hi:], notLetter)
		if end < 0 {
			hi = len(text)
			break
		}
		hi += end
	}
	return text[lo:hi]
}

func isApostrophe(r rune) bool { return r == '\'' || r == '’' }

func notLetter(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsMark(r) }
