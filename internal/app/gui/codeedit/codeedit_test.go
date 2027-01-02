package codeedit

import (
	"image/color"
	"math"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/pkg/rope"
)

// editorProbe shows an editor over text and focuses it.
func defaultStyle() Style { return Style{FontSize: 13, LineHeight: 1.4, CursorBlink: true} }

func editorProbe(t *testing.T, text string) (*Editor, *ggui.StateValue[string], *ggui.Probe) {
	t.Helper()
	v := ggui.State(text)
	e := New(v, defaultStyle)
	p := ggui.ProbeBuilder(func() ggui.Widget { return e.Widget() }, ggui.Sz(600, 400))
	t.Cleanup(p.Close)
	p.Frame()
	p.Click(ggui.Pt(300, 380))
	p.Frame()
	if !e.focused {
		t.Fatal("a click did not focus the editor")
	}
	return e, v, p
}

func TestEnterKeepsTheIndent(t *testing.T) {
	e, v, p := editorProbe(t, "func f() {\n\tif x {")
	e.input.Select(len(signal.Peek(v)), len(signal.Peek(v)))
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	p.Text("y")
	if got := signal.Peek(v); got != "func f() {\n\tif x {\n\ty" {
		t.Fatalf("got %q", got)
	}
}

func TestTabIndentsTheSelectedLines(t *testing.T) {
	e, v, p := editorProbe(t, "a\n  b\nc")
	e.input.Select(0, 4) // into the second line
	p.Type(ggui.Mods{}, ggui.KeyTab)
	if got := signal.Peek(v); got != "    a\n      b\nc" {
		t.Fatalf("indented %q", got)
	}
	p.Type(ggui.Mods{Shift: true}, ggui.KeyTab)
	if got := signal.Peek(v); got != "a\n  b\nc" {
		t.Fatalf("outdented %q", got)
	}
	// Without a selection Tab inserts an indent, as tabs where the text
	// has them.
	e2, v2, p2 := editorProbe(t, "\tx\ny")
	e2.input.Select(len("\tx\ny"), len("\tx\ny"))
	p2.Type(ggui.Mods{}, ggui.KeyTab)
	if got := signal.Peek(v2); got != "\tx\ny\t" {
		t.Fatalf("tab inserted %q", got)
	}
}

func TestUpAndDownKeepTheColumn(t *testing.T) {
	// The caret after "\tab" is at column 6; the line above, of spaces,
	// has its column 6 after six of them, and the short line between
	// takes the caret to its end and gives it back after.
	text := "        long\nx\n\tab"
	e, _, p := editorProbe(t, text)
	e.input.Select(len(text), len(text))
	p.Type(ggui.Mods{}, ggui.KeyArrowUp)
	if c := e.input.EditingState().Caret; c != 14 {
		t.Fatalf("up to the short line: caret %d, want its end, 14", c)
	}
	p.Type(ggui.Mods{}, ggui.KeyArrowUp)
	if c := e.input.EditingState().Caret; c != 6 {
		t.Fatalf("up again: caret %d, want 6", c)
	}
	p.Type(ggui.Mods{Shift: true}, ggui.KeyArrowDown, ggui.KeyArrowDown)
	if st := e.input.EditingState(); st.Anchor != 6 || st.Caret != len(text) {
		t.Fatalf("shift-down selected %d..%d", st.Anchor, st.Caret)
	}
}

func TestColumnsCountTabsAndWideCharacters(t *testing.T) {
	e := New(ggui.State(""), defaultStyle)
	line := "\t한a"
	if got := e.column(line, len(line)); got != 4+2+1 {
		t.Fatalf("column %d", got)
	}
	if got := e.offsetAtColumn(line, 5); got != 1 {
		t.Fatalf("column 5, inside 한, is offset %d, want before it", got)
	}
	if got := e.offsetAtColumn(line, 6); got != len("\t한") {
		t.Fatalf("column 6 is offset %d, want after 한", got)
	}
}

