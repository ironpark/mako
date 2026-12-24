package mdview

import (
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

func TestDrawnRulesStandApart(t *testing.T) {
	dashes := strings.Repeat("─", 40)
	open, end := "`★ Insight "+dashes+"`\n", "`"+dashes+"`"
	for name, tc := range map[string]struct {
		src  string
		want []string
	}{
		"list":       {open + "- one\n- two\n" + end, []string{"DrawnRule", "List", "DrawnRule"}},
		"paragraph":  {open + "some text\n" + end + "\nafter", []string{"DrawnRule", "Paragraph", "DrawnRule", "Paragraph"}},
		"after text": {"before\n" + open + "\ntext\n\n" + end, []string{"Paragraph", "DrawnRule", "Paragraph", "DrawnRule"}},
		"code":       {"`git status`", []string{"Paragraph"}},
		"in a line":  {"see " + end + " here", []string{"Paragraph"}},
		"fence":      {"```\n" + end + "\n```", []string{"FencedCodeBlock"}},
	} {
		t.Run(name, func(t *testing.T) {
			doc := markdown.Parser().Parse(text.NewReader([]byte(tc.src)))
			var got []string
			for c := doc.FirstChild(); c != nil; c = c.NextSibling() {
				got = append(got, c.Kind().String())
				if l, ok := c.(*ast.List); ok && l.ChildCount() != 2 {
					t.Errorf("list has %d items", l.ChildCount())
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("blocks %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDrawnRuleFitsANarrowColumn(t *testing.T) {
	src := "`★ Insight " + strings.Repeat("─", 80) + "`\n- one\n`" + strings.Repeat("─", 80) + "`"
	p := ggui.NewProbe(Column(Base{}, src), ggui.Sz(220, 400))
	defer p.Close()
	p.Frame()
	title, ok := p.Semantics().Find(ggui.RoleText, "★ Insight")
	if !ok {
		t.Fatalf("no title in %s", p.Semantics().String())
	}
	if title.Rect.Size.H > 2*mdBodySize {
		t.Errorf("title wraps: %v", title.Rect)
	}
	if s := p.Semantics().String(); strings.Contains(s, "─") {
		t.Errorf("dashes drawn as text: %s", s)
	}
}
