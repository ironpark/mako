package mdview

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
)

func selectedSemanticsText(p *ggui.Probe) string {
	for _, n := range p.Semantics().All() {
		if n.Role == ggui.RoleText && n.SelEnd > n.SelStart {
			return n.Name
		}
	}
	return ""
}

func buildTallMarkdown() string {
	var b strings.Builder
	b.WriteString("# Document Title\n\n")
	b.WriteString("Opening paragraph with the first Haystack match right near the top.\n\n")
	for i := range 30 {
		fmt.Fprintf(&b, "Filler paragraph %d with enough prose to push subsequent sections far past the initial viewport height.\n\n", i)
	}
	b.WriteString("## Middle Section\n\n")
	b.WriteString("> A quoted remark containing the second HAYSTACK occurrence far below the fold.\n\n")
	for i := range 30 {
		fmt.Fprintf(&b, "- List item %d padding out the middle of the long Markdown file.\n", i)
	}
	b.WriteString("\n| Column | Details |\n| --- | --- |\n| row | third haystack inside table cell |\n\n")
	return b.String()
}

func TestFinderTallMultiScreenDocument(t *testing.T) {
	src := buildTallMarkdown()
	f := &Finder{}
	p := ggui.NewProbe(PageWithFind(Base{}, src, f), ggui.Sz(800, 600))
	defer p.Close()
	p.Frame()

	// Ensure the document really is tall (>1500px).
	if maxOff := f.scroll.MaxOffset(); maxOff < 900 {
		t.Fatalf("expected tall document (>1500px total height, maxOffset >= 900), got maxOffset=%v", maxOff)
	}

	// Query counts ALL matches across onscreen + offscreen blocks immediately.
	at, count := f.Query("haystack")
	if at != 1 || count != 3 {
		t.Fatalf("Query(haystack) = (%d, %d), want (1, 3)", at, count)
	}
	for range 4 {
		p.Frame()
	}
	if got := selectedSemanticsText(p); !strings.Contains(got, "first Haystack match") {
		t.Fatalf("match 1 selected %q, want opening paragraph", got)
	}
	if off := f.ScrollOffset(); off != 0 {
		t.Fatalf("match 1 scrollOffset = %v, want 0", off)
	}

	// Step forward to match 2/3 (far below the initial 600px viewport).
	at, count = f.Step(true)
	if at != 2 || count != 3 {
		t.Fatalf("Step(true) #2 = (%d, %d), want (2, 3)", at, count)
	}
	for range 4 {
		p.Frame()
	}
	if got := selectedSemanticsText(p); !strings.Contains(got, "second HAYSTACK occurrence") {
		t.Fatalf("match 2 selected %q, want middle blockquote", got)
	}
	midOff := f.ScrollOffset()
	if midOff <= 200 {
		t.Fatalf("match 2 did not scroll down to offscreen match: scrollOffset=%v", midOff)
	}

	// Step forward to match 3/3 (table cell near bottom).
	at, count = f.Step(true)
	if at != 3 || count != 3 {
		t.Fatalf("Step(true) #3 = (%d, %d), want (3, 3)", at, count)
	}
	for range 4 {
		p.Frame()
	}
	if got := selectedSemanticsText(p); !strings.Contains(got, "third haystack inside table cell") {
		t.Fatalf("match 3 selected %q, want table cell", got)
	}
	botOff := f.ScrollOffset()
	if botOff <= midOff {
		t.Fatalf("match 3 scrollOffset (%v) did not advance past match 2 (%v)", botOff, midOff)
	}

	// Wrap forward 3/3 -> 1/3 scrolls back to the top.
	at, count = f.Step(true)
	if at != 1 || count != 3 {
		t.Fatalf("wrap forward = (%d, %d), want (1, 3)", at, count)
	}
	for range 4 {
		p.Frame()
	}
	if got := selectedSemanticsText(p); !strings.Contains(got, "first Haystack match") {
		t.Fatalf("wrapped match 1 selected %q", got)
	}
	if off := f.ScrollOffset(); off >= midOff {
		t.Fatalf("wrap forward did not scroll back near top: scrollOffset=%v", off)
	}

	// Wrap backward 1/3 -> 3/3 scrolls back down to bottom.
	at, count = f.Step(false)
	if at != 3 || count != 3 {
		t.Fatalf("wrap backward = (%d, %d), want (3, 3)", at, count)
	}
	for range 4 {
		p.Frame()
	}
	if got := selectedSemanticsText(p); !strings.Contains(got, "third haystack inside table cell") {
		t.Fatalf("backward wrapped match 3 selected %q", got)
	}
	if off := f.ScrollOffset(); off <= midOff {
		t.Fatalf("wrap backward did not scroll to bottom: scrollOffset=%v", off)
	}

	// EndFind clears pending state and SelectionArea selection.
	f.EndFind()
	p.Frame()
	if got := selectedSemanticsText(p); got != "" {
		t.Fatalf("EndFind left text selected: %q", got)
	}
}

