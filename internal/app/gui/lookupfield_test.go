package gui

import (
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/surface"
)

// lookUpBox shows a message box holding draft, on any platform.
func lookUpBox(t testing.TB, draft string) (w *lookUpWindow, input *widget.TextInputWidget) {
	text := ggui.State(draft)
	w = newLookUpWindow(t, func(w *lookUpWindow) ggui.Widget {
		field := ui.TextField(text).Lines(2).Name("Message")
		input = field.Input()
		box := widget.Box(inlineField(field)).MaxHeight(composerMaxHeight)
		return widget.Column(surface.Widget(newLookUpField(w.m, input, box))).Stretch()
	})
	return w, input
}

// typed is where the n-th s in input is painted, by the caret at each end.
func (w *lookUpWindow) typed(t testing.TB, input *widget.TextInputWidget, s string, n int) ggui.Rect {
	t.Helper()
	text, lo := input.EditingState().Text, 0
	for i := 0; ; i++ {
		at := strings.Index(text[lo:], s)
		if at < 0 {
			t.Fatalf("%q %d is not in the box", s, n)
		}
		if lo += at; i == n {
			break
		}
		lo += len(s)
	}
	var ends [2]ggui.Rect
	for i, at := range []int{lo, lo + len(s)} {
		input.Select(at, at)
		w.Window().Repaint()
		w.frames(2)
		var ok bool
		if ends[i], ok = input.CaretRect(); !ok {
			t.Fatalf("the caret at %d is not shown", at)
		}
	}
	from, to := min(ends[0].Origin.X, ends[1].Origin.X), max(ends[0].Origin.X, ends[1].Origin.X)
	return ggui.Rct(ggui.Pt(from, ends[0].Origin.Y), ggui.Sz(to-from, ends[0].Size.H))
}

func selected(input *widget.TextInputWidget) string {
	s := input.EditingState()
	return s.Text[min(s.Anchor, s.Caret):max(s.Anchor, s.Caret)]
}

// The word pressed in a message box is the one looked up, on any line and
// scrolled or not, and stays selected.
func TestATypedWordIsLookedUp(t *testing.T) {
	w, input := lookUpBox(t, "hello my name is\n"+strings.Repeat("the ship and the sea and ", 60)+"\nit doesn’t say كلمة lighthouse")
	for _, tt := range []struct {
		word string
		nth  int
	}{{"hello", 0}, {"name", 0}, {"is", 0}, {"the", 40}, {"doesn’t", 0}, {"lighthouse", 0}} {
		box := w.typed(t, input, tt.word, tt.nth)
		for _, dx := range []float64{1, box.Size.W / 2, box.Size.W - 1} {
			got := w.forceClick(ggui.Pt(box.Origin.X+dx, box.Center().Y))
			if !slices.Equal(got, []string{tt.word}) {
				t.Errorf("pressing %q %d, %v in, looked up %q", tt.word, tt.nth, dx, got)
				continue
			}
			if d := w.boxes[0].Center().Sub(box.Center()); max(d.X, -d.X, d.Y, -d.Y) > 2 {
				t.Errorf("%q is shown at %v, painted at %v", tt.word, w.boxes[0], box)
			}
			if got := selected(input); got != tt.word {
				t.Errorf("pressing %q left %q selected", tt.word, got)
			}
		}
	}
}

// A right-to-left word is found between the words painted beside it.
func TestARightToLeftWordIsLookedUp(t *testing.T) {
	w, input := lookUpBox(t, "say كلمة lighthouse")
	before, after := w.typed(t, input, "say", 0), w.typed(t, input, "lighthouse", 0)
	left, right := before.Origin.X+before.Size.W, after.Origin.X
	at := ggui.Pt((left+right)/2, before.Center().Y)
	if got := w.forceClick(at); !slices.Equal(got, []string{"كلمة"}) || selected(input) != "كلمة" {
		t.Fatalf("looked up %q and selected %q", got, selected(input))
	}
	if box := w.boxes[0]; box.Origin.X < left || box.Origin.X+box.Size.W > right || box.Size.W < (right-left)/3 {
		t.Errorf("shown at %v, painted between %v and %v", box, left, right)
	}
}

// The hand moves as it presses hard: the word stays selected, and the box
// is typed in and clicked as before once it is let go.
func TestAWordLookedUpInTheBoxStaysSelected(t *testing.T) {
	w, input := lookUpBox(t, "hello my name is")
	at, away := w.typed(t, input, "name", 0).Center(), w.typed(t, input, "hello", 0).Center()
	w.looked = nil
	w.press(at)
	w.frames(2)
	w.force(at)
	w.frames(3)
	w.Move(away)
	w.frames(2)
	if got := selected(input); got != "name" {
		t.Errorf("a drag after the look up selected %q", got)
	}
	w.Release(away)
	w.frames(2)
	if got := selected(input); got != "name" || !slices.Equal(w.looked, []string{"name"}) {
		t.Errorf("looked up %q, and letting go left %q selected", w.looked, got)
	}
	w.Text("title")
	w.frames(2)
	if got := input.EditingState().Text; got != "hello my title is" {
		t.Errorf("typing over the word gave %q", got)
	}
	w.click(away)
	w.frames(2)
	if got := selected(input); got != "" {
		t.Errorf("a click after it selected %q", got)
	}
}

// A press beside the words, or in an empty box, only moves the caret.
func TestAPressBesideTypedWordsLooksNothingUp(t *testing.T) {
	w, input := lookUpBox(t, "hello 42")
	word := w.typed(t, input, "hello", 0)
	for name, at := range map[string]ggui.Point{
		"a number":           w.typed(t, input, "42", 0).Center(),
		"the room beside it": word.Center().Add(ggui.Pt(400, 0)),
		"the line below":     word.Center().Add(ggui.Pt(0, word.Size.H*1.5)),
	} {
		if got := w.forceClick(at); got != nil || selected(input) != "" {
			t.Errorf("pressing %s looked up %q and selected %q", name, got, selected(input))
		}
	}
	empty, _ := lookUpBox(t, "")
	if got := empty.forceClick(word.Center()); got != nil {
		t.Errorf("an empty box looked up %q", got)
	}
}

// Measuring the text for a look up leaves screen reader detail as it was.
func TestLookingUpLeavesAccessibilityDetailAlone(t *testing.T) {
	w, input := lookUpBox(t, "hello")
	at := w.typed(t, input, "hello", 0).Center()
	for _, on := range []bool{false, true} {
		ggui.SetAccessibilityDetail(on)
		t.Cleanup(func() { ggui.SetAccessibilityDetail(false) })
		if got := w.forceClick(at); !slices.Equal(got, []string{"hello"}) || ggui.AccessibilityDetail() != on {
			t.Errorf("with detail %v it looked up %q and left it %v", on, got, ggui.AccessibilityDetail())
		}
	}
}
