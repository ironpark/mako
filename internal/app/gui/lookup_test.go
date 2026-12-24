package gui

import (
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// lookUpProbe shows a conversation of texts, the user's first, whose words
// can be looked up.
func lookUpProbe(t *testing.T, texts ...string) (*model, *ggui.Probe, *lookUpArea) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude"}})
	var msgs []*protocol.ChatMessage
	for i, text := range texts {
		msgs = append(msgs, &protocol.ChatMessage{Role: pick(i%2 == 0, "user", "assistant"), Text: text, Id: strconv.Itoa(i)})
	}
	state, turns := m.chatState("s"), ggui.State(chatTurns(msgs, nil))
	var a *lookUpArea
	p := ggui.ProbeBuilder(func() ggui.Widget {
		scroll, _ := chatFeed(m, "s", state, turns, widget.EmptyBox(), nil)
		a = &lookUpArea{area: widget.SelectionArea(scroll)}
		return surface.Widget(a)
	}, ggui.Sz(900, 900))
	t.Cleanup(p.Close)
	p.Frame()
	return m, p, a
}

// The word pressed is the one looked up, whichever message, style or line
// it is in and however often it is said, and it is left selected.
func TestAPressedWordIsLookedUp(t *testing.T) {
	long := strings.Repeat("the ship and the sea and ", 20) + "the lighthouse"
	_, p, a := lookUpProbe(t,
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
		at, ok := a.area.Find(tt.word, 0, tt.nth)
		if !ok {
			t.Fatalf("%q %d is not painted", tt.word, tt.nth)
		}
		p.Press(at.Center())
		word, box, ok := a.pressedWord()
		if !ok || word != tt.word || box != at {
			t.Errorf("pressing %q %d at %v looked up %q at %v, %v", tt.word, tt.nth, at, word, box, ok)
		}
		if got := a.area.SelectedText(); got != tt.word {
			t.Errorf("pressing %q left %q selected", tt.word, got)
		}
	}
}

// A press beside the words looks nothing up and selects nothing.
func TestAPressBesideWordsLooksNothingUp(t *testing.T) {
	_, p, a := lookUpProbe(t, "Hello there", "One word. 42 !!!")
	number, ok := a.area.Find("42", 0, 0)
	if !ok {
		t.Fatal("the number is not painted")
	}
	word, _ := a.area.Find("word", 0, 0)
	for name, at := range map[string]ggui.Point{
		"a number":           number.Center(),
		"the room below":     ggui.Pt(word.Center().X, word.Origin.Y+word.Size.H+60),
		"the room beside it": ggui.Pt(word.Origin.X+400, word.Center().Y),
	} {
		p.Press(at)
		if got, _, ok := a.pressedWord(); ok {
			t.Errorf("pressing %s looked up %q", name, got)
		}
		if got := a.area.SelectedText(); got != "" {
			t.Errorf("pressing %s left %q selected", name, got)
		}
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
		got := wordAround(text, lo, hi)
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
		if got := wordAround(tt.text, lo, lo+len(tt.click)); got != tt.want {
			t.Errorf("clicking %q in %q looks up %q, want %q", tt.click, tt.text, got, tt.want)
		}
	}
}

// Letting go of a link whose word was looked up does not open it; the next
// click on it does.
func TestLookingUpALinksWordDoesNotOpenIt(t *testing.T) {
	m, p, a := lookUpProbe(t, "Hello", "Read [the manual](https://example.com) first.")
	var opened []string
	m.openExternalURL = func(url string) error { opened = append(opened, url); return nil }
	at, ok := a.area.Find("manual", 0, 0)
	if !ok {
		t.Fatal("the link is not painted")
	}
	p.Press(at.Center())
	if word, _, _ := a.pressedWord(); word != "manual" {
		t.Fatalf("looked up %q", word)
	}
	m.lookedUp = true
	p.Release(at.Center())
	if len(opened) != 0 {
		t.Errorf("letting go opened %q", opened)
	}
	m.lookedUp = false
	p.Click(at.Center())
	if len(opened) != 1 {
		t.Errorf("a click opened %q", opened)
	}
}

func BenchmarkPressedWord(b *testing.B) {
	line := strings.Repeat("the ship and the sea and the shore ", 3) + "\n"
	text := widget.RichText(widget.Span(strings.Repeat(line, 1000) + "lighthouse")).NoWrap().Selectable()
	a := &lookUpArea{area: widget.SelectionArea(text)}
	p := ggui.NewProbe(surface.Widget(a), ggui.Sz(900, 700))
	defer p.Close()
	p.Frame()
	at, _ := a.area.Find("the", 0, 200)
	p.Press(at.Center())
	for b.Loop() {
		if word, _, _ := a.pressedWord(); word != "the" {
			b.Fatalf("looked up %q", word)
		}
	}
}
