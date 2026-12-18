package mdview

import (
	"fmt"
	"strings"
	"testing"

	"github.com/yuin/goldmark/ast"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func countStrikethrough(src string) int {
	doc := markdown.Parser().Parse(text.NewReader([]byte(src)))
	count := 0
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			if _, ok := n.(*east.Strikethrough); ok {
				count++
			}
		}
		return ast.WalkContinue, nil
	})
	return count
}

func TestMarkdownStrikethroughInvariantHomun(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		wordA := t.Draw("word_a", gen.StringAlphaNum(1, 16))
		wordB := t.Draw("word_b", gen.StringAlphaNum(1, 16))

		// 1. Single tildes MUST NEVER produce Strikethrough AST nodes.
		single1 := fmt.Sprintf("takes ~%s~ seconds", wordA)
		single2 := fmt.Sprintf("bench ~%s evals vs ~%s evals", wordA, wordB)
		if n := countStrikethrough(single1); n != 0 {
			t.Fatalf("single-tilde %q produced %d Strikethrough nodes, want 0", single1, n)
		}
		if n := countStrikethrough(single2); n != 0 {
			t.Fatalf("paired single-tilde prose %q produced %d Strikethrough nodes, want 0", single2, n)
		}

		// 2. Double tildes MUST ALWAYS produce exactly 1 Strikethrough AST node.
		dbl := fmt.Sprintf("old ~~%s~~ new", wordA)
		if n := countStrikethrough(dbl); n != 1 {
			t.Fatalf("double-tilde %q produced %d Strikethrough nodes, want 1", dbl, n)
		}

		// 3. Mixed single + double tildes: only double-tilde spans become Strikethrough.
		mixed := fmt.Sprintf("~%sms and ~~%s~~ and ~%sms", wordA, wordB, wordA)
		if n := countStrikethrough(mixed); n != 1 {
			t.Fatalf("mixed tilde %q produced %d Strikethrough nodes, want 1", mixed, n)
		}
	}, homun.WithChecks(250), homun.WithPropID("mdview_strikethrough"))
}

func checkMarkdownParserAndWidgetCrashFree(t *homun.T) {
	blocks := []string{
		"# Heading\n\n",
		"Paragraph with **bold**, *italic*, ~~strike~~, ~approx~, `code`.\n\n",
		"- [x] done\n- [ ] todo\n\n",
		"| A | B |\n|---|---|\n| 1 | 2 |\n\n",
		"```go\nfunc f() { _ = 1 }\n```\n\n",
		"<details><summary>More</summary>\n\nHidden body.\n\n</details>\n\n",
		"Inline math $x^2 + y^2 = z^2$ and display:\n\n$$\n\\frac{a}{b}\n$$\n\n",
		"Link [go](https://go.dev) and footnote[^1].\n\n[^1]: note\n\n",
		`<img src="a.png" width=40 alt="x &amp; y">` + "\n\n",
		"Escaped \\<tag> and \\~notstrike\\~\n\n",
	}

	n := t.Draw("n_blocks", gen.IntRange(1, 6))
	var sb strings.Builder
	for range n {
		if t.Draw("use_struct", gen.Bool()) {
			sb.WriteString(t.Draw("block", gen.OneOf(blocks...)))
		} else {
			sb.WriteString(t.Draw("raw_utf8", gen.StringUTF8(0, 40)))
			sb.WriteByte('\n')
		}
	}
	src := sb.String()

	// 1. Parser must never panic and must produce identical AST node count on repeat parse.
	countNodes := func(s string) int {
		doc := markdown.Parser().Parse(text.NewReader([]byte(s)))
		c := 0
		_ = ast.Walk(doc, func(_ ast.Node, entering bool) (ast.WalkStatus, error) {
			if entering {
				c++
			}
			return ast.WalkContinue, nil
		})
		return c
	}
	c1 := countNodes(src)
	c2 := countNodes(src)
	if c1 != c2 {
		t.Fatalf("markdown parse node count not deterministic: %d vs %d", c1, c2)
	}

	// 2. Building the ggui Page widget tree must never panic.
	w := Page(Base{}, src)
	if w == nil {
		t.Fatalf("Page returned nil widget")
	}

	// 3. HTML attribute extractor must never panic on arbitrary fragments.
	frag := t.Draw("html_frag", gen.StringUTF8(0, 48))
	_ = attr(frag, "src")
	_ = attr(frag, "alt")
	_ = attr(frag, "width")
}

func TestMarkdownPageAndAttrCrashFreeHomun(t *testing.T) {
	homun.Check(t, checkMarkdownParserAndWidgetCrashFree,
		homun.WithChecks(150),
		homun.WithPropID("mdview_parse_render"),
	)
}

func FuzzMarkdownPageAndAttr(f *testing.F) {
	homun.Fuzz(f, checkMarkdownParserAndWidgetCrashFree, homun.WithPropID("mdview_parse_render"))
}
