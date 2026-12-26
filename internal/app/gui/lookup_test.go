package gui

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// lookUpWindow is a window whose force clicks the test makes: the platform's
// part, as watchLookUps plays it.
type lookUpWindow struct {
	*ggui.WindowProbe
	m      *model
	area   *widget.SelectionAreaWidget // the one painted last
	looked []string                    // the words shown
	boxes  []ggui.Rect
}

const lookUpFrame = 16 * time.Millisecond

var lookUpSize = ggui.Sz(900, 900)

func newLookUpWindow(t testing.TB, build func(w *lookUpWindow) ggui.Widget) *lookUpWindow {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	w := &lookUpWindow{m: newModel(config.Default(), "")}
	w.m.post = func(fn func()) { fn() }
	w.WindowProbe = ggui.NewWindowProbe(func() ggui.Widget { return build(w) }, lookUpSize)
	t.Cleanup(w.Close)
	w.frames(3)
	return w
}

// words lets area be looked up in, on any platform.
func (w *lookUpWindow) words(area *widget.SelectionAreaWidget) ggui.Widget {
	w.area = area
	return surface.Widget(newLookUpArea(w.m, area))
}

// lookUpChat shows a conversation of texts, the user's first.
func lookUpChat(t testing.TB, texts ...string) *lookUpWindow {
	return newLookUpWindow(t, func(w *lookUpWindow) ggui.Widget {
		signal.Set(w.m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude"}})
		var msgs []*protocol.ChatMessage
		for i, text := range texts {
			msgs = append(msgs, &protocol.ChatMessage{Role: pick(i%2 == 0, "user", "assistant"), Text: text, Id: strconv.Itoa(i)})
		}
		scroll, _ := chatFeed(w.m, "s", w.m.chatState("s"), ggui.State(chatTurns(msgs, nil)), widget.EmptyBox(), nil, nil)
		return w.words(widget.SelectionArea(scroll))
	})
}

func (w *lookUpWindow) frames(n int) {
	for range n {
		w.Step(lookUpFrame)
	}
}

func (w *lookUpWindow) press(at ggui.Point) {
	w.m.lookUps.downs.Add(1)
	w.Press(at)
}

func (w *lookUpWindow) click(at ggui.Point) {
	w.press(at)
	w.Release(at)
}

// force has the press at at go on to be a force click.
func (w *lookUpWindow) force(at ggui.Point) {
	w.m.lookUps.force(forceClick{
		down: w.m.lookUps.downs.Load(),
		at:   ggui.Pt(at.X/lookUpSize.W, at.Y/lookUpSize.H),
		show: func(word string, box ggui.Rect, size ggui.Size) {
			if size != lookUpSize {
				panic("the window's size is wrong")
			}
			w.looked, w.boxes = append(w.looked, word), append(w.boxes, box)
		},
	})
}

// forceClick is a whole force click at at, and what it looked up.
func (w *lookUpWindow) forceClick(at ggui.Point) []string {
	w.looked, w.boxes = nil, nil
	w.press(at)
	w.frames(2)
	w.force(at)
	w.frames(5)
	w.Release(at)
	w.frames(3)
	return w.looked
}

// at is where the n-th match of s is painted. Finding it selects it, which
// a click beside the words undoes.
func (w *lookUpWindow) at(t testing.TB, s string, n int) ggui.Rect {
	t.Helper()
	box, ok := w.area.Find(s, 0, n)
	if !ok {
		t.Fatalf("%q %d is not painted", s, n)
	}
	w.area.HandlePointer(ggui.PointerEvent{Kind: ggui.PointerDown, Button: ggui.MouseButtonLeft})
	return box
}

// The word pressed is the one looked up, whichever message, style or line
// it is in and however often it is said, and it stays selected after the
// button is let go.
func TestAPressedWordIsLookedUp(t *testing.T) {
	long := strings.Repeat("the ship and the sea and ", 20) + "the lighthouse"
	w := lookUpChat(t,
		"What does ephemeral mean?",
		"It means **transient**, as in [a fleeting moment](https://example.com).\n\n"+long+"\n\n- the last ephemeral item, which doesn’t last",
	)
	for _, tt := range []struct {
		word string
		nth  int
	}{
		{"What", 0}, {"ephemeral", 0}, {"ephemeral", 1}, {"transient", 0}, {"fleeting", 0},
		{"the", 0}, {"the", 7}, {"the", 40}, {"lighthouse", 0}, {"doesn’t", 0},
	} {
		box := w.at(t, tt.word, tt.nth)
		// Near either end of the word the nearest offset is its edge.
		for _, dx := range []float64{1, box.Size.W / 2, box.Size.W - 1} {
			got := w.forceClick(ggui.Pt(box.Origin.X+dx, box.Center().Y))
			if !slices.Equal(got, []string{tt.word}) || w.boxes[0] != box {
				t.Errorf("pressing %q %d, %v in, looked up %q at %v, want %v", tt.word, tt.nth, dx, got, w.boxes, box)
			}
			if got := w.area.SelectedText(); got != tt.word {
				t.Errorf("pressing %q left %q selected", tt.word, got)
			}
		}
	}
}

// A word said earlier that is part of the one pressed is not looked up in
// its place.
func TestAShorterWordElsewhereIsNotLookedUp(t *testing.T) {
	for _, tt := range []struct {
		texts []string
		press string
		nth   int
	}{
		{[]string{"the", "other"}, "other", 0},
		{[]string{"a", "cat"}, "cat", 0},
		{[]string{"in", "The meaning."}, "meaning", 0},
		{[]string{"other", "the"}, "the", 1},
		{[]string{"x", "| he | there |\n|---|---|\n| here | the |"}, "there", 0},
	} {
		w := lookUpChat(t, tt.texts...)
		if got := w.forceClick(w.at(t, tt.press, tt.nth).Center()); !slices.Equal(got, []string{tt.press}) {
			t.Errorf("pressing %q in %q looked up %q", tt.press, tt.texts, got)
		}
	}
}

// A press beside the words looks nothing up and selects nothing, and the
// click after it counts from there.
func TestAPressBesideWordsLooksNothingUp(t *testing.T) {
	w := lookUpChat(t, "Hello there", "One word. 42 !!!")
	number, word := w.at(t, "42", 0).Center(), w.at(t, "word", 0)
	for name, at := range map[string]ggui.Point{
		"a number":           number,
		"the room below":     ggui.Pt(word.Center().X, word.Origin.Y+word.Size.H+60),
		"the room beside it": ggui.Pt(word.Origin.X+400, word.Center().Y),
	} {
		if got := w.forceClick(at); got != nil {
			t.Errorf("pressing %s looked up %q", name, got)
		}
		if got := w.area.SelectedText(); got != "" {
			t.Errorf("pressing %s left %q selected", name, got)
		}
		w.Step(time.Second)
		w.frames(30)
	}
	w.forceClick(number)
	w.click(number)
	w.frames(2)
	if got := w.area.SelectedText(); got != "42" {
		t.Errorf("a double click on the number selected %q", got)
	}
}

// The platform's report and ggui's press come in either order.
func TestAForceClickMeetsItsPressInEitherOrder(t *testing.T) {
	w := lookUpChat(t, "Hello", "One lighthouse.")
	at := w.at(t, "lighthouse", 0).Center()
	w.m.lookUps.downs.Add(1)
	w.force(at)
	w.frames(1)
	w.Press(at)
	w.frames(3)
	if !slices.Equal(w.looked, []string{"lighthouse"}) {
		t.Errorf("reported first, it looked up %q", w.looked)
	}
}

// A force click looks up nothing for a press that is over, or that went
// elsewhere: a click in one frame, a press on what covers the chat.
func TestAForceClickElsewhereLooksNothingUp(t *testing.T) {
	covered := ggui.State(false)
	w := newLookUpWindow(t, func(w *lookUpWindow) ggui.Widget {
		text := w.words(widget.SelectionArea(widget.Text("lighthouse").Selectable()))
		return widget.Stack(text, ggui.Reactive(func() ggui.Widget {
			if !signal.Get(covered) {
				return widget.EmptyBox()
			}
			return widget.Tap(widget.Box(widget.EmptyBox()).Size(900, 900), func(ggui.UI) {})
		}))
	})
	at := w.at(t, "lighthouse", 0).Center()
	w.click(at)
	w.frames(2)
	w.force(at)
	w.frames(3)
	if w.looked != nil {
		t.Errorf("a click already let go looked up %q", w.looked)
	}
	signal.Set(covered, true)
	w.frames(3)
	if got := w.forceClick(at); got != nil {
		t.Errorf("a press on the cover looked up %q", got)
	}
	signal.Set(covered, false)
	w.frames(3)
	// The report's own place counts too.
	w.press(at)
	w.frames(1)
	w.force(at.Add(ggui.Pt(0, 200)))
	w.frames(3)
	w.Release(at)
	w.frames(2)
	if w.looked != nil {
		t.Errorf("a press reported elsewhere looked up %q", w.looked)
	}
	if got := w.forceClick(at); !slices.Equal(got, []string{"lighthouse"}) {
		t.Errorf("the next press looked up %q", got)
	}
	// The text keeps the focus, and with it the keys that copy and clear.
	w.Key("escape")
	w.frames(2)
	if got := w.area.SelectedText(); got != "" {
		t.Errorf("Escape left %q selected", got)
	}
}

// A formula matches by its source, which the text around it does not hold.
func TestAWordAfterAFormulaIsLookedUp(t *testing.T) {
	w := lookUpChat(t, "Hello", "Since $sin(x) + sin(y)$ is small, a sin is found.")
	for n := range 9 {
		box, ok := w.area.Find("sin", 0, n)
		if !ok {
			t.Fatal("the last word is not painted")
		}
		if got := w.forceClick(box.Center()); slices.Equal(got, []string{"sin"}) && w.boxes[0] == box {
			if n < 2 {
				t.Fatalf("the formula does not match, so match %d proves nothing", n)
			}
			return
		}
	}
	t.Error("the word after the formula was not looked up")
}

// An answer that streams in rebuilds the text under the press.
func TestARebuiltTextIsLookedUp(t *testing.T) {
	answer := ggui.State("lighthouse")
	w := newLookUpWindow(t, func(w *lookUpWindow) ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			return w.words(widget.SelectionArea(widget.Text(signal.Get(answer)).Selectable()))
		})
	})
	at := w.at(t, "lighthouse", 0).Center()
	w.press(at)
	w.frames(1)
	signal.Set(answer, "lighthouse and more")
	w.force(at)
	w.frames(4)
	if !slices.Equal(w.looked, []string{"lighthouse"}) {
		t.Errorf("looked up %q", w.looked)
	}
	signal.Set(answer, "lighthouse and more still")
	w.frames(2)
	w.Release(at)
	w.frames(3)
	if got := w.forceClick(at); !slices.Equal(got, []string{"lighthouse"}) {
		t.Errorf("the next press looked up %q", got)
	}
}

