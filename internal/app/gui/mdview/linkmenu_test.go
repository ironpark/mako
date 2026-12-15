package mdview

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
)

type linkMenuSpyHost struct {
	Base
	menuDests []string
	clicked   []string
	images    map[string]*ggui.StateValue[Image]
}

func (h *linkMenuSpyHost) Image(dest string) *ggui.StateValue[Image] {
	if h.images != nil {
		return h.images[dest]
	}
	return nil
}

func (h *linkMenuSpyHost) LinkMenu(dest string) []ui.MenuEntry {
	h.menuDests = append(h.menuDests, dest)
	return []ui.MenuEntry{
		ui.MenuItem("Action for "+dest, func(ggui.UI) {
			h.clicked = append(h.clicked, dest)
		}),
	}
}

func rectCenter(r ggui.Rect) ggui.Point {
	return ggui.Pt(r.Origin.X+r.Size.W/2, r.Origin.Y+r.Size.H/2)
}

func TestLinkMenuInlineAndPlainText(t *testing.T) {
	host := &linkMenuSpyHost{}
	dest := "https://example.com/docs"
	src := "Plain leading text before [docs](" + dest + ") and plain trailing text.\n"
	p := ggui.NewProbe(Page(host, src), ggui.Sz(800, 300))
	defer p.Close()
	p.Frame()

	link, ok := p.Semantics().Find(ggui.RoleLink, dest)
	if !ok {
		t.Fatalf("link %q not found in semantics", dest)
	}
	para, ok := p.Semantics().Find(ggui.RoleText, "Plain leading text before docs and plain trailing text.")
	if !ok {
		t.Fatal("paragraph text not found in semantics")
	}

	// Right-clicking plain text in the same paragraph must not open a menu.
	plainPt := ggui.Pt(para.Rect.Origin.X+10, para.Rect.Origin.Y+para.Rect.Size.H/2)
	if link.Rect.Contains(plainPt) {
		t.Fatalf("plain test point %v unexpectedly overlaps link rect %v", plainPt, link.Rect)
	}
	p.ClickButton(plainPt, ggui.MouseButtonRight)
	p.Frame()
	if len(host.menuDests) != 0 {
		t.Fatalf("right-click on plain text opened LinkMenu: %v", host.menuDests)
	}
	if _, ok := p.Semantics().Find(ggui.RoleMenuItem, ""); ok {
		t.Fatal("right-click on plain text rendered a menu item")
	}

	// Right-clicking the inline link opens its menu and clicking invokes its action.
	p.ClickButton(rectCenter(link.Rect), ggui.MouseButtonRight)
	p.Frame()
	if len(host.menuDests) != 1 || host.menuDests[0] != dest {
		t.Fatalf("LinkMenu calls = %v, want [%q]", host.menuDests, dest)
	}
	item, ok := p.Semantics().Find(ggui.RoleMenuItem, "Action for "+dest)
	if !ok {
		t.Fatalf("menu item %q not found after right-click", "Action for "+dest)
	}
	p.Click(rectCenter(item.Rect))
	p.Frame()
	if len(host.clicked) != 1 || host.clicked[0] != dest {
		t.Fatalf("clicked menu actions = %v, want [%q]", host.clicked, dest)
	}
}

