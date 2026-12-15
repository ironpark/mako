package gui

import (
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
)

func TestHoverZoomReturnsToRest(t *testing.T) {
	p := ggui.ProbeBuilder(func() ggui.Widget {
		tile := ui.ButtonWith(widget.EmptyBox().Size(workTileSize, workTileSize), func(ggui.UI) {}).Ghost().Pad(0).Name("tile")
		return widget.Center(hoverZoom(tile))
	}, ggui.Sz(160, 120))
	defer p.Close()
	bounds := func() ggui.Rect {
		t.Helper()
		f, ok := p.Find("tile")
		if !ok {
			t.Fatal("missing tile")
		}
		return f.Rect
	}
	start := bounds()
	p.Move(ggui.Pt(80, 60))
	p.Frame()
	p.Advance(switchDuration / 2)
	mid := bounds()
	p.Advance(switchDuration)
	end := bounds()
	if !(start.Size.W < mid.Size.W && mid.Size.W < end.Size.W) {
		t.Fatalf("hover bounds %v -> %v -> %v", start, mid, end)
	}
	p.Move(ggui.Pt(5, 5))
	p.Frame()
	p.Advance(switchDuration * 2)
	if got := bounds(); got != start {
		t.Fatalf("tile stayed at %v, want %v", got, start)
	}
}