func TestFinderIncrementalQueryAndCodeBlocks(t *testing.T) {
	src := "First paragraph.\n\n```go\nfunc alphaBeta() {}\n```\n\nSecond alphaBeta paragraph.\n"
	f := &Finder{}
	p := ggui.NewProbe(PageWithFind(Base{}, src, f), ggui.Sz(700, 500))
	defer p.Close()
	p.Frame()

	at, count := f.Query("alpha")
	if at != 1 || count != 2 {
		t.Fatalf("Query(alpha) = (%d, %d), want (1, 2)", at, count)
	}
	// Step to match 2, then refine incrementally to "alphaBeta": should stay on match 2.
	at, count = f.Step(true)
	if at != 2 || count != 2 {
		t.Fatalf("Step(true) = (%d, %d), want (2, 2)", at, count)
	}
	at, count = f.Query("alphaBeta")
	if at != 2 || count != 2 {
		t.Fatalf("incremental Query(alphaBeta) = (%d, %d), want (2, 2)", at, count)
	}
	for range 3 {
		p.Frame()
	}
	if got := selectedSemanticsText(p); !strings.Contains(got, "Second alphaBeta paragraph.") {
		t.Fatalf("incremental query selected %q, want second paragraph", got)
	}
}

// nonSelectableCodeHost simulates pageHost.Code returning a LinesWidget (not
// registered in SelectionAreaWidget) to verify code block matches do not
// overshoot selection into subsequent paragraphs.
type nonSelectableCodeHost struct{ Base }

func (nonSelectableCodeHost) Code(src, _ string) ggui.Widget {
	return widget.Text(strings.TrimSuffix(src, "\n")).Font(ggui.DefaultMonoFont())
}

func TestFinderNonSelectableCodeBlockDoesNotOvershootSelection(t *testing.T) {
	src := "```go\nconst target = 1\n```\n\nParagraph with target below.\n"
	f := &Finder{}
	p := ggui.NewProbe(PageWithFind(nonSelectableCodeHost{}, src, f), ggui.Sz(700, 500))
	defer p.Close()
	p.Frame()

	at, count := f.Query("target")
	if at != 1 || count != 2 {
		t.Fatalf("Query(target) = (%d, %d), want (1, 2)", at, count)
	}
	for range 3 {
		p.Frame()
	}
	// Match 1 is inside the non-SelectionArea code block: must NOT falsely
	// highlight the paragraph below.
	if got := selectedSemanticsText(p); got != "" {
		t.Fatalf("code block match falsely selected %q", got)
	}

	// Stepping to match 2 selects the paragraph below cleanly.
	at, count = f.Step(true)
	if at != 2 || count != 2 {
		t.Fatalf("Step(true) = (%d, %d), want (2, 2)", at, count)
	}
	for range 3 {
		p.Frame()
	}
	if got := selectedSemanticsText(p); got != "Paragraph with target below." {
		t.Fatalf("match 2 selected %q, want paragraph", got)
	}
}