func TestReadOnlyEditorTakesNoEdits(t *testing.T) {
	e, v, p := editorProbe(t, "keep")
	e.ReadOnly(true)
	p.Text("x")
	p.Type(ggui.Mods{}, ggui.KeyBackspace, ggui.KeyEnter)
	if got := signal.Peek(v); got != "keep" {
		t.Fatalf("read-only text became %q", got)
	}
}

func TestWordAt(t *testing.T) {
	s := "foo_bar(baz)  x"
	for at, want := range map[int]string{0: "foo_bar", 5: "foo_bar", 7: "(", 9: "baz", 12: "  "} {
		a, b := wordAt(s, at)
		if s[a:b] != want {
			t.Errorf("at %d: %q, want %q", at, s[a:b], want)
		}
	}
}

func TestCommentToggle(t *testing.T) {
	e, v, p := editorProbe(t, "\tif x {\n\t\ty()\n\t}")
	e.Comment("// ")
	e.input.Select(0, len(signal.Peek(v)))
	cmd := ggui.Mods{Meta: runtime.GOOS == "darwin", Ctrl: runtime.GOOS != "darwin"}
	p.Type(cmd, ggui.KeySlash)
	if got := signal.Peek(v); got != "\t// if x {\n\t// \ty()\n\t// }" {
		t.Fatalf("commented %q", got)
	}
	p.Type(cmd, ggui.KeySlash)
	if got := signal.Peek(v); got != "\tif x {\n\t\ty()\n\t}" {
		t.Fatalf("uncommented %q", got)
	}
}

func TestLargeFileNavigationAndEditing(t *testing.T) {
	lines := make([]string, 1000)
	for i := range lines {
		lines[i] = "fmt.Println(\"line\")"
	}
	text := strings.Join(lines, "\n")
	e, v, p := editorProbe(t, text)

	// goToLine to line 500
	e.GoToLine(500)
	p.Frame()
	if c := signal.Get(e.Caret); c.Line != 500 || c.Lines != 1000 {
		t.Fatalf("expected caret at line 500 (total 1000), got %+v", c)
	}

	// Press Enter to split line
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	p.Frame()
	if c := signal.Get(e.Caret); c.Line != 501 || c.Lines != 1001 {
		t.Fatalf("after Enter, expected line 501 / total 1001, got %+v", c)
	}

	// Verify Rope state is synchronized
	if e.rope.Lines() != 1001 {
		t.Fatalf("expected rope lines 1001, got %d", e.rope.Lines())
	}
	_ = v
}

func TestEnsureRopeIncrementalParityAndUTF8Boundaries(t *testing.T) {
	text := ggui.State("")
	ed := New(text, defaultStyle)

	assertParity := func(step, s string) {
		t.Helper()
		r := ed.ensureRope(s)
		want := rope.New(s)
		if got := r.String(); got != s {
			t.Fatalf("%s: rope.String() = %q, want %q", step, got, s)
		}
		if ed.widest != want.LongestLine() {
			t.Fatalf("%s: widest = %d, want %d", step, ed.widest, want.LongestLine())
		}
		if r.Lines() != want.Lines() {
			t.Fatalf("%s: lines = %d, want %d", step, r.Lines(), want.Lines())
		}
		for i := range want.Lines() {
			if r.LineStart(i) != want.LineStart(i) || r.LineEnd(i) != want.LineEnd(i) {
				t.Fatalf("%s: line %d [%d,%d) != [%d,%d)", step, i, r.LineStart(i), r.LineEnd(i), want.LineStart(i), want.LineEnd(i))
			}
		}
		for pos := 0; pos <= len(s); pos++ {
			if r.LineOf(pos) != want.LineOf(pos) {
				t.Fatalf("%s: LineOf(%d) = %d, want %d", step, pos, r.LineOf(pos), want.LineOf(pos))
			}
		}
	}

	steps := []struct {
		name string
		text string
	}{
		{"initial", "alpha\nbeta\ngamma"},
		{"unchanged", "alpha\nbeta\ngamma"},
		{"insert-middle", "alpha\nbeta-two\ngamma"},
		{"repeated-char-insert", "aa"},
		{"repeated-char-grow", "aaa"},
		{"repeated-char-shrink", "aa"},
		{"prepend", "prefix-" + "aa"},
		{"append", "prefix-aa-suffix"},
		{"delete-middle", "prefix-suffix"},
		{"utf8-emoji-init", "hello 👋 world\nline2"},
		{"utf8-emoji-replace", "hello 🌍 world\nline2"},
		{"utf8-accent-init", "café"},
		{"utf8-accent-replace", "cafè"},
		{"utf8-hangul", "가나다\n라마바사"},
		{"utf8-hangul-edit", "가나X다\n라마바사"},
		{"full-replace", "completely different\ncontent\nhere"},
		{"empty", ""},
		{"from-empty", "back again\nwith lines"},
		{"large-prefix-edit", strings.Repeat("line\n", 200) + "middle\n" + strings.Repeat("tail\n", 200)},
		{"large-prefix-edit-2", strings.Repeat("line\n", 200) + "MIDDLE-UPDATED\n" + strings.Repeat("tail\n", 200)},
	}
	for _, st := range steps {
		assertParity(st.name, st.text)
	}
}

