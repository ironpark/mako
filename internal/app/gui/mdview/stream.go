package mdview

import (
	"bytes"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// Stream is Column for a text that grows at its end, as an answer does while
// its agent writes it: the blocks no more text can change stay as they were
// built, and only those from the last such on are parsed and built again. It
// shows what Column shows of the same text, whatever came before it, but
// tells its host's blocks apart by where they are rather than by their count.
func Stream(h Host, src ggui.Readable[string]) ggui.Widget {
	var s splitter
	sections := ggui.Derived(func(read ggui.Read) []*section { return s.split(read.Get(src)) })
	return widget.EachKeyed(sections, func(s *section) int { return s.start }, func(_ ggui.Build, _ int, s ggui.Source[*section]) ggui.Widget {
		return ggui.View(s, func(s *section) ggui.Widget {
			// Numbered from its place in the text: a block takes more bytes
			// than numbers, so no two sections share one.
			r := &mdRenderer{host: h, src: s.src, numCode: s.start, folds: s.start}
			blocks := r.blockList(s.nodes)
			if len(blocks) == 0 {
				return ggui.Empty()
			}
			return widget.Column(blocks...).Gap(columnGap).Stretch()
		})
	}).Gap(columnGap).Stretch().Unlisted()
}

// section is a run of a text's top-level blocks, parsed from src, which
// starts at start in the text. It does not change once made.
type section struct {
	start int
	src   []byte
	nodes []ast.Node
}

// splitter splits a text into sections as it grows: those done, which no
// text after them can change, and an open one, the rest.
//
// A top-level block ends where the next begins, and Markdown is read a line
// at a time: once it is known what the line that begins the next is, nothing
// further on goes back to what is before it. Where a blank line is before that line as
// well, no paragraph is left open for it to go on, and what follows reads the
// same on its own as after the rest. Only a definition acts at a distance, a
// link's on every reference to it and a footnote's on its marks, so a text
// with any is one section.
type splitter struct {
	text string // the last text split
	done []*section
	open int // where the open section starts
}

func (s *splitter) split(src string) []*section {
	if !strings.HasPrefix(src, s.text[:s.open]) {
		*s = splitter{}
	}
	tail := []byte(src[s.open:])
	nodes, apart := parseSection(tail)
	if !apart && s.open > 0 {
		*s = splitter{}
		tail = []byte(src)
		nodes, apart = parseSection(tail)
	}
	s.text = src
	if apart {
		if n, at := (&mdRenderer{src: tail}).settled(nodes); n > 0 {
			s.done = append(s.done, &section{start: s.open, src: tail, nodes: nodes[:n]})
			s.open += at
			nodes = nodes[n:]
		}
	}
	return append(slices.Clip(s.done), &section{start: s.open, src: tail, nodes: nodes})
}

// footnoteDef is a line that may define a footnote; one no mark refers to
// is not in the tree.
var footnoteDef = regexp.MustCompile(`\[\^.*\]:`)

// parseSection is the top-level blocks of src, and whether they define
// nothing that blocks elsewhere may refer to.
func parseSection(src []byte) (nodes []ast.Node, apart bool) {
	pc := parser.NewContext()
	doc := markdown.Parser().Parse(text.NewReader(src), parser.WithContext(pc))
	return children(doc), len(pc.References()) == 0 && !footnoteDef.Match(src)
}

// settled is how many of the first of nodes, the top-level blocks of r's
// source, no text after it can change, and where the one after them starts;
// zero for none.
func (r *mdRenderer) settled(nodes []ast.Node) (n, at int) {
	for i := 0; i < len(nodes); {
		if start, ok := r.startsAfresh(nodes[i]); ok && i > 0 {
			n, at = i, start
		}
		span, _ := r.detailsSpan(nodes[i:])
		i += span
	}
	return n, at
}

// startsAfresh reports whether the top-level block n starts on a line with a
// blank one before it, whatever more comes of that line, and where that line
// starts. A line cut short may be another thing yet, as "2" is an item of the
// list above it at "2. "; one that starts with a letter is text.
func (r *mdRenderer) startsAfresh(n ast.Node) (start int, ok bool) {
	pos := n.Pos()
	if pos < 0 || pos >= len(r.src) {
		return 0, false // made of another block, as a table of its paragraph
	}
	start = bytes.LastIndexByte(r.src[:pos], '\n') + 1
	letter := r.src[pos] >= utf8.RuneSelf || 'a' <= r.src[pos]|0x20 && r.src[pos]|0x20 <= 'z'
	if start == 0 || !letter && bytes.IndexByte(r.src[pos:], '\n') < 0 {
		return 0, false
	}
	before := r.src[:start-1]
	return start, util.IsBlank(before[bytes.LastIndexByte(before, '\n')+1:])
}