func FuzzWordAround(f *testing.F) {
	f.Add("I don't know", 2, 5)
	f.Add("’tis the sailors’ rock’n’roll", 25, 26)
	f.Add("naïve café", 0, 6)
	f.Add("42", 0, 2)
	f.Fuzz(func(t *testing.T, text string, lo, hi int) {
		if !utf8.ValidString(text) || lo < 0 || hi > len(text) || lo >= hi || !utf8.ValidString(text[:lo]) || !utf8.ValidString(text[lo:hi]) {
			t.Skip()
		}
		from, to := wordAround(text, lo, hi)
		got := text[from:to]
		if got != "" && !strings.Contains(got, text[lo:hi]) {
			t.Errorf("wordAround(%q, %d, %d) = %q, without what was clicked", text, lo, hi, got)
		}
		if !utf8.ValidString(got) {
			t.Errorf("wordAround(%q, %d, %d) = %q, which splits a letter", text, lo, hi, got)
		}
	})
}

func TestWordAroundApostrophes(t *testing.T) {
	for _, tt := range []struct{ text, click, want string }{
		{"I don't know", "don", "don't"},
		{"I don't know", "t", "don't"},
		{"rock’n’roll", "n", "rock’n’roll"},
		{"the 'quoted' word", "quoted", "quoted"},
		{"the sailors' ship", "sailors", "sailors"},
		{"version 42", "42", ""},
	} {
		lo := strings.Index(tt.text, tt.click)
		if tt.click == "t" {
			lo = strings.Index(tt.text, "'t") + 1
		}
		from, to := wordAround(tt.text, lo, lo+len(tt.click))
		if got := tt.text[from:to]; got != tt.want {
			t.Errorf("clicking %q in %q looks up %q, want %q", tt.click, tt.text, got, tt.want)
		}
	}
}