func TestRopeEditBoundsNoOverlapAndRuneBoundaries(t *testing.T) {
	pairs := [][2]string{
		{"aa", "aaa"},
		{"aaa", "aa"},
		{"ababa", "abababa"},
		{"é", "è"},
		{"hello 👋 world", "hello 🌍 world"},
		{"가나다", "가라다"},
		{"", "abc"},
		{"abc", ""},
	}
	for _, p := range pairs {
		prev, next := p[0], p[1]
		pre, suf := ropeEditBounds(prev, next)
		limit := min(len(prev), len(next))
		if pre < 0 || suf < 0 || pre+suf > limit {
			t.Fatalf("overlap for %q -> %q: pre=%d suf=%d limit=%d", prev, next, pre, suf, limit)
		}
		if pre < len(prev) && !utf8.RuneStart(prev[pre]) {
			t.Fatalf("pre=%d not rune start in %q", pre, prev)
		}
		if pre < len(next) && !utf8.RuneStart(next[pre]) {
			t.Fatalf("pre=%d not rune start in %q", pre, next)
		}
		if suf > 0 && (!utf8.RuneStart(prev[len(prev)-suf]) || !utf8.RuneStart(next[len(next)-suf])) {
			t.Fatalf("suf=%d not rune start for %q -> %q", suf, prev, next)
		}
		rebuilt := prev[:pre] + next[pre:len(next)-suf] + prev[len(prev)-suf:]
		if rebuilt != next {
			t.Fatalf("rebuilt %q != %q (pre=%d suf=%d)", rebuilt, next, pre, suf)
		}
	}
}

func TestEditorPublishesTheCaret(t *testing.T) {
	e, _, p := editorProbe(t, "ab\n한글x")
	e.input.Select(0, 0)
	p.Type(ggui.Mods{}, ggui.KeyArrowDown, ggui.KeyArrowRight, ggui.KeyArrowRight)
	if c := signal.Peek(e.Caret); c != (CaretPos{Line: 2, Col: 3, Lines: 2}) {
		t.Fatalf("caret %+v", c)
	}
	p.Type(ggui.Mods{Shift: true}, ggui.KeyArrowLeft)
	if c := signal.Peek(e.Caret); c.Selected != 1 {
		t.Fatalf("selected %+v", c)
	}
}

func TestGoToLineAfterAsyncTextLoad(t *testing.T) {
	e, v, p := editorProbe(t, "")
	signal.Set(v, "l1\nl2\nl3\nl4\nl5\n")
	// Call GoToLine before the next frame flushes TextInput's observer.
	e.GoToLine(4)
	p.Frame()
	if c := signal.Peek(e.Caret); c.Line != 4 || c.Col != 1 {
		t.Fatalf("caret after deferred GoToLine = %+v, want line 4 col 1", c)
	}
}

