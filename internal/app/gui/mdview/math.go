package mdview

import (
	"bytes"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// Mathematics in Markdown is TeX between dollar signs, as GitHub and the
// agents write it: $x$ or \(x\) in a line of text, $$x$$ or \[x\] for a
// formula on lines of its own, as a ```math block is. A MathHost typesets
// it; what is not TeX, and a page with no such host, show as written.

// mathInline is a formula in a line of text.
type mathInline struct {
	ast.BaseInline
	tex     string
	display bool // written $$x$$ or \[x\], within a paragraph
	source  string
}

var kindMathInline = ast.NewNodeKind("MathInline")

func (n *mathInline) Kind() ast.NodeKind         { return kindMathInline }
func (n *mathInline) Dump(src []byte, level int) { ast.DumpHelper(n, src, level, nil, nil) }

// mathBlock is a formula on lines of its own. One not closed is not yet a
// formula: an agent is still writing it, and it shows as written. It runs
// no further than a blank line, as TeX's display mathematics does, so an
// opener left unclosed takes its own paragraph and not the page after it.
type mathBlock struct {
	ast.BaseBlock
	closer []byte
	closed bool
}

var kindMathBlock = ast.NewNodeKind("MathBlock")

func (n *mathBlock) Kind() ast.NodeKind         { return kindMathBlock }
func (n *mathBlock) Dump(src []byte, level int) { ast.DumpHelper(n, src, level, nil, nil) }

// mathFences are what opens a formula, to what closes it.
var mathFences = [...]struct {
	open, close string
	display     bool
}{
	{"$$", "$$", true},
	{`\[`, `\]`, true},
	{`\(`, `\)`, false},
	{"$", "$", false},
}

type mathInlineParser struct{}

func (mathInlineParser) Trigger() []byte { return []byte{'$', '\\'} }

func (mathInlineParser) Parse(_ ast.Node, block text.Reader, _ parser.Context) ast.Node {
	line, _ := block.PeekLine()
	for _, f := range mathFences {
		if !bytes.HasPrefix(line, []byte(f.open)) {
			continue
		}
		body := line[len(f.open):]
		end := closingFence(body, f.close)
		if end < 0 {
			return nil
		}
		tex := body[:end]
		if f.open == "$" {
			// As pandoc reads a dollar: "$5 and $10" is money.
			after := body[end+1:]
			if util.IsSpace(tex[0]) || util.IsSpace(tex[len(tex)-1]) || (len(after) > 0 && after[0] >= '0' && after[0] <= '9') {
				return nil
			}
		}
		n := len(f.open) + end + len(f.close)
		block.Advance(n)
		return &mathInline{tex: strings.TrimSpace(string(tex)), display: f.display, source: string(line[:n])}
	}
	return nil
}

// closingFence is where close ends the formula s opens, or -1: not at a
// dollar TeX escapes, and not at once, for a formula has something in it.
func closingFence(s []byte, close string) int {
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\\' && !bytes.HasPrefix(s[i:], []byte(close)):
			i++
		case i > 0 && bytes.HasPrefix(s[i:], []byte(close)):
			return i
		}
	}
	return -1
}

type mathBlockParser struct{}

func (mathBlockParser) Trigger() []byte { return []byte{'$', '\\'} }

func (mathBlockParser) Open(_ ast.Node, reader text.Reader, pc parser.Context) (ast.Node, parser.State) {
	line, seg := reader.PeekLine()
	pos := pc.BlockOffset()
	if pos < 0 {
		return nil, parser.NoChildren
	}
	for _, f := range mathFences {
		if !f.display || !bytes.HasPrefix(line[pos:], []byte(f.open)) {
			continue
		}
		n := &mathBlock{closer: []byte(f.close)}
		rest := bytes.TrimRight(line[pos+len(f.open):], " \t\r\n")
		start := seg.Start - seg.Padding + pos + len(f.open)
		switch end := bytes.Index(rest, n.closer); {
		case end >= 0 && end+len(n.closer) < len(rest):
			return nil, parser.NoChildren // text follows it: a formula in a line
		case end >= 0:
			n.Lines().Append(text.NewSegment(start, start+end))
			n.closed = true
		case len(rest) > 0:
			n.Lines().Append(text.NewSegment(start, seg.Stop))
		}
		reader.AdvanceToEOL()
		return n, parser.NoChildren
	}
	return nil, parser.NoChildren
}

func (mathBlockParser) Continue(node ast.Node, reader text.Reader, _ parser.Context) parser.State {
	n := node.(*mathBlock)
	if n.closed {
		return parser.Close
	}
	line, seg := reader.PeekLine()
	if util.IsBlank(line) {
		return parser.Close
	}
	trimmed := bytes.TrimRight(line, " \t\r\n")
	if bytes.HasSuffix(trimmed, n.closer) {
		if stop := seg.Start + len(trimmed) - len(n.closer); stop > seg.Start {
			n.Lines().Append(text.NewSegment(seg.Start, stop))
		}
		n.closed = true
		reader.AdvanceToEOL()
		return parser.Close
	}
	n.Lines().Append(seg)
	reader.AdvanceToEOL()
	return parser.Continue | parser.NoChildren
}

func (mathBlockParser) Close(ast.Node, text.Reader, parser.Context) {}
func (mathBlockParser) CanInterruptParagraph() bool                 { return true }
func (mathBlockParser) CanAcceptIndentedLine() bool                 { return false }

// mathSyntax reads mathematics: before the code spans and escapes a
// backslash or a dollar would otherwise be, and the paragraphs a $$ would
// otherwise start.
type mathSyntax struct{}

func (mathSyntax) Extend(m goldmark.Markdown) {
	m.Parser().AddOptions(
		parser.WithBlockParsers(util.Prioritized(mathBlockParser{}, 90)),
		parser.WithInlineParsers(util.Prioritized(mathInlineParser{}, 90)),
	)
}
