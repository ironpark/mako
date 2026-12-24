package mdview

import (
	"bytes"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"

	"github.com/ironpark/mako/internal/app/gui/skin"
)

// drawnRule is a rule an agent draws for a terminal, a line that is one
// code span ending in box-drawing dashes, with or without a title before
// them: `★ Insight ─────`. Markdown would run it into the text beside it,
// or into the last item of a list above it; here it is a block of its own.
type drawnRule struct {
	ast.BaseBlock
	title string
}

var kindDrawnRule = ast.NewNodeKind("DrawnRule")

func (n *drawnRule) Kind() ast.NodeKind         { return kindDrawnRule }
func (n *drawnRule) Dump(src []byte, level int) { ast.DumpHelper(n, src, level, nil, nil) }

// minRuleDashes is how many dashes make a rule rather than a line of code
// that ends in one.
const minRuleDashes = 5

// parseDrawnRule is the title of the rule line draws, "" for one without.
func parseDrawnRule(line []byte) (title string, ok bool) {
	line = bytes.TrimSpace(line)
	if len(line) < 2 || line[0] != '`' || line[len(line)-1] != '`' {
		return "", false
	}
	body := bytes.TrimSpace(line[1 : len(line)-1])
	head := bytes.TrimRight(body, "─")
	if bytes.IndexByte(body, '`') >= 0 || len(body)-len(head) < minRuleDashes*len("─") {
		return "", false
	}
	return string(bytes.TrimSpace(bytes.TrimLeft(head, "─"))), true
}

type drawnRuleParser struct{}

func (drawnRuleParser) Trigger() []byte { return []byte{'`'} }

func (drawnRuleParser) Open(_ ast.Node, reader text.Reader, _ parser.Context) (ast.Node, parser.State) {
	line, _ := reader.PeekLine()
	title, ok := parseDrawnRule(line)
	if !ok {
		return nil, parser.NoChildren
	}
	reader.AdvanceToEOL()
	return &drawnRule{title: title}, parser.NoChildren
}

func (drawnRuleParser) Continue(ast.Node, text.Reader, parser.Context) parser.State {
	return parser.Close
}
func (drawnRuleParser) Close(ast.Node, text.Reader, parser.Context) {}
func (drawnRuleParser) CanInterruptParagraph() bool                 { return true }
func (drawnRuleParser) CanAcceptIndentedLine() bool                 { return false }

type drawnRules struct{}

func (drawnRules) Extend(m goldmark.Markdown) {
	m.Parser().AddOptions(parser.WithBlockParsers(util.Prioritized(drawnRuleParser{}, 95)))
}

// drawnRule is a hairline across the column, after its title when it has
// one, however many dashes it was drawn with.
func (r *mdRenderer) drawnRule(n *drawnRule) ggui.Widget {
	if n.title == "" {
		return hline()
	}
	r.noteText(n.title, true)
	title := widget.RichText(widget.Span(n.title)).Size(mdBodySize).LineHeight(1.55).
		Weight(ggui.WeightSemibold).Color(skin.AccentBright).Selectable()
	return widget.Row(title, widget.Expanded(hline())).Gap(10).Align(widget.AlignCenter)
}
