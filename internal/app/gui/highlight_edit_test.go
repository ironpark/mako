package gui

import (
	"fmt"
	"image/color"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/app/gui/skin"
)

// bytesColors is the colour of each byte of [from, to).
func bytesColors(spans []styleSpan, from, to int) []color.Color {
	out := make([]color.Color, to-from)
	for _, s := range spans {
		for i := max(s.Start, from); i < min(s.End, to); i++ {
			out[i-from] = s.Color
		}
	}
	return out
}

// editSources is a text per language: ones whose grammar was seen to parse an
// edited tree unlike the text alone, and one with parts in others, long
// enough that a file of it has fewer than maxInjections.
var editSources = map[string]string{
	"a.go":   "package main\n\nimport \"fmt\"\n\n// 주석 says hi.\nfunc main() {\n\tx := []int{1, 2}\n\tfmt.Println(\"안녕\", x[0], `raw\ntext`)\n}\n",
	"a.md":   "# Title\n\nSome *text* and `code` 한글.\n\n```go\n" + strings.Repeat("func f() string { return \"a\" }\n", 20) + "```\n\n- item\n\n```sh\ncat <<EOF\n$x\nEOF\n```\n\n> quote\n",
	"a.sh":   "set -eu\nfor f in *.go; do\n  echo \"$f ${HOME}\" | grep -v x > /dev/null\ndone\ncat <<EOF\nhi $x\nEOF\n",
	"a.c":    "#include <stdio.h>\n\n/* c */\nstatic int add(int a, int b) { return a + b; }\nint main(void) { printf(\"%d\\n\", add(1, 2)); return 0; }\n",
	"a.java": "public class A<T> {\n  @Override\n  public String toString() { return \"a\" + List.of(1).size(); }\n}\n",
	"a.css":  "@media (min-width: 10px) {\n  .a > #b:hover { color: #fff; margin: 0 auto !important; }\n}\n",
}

// Whatever edits a text came by, and whichever part of it shows, that part is
// coloured as a file opened with that text is once the edits stop.
func TestEditedTextIsColouredAsANewOne(t *testing.T) {
	h := newHighlighter()
	defer h.close()
	const rounds = 2
	for path, chunk := range editSources {
		t.Run(path, func(t *testing.T) {
			l, ok := h.languageFor(path, "")
			if !ok {
				t.Fatal("no language")
			}
			rng := rand.New(rand.NewPCG(3, 7))
			for round := range rounds {
				// More than what is highlighted at once.
				text := strings.Repeat(chunk, 3*hlMargin/len(chunk)+1)
				d := &docSyntax{h: h, lang: l, wake: func() {}}
				for step := range 12 {
					at := rng.IntN(len(text))
					if step%3 != 0 {
						at = len(text)/2 + rng.IntN(200)
					}
					cut, put := 0, ""
					switch rng.IntN(4) {
					case 0:
						cut = rng.IntN(6)
					case 1:
						put = []string{"\"", "(", "}", "\n", " ", "한", "/*", "`", "```\n", "EOF"}[rng.IntN(10)]
					case 2:
						put = chunk[rng.IntN(len(chunk)):]
					case 3:
						cut, put = rng.IntN(40), "x"
					}
					text = text[:at] + put + text[min(at+cut, len(text)):]
					from := min(max(at-rng.IntN(2000), 0), len(text))
					to := min(from+rng.IntN(4000), len(text))
					d.colorsIn(text, from, to, skin.Dark)
					if rng.IntN(3) == 0 {
						continue // typed on before it is parsed
					}
					awaitIdle(t, d)
					d.settle()
					awaitIdle(t, d)
					got := bytesColors(d.colorsIn(text, from, to, skin.Dark), from, to)
					fresh := &docSyntax{h: h, lang: l, wake: func() {}}
					fresh.colors(text, skin.Dark)
					awaitIdle(t, fresh)
					want := bytesColors(fresh.colors(text, skin.Dark), from, to)
					for i := range got {
						if got[i] != want[i] {
							t.Fatalf("round %d, step %d: byte %d, in %q, is %v, want %v", round, step, from+i,
								text[max(from+i-20, 0):min(from+i+20, len(text))], got[i], want[i])
						}
					}
				}
			}
		})
	}
}

// The tree of an edited text can be another than the text's own, as with a
// name typed before a function in C. The colours are right once it has not
// changed for a while.
func TestEditedTextSettles(t *testing.T) {
	h := newHighlighter()
	defer h.close()
	l, _ := h.languageFor("a.c", "")
	text := "#include <stdio.h>\n\n/* c */\nstatic int add(int a, int b) { return a + b; }\n"
	typed := strings.Replace(text, "\n\n", "\nx\n", 1)
	woke := make(chan struct{}, 8)
	wake := func() { woke <- struct{}{} }
	want := colorAt(awaitColors(t, &docSyntax{h: h, lang: l, wake: wake}, woke, typed), typed, "int")

	d := &docSyntax{h: h, lang: l, wake: wake}
	awaitColors(t, d, woke, text)
	if got := colorAt(awaitColors(t, d, woke, typed), typed, "int"); got == want {
		t.Skip("the grammar parses the edited tree as the text alone")
	}
	if got := colorAt(awaitColors(t, d, woke, typed), typed, "int"); got != want {
		t.Fatalf("settled, it is coloured %v, want %v", got, want)
	}
	awaitIdle(t, d)
	if d.settle(); len(woke) != 0 {
		t.Fatal("the same colours were shown again")
	}
}

