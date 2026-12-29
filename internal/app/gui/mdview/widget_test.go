package mdview

import (
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
)

func TestWidgetBridgesGGUIOptInMarkdown(t *testing.T) {
	var opened string
	h := &bridgeTestHost{onOpen: func(dest string) { opened = dest }}
	src := "# Heading\n\n" +
		"Visit [Docs](https://example.com)[^1] with ~10 and ~~del~~.\n\n" +
		"`★ Section ────────`\n\n" +
		"<details open>\n<summary>Extra</summary>\n\nInside details.\n\n</details>\n\n" +
		"[^1]: Footnote text.\n"

	finder := ui.NewMarkdownFinder()
	p := ggui.NewProbe(ui.MarkdownPage(Widget(h, src), finder), ggui.Sz(640, 480))
	defer p.Close()
	p.Frame()

	for _, want := range []string{"Heading", "★ Section", "Extra", "Inside details.", "Footnote text."} {
		if _, ok := p.FindText(want); !ok {
			t.Errorf("missing expected node %q", want)
		}
	}
	at, count := finder.Query("Inside")
	if at != 1 || count != 1 {
		t.Fatalf("finder.Query(Inside) = (%d, %d), want (1, 1)", at, count)
	}
	link, ok := p.FindSemantics(ggui.RoleLink, "Docs")
	if !ok {
		t.Fatal("Docs link not found")
	}
	p.Click(link.Rect.Center())
	p.Frame()
	if opened != "https://example.com" {
		t.Fatalf("opened = %q, want https://example.com", opened)
	}
}

type bridgeTestHost struct {
	Base
	onOpen func(string)
}

func (h *bridgeTestHost) Open(dest string) {
	if h.onOpen != nil {
		h.onOpen(dest)
	}
}