func TestFinderWithLinkMenuScrolledAndInline(t *testing.T) {
	host := &linkMenuSpyHost{}
	topLink := "https://example.com/top-docs"
	deepLink := "https://example.com/deep-docs"
	var b strings.Builder
	b.WriteString("Top paragraph with [top docs](" + topLink + ") and first needle here.\n\n")
	for i := range 36 {
		fmt.Fprintf(&b, "Filler paragraph %d pushing the linked section well past 1500 pixels down the page.\n\n", i)
	}
	b.WriteString("Plain prefix before [deep docs](" + deepLink + ") and second needle offscreen.\n\n")
	for i := range 10 {
		fmt.Fprintf(&b, "Trailing filler paragraph %d.\n\n", i)
	}

	f := &Finder{}
	p := ggui.NewProbe(PageWithFind(host, b.String(), f), ggui.Sz(800, 500))
	defer p.Close()
	p.Frame()

	// 1. Search counts both top and offscreen link-bearing paragraphs.
	at, count := f.Query("needle")
	if at != 1 || count != 2 {
		t.Fatalf("Query(needle) = (%d, %d), want (1, 2)", at, count)
	}
	for range 4 {
		p.Frame()
	}
	if got := selectedSemanticsText(p); !strings.Contains(got, "first needle here") {
		t.Fatalf("match 1 selected %q, want top paragraph", got)
	}

	// 2. Step to match 2/2: scrolls offscreen link-bearing paragraph into view and highlights it.
	at, count = f.Step(true)
	if at != 2 || count != 2 {
		t.Fatalf("Step(true) = (%d, %d), want (2, 2)", at, count)
	}
	for range 4 {
		p.Frame()
	}
	if got := selectedSemanticsText(p); !strings.Contains(got, "second needle offscreen") {
		t.Fatalf("match 2 selected %q, want offscreen linked paragraph", got)
	}
	if off := f.ScrollOffset(); off <= 400 {
		t.Fatalf("expected scroll to offscreen linked paragraph, got offset=%v", off)
	}

	// 3. Right-click the link in the scrolled paragraph while find is active.
	link, ok := p.Semantics().Find(ggui.RoleLink, deepLink)
	if !ok || link.Offscreen {
		t.Fatalf("scrolled link %q not visible in semantics: ok=%v node=%+v", deepLink, ok, link)
	}
	p.ClickButton(rectCenter(link.Rect), ggui.MouseButtonRight)
	p.Frame()
	if len(host.menuDests) != 1 || host.menuDests[0] != deepLink {
		t.Fatalf("PageWithFind right-click LinkMenu calls = %v, want [%q]", host.menuDests, deepLink)
	}
	item, ok := p.Semantics().Find(ggui.RoleMenuItem, "Action for "+deepLink)
	if !ok {
		t.Fatalf("menu item %q not found in PageWithFind", "Action for "+deepLink)
	}
	p.Click(rectCenter(item.Rect))
	p.Frame()
	if len(host.clicked) != 1 || host.clicked[0] != deepLink {
		t.Fatalf("PageWithFind menu click = %v, want [%q]", host.clicked, deepLink)
	}

	// 4. Right-click plain text in the same scrolled link-bearing paragraph: suppresses menu.
	para, ok := p.Semantics().Find(ggui.RoleText, "Plain prefix before deep docs and second needle offscreen.")
	if !ok {
		t.Fatal("scrolled linked paragraph text not found")
	}
	plainPt := ggui.Pt(para.Rect.Origin.X+8, para.Rect.Origin.Y+para.Rect.Size.H/2)
	p.ClickButton(plainPt, ggui.MouseButtonRight)
	p.Frame()
	if len(host.menuDests) != 1 {
		t.Fatalf("right-click on plain text in PageWithFind opened menu: %v", host.menuDests)
	}

	// 5. Find navigation continues cleanly after interacting with link menus.
	at, count = f.Step(true)
	if at != 1 || count != 2 {
		t.Fatalf("Step(true) wrap after link menu = (%d, %d), want (1, 2)", at, count)
	}
	for range 4 {
		p.Frame()
	}
	if got := selectedSemanticsText(p); !strings.Contains(got, "first needle here") {
		t.Fatalf("wrapped match 1 selected %q", got)
	}
	f.EndFind()
	p.Frame()
	if got := selectedSemanticsText(p); got != "" {
		t.Fatalf("EndFind left selection %q", got)
	}
}
