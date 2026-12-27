package mdview

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	eemoji "github.com/yuin/goldmark-emoji/ast"
	"github.com/yuin/goldmark/ast"
	east "github.com/yuin/goldmark/extension/ast"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

// outline writes nodes, top-level blocks of r's source, as everything they
// are rendered from, each group blockList shows as one on lines of its own.
func outline(b *strings.Builder, r *mdRenderer, nodes []ast.Node) {
	for len(nodes) > 0 {
		span, closed := r.detailsSpan(nodes)
		fmt.Fprintf(b, "%d %v\n", span, closed)
		for _, n := range nodes[:span] {
			outlineNode(b, r, n, 1)
		}
		nodes = nodes[span:]
	}
}

func outlineNode(b *strings.Builder, r *mdRenderer, n ast.Node, depth int) {
	fmt.Fprintf(b, "%*s%s", depth, "", n.Kind())
	switch n := n.(type) {
	case *ast.Heading:
		fmt.Fprint(b, n.Level)
	case *ast.List:
		fmt.Fprint(b, n.Marker, n.Start, n.IsTight)
	case *ast.FencedCodeBlock:
		fmt.Fprintf(b, "%q%v", n.Language(r.src), r.fenceClosed(n))
	case *ast.HTMLBlock:
		fmt.Fprintf(b, "%q", r.htmlBlockText(n))
	case *mathBlock:
		fmt.Fprint(b, n.closed)
	case *drawnRule:
		fmt.Fprintf(b, "%q", n.title)
	case *mathInline:
		fmt.Fprintf(b, "%q%v", n.source, n.display)
	case *ast.Text:
		fmt.Fprintf(b, "%q%v%v%v", n.Value(r.src), n.IsRaw(), n.SoftLineBreak(), n.HardLineBreak())
	case *ast.String:
		fmt.Fprintf(b, "%q", n.Value)
	case *ast.RawHTML:
		fmt.Fprintf(b, "%q", r.segmentsText(n.Segments))
	case *ast.Emphasis:
		fmt.Fprint(b, n.Level)
	case *ast.Link:
		fmt.Fprintf(b, "%q", n.Destination)
	case *ast.Image:
		fmt.Fprintf(b, "%q", n.Destination)
	case *ast.AutoLink:
		fmt.Fprintf(b, "%q%q", n.URL(r.src), n.Label(r.src))
	case *east.TableCell:
		fmt.Fprint(b, n.Alignment)
	case *east.TaskCheckBox:
		fmt.Fprint(b, n.IsChecked)
	case *east.Footnote:
		fmt.Fprint(b, n.Index)
	case *east.FootnoteLink:
		fmt.Fprint(b, n.Index)
	case *eemoji.Emoji:
		fmt.Fprintf(b, "%q", n.ShortName)
	}
	if n.Type() == ast.TypeBlock {
		fmt.Fprintf(b, " %q", r.segmentsText(n.Lines()))
	}
	b.WriteByte('\n')
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		outlineNode(b, r, c, depth+1)
	}
}

// checkSplit fails t where the sections of src do not read as src does.
func checkSplit(t *testing.T, s *splitter, src string) {
	t.Helper()
	var got, want strings.Builder
	last := -1
	for _, sec := range s.split(src) {
		if sec.start <= last {
			t.Fatalf("sections at %d and %d of %q", last, sec.start, src)
		}
		last = sec.start
		outline(&got, &mdRenderer{src: sec.src}, sec.nodes)
	}
	nodes, _ := parseSection([]byte(src))
	outline(&want, &mdRenderer{src: []byte(src)}, nodes)
	if got.String() != want.String() {
		t.Fatalf("%q in sections reads\n%s\nand whole\n%s", src, got.String(), want.String())
	}
}

// streamed splits src as it comes, a few bytes at a time as rng has them.
func streamed(t *testing.T, src string, rng *rand.Rand) {
	t.Helper()
	var s splitter
	step := 1 + rng.IntN(1+rng.IntN(40))
	for at := 0; at < len(src); {
		at = min(at+1+rng.IntN(step), len(src))
		checkSplit(t, &s, src[:at])
	}
}