func TestLinkMenuScrolledPage(t *testing.T) {
	host := &linkMenuSpyHost{}
	var b strings.Builder
	b.WriteString("Top paragraph with [top](https://example.com/top).\n\n")
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&b, "Filler paragraph number %d with enough text to push the page height well past 1200 logical pixels.\n\n", i)
	}
	target := "https://example.com/scrolled-target"
	b.WriteString("Plain prefix in target paragraph and [target](" + target + ") link.\n\n")
	for i := 1; i <= 15; i++ {
		fmt.Fprintf(&b, "Trailing filler paragraph %d.\n\n", i)
	}

	p := ggui.NewProbe(Page(host, b.String()), ggui.Sz(600, 400))
	defer p.Close()
	p.Frame()

	// Confirm the target link starts offscreen below the 400px viewport.
	initial, ok := p.Semantics().Find(ggui.RoleLink, target)
	if !ok {
		t.Fatalf("target link %q missing from semantics", target)
	}
	if initial.Full.Origin.Y < 1200 {
		t.Fatalf("expected tall page (>1200px) before scroll, got target Y=%.1f", initial.Full.Origin.Y)
	}

	// Scroll down until target is comfortably inside the viewport.
	center := ggui.Pt(300, 200)
	var scrolledLink ggui.SemNode
	for range 30 {
		n, ok := p.Semantics().Find(ggui.RoleLink, target)
		if ok && !n.Offscreen && n.Rect.Origin.Y >= 60 && n.Rect.Origin.Y+n.Rect.Size.H <= 340 {
			scrolledLink = n
			break
		}
		p.ScrollPixels(center, ggui.Pt(0, -120), ggui.Mods{})
		p.Frame()
	}
	if scrolledLink.Name != target || scrolledLink.Offscreen || scrolledLink.Rect.Empty() {
		t.Fatalf("failed to scroll target link into view: %+v", scrolledLink)
	}

	// Right-click the scrolled link: must hit-test accurately with zero scroll-offset drift.
	p.ClickButton(rectCenter(scrolledLink.Rect), ggui.MouseButtonRight)
	p.Frame()
	if len(host.menuDests) != 1 || host.menuDests[0] != target {
		t.Fatalf("scrolled LinkMenu calls = %v, want [%q]", host.menuDests, target)
	}
	if _, ok := p.Semantics().Find(ggui.RoleMenuItem, "Action for "+target); !ok {
		t.Fatalf("expected menu item for scrolled link %q", target)
	}

	// Dismiss menu with Escape, then verify plain text in the same scrolled paragraph opens nothing.
	p.Type(ggui.Mods{}, ggui.KeyEscape)
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleMenuItem, ""); ok {
		t.Fatal("menu did not close on Escape")
	}
	para, ok := p.Semantics().Find(ggui.RoleText, "Plain prefix in target paragraph and target link.")
	if !ok {
		t.Fatal("target paragraph text not found")
	}
	plainPt := ggui.Pt(para.Rect.Origin.X+8, para.Rect.Origin.Y+para.Rect.Size.H/2)
	p.ClickButton(plainPt, ggui.MouseButtonRight)
	p.Frame()
	if len(host.menuDests) != 1 {
		t.Fatalf("right-click on scrolled plain text unexpectedly invoked LinkMenu: %v", host.menuDests)
	}
}

func TestLinkMenuLinkedImage(t *testing.T) {
	img := ggfx.NewImage(96, 32)
	host := &linkMenuSpyHost{
		images: map[string]*ggui.StateValue[Image]{
			"badge.png": ggui.State(Image{Img: img, Size: ggui.Sz(96, 32)}),
		},
	}
	dest := "https://example.com"
	p := ggui.NewProbe(Page(host, "[![build badge](badge.png)]("+dest+")\n"), ggui.Sz(600, 200))
	defer p.Close()
	p.Frame()

	pic, ok := p.Semantics().Find(ggui.RoleImage, "build badge")
	if !ok {
		t.Fatal("linked image not found in semantics")
	}
	p.ClickButton(rectCenter(pic.Rect), ggui.MouseButtonRight)
	p.Frame()
	if len(host.menuDests) != 1 || host.menuDests[0] != dest {
		t.Fatalf("linked image LinkMenu calls = %v, want [%q]", host.menuDests, dest)
	}
	if _, ok := p.Semantics().Find(ggui.RoleMenuItem, "Action for "+dest); !ok {
		t.Fatalf("expected menu item for linked image %q", dest)
	}
}