// Scrolled to, text far from what was highlighted gets its colours, from the
// tree the text has already (for wasmtime-backed grammars) and via range
// highlighting (for ggui/syntax/builtin grammars).
func TestScrollingHighlightsWhatShows(t *testing.T) {
	cases := []struct {
		file      string
		keyword   string
		keepsTree bool
	}{
		{file: "a.go", keyword: "func", keepsTree: false},
		{file: "a.java", keyword: "public", keepsTree: true},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			h := newHighlighter()
			defer h.close()
			l, ok := h.languageFor(tc.file, "")
			if !ok {
				t.Fatalf("no language for %s", tc.file)
			}
			text := strings.Repeat(editSources[tc.file], 2000)
			woke := make(chan struct{}, 8)
			d := &docSyntax{h: h, lang: l, wake: func() { woke <- struct{}{} }}
			d.colorsIn(text, 0, 2000, skin.Dark)
			awaitIdle(t, d)
			spans := d.colorsIn(text, 0, 2000, skin.Dark)
			if n := len(spans); n == 0 || spans[n-1].End > 2000+hlMargin {
				t.Fatalf("highlighted up to %d", spans[n-1].End)
			}
			var tree any
			if tc.keepsTree {
				if len(d.h.trees.kept) == 0 {
					t.Fatal("expected cached tree for wasmtime grammar")
				}
				tree = d.h.trees.kept[0].tree
			}
			// Scrolled a little, there is nothing to ask for.
			d.colorsIn(text, 1000, 3000, skin.Dark)
			if len(woke) != 1 || d.running {
				t.Fatalf("%d results, running %v", len(woke), d.running)
			}
			for _, from := range []int{len(text) / 2, len(text) - 2000, 0} {
				at := from + strings.Index(text[from:], tc.keyword)
				d.colorsIn(text, from, from+2000, skin.Dark)
				awaitIdle(t, d)
				for _, s := range d.colorsIn(text, from, from+2000, skin.Dark) {
					if s.Start == at && s.Color == captureColor("keyword", skin.Dark) {
						at = -1
					}
				}
				if at >= 0 {
					t.Errorf("shown from %d, %s at %d is not coloured", from, tc.keyword, at)
				}
			}
			if tc.keepsTree && d.h.trees.kept[0].tree != tree {
				t.Error("scrolling parsed the text again")
			}
		})
	}
}

func TestTheTreesKeptAreBounded(t *testing.T) {
	h := newHighlighter()
	defer h.close()
	// Java uses the wasmtime syntax runtime whose parsed trees live in h.trees.
	l, ok := h.languageFor("a.java", "")
	if !ok {
		t.Fatal("no language for a.java")
	}
	docs := make([]*docSyntax, maxTrees+3)
	for i := range docs {
		docs[i] = &docSyntax{h: h, lang: l, wake: func() {}}
		docs[i].colors(fmt.Sprintf("class P%d {}\n", i), skin.Dark)
		awaitIdle(t, docs[i])
	}
	if n := len(h.trees.kept); n != maxTrees || h.trees.kept[n-1].of != docs[len(docs)-1] || h.trees.kept[0].of != docs[3] {
		t.Fatalf("%d trees kept", n)
	}
	// One pushed out is parsed from its start, and edited as any other.
	typed := "class P0 {}\n\npublic class X {}\n"
	docs[0].colors(typed, skin.Dark)
	awaitIdle(t, docs[0])
	if colorAt(docs[0].colors(typed, skin.Dark), typed, "public") != captureColor("keyword", skin.Dark) {
		t.Fatal("the text was not highlighted")
	}
	// Large ones push out more, and one too large by itself is not kept.
	s := &treeStore{}
	p := func(n int) *parsedText { return &parsedText{src: strings.Repeat("x", n)} }
	if got := s.put(docs[0], p(maxTreeBytes/2)); len(got) != 0 {
		t.Fatalf("dropped %d", len(got))
	}
	s.put(docs[1], p(maxTreeBytes/2))
	if got := s.put(docs[2], p(1)); len(got) != 1 || s.take(docs[0]) != nil || s.take(docs[1]) == nil {
		t.Fatalf("dropped %d", len(got))
	}
	if got := s.put(docs[3], p(maxTreeBytes+1)); len(got) != 2 || len(s.kept) != 0 {
		t.Fatalf("dropped %d, kept %d", len(got), len(s.kept))
	}
}

// BenchmarkTyping is a letter typed in the middle of a Go file, until its
// colours are there.
func BenchmarkTyping(b *testing.B) {
	h := newHighlighter()
	defer h.close()
	l, _ := h.languageFor("a.go", "")
	for _, size := range []int{10 << 10, 100 << 10, 1 << 20, 4<<20 - 1<<10} {
		b.Run(fmt.Sprint(size>>10, "KB"), func(b *testing.B) {
			text := strings.Repeat(editSources["a.go"], size/len(editSources["a.go"]))
			at := len(text)/2 + strings.Index(text[len(text)/2:], "says")
			woke := make(chan struct{}, 1)
			d := &docSyntax{h: h, lang: l, wake: func() { woke <- struct{}{} }}
			show := func(text string) { d.colorsIn(text, at-2000, at+2000, skin.Dark) }
			show(text)
			<-woke
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				typed := text[:at] + "abcdefgh"[i%8:i%8+1] + text[at:]
				show(typed)
				<-woke
				show(typed)
			}
		})
	}
}
