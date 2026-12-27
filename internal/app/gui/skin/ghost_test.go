package skin

import (
	"image/color"
	"testing"

	"github.com/ironpark/ggui/ui"
)

// A sidebar row lights up under the pointer, and once clicked shows that it
// is selected with the pointer still over it.
func TestAHoveredRowShowsItsSelection(t *testing.T) {
	for _, p := range []Palette{Light, Dark} {
		hover := ui.ButtonGhost.Style(Theme(p)).Hover
		if got := over(hover, p.Sidebar); near(got, p.Sidebar) {
			t.Errorf("%s: a hovered row is %v, as the sidebar", p.Name, got)
		}
		if got := over(hover, p.SidebarSelected); !near(got, p.SidebarSelected) {
			t.Errorf("%s: a selected row is %v hovered, want %v", p.Name, got, p.SidebarSelected)
		}
	}
}

// over is top drawn on an opaque ground.
func over(top color.Color, ground color.RGBA) color.RGBA {
	r, g, b, a := top.RGBA()
	on := func(c uint32, under uint8) uint8 { return uint8((c + uint32(under)*0x101*(0xffff-a)/0xffff) >> 8) }
	return color.RGBA{on(r, ground.R), on(g, ground.G), on(b, ground.B), 0xff}
}

// near tells whether two colours are the same but for rounding.
func near(a, b color.RGBA) bool {
	d := func(x, y uint8) int { return max(int(x)-int(y), int(y)-int(x)) }
	return max(d(a.R, b.R), d(a.G, b.G), d(a.B, b.B)) <= 2
}
