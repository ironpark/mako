package codeedit

import (
	"regexp"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

var cmdKey = ggui.Mods{Meta: runtime.GOOS == "darwin", Ctrl: runtime.GOOS != "darwin"}

// withBreaks is text, whose lines end in "\n", with those the bits of crlf
// pick, over and over, ending in "\r\n", and where each offset of text is in
// it.
func withBreaks(text string, crlf uint8) (string, []int) {
	var b strings.Builder
	at := make([]int, 0, len(text)+1)
	n := 0
	for i := range len(text) {
		at = append(at, b.Len())
		if text[i] == '\n' {
			if crlf>>(n%8)&1 == 1 {
				b.WriteByte('\r')
			}
			n++
		}
		b.WriteByte(text[i])
	}
	return b.String(), append(at, b.Len())
}

var lineBreaks = regexp.MustCompile(`\r?\n`)

// The commands over lines do to a text what they do to the same text with
// every line ending in "\n", whatever ends its lines, and leave each line
// its own ending; Enter gives the new line the ending of the one it breaks.
func FuzzLineCommandsKeepTheLineBreaks(f *testing.F) {
	for _, crlf := range []uint8{0, 0xff, 0b0110} {
		f.Add("a\n\nb\n", crlf, uint16(0), uint16(4))
		f.Add("if x {\n\ta\n}\n", crlf, uint16(6), uint16(6))
		f.Add("// a\n\n// b\n", crlf, uint16(0), uint16(11))
		f.Add("  한글 // 😀\n\t\n    é\nlast", crlf, uint16(5), uint16(24))
		f.Add("\n\n", crlf, uint16(1), uint16(1))
		f.Add("x", crlf, uint16(1), uint16(0))
	}
	f.Fuzz(func(t *testing.T, text string, crlf uint8, anchor, caret uint16) {
		if !utf8.ValidString(text) || strings.Contains(text, "\r") || len(text) > 1<<12 {
			t.Skip()
		}
		src, at := withBreaks(text, crlf)
		a, c := int(anchor)%len(at), int(caret)%len(at)
		run := func(text string, a, c int, op func(*Editor)) (string, int, int) {
			v := ggui.State(text)
			e := New(v, defaultStyle).Comment("// ")
			e.input.Select(a, c)
			op(e)
			st := e.input.EditingState()
			got := signal.Peek(v)
			if st.Text != got {
				t.Fatalf("the editor has %q, its text is %q", st.Text, got)
			}
			for _, i := range []int{st.Anchor, st.Caret} {
				if i < 0 || i > len(got) || i < len(got) && !utf8.RuneStart(got[i]) || i > 0 && i < len(got) && got[i-1:i+1] == "\r\n" {
					t.Fatalf("offset %d splits a character of %q", i, got)
				}
			}
			return got, st.Anchor, st.Caret
		}
		ops := map[string]func(*Editor){
			"indent":  func(e *Editor) { e.indent(false) },
			"outdent": func(e *Editor) { e.indent(true) },
			"comment": func(e *Editor) { e.toggleComment() },
			"enter":   func(e *Editor) { e.command(ggui.KeyEvent{Kind: ggui.KeyPress, Key: ggui.KeyEnter}) },
			"down":    func(e *Editor) { e.moveLines(1, true) },
			"up":      func(e *Editor) { e.moveLines(-1, false) },
		}
		for name, op := range ops {
			want, wa, wc := run(text, a, c, op)
			got, ga, gc := run(src, at[a], at[c], op)
			if lf := strings.ReplaceAll(got, "\r\n", "\n"); lf != want {
				t.Fatalf("%s of %q (%d, %d): %q, want the lines of %q", name, src, at[a], at[c], got, want)
			}
			for _, o := range [][2]int{{ga, wa}, {gc, wc}} {
				if lf := len(strings.ReplaceAll(got[:o[0]], "\r\n", "\n")); lf != o[1] {
					t.Fatalf("%s of %q: selected %d..%d of %q, want %d..%d of %q", name, src, ga, gc, got, wa, wc, want)
				}
			}
			before, after := lineBreaks.FindAllString(src, -1), lineBreaks.FindAllString(got, -1)
			// The selection's line breaks go where the text replaces it.
			lo, hi := min(at[a], at[c]), max(at[a], at[c])
			first, last := strings.Count(src[:lo], "\n"), strings.Count(src[:hi], "\n")
			if len(after) != len(before) || name == "enter" {
				kept := append([]string{}, before[:first]...)
				if name == "enter" {
					br := "\n"
					if len(before) > 0 {
						br = before[min(first, len(before)-1)]
					}
					kept = append(kept, br)
				}
				before = append(kept, before[last:]...)
			}
			if strings.Join(after, ",") != strings.Join(before, ",") {
				t.Fatalf("%s of %q (%d, %d): %q ends its lines in %q, want %q", name, src, lo, hi, got, after, before)
			}
		}
		// Indented and taken back, or commented out and in again, the text
		// is as it was.
		if first, last := strings.Count(text[:min(a, c)], "\n"), strings.Count(text[:max(a, c)], "\n"); last > first+1 {
			if got, _, _ := run(src, at[a], at[c], func(e *Editor) { e.indent(false); e.indent(true) }); got != src {
				t.Fatalf("indented and outdented %q is %q", src, got)
			}
		}
		if !strings.Contains(text, "//") {
			if got, _, _ := run(src, at[a], at[c], func(e *Editor) { e.toggleComment(); e.toggleComment() }); got != src {
				t.Fatalf("commented out and in %q is %q", src, got)
			}
		}
	})
}

func TestLineCommandsInACRLFText(t *testing.T) {
	const text = "if x {\r\n\ta\r\n\r\n}\r\n"
	for _, tc := range []struct {
		name          string
		anchor, caret int
		mods          ggui.Mods
		key           ggui.KeyboardKey
		want          string
	}{
		{"enter", 6, 6, ggui.Mods{}, ggui.KeyEnter, "if x {\r\n\r\n\ta\r\n\r\n}\r\n"},
		{"indent", 0, len(text), ggui.Mods{}, ggui.KeyTab, "\tif x {\r\n\t\ta\r\n\r\n\t}\r\n"},
		{"comment", 0, len(text), cmdKey, ggui.KeySlash, "// if x {\r\n// \ta\r\n\r\n// }\r\n"},
		{"paste", 6, 6, cmdKey, ggui.KeyV, "if x {1\r\n2\r\n3\r\n\ta\r\n\r\n}\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, v, p := editorProbe(t, text)
			e.Comment("// ")
			p.Clipboard().Write("1\n2\r\n3")
			e.input.Select(tc.anchor, tc.caret)
			p.Type(tc.mods, tc.key)
			if got := signal.Peek(v); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// The end of a line is before its break: where End, a click past it and a
// word selected there stop.
func TestALineEndsBeforeItsCRLF(t *testing.T) {
	e, _, p := editorProbe(t, "ab)\r\nlonger line\r\n")
	e.input.Select(len("ab)\r\nlonger"), len("ab)\r\nlonger"))
	p.Type(ggui.Mods{}, ggui.KeyArrowUp)
	if c := e.input.EditingState().Caret; c != 3 {
		t.Fatalf("up to the shorter line: caret %d, want 3", c)
	}
	if a, b := wordAt("ab)\r\n", 3); a != 3 || b != 3 {
		t.Fatalf("the word at the end of the line is %d..%d", a, b)
	}
}
