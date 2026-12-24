package mdview

import (
	"bytes"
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
		"spaces":     {"    " + end, []string{"CodeBlock"}},
		"tab":        {"\t" + end, []string{"CodeBlock"}},
		"tree":       {"`├──────`\n`└──────────`", []string{"Paragraph"}},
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

func TestDrawnRuleInAQuote(t *testing.T) {
	src := "> before\n> `★ Insight ─────`\n> text\n> `─────`"
	quote := markdown.Parser().Parse(text.NewReader([]byte(src))).FirstChild()
	var got []string
	for c := quote.FirstChild(); c != nil; c = c.NextSibling() {
		got = append(got, c.Kind().String())
	}
	if want := []string{"Paragraph", "DrawnRule", "Paragraph", "DrawnRule"}; quote.Kind() != ast.KindBlockquote || !slices.Equal(got, want) {
		t.Errorf("%s of %v, want Blockquote of %v", quote.Kind(), got, want)
	}
}

func TestParseDrawnRule(t *testing.T) {
	for _, tc := range []struct {
		line, title string
		ok          bool
	}{
		{"`─────`", "", true},
		{"`────`", "", false},
		{"`★ Insight ─────`\r\n", "★ Insight", true},
		{"`★ Insight ────`", "", false},
		{"`── Insight ─────`", "Insight", true},
		{"`─ ─ Insight ─ ─────`", "Insight", true},
		{"`├── src ─────`", "├── src", true},
		{"`├──────`", "", false},
		{"`└──────────`", "", false},
		{"`│   ├──────`", "", false},
		{"`a` `─────`", "", false},
	} {
		if title, ok := parseDrawnRule([]byte(tc.line)); title != tc.title || ok != tc.ok {
			t.Errorf("parseDrawnRule(%q) = %q, %v, want %q, %v", tc.line, title, ok, tc.title, tc.ok)
		}
	}
}

func FuzzParseDrawnRule(f *testing.F) {
	for _, s := range []string{"", "`", "``", "`─────`", "`★ Insight ─────`\r\n", "`─ ─ a ─ ─────`", "`│ ├──────`", "`\xe2\x94─────`"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, line []byte) {
		title, ok := parseDrawnRule(line)
		if !ok {
			if title != "" {
				t.Fatalf("%q is no rule but has the title %q", line, title)
			}
			return
		}
		if !bytes.Contains(line, []byte("─────")) {
			t.Fatalf("%q is a rule without five dashes", line)
		}
		// A rule redrawn from its title is the same rule.
		redrawn := "`" + title + " ─────`"
		if again, ok := parseDrawnRule([]byte(redrawn)); !ok || again != title {
			t.Fatalf("%q has the title %q, but %q has %q, %v", line, title, redrawn, again, ok)
		}
	})
}

func TestFindSkipsDrawnDashes(t *testing.T) {
	f := &Finder{}
	src := "`★ Insight ─────`\n- one\n- two\n`─────`\n\nAnother insight."
	p := ggui.NewProbe(PageWithFind(Base{}, src, f), ggui.Sz(700, 500))
	defer p.Close()
	p.Frame()
	if _, count := f.Query("─"); count != 0 {
		t.Errorf("found %d drawn dashes", count)
	}
	for i, want := range []string{"★ Insight", "Another insight."} {
		at, count := f.Query("insight")
		if i > 0 {
			at, count = f.Step(true)
		}
		if at != i+1 || count != 2 {
			t.Fatalf("match %d of %d, want %d of 2", at, count, i+1)
		}
		for range 3 {
			p.Frame()
		}
		if got := selectedSemanticsText(p); got != want {
			t.Errorf("match %d selects %q, want %q", at, got, want)
		}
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
