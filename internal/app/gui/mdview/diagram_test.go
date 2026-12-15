package mdview

import (
	"strings"
	"testing"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

// diagrams is a host that draws a mermaid block as img.
type diagrams struct {
	Base
	img *ggui.StateValue[Image]
}

func (d diagrams) Diagram(_, lang string) *ggui.StateValue[Image] {
	if lang != "mermaid" {
		return nil
	}
	return d.img
}

// A block in a diagram's language shows as the picture the host draws of
// it, and as its code while it cannot be drawn, or where the host draws
// none.
func TestADiagramBlockShowsAsItsPicture(t *testing.T) {
	src := "```mermaid\nflowchart LR\n  A --> B\n```\n"
	img := ggui.State(Image{})
	p := ggui.NewProbe(Page(diagrams{img: img}, src), ggui.Sz(900, 600))
	defer p.Close()
	p.Frame()
	if page := p.Semantics().String(); !strings.Contains(page, "flowchart LR") {
		t.Fatalf("a diagram that cannot be drawn does not show its code:\n%s", page)
	}
	pic := ggfx.NewImage(40, 20)
	defer pic.Deallocate()
	signal.Set(img, Image{Img: pic, Size: ggui.Sz(40, 20)})
	p.Frame()
	page := p.Semantics().String()
	if strings.Contains(page, "flowchart LR") || !strings.Contains(page, "mermaid") {
		t.Fatalf("a drawn diagram shows its code, or not its picture:\n%s", page)
	}

	// Turned to its code, and back.
	button, ok := p.Semantics().Find(ggui.RoleButton, "Code")
	if !ok {
		t.Fatalf("no button to show the code:\n%s", page)
	}
	p.Click(button.Rect.Center())
	p.Frame()
	if page := p.Semantics().String(); !strings.Contains(page, "flowchart LR") {
		t.Fatalf("turned to its code, the diagram does not show it:\n%s", page)
	}

	// One that cannot be drawn says why, under its code.
	signal.Set(img, Image{Err: "line 2: unexpected arrow"})
	p.Frame()
	if page := p.Semantics().String(); !strings.Contains(page, "flowchart LR") || !strings.Contains(page, "unexpected arrow") {
		t.Fatalf("a mistake is not shown under the code:\n%s", page)
	}

	q := ggui.NewProbe(Page(Base{}, src), ggui.Sz(900, 600))
	defer q.Close()
	q.Frame()
	if page := q.Semantics().String(); !strings.Contains(page, "flowchart LR") {
		t.Fatalf("a host that draws no diagrams does not show the code:\n%s", page)
	}
}

func TestDiagramControls(t *testing.T) {
	const src = "flowchart LR\n  A --> B"
	pic := ggfx.NewImage(320, 160)
	defer pic.Deallocate()
	host := diagrams{img: ggui.State(Image{Img: pic, Size: ggui.Sz(320, 160)})}
	p := ggui.NewProbe(Page(host, "```mermaid\n"+src+"\n```\n"), ggui.Sz(900, 600))
	defer p.Close()
	p.Frame()
	bounds := func() ggui.Rect {
		t.Helper()
		img, ok := p.Semantics().Find(ggui.RoleImage, "mermaid")
		if !ok {
			t.Fatal("missing diagram")
		}
		return img.Rect
	}
	click := func(name string) {
		t.Helper()
		b, ok := p.Semantics().Find(ggui.RoleButton, name)
		if !ok {
			t.Fatalf("missing %s", name)
		}
		p.Click(b.Rect.Center())
		p.Frame()
	}
	click("Copy code")
	if got := p.Clipboard().Read(); got != src {
		t.Fatalf("copied %q", got)
	}
	initial := bounds()
	click("Zoom in")
	enlarged := bounds()
	if enlarged.Size.W <= initial.Size.W {
		t.Fatal("zoom did not enlarge the diagram")
	}
	click("Pan right")
	if bounds().Center().X >= enlarged.Center().X {
		t.Fatal("pan did not move the viewport right")
	}
	click("Pan left")
	click("Zoom out")
	if bounds() != initial {
		t.Fatal("inverse operations did not restore the initial view")
	}
	click("Pan up")
	if bounds().Center().Y <= initial.Center().Y {
		t.Fatal("pan did not move the viewport up")
	}
	click("Pan down")
	if bounds() != initial {
		t.Fatal("pan down did not restore the view")
	}
	click("Fit to width")
	wide := bounds()
	if wide.Size.W <= enlarged.Size.W {
		t.Fatal("diagram did not fit available width")
	}
	click("Code")
	if _, ok := p.Semantics().Find(ggui.RoleButton, "Zoom in"); ok {
		t.Fatal("zoom controls shown over source")
	}
	click("Diagram")
	if bounds() != wide {
		t.Fatal("switching views lost the zoom")
	}
	click("Reset view")
	if bounds() != initial {
		t.Fatal("reset did not restore the initial view")
	}
}
