package codeedit

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
)

func TestFindCaseInsensitiveAndUTF8(t *testing.T) {
	text := "Hello Über 한글\nüber HELLO\n한글 world"
	v := ggui.State(text)
	e := New(v, defaultStyle)

	at, count := e.FindQuery("über")
	if at != 1 || count != 2 {
		t.Fatalf("FindQuery(über) = (%d, %d), want (1, 2)", at, count)
	}
	st := e.input.EditingState()
	if got := st.Text[st.Anchor:st.Caret]; got != "Über" {
		t.Fatalf("selected %q, want %q", got, "Über")
	}

	at, count = e.Find("über", true)
	if at != 2 || count != 2 {
		t.Fatalf("Find(über, true) = (%d, %d), want (2, 2)", at, count)
	}
	st = e.input.EditingState()
	if got := st.Text[st.Anchor:st.Caret]; got != "über" {
		t.Fatalf("selected %q, want %q", got, "über")
	}

	at, count = e.FindQuery("한글")
	if at != 2 || count != 2 {
		// Caret was on line 2 after "über", so next "한글" is on line 3 (match 2/2).
		t.Fatalf("FindQuery(한글) from mid-file = (%d, %d), want (2, 2)", at, count)
	}
	st = e.input.EditingState()
	if got := st.Text[st.Anchor:st.Caret]; got != "한글" {
		t.Fatalf("selected %q, want %q", got, "한글")
	}
}

func TestFindIncrementalQueryStaysOnMatch(t *testing.T) {
	text := "alpha hay haystack hall"
	v := ggui.State(text)
	e := New(v, defaultStyle)

	// Start at byte 0: "h" matches "alpha" (1), "hay" (2), "haystack" (3), "hall" (4).
	at, count := e.FindQuery("h")
	if at != 1 || count != 4 {
		t.Fatalf("FindQuery(h) = (%d, %d), want (1, 4)", at, count)
	}
	// Step to "hay" (match 2).
	at, count = e.Find("h", true)
	if at != 2 || count != 4 {
		t.Fatalf("step to 2nd h = (%d, %d), want (2, 4)", at, count)
	}
	wantPos := strings.Index(text, "hay")
	if st := e.input.EditingState(); st.Anchor != wantPos || st.Caret != wantPos+1 {
		t.Fatalf("2nd h range = [%d,%d), want [%d,%d)", st.Anchor, st.Caret, wantPos, wantPos+1)
	}

	// Incremental typing "h" -> "ha" -> "hay" stays anchored at wantPos ("hay").
	// Note "alpha" also ends in "ha", so "ha" has 4 matches and "hay" is match 2/4.
	at, count = e.FindQuery("ha")
	if at != 2 || count != 4 {
		t.Fatalf("FindQuery(ha) = (%d, %d), want (2, 4)", at, count)
	}
	if st := e.input.EditingState(); st.Anchor != wantPos || st.Caret != wantPos+2 {
		t.Fatalf("ha range = [%d,%d), want [%d,%d)", st.Anchor, st.Caret, wantPos, wantPos+2)
	}

	at, count = e.FindQuery("hay")
	if at != 1 || count != 2 {
		t.Fatalf("FindQuery(hay) = (%d, %d), want (1, 2)", at, count)
	}
	if st := e.input.EditingState(); st.Anchor != wantPos || st.Caret != wantPos+3 {
		t.Fatalf("hay range = [%d,%d), want [%d,%d)", st.Anchor, st.Caret, wantPos, wantPos+3)
	}

	// Typing "hays" advances cleanly to "haystack".
	wantStack := strings.Index(text, "haystack")
	at, count = e.FindQuery("hays")
	if at != 1 || count != 1 {
		t.Fatalf("FindQuery(hays) = (%d, %d), want (1, 1)", at, count)
	}
	if st := e.input.EditingState(); st.Anchor != wantStack || st.Caret != wantStack+4 {
		t.Fatalf("hays range = [%d,%d), want [%d,%d)", st.Anchor, st.Caret, wantStack, wantStack+4)
	}
}