func TestPaintLineClampsHugeSingleLine(t *testing.T) {
	// A 500 KB single-line minified payload must only emit the visible columns,
	// both at scrollX=0 and scrolled deep into the line.
	const total = 500_000
	line := strings.Repeat("abcdefghij", total/10)
	fg := color.RGBA{R: 200, G: 200, B: 200, A: 255}
	hi := color.RGBA{R: 255, G: 100, B: 100, A: 255}
	spans := []StyleSpan{{Start: 250_005, End: 250_015, Color: hi}}

	const cellW = 8.0
	const left = 40.0
	const right = 40.0 + 80*cellW // 80 visible columns

	for _, tc := range []struct {
		name    string
		scrollX float64
		wantMax int
	}{
		{"start", 0, 85},
		{"scrolled-mid", 250_000 * cellW, 85},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var emittedBytes int
			var sawHighlight bool
			visitVisibleLineRuns(line, 0, spans, left-tc.scrollX, left, right, cellW, 4, fg, func(run string, x float64, c color.Color, ascii bool) {
				emittedBytes += len(run)
				if c == hi {
					sawHighlight = true
				}
				if x+float64(len(run))*cellW < left-cellW {
					t.Errorf("emitted off-screen left run %q at x=%.1f (left=%.1f)", run, x, left)
				}
				if x > right {
					t.Errorf("emitted off-screen right run %q at x=%.1f (right=%.1f)", run, x, right)
				}
			})
			if emittedBytes == 0 || emittedBytes > tc.wantMax {
				t.Fatalf("emitted %d bytes, want in (0, %d]", emittedBytes, tc.wantMax)
			}
			if tc.name == "scrolled-mid" && !sawHighlight {
				t.Fatal("expected highlighted span in scrolled viewport")
			}
		})
	}
}

func FuzzPaintLineClamping(f *testing.F) {
	f.Add("hello\tworld 한á🎉  end", 0, 120, 4, 3, 10)
	f.Add(strings.Repeat("xy", 200), 150, 80, 4, 20, 40)
	f.Add("   \t\t가나다라마바사\t1234567890", 30, 60, 8, 5, 18)

	fg := color.RGBA{R: 10, G: 20, B: 30, A: 255}
	hi := color.RGBA{R: 200, G: 50, B: 60, A: 255}

	type cell struct {
		text string
		fg   color.Color
	}
	f.Fuzz(func(t *testing.T, line string, scrollCols, viewCols, tabSize, spanA, spanB int) {
		if !utf8.ValidString(line) || len(line) > 4096 {
			return
		}
		scrollCols = ((scrollCols % 500) + 500) % 500
		viewCols = ((viewCols%200)+200)%200 + 1
		tabSize = ((tabSize%8)+8)%8 + 1

		var spans []StyleSpan
		if len(line) > 0 {
			a := ((spanA % len(line)) + len(line)) % len(line)
			b := ((spanB % len(line)) + len(line)) % len(line)
			if a > b {
				a, b = b, a
			}
			if a < b {
				spans = []StyleSpan{{Start: a, End: b, Color: hi}}
			}
		}

		const cellW = 8.0
		const left = 32.0
		right := left + float64(viewCols)*cellW
		x0 := left - float64(scrollCols)*cellW

		// Reference: walk the whole line and record every non-space grapheme
		// whose horizontal interval overlaps [left, right].
		want := map[int]cell{}
		col := 0
		for i := 0; i < len(line); {
			x := x0 + float64(col)*cellW
			c := line[i]
			switch {
			case c == '\t':
				col += tabSize - col%tabSize
				i++
			case c == ' ':
				col++
				i++
			case c < utf8.RuneSelf:
				var colr color.Color = fg
				if len(spans) == 1 && i >= spans[0].Start && i < spans[0].End {
					colr = hi
				}
				if x+cellW > left && x < right {
					want[col] = cell{text: line[i : i+1], fg: colr}
				}
				col++
				i++
			default:
				r, n := utf8.DecodeRuneInString(line[i:])
				j := i + n
				for j < len(line) {
					r2, n2 := utf8.DecodeRuneInString(line[j:])
					if RuneCells(r2) != 0 {
						break
					}
					j += n2
				}
				w := max(RuneCells(r), 1)
				var colr color.Color = fg
				if len(spans) == 1 && i >= spans[0].Start && i < spans[0].End {
					colr = hi
				}
				if x+float64(w)*cellW > left && x < right {
					want[col] = cell{text: line[i:j], fg: colr}
				}
				col += w
				i = j
			}
		}

		got := map[int]cell{}
		visitVisibleLineRuns(line, 0, spans, x0, left, right, cellW, tabSize, fg, func(run string, x float64, c color.Color, ascii bool) {
			if ascii {
				baseCol := int(math.Round((x - x0) / cellW))
				for k := range len(run) {
					if run[k] == ' ' {
						continue
					}
					cx := x0 + float64(baseCol+k)*cellW
					if cx+cellW > left && cx < right {
						got[baseCol+k] = cell{text: run[k : k+1], fg: c}
					}
				}
			} else {
				baseCol := int(math.Round((x - x0) / cellW))
				r, _ := utf8.DecodeRuneInString(run)
				w := max(RuneCells(r), 1)
				if x+float64(w)*cellW > left && x < right {
					got[baseCol] = cell{text: run, fg: c}
				}
			}
		})

		if len(got) != len(want) {
			t.Fatalf("visible cell count mismatch: got %d, want %d (line=%q scroll=%d view=%d)", len(got), len(want), line, scrollCols, viewCols)
		}
		for k, w := range want {
			if g, ok := got[k]; !ok || g != w {
				t.Fatalf("col %d: got %+v (ok=%v), want %+v", k, g, ok, w)
			}
		}
	})
}