// markdownPieces are what a text is put together from at random: what opens,
// goes on, closes and interrupts each kind of block, and what refers to or
// defines something elsewhere.
var markdownPieces = []string{
	"word", "two words", "한글 텍스트", "**bold** and `code`", "~~gone~~", ":tada:", "https://example.com/a", "line  ", "line\\",
	"# Title", "#", "###### Six", "===", "---", "- - -", "***", "`★ Note ─────`", "`──────`",
	"- item", "-", "- [ ] task", "* star", "+ plus", "1. one", "2. two", "2", "7) seven", "- - nested", "- ```go", "- > quoted",
	"  more", "    deep", "\ttab", "   three", "     five",
	"> quote", ">", "> > twice", "> - item", "> ```mermaid", "> A --> B", "> [!NOTE]", "> $$",
	"```", "```go", "```mermaid", "~~~", "````md", "```math", "x := a[i]", "if a[i]: pass",
	"$$", "$$x^2$$", "\\[", "\\]", "$a$ and \\(b\\)", "x = y",
	"| a | b |", "|---|:-:|", "| 1 | 2 |", "a | b", "-|-",
	"<details>", "<details open>", "<summary>More</summary>", "</details>", "<details><summary>S</summary>in</details>",
	"<div align=\"center\">", "</div>", "<!-- note", "-->", "<!-- all -->", "<pre>", "</pre>", "<br>", "<b>b</b>", "<svg>", "</svg>", "<?php", "?>",
	"![pic](a.png)", "[text](b.md)", "[foo]", "[foo][bar]", "[foo]: /url", "[bar]:", "'title'", "\"open title", "[^1]", "[^1]: note", "[^n]:",
}

func randomMarkdown(rng *rand.Rand) string {
	// Most texts define nothing: one that does is not split.
	pieces := markdownPieces
	if rng.IntN(4) > 0 {
		pieces = pieces[:len(pieces)-8]
	}
	var b strings.Builder
	for range 1 + rng.IntN(16) {
		b.WriteString(strings.Repeat(" ", max(0, rng.IntN(12)-7)))
		b.WriteString(pieces[rng.IntN(len(pieces))])
		b.WriteString([...]string{"\n", "\n", "\n", "\n\n", "\n\n", "\n\n", "\n \n", "\n\n\n", "\r\n", "\r\n\r\n", " ", ""}[rng.IntN(12)])
	}
	return b.String()
}

// However a text comes in, its sections read as the whole does.
func TestStreamReadsAsTheWhole(t *testing.T) {
	n := 3000
	if testing.Short() {
		n = 300
	}
	for seed := range uint64(n) {
		rng := rand.New(rand.NewPCG(seed, 1))
		streamed(t, randomMarkdown(rng), rng)
	}
}

func FuzzStreamReadsAsTheWhole(f *testing.F) {
	for seed := range uint64(64) {
		f.Add(randomMarkdown(rand.New(rand.NewPCG(seed, 2))), seed)
	}
	f.Fuzz(func(t *testing.T, src string, seed uint64) {
		if len(src) > 400 {
			return
		}
		streamed(t, src, rand.New(rand.NewPCG(seed, 3)))
	})
}

// numbered is a host that notes the numbers blocks are asked for by.
type numbered struct {
	Base
	code map[int]string
	asks int
}

func (h *numbered) Code(n int, src, lang string) ggui.Widget {
	h.asks++
	h.code[n] = src
	return h.Base.Code(n, src, lang)
}

// What a stream shows, and where, is what a Column of the same text does.
func TestStreamShowsTheWhole(t *testing.T) {
	size := ggui.Sz(500, 4000)
	for seed := range uint64(120) {
		rng := rand.New(rand.NewPCG(seed, 4))
		doc := randomMarkdown(rng)
		src := ggui.State("")
		p := ggui.NewProbe(Stream(Base{}, src), size)
		for at := 0; at < len(doc); {
			at = min(at+1+rng.IntN(60), len(doc))
			signal.Set(src, doc[:at])
			p.Frame()
			q := ggui.NewProbe(Column(Base{}, doc[:at]), size)
			q.Frame()
			got, want := p.Semantics().String(), q.Semantics().String()
			q.Close()
			if got != want {
				t.Fatalf("%q streamed shows\n%s\nand whole\n%s", doc[:at], got, want)
			}
		}
		p.Close()
	}
}

// Blocks no more text changes are built once, and those still coming keep
// the number their host knows them by.
func TestStreamKeepsWhatIsDone(t *testing.T) {
	const done = "One.\n\n```go\na\n```\n\n- two\n- three\n\n```go\nb\n```\n\n"
	h := &numbered{code: map[int]string{}}
	src := ggui.State(done + "And")
	p := ggui.NewProbe(Stream(h, src), ggui.Sz(500, 900))
	defer p.Close()
	p.Frame()
	h.asks = 0
	for range 20 {
		signal.Update(src, func(s string) string { return s + " on" })
		p.Frame()
	}
	if h.asks != 0 {
		t.Fatalf("20 words after them, the blocks done were built again %d times", h.asks)
	}
	clear(h.code)
	signal.Update(src, func(s string) string { return s + "\n\n```go\n" })
	for range 20 {
		signal.Update(src, func(s string) string { return s + "x()\n" })
		p.Frame()
	}
	if len(h.code) != 1 {
		t.Fatalf("one block being written is known by %d numbers", len(h.code))
	}
	signal.Set(src, "Something else\n\nentirely")
	p.Frame()
	if page := p.Semantics().String(); strings.Contains(page, "two") || !strings.Contains(page, "entirely") {
		t.Fatalf("another text shows as\n%s", page)
	}
}