func TestLinkMenuFreshHostWithoutPriorSemanticsCall(t *testing.T) {
	host := &linkMenuSpyHost{}
	dest := "https://example.com/fresh"
	p := ggui.NewProbe(Page(host, "Click [fresh]("+dest+") here.\n"), ggui.Sz(600, 200))
	defer p.Close()
	p.Frame()

	// Locate via hit regions (FindRole) without ever calling p.Semantics() first.
	found, ok := p.FindRole(ggui.RoleLink, dest)
	if !ok {
		t.Fatalf("FindRole(%q) not found", dest)
	}
	p.ClickButton(found.Center(), ggui.MouseButtonRight)
	p.Frame()
	if len(host.menuDests) != 1 || host.menuDests[0] != dest {
		t.Fatalf("fresh host LinkMenu calls = %v, want [%q]", host.menuDests, dest)
	}
	if _, ok := p.FindRole(ggui.RoleMenuItem, "Action for "+dest); !ok {
		t.Fatalf("expected menu item %q on fresh host", "Action for "+dest)
	}
}

func TestLinkMenuHeadingsTablesAlertsAndFootnotes(t *testing.T) {
	host := &linkMenuSpyHost{}
	src := strings.Join([]string{
		"## Heading [hlink](https://example.com/h)",
		"",
		"| Col |",
		"| --- |",
		"| [tlink](https://example.com/t) |",
		"",
		"> [!NOTE]",
		"> Alert [nlink](https://example.com/n) body.",
		"",
		"Body with footnote[^1].",
		"",
		"[^1]: Footnote [flink](https://example.com/f) text.",
		"",
	}, "\n")
	p := ggui.NewProbe(Page(host, src), ggui.Sz(800, 600))
	defer p.Close()
	p.Frame()

	for _, dest := range []string{
		"https://example.com/h",
		"https://example.com/t",
		"https://example.com/n",
		"https://example.com/f",
	} {
		n, ok := p.Semantics().Find(ggui.RoleLink, dest)
		if !ok {
			t.Fatalf("link %q not found in semantics", dest)
		}
		before := len(host.menuDests)
		p.ClickButton(rectCenter(n.Rect), ggui.MouseButtonRight)
		p.Frame()
		if len(host.menuDests) != before+1 || host.menuDests[before] != dest {
			t.Fatalf("right-click on %q: menuDests=%v", dest, host.menuDests)
		}
		if _, ok := p.Semantics().Find(ggui.RoleMenuItem, "Action for "+dest); !ok {
			t.Fatalf("menu item for %q did not open", dest)
		}
		p.Type(ggui.Mods{}, ggui.KeyEscape)
		p.Frame()
		if _, ok := p.Semantics().Find(ggui.RoleMenuItem, ""); ok {
			t.Fatalf("menu for %q did not close on Escape", dest)
		}
	}
}

func TestWithLinkMenuNilHostAndAdjacentLinks(t *testing.T) {
	rt := widget.RichText(widget.Span("plain"))
	if got := WithLinkMenu(rt, nil); got != rt {
		t.Fatalf("WithLinkMenu(rt, nil) = %T, want original RichTextWidget", got)
	}

	host := &linkMenuSpyHost{}
	a, b := "https://a.example", "https://b.example"
	p := ggui.NewProbe(Page(host, "Links: [first]("+a+") and [second]("+b+").\n"), ggui.Sz(600, 200))
	defer p.Close()
	p.Frame()

	for _, dest := range []string{a, b} {
		n, ok := p.Semantics().Find(ggui.RoleLink, dest)
		if !ok {
			t.Fatalf("link %q not found", dest)
		}
		p.ClickButton(rectCenter(n.Rect), ggui.MouseButtonRight)
		p.Frame()
		if got := host.menuDests[len(host.menuDests)-1]; got != dest {
			t.Fatalf("right-click on %q opened menu for %q", dest, got)
		}
		p.Type(ggui.Mods{}, ggui.KeyEscape)
		p.Frame()
	}
}
