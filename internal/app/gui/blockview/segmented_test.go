package blockview

import (
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestSegmentedControlsShareWidthWithoutTakingPanelHeight(t *testing.T) {
	tree := &protocol.UiNode{Id: "/", Kind: "column", Children: []*protocol.UiNode{
		{Id: "/scope", Kind: "row", Variant: "segmented", Children: []*protocol.UiNode{
			{Id: "/scope/a", Kind: "button", Text: "Local", Variant: "ghost", Tap: true, Grow: 1},
			{Id: "/scope/b", Kind: "button", Text: "Commits", Variant: "secondary", Tap: true, Grow: 2},
		}},
		{Id: "/body", Kind: "button", Text: "Commit", Tap: true},
	}}
	p := NewUiTreeProbe(tree, nil, ggui.Sz(320, 600))
	defer p.Close()
	for _, width := range []float64{260, 530} {
		p.Resize(ggui.Sz(width, 600))
		p.Frame()
		a, _ := p.Find("Local")
		b, _ := p.Find("Commits")
		body, ok := p.Find("Commit")
		if !ok || body.Rect.Origin.Y > 60 || a.Rect.Size.W < width*0.30 || b.Rect.Size.W < width*0.62 {
			t.Fatalf("width %.0f: controls %v and %v, body %v", width, a.Rect, b.Rect, body.Rect)
		}
	}
}