func TestFindForwardBackwardWrapAndScroll(t *testing.T) {
	var b strings.Builder
	for i := range 80 {
		if i == 1 || i == 40 || i == 75 {
			fmt.Fprintf(&b, "line %d has needle here\n", i)
		} else {
			fmt.Fprintf(&b, "line %d plain content\n", i)
		}
	}
	v := ggui.State(b.String())
	e := New(v, defaultStyle)
	p := ggui.ProbeBuilder(func() ggui.Widget { return e.Widget() }, ggui.Sz(500, 200))
	defer p.Close()
	p.Frame()

	at, count := e.FindQuery("needle")
	if at != 1 || count != 3 {
		t.Fatalf("initial FindQuery = (%d, %d), want (1, 3)", at, count)
	}
	p.Frame()
	if e.scrollY != 0 {
		t.Fatalf("scrollY for line 1 = %v, want 0", e.scrollY)
	}

	// Step forward to match 2/3 (line 40, offscreen): scrollY must advance.
	at, count = e.Find("needle", true)
	if at != 2 || count != 3 {
		t.Fatalf("step 2 = (%d, %d), want (2, 3)", at, count)
	}
	p.Frame()
	if e.scrollY <= 0 {
		t.Fatalf("scrollY did not advance for line 40 match: %v", e.scrollY)
	}
	midScroll := e.scrollY

	// Step forward to 3/3 (line 75): scrolls further down.
	at, count = e.Find("needle", true)
	if at != 3 || count != 3 {
		t.Fatalf("step 3 = (%d, %d), want (3, 3)", at, count)
	}
	p.Frame()
	if e.scrollY <= midScroll {
		t.Fatalf("scrollY (%v) did not advance past midScroll (%v) for line 75", e.scrollY, midScroll)
	}

	// Wrap forward 3/3 -> 1/3.
	at, count = e.Find("needle", true)
	if at != 1 || count != 3 {
		t.Fatalf("wrap forward = (%d, %d), want (1, 3)", at, count)
	}
	p.Frame()
	if e.scrollY >= midScroll {
		t.Fatalf("scrollY (%v) did not return near top on wrap", e.scrollY)
	}

	// Wrap backward 1/3 -> 3/3.
	at, count = e.Find("needle", false)
	if at != 3 || count != 3 {
		t.Fatalf("wrap backward = (%d, %d), want (3, 3)", at, count)
	}
	p.Frame()
	if e.scrollY <= midScroll {
		t.Fatalf("scrollY (%v) did not scroll to bottom on backward wrap", e.scrollY)
	}
}

func TestFindHighlightsUnfocusedAndEndFindClearsThem(t *testing.T) {
	// Verify both Dark and Light palettes produce distinct opaque highlight colors.
	for _, pal := range []skin.Palette{skin.Dark, skin.Light} {
		passive, active := findHighlightColors(pal)
		if passive.A != 0xff || active.A != 0xff {
			t.Fatalf("%s highlight colors must be opaque: passive=%+v active=%+v", pal.Name, passive, active)
		}
		if passive == active || passive == pal.Surface0 || active == pal.Surface0 || active == pal.Selection {
			t.Fatalf("%s highlight colors lack distinction: passive=%+v active=%+v bg=%+v sel=%+v",
				pal.Name, passive, active, pal.Surface0, pal.Selection)
		}
	}

	v := ggui.State("foo bar foo baz foo")
	e := New(v, defaultStyle)
	p := ggui.ProbeBuilder(func() ggui.Widget { return e.Widget() }, ggui.Sz(500, 160))
	defer p.Close()
	p.Frame()
	if e.focused {
		t.Fatal("expected editor to start unfocused")
	}

	at, count := e.FindQuery("foo")
	if at != 1 || count != 3 {
		t.Fatalf("FindQuery = (%d, %d), want (1, 3)", at, count)
	}
	p.Frame()
	if e.focused {
		t.Fatal("FindQuery should not require editor focus")
	}
	if len(e.findMatches) != 3 || e.findCur != 0 {
		t.Fatalf("find state while unfocused: matches=%d cur=%d", len(e.findMatches), e.findCur)
	}

	// Remember caret/selection before EndFind.
	before := e.input.EditingState()
	e.EndFind()
	p.Frame()

	after := e.input.EditingState()
	if after.Anchor != before.Anchor || after.Caret != before.Caret {
		t.Fatalf("EndFind moved selection from [%d,%d) to [%d,%d)", before.Anchor, before.Caret, after.Anchor, after.Caret)
	}
	if e.findNeedle != "" || len(e.findMatches) != 0 || e.findCur != -1 {
		t.Fatalf("EndFind did not clear find state: needle=%q matches=%d cur=%d", e.findNeedle, len(e.findMatches), e.findCur)
	}
}

