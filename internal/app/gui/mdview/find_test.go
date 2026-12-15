package mdview

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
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

func (nonSelectableCodeHost) Code(_ int, src, _ string) ggui.Widget {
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

func TestFinderDetailsVisibilityAndNestedFolds(t *testing.T) {
	src := strings.Join([]string{
		"<details>",
		"<summary>Outer summary</summary>",
		"",
		"Hidden needle inside outer.",
		"",
		"<details open>",
		"<summary>Inner summary</summary>",
		"",
		"Deep nested needle.",
		"",
		"</details>",
		"",
		"</details>Trailing needle after details.",
		"",
		"Final needle paragraph.",
		"",
	}, "\n")

	f := &Finder{}
	p := ggui.NewProbe(ggui.Provide(ggui.ReducedMotionKey, true, PageWithFind(Base{}, src, f)), ggui.Sz(800, 600))
	defer p.Close()
	p.Frame()

	// Closed <details> hides outer + nested body matches without shifting areaN
	// for visible trailing text in the same block.
	at, count := f.Query("needle")
	if at != 1 || count != 2 {
		t.Fatalf("closed details Query(needle) = (%d, %d), want (1, 2)", at, count)
	}
	for range 3 {
		p.Frame()
	}
	if got := selectedSemanticsText(p); got != "Trailing needle after details." {
		t.Fatalf("closed details match 1 selected %q, want trailing text", got)
	}

	at, count = f.Step(true)
	if at != 2 || count != 2 {
		t.Fatalf("closed details Step(true) = (%d, %d), want (2, 2)", at, count)
	}
	for range 3 {
		p.Frame()
	}
	if got := selectedSemanticsText(p); got != "Final needle paragraph." {
		t.Fatalf("closed details match 2 selected %q, want final paragraph", got)
	}

	// Outer <summary> is always visible; nested <summary> is hidden while outer is closed.
	if at, count := f.Query("Outer summary"); at != 1 || count != 1 {
		t.Fatalf("Query(Outer summary) = (%d, %d), want (1, 1)", at, count)
	}
	if at, count := f.Query("Inner summary"); at != 0 || count != 0 {
		t.Fatalf("closed outer Query(Inner summary) = (%d, %d), want (0, 0)", at, count)
	}

	// Expand outer <details>: Version bumps and both outer + open inner bodies become searchable & selectable.
	f.Query("needle")
	p.Frame()
	v0 := signal.Peek(f.Version())
	outerSummary, ok := p.Semantics().Find(ggui.RoleDisclosure, "Outer summary")
	if !ok {
		t.Fatalf("Outer summary disclosure not found:\n%s", p.Semantics())
	}
	p.Click(outerSummary.Rect.Center())
	p.Settle(time.Second)

	if v1 := signal.Peek(f.Version()); v1 <= v0 {
		t.Fatalf("expanding <details> did not bump Finder.Version(): before=%d after=%d", v0, v1)
	}
	// Refresh keeps the existing anchor on "Trailing needle after details." (now 3/4).
	if at, count := f.Refresh(); at != 3 || count != 4 {
		t.Fatalf("open details Refresh = (%d, %d), want (3, 4)", at, count)
	}
	// Fresh query starts at match 1/4 inside the newly expanded outer <details> body.
	f.EndFind()
	at, count = f.Query("needle")
	if at != 1 || count != 4 {
		t.Fatalf("open details Query(needle) = (%d, %d), want (1, 4)", at, count)
	}
	for range 3 {
		p.Frame()
	}
	if got := selectedSemanticsText(p); got != "Hidden needle inside outer." {
		t.Fatalf("open details match 1 selected %q, want outer body", got)
	}
	at, count = f.Step(true)
	if at != 2 || count != 4 {
		t.Fatalf("open details match 2 = (%d, %d), want (2, 4)", at, count)
	}
	for range 3 {
		p.Frame()
	}
	if got := selectedSemanticsText(p); got != "Deep nested needle." {
		t.Fatalf("open details match 2 selected %q, want inner body", got)
	}
	at, count = f.Step(true)
	if at != 3 || count != 4 {
		t.Fatalf("open details match 3 = (%d, %d), want (3, 4)", at, count)
	}
	for range 3 {
		p.Frame()
	}
	if got := selectedSemanticsText(p); got != "Trailing needle after details." {
		t.Fatalf("open details match 3 selected %q, want trailing text", got)
	}

	// Collapse inner <details>: Version bumps and nested body is hidden while outer stays visible.
	v1 := signal.Peek(f.Version())
	innerSummary, ok := p.Semantics().Find(ggui.RoleDisclosure, "Inner summary")
	if !ok {
		t.Fatalf("Inner summary disclosure not found:\n%s", p.Semantics())
	}
	p.Click(innerSummary.Rect.Center())
	p.Settle(time.Second)

	if v2 := signal.Peek(f.Version()); v2 <= v1 {
		t.Fatalf("collapsing inner <details> did not bump Finder.Version(): before=%d after=%d", v1, v2)
	}
	if _, count := f.Refresh(); count != 3 {
		t.Fatalf("after collapsing inner <details>, Refresh count = %d, want 3", count)
	}
}

type nonSelectableDiagramHost struct {
	nonSelectableCodeHost
	img *ggui.StateValue[Image]
}

func (h nonSelectableDiagramHost) Diagram(_, lang string) *ggui.StateValue[Image] {
	if lang != "mermaid" {
		return nil
	}
	return h.img
}

func TestFinderDiagramCodeToggleAndErrorFallback(t *testing.T) {
	t.Run("image_code_toggle", func(t *testing.T) {
		src := "```mermaid\ngraph TD\n  A[diagramNeedle] --> B\n```\n\nParagraph diagramNeedle below.\n"
		pic := ggfx.NewImage(60, 30)
		defer pic.Deallocate()
		img := ggui.State(Image{Img: pic, Size: ggui.Sz(60, 30)})

		f := &Finder{}
		p := ggui.NewProbe(PageWithFind(diagrams{img: img}, src, f), ggui.Sz(800, 600))
		defer p.Close()
		p.Frame()

		// While rendered as a diagram image, hidden source code is not counted.
		at, count := f.Query("diagramNeedle")
		if at != 1 || count != 1 {
			t.Fatalf("diagram image mode Query = (%d, %d), want (1, 1)", at, count)
		}
		for range 3 {
			p.Frame()
		}
		if got := selectedSemanticsText(p); got != "Paragraph diagramNeedle below." {
			t.Fatalf("diagram image mode selected %q, want paragraph", got)
		}

		// Toggle to "Code": Version bumps and diagram source match becomes countable & selectable.
		v0 := signal.Peek(f.Version())
		codeBtn, ok := p.Semantics().Find(ggui.RoleButton, "Code")
		if !ok {
			t.Fatalf("Code toggle button not found:\n%s", p.Semantics())
		}
		p.Click(codeBtn.Rect.Center())
		p.Frame()
		p.Frame()

		if v1 := signal.Peek(f.Version()); v1 <= v0 {
			t.Fatalf("toggling diagram to Code did not bump Finder.Version(): before=%d after=%d", v0, v1)
		}
		// Refresh preserves anchor on the paragraph below (now 2/2).
		if at, count := f.Refresh(); at != 2 || count != 2 {
			t.Fatalf("Code mode Refresh = (%d, %d), want (2, 2)", at, count)
		}
		// Stepping backward (or a fresh query) selects match 1/2 inside the diagram source.
		at, count = f.Step(false)
		if at != 1 || count != 2 {
			t.Fatalf("Code mode Step(false) = (%d, %d), want (1, 2)", at, count)
		}
		for range 3 {
			p.Frame()
		}
		if got := selectedSemanticsText(p); !strings.Contains(got, "A[diagramNeedle]") {
			t.Fatalf("Code mode match 1 selected %q, want diagram source", got)
		}

		// Toggle back to "Diagram": Version bumps and source match disappears.
		v1 := signal.Peek(f.Version())
		diagBtn, ok := p.Semantics().Find(ggui.RoleButton, "Diagram")
		if !ok {
			t.Fatalf("Diagram toggle button not found:\n%s", p.Semantics())
		}
		p.Click(diagBtn.Rect.Center())
		p.Frame()
		p.Frame()

		if v2 := signal.Peek(f.Version()); v2 <= v1 {
			t.Fatalf("toggling diagram back to Diagram did not bump Finder.Version(): before=%d after=%d", v1, v2)
		}
		if _, count := f.Refresh(); count != 1 {
			t.Fatalf("Diagram mode Refresh count = %d, want 1", count)
		}
	})

	t.Run("loading_to_error_fallback", func(t *testing.T) {
		src := "```mermaid\ngraph TD\n  X[fallbackNeedle] --> Y\n```\n"
		img := ggui.State(Image{Loading: true})

		f := &Finder{}
		p := ggui.NewProbe(PageWithFind(diagrams{img: img}, src, f), ggui.Sz(800, 600))
		defer p.Close()
		p.Frame()

		// While loading (spinner shown), code block is not visible.
		if at, count := f.Query("fallbackNeedle"); at != 0 || count != 0 {
			t.Fatalf("loading diagram Query = (%d, %d), want (0, 0)", at, count)
		}

		// Diagram fails and falls back to code block: Version bumps and match becomes visible.
		v0 := signal.Peek(f.Version())
		signal.Set(img, Image{Err: "syntax error"})
		p.Frame()
		p.Frame()

		if v1 := signal.Peek(f.Version()); v1 <= v0 {
			t.Fatalf("diagram error fallback did not bump Finder.Version(): before=%d after=%d", v0, v1)
		}
		if at, count := f.Refresh(); at != 1 || count != 1 {
			t.Fatalf("error fallback Refresh = (%d, %d), want (1, 1)", at, count)
		}
	})

	t.Run("non_selectable_code_inside_details_preserves_areaN", func(t *testing.T) {
		src := strings.Join([]string{
			"<details open>",
			"<summary>Diagrams</summary>",
			"",
			"```mermaid",
			"graph TD",
			"  A[sameBlockNeedle] --> B",
			"```",
			"",
			"Paragraph with sameBlockNeedle below diagram.",
			"",
			"</details>",
			"",
		}, "\n")
		img := ggui.State(Image{Err: "failed"})

		f := &Finder{}
		p := ggui.NewProbe(PageWithFind(nonSelectableDiagramHost{img: img}, src, f), ggui.Sz(800, 600))
		defer p.Close()
		p.Frame()

		at, count := f.Query("sameBlockNeedle")
		if at != 1 || count != 2 {
			t.Fatalf("Query(sameBlockNeedle) = (%d, %d), want (1, 2)", at, count)
		}
		for range 3 {
			p.Frame()
		}
		// Match 1 is in non-selectable code fallback -> must not mis-select paragraph.
		if got := selectedSemanticsText(p); got != "" {
			t.Fatalf("non-selectable diagram code match falsely selected %q", got)
		}
		// Match 2 selects the paragraph cleanly with accurate areaN=0.
		at, count = f.Step(true)
		if at != 2 || count != 2 {
			t.Fatalf("Step(true) = (%d, %d), want (2, 2)", at, count)
		}
		for range 3 {
			p.Frame()
		}
		if got := selectedSemanticsText(p); got != "Paragraph with sameBlockNeedle below diagram." {
			t.Fatalf("match 2 selected %q, want paragraph", got)
		}
	})
}