// Letting go of a link whose word was looked up does not open it, on any
// line the link runs over. The very next click on it does.
func TestLookingUpALinksWordDoesNotOpenIt(t *testing.T) {
	w := lookUpChat(t, "Hello", "Read [the manual](https://example.com) first, [then "+strings.Repeat("of the ship and the sea ", 12)+"lighthouse](https://example.com).")
	var opened []string
	w.m.openExternalURL = func(url string) error { opened = append(opened, url); return nil }
	for _, word := range []string{"manual", "lighthouse"} {
		opened = nil
		at := w.at(t, word, 0).Center()
		if got := w.forceClick(at); !slices.Equal(got, []string{word}) {
			t.Errorf("pressing %q looked up %q", word, got)
		}
		if len(opened) != 0 {
			t.Errorf("letting go of %q opened %q", word, opened)
		}
		w.click(at)
		w.frames(2)
		if len(opened) != 1 {
			t.Errorf("a click on %q opened %q", word, opened)
		}
	}
	// After releasing a looked-up press, the stale taken state is cleared so
	// pressing outside or starting a new press never leaves the area inert.
	if w.m.lookUps.taken != 0 || w.m.lookUps.press.down != 0 {
		t.Errorf("stale lookup state after release: press=%+v taken=%d", w.m.lookUps.press, w.m.lookUps.taken)
	}
}

func BenchmarkLookUp(b *testing.B) {
	line := strings.Repeat("the ship and the sea and the shore ", 3) + "\n"
	text := widget.RichText(widget.Span(strings.Repeat(line, 1000) + "lighthouse")).NoWrap().Selectable()
	w := newLookUpWindow(b, func(w *lookUpWindow) ggui.Widget { return w.words(widget.SelectionArea(text)) })
	a := newLookUpArea(w.m, w.area)
	a.keys = []ggui.KeyHandler{text}
	at := w.at(b, "the", 8990).Center()
	for b.Loop() {
		if word, _, _ := a.pressedWord(text, at); word != "the" {
			b.Fatalf("looked up %q", word)
		}
	}
}