func TestTheEditorAsksForTheColoursOfWhatShows(t *testing.T) {
	text := strings.Repeat("some text\r\n", 500) + "the end"
	v := ggui.State(text)
	type asked struct{ from, to int }
	var last asked
	e := New(v, defaultStyle).Colors(func(s string, from, to int, _ skin.Palette) []StyleSpan {
		if s != text {
			t.Fatalf("asked for the colours of %q", s)
		}
		last = asked{from, to}
		return nil
	})
	p := ggui.ProbeBuilder(func() ggui.Widget { return e.Widget() }, ggui.Sz(600, 400))
	defer p.Close()
	p.Frame()
	line := len("some text\r\n")
	if last.from != 0 || last.to < 15*line || last.to > 40*line {
		t.Fatalf("at the start it asks for %+v", last)
	}
	e.GoToLine(250)
	p.Frame()
	if last.from > 249*line || last.to < 250*line-2 || last.to-last.from > 40*line || last.from%line != 0 {
		t.Fatalf("at line 250 it asks for %+v, line %d", last, 249*line)
	}
	e.GoToLine(501)
	p.Frame()
	if last.to != len(text) {
		t.Fatalf("at the end it asks for %+v of %d", last, len(text))
	}
}

func TestEditorPointerCancelClearsDragState(t *testing.T) {
	v := ggui.State("alpha beta gamma")
	e := New(v, defaultStyle)
	p := ggui.ProbeBuilder(func() ggui.Widget { return e.Widget() }, ggui.Sz(400, 120))
	defer p.Close()
	p.Frame()

	e.HandlePointer(ggui.PointerEvent{Kind: ggui.PointerDown, Button: ggui.MouseButtonLeft, Pos: ggui.Pt(e.textX+4, e.rect.Origin.Y+4)})
	if e.dragFrom < 0 {
		t.Fatal("expected PointerDown to start selection drag")
	}
	e.HandlePointer(ggui.PointerEvent{Kind: ggui.PointerCancel, Button: ggui.MouseButtonLeft})
	if e.dragFrom != -1 {
		t.Fatalf("expected PointerCancel to clear dragFrom, got %d", e.dragFrom)
	}
}