func TestFindLiveEditRefreshesWithoutStaleOffsets(t *testing.T) {
	v := ggui.State("cat dog cat bird cat")
	e := New(v, defaultStyle)
	p := ggui.ProbeBuilder(func() ggui.Widget { return e.Widget() }, ggui.Sz(500, 160))
	defer p.Close()
	p.Frame()

	at, count := e.FindQuery("cat")
	if at != 1 || count != 3 {
		t.Fatalf("initial = (%d, %d), want (1, 3)", at, count)
	}

	// Shrink text dramatically while find is active; Paint and FindRefresh must
	// recompute cleanly without out-of-bounds panics.
	signal.Set(v, "cat")
	p.Frame()
	at, count = e.FindRefresh()
	if at != 1 || count != 1 {
		t.Fatalf("after shrink FindRefresh = (%d, %d), want (1, 1)", at, count)
	}

	// Remove all matches.
	signal.Set(v, "none")
	p.Frame()
	at, count = e.FindRefresh()
	if at != 0 || count != 0 {
		t.Fatalf("after removing matches FindRefresh = (%d, %d), want (0, 0)", at, count)
	}

	// Empty query clears find.
	at, count = e.Find("", true)
	if at != 0 || count != 0 {
		t.Fatalf("Find empty = (%d, %d), want (0, 0)", at, count)
	}
}

func FuzzComputeFindMatches(f *testing.F) {
	seeds := [][2]string{
		{"", ""},
		{"abc", ""},
		{"", "abc"},
		{"a", "A"},
		{"İ", "i"},
		{"ı", "I"},
		{"İstanbul ıstanbul", "i"},
		{"ß", "s"},
		{"straße STRASSE", "straße"},
		{"\u212a", "k"},
		{"kelvin \u212a K", "k"},
		{"ǅ Ǆ ǆ", "ǆ"},
		{"hello\nworld\nHELLO\nWORLD", "hello"},
		{"hello\nworld", "\n"},
		{"\xff\xfeabc\xffABC", "abc"},
		{"\xff\xfeabc", "\xff"},
		{"αβγ ΑΒΓ", "β"},
	}
	for _, s := range seeds {
		f.Add(s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, text, needle string) {
		matches := computeFindMatches(text, needle)
		if needle == "" || text == "" {
			if len(matches) != 0 {
				t.Fatalf("expected no matches for text=%q needle=%q, got %v", text, needle, matches)
			}
			return
		}
		validUTF8 := utf8.ValidString(text)
		prevHi := 0
		for i, m := range matches {
			lo, hi := m[0], m[1]
			if lo < 0 || lo >= hi || hi > len(text) {
				t.Fatalf("match[%d] = [%d, %d) out of bounds for len(text)=%d", i, lo, hi, len(text))
			}
			if i > 0 && lo < prevHi {
				t.Fatalf("match[%d] = [%d, %d) overlaps or is unsorted after prevHi=%d", i, lo, hi, prevHi)
			}
			if validUTF8 {
				if !utf8.RuneStart(text[lo]) {
					t.Fatalf("match[%d] lo=%d is not a UTF-8 rune boundary in %q", i, lo, text)
				}
				if hi < len(text) && !utf8.RuneStart(text[hi]) {
					t.Fatalf("match[%d] hi=%d is not a UTF-8 rune boundary in %q", i, hi, text)
				}
			}
			prevHi = hi
		}
	})
}
