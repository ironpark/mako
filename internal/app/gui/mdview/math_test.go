package mdview

import (
	"fmt"
	"strings"
	"testing"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// formulas are the formulas Markdown reads in src, in order: each as
// "inline", "display" (in a line, written $$ or \[) or "block", and its TeX.
func formulas(src string) []string {
	var out []string
	doc := markdown.Parser().Parse(text.NewReader([]byte(src)))
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *mathInline:
			kind := "inline"
			if n.display {
				kind = "display"
			}
			out = append(out, kind+": "+n.tex)
		case *mathBlock:
			var b strings.Builder
			for i := 0; i < n.Lines().Len(); i++ {
				seg := n.Lines().At(i)
				b.Write(seg.Value([]byte(src)))
			}
			out = append(out, "block: "+strings.TrimSpace(b.String()))
		}
		return ast.WalkContinue, nil
	})
	return out
}

// Mathematics is read where it is written as mathematics, and nowhere a
// dollar or a backslash means something else.
func TestMathIsReadWhereItIsWritten(t *testing.T) {
	for _, c := range []struct {
		src  string
		want []string
	}{
		{`the root $x^2$ and \(y_1\)`, []string{"inline: x^2", "inline: y_1"}},
		{`it costs $5 and $10`, nil},
		{`a $ b $ c`, nil},
		{`escaped \$x\$ and code ` + "`$x$`", nil},
		{`a price \$5 beside $a\$b$`, []string{`inline: a\$b`}},
		{`in a line $$x$$ and \[y\] too`, []string{"display: x", "display: y"}},
		{"$$\nx\n+ y\n$$", []string{"block: x\n+ y"}},
		{"text\n$$x = 1$$\nmore", []string{"block: x = 1"}},
		{"\\[\na &= b \\\\\n- c\n\\]\n\nafter $z$", []string{"block: a &= b \\\\\n- c", "inline: z"}},
		{"$$\nnever closed", []string{"block: never closed"}},
		{"$$\nnot closed\n\n# Heading\n\nafter $z$", []string{"block: not closed", "inline: z"}},
		{"\\[\n\nx\n\\]", []string{"block: "}}, // no formula holds a blank line
		{"    $$\n    x\n    $$", nil},         // indented: code
		{"```\n$x$\n```", nil},
		{`\[a\] is [a] and \(`, []string{"display: a"}},
		{`*$x$* and [$y$](z)`, []string{"inline: x", "inline: y"}},
		{"| a | $x \\mid y$ |\n|---|---|\n", []string{`inline: x \mid y`}},
	} {
		if got := formulas(c.src); fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%q:\n got %q\nwant %q", c.src, got, c.want)
		}
	}
}

// Whatever is written, a page is read and laid out without a panic.
func FuzzMathSyntax(f *testing.F) {
	for _, s := range []string{"$x$", "$$\nx\n$$", `\[x\]`, `\(x\)`, "$", "$$", `\`, "$$$", `$\$`, "> $$\n> x\n> $$", "- $$x\n  $$", "$$ x $$ y", "\\[\n"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		formulas(src)
		render(Base{}, src)
	})
}
