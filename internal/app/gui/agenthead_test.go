package gui

import (
	"math"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/surface"
)

// The title of an agent's row keeps its room whatever stands beside it, the
// tag gives way before the time does, and the parts never outgrow the line.
func FuzzAgentHead(f *testing.F) {
	f.Add(uint16(110), uint16(200), uint16(90), uint16(24), uint16(30), uint8(0))
	f.Add(uint16(300), uint16(80), uint16(140), uint16(24), uint16(30), uint8(6))
	f.Add(uint16(60), uint16(20), uint16(0), uint16(0), uint16(40), uint8(0))
	f.Add(uint16(110), uint16(200), uint16(90), uint16(24), uint16(180), uint8(10))
	f.Add(uint16(300), uint16(158), uint16(125), uint16(48), uint16(45), uint8(6))
	f.Fuzz(func(t *testing.T, line, title, tag, when, key uint16, zoom uint8) {
		const eps = 1e-9 // what rounding may take
		width, scale := float64(line%600), 1+float64(zoom%20)/10
		natural := func(v uint16) float64 { return float64(v % 400) }
		titleW, tagW, whenW, keyW := natural(title), natural(tag), natural(when), natural(key)
		room, keyRoom, timed := fitAgentHead(width, titleW, tagW, whenW, keyW, scale)

		if keyRoom > keyW || keyRoom < min(keyW, width/2-agentHeadGap)-eps {
			t.Fatalf("the shortcut has %v of %v on a line of %v", keyRoom, keyW, width)
		}
		need := min(titleW, agentTitleMin*scale)
		left := width - agentHeadTaken(keyRoom)
		if left < -eps {
			t.Fatalf("the shortcut has %v of a line of %v", keyRoom, width)
		}
		if timed {
			left -= agentHeadTaken(whenW)
		}
		if (room > 0 || timed) && left-agentHeadTaken(room) < need-eps {
			t.Fatalf("the title has %v, want at least %v", left-agentHeadTaken(room), need)
		}
		if room > 0 && (room > min(tagW, agentTagMax) || room < min(tagW, agentTagMax, agentTagMin*scale)-eps) {
			t.Fatalf("the tag has %v of %v", room, tagW)
		}
		if room > 0 && !timed {
			t.Fatal("the time gave way before the tag")
		}
		// Nothing gives way that there is room for.
		if !timed && left-agentHeadTaken(whenW) >= need+eps {
			t.Fatalf("no time, with %v left for a title of %v", left, need)
		}
		if full := min(tagW, agentTagMax); timed && room < full && left-agentHeadTaken(full) >= need+eps {
			t.Fatalf("the tag has %v of %v, with %v left for a title of %v", room, full, left, need)
		}
	})
}

// The parts of a row's first line stand side by side within it, a long
// shortcut of the user's own included.
func TestAgentHeadStaysOnItsLine(t *testing.T) {
	for _, key := range []string{"", "⌘1", "Ctrl+Alt+Shift+Super+PageDown"} {
		for _, scale := range []float64{1, 1.6} {
			for _, width := range []float64{60, 110, 200, 400} {
				text := func(s string) ggui.Widget { return widget.Text(s).Size(13).NoWrap().Ellipsis() }
				h := &agentHead{title: text("Fix the flaky scheduler test"), tag: text("reviewer"), when: text("12m")}
				if key != "" {
					h.key = agentKeyHint(key)
				}
				p := ggui.ProbeBuilder(func() ggui.Widget {
					return ggui.Provide(ggui.TextScaleKey, scale, widget.Align(widget.Box(surface.Widget(h)).Width(width)).Top().Left())
				}, ggui.Sz(500, 60))
				p.Frame()
				p.Close()
				var end float64
				for i, part := range h.parts {
					if i > 0 && part.r.Origin.X < end+agentHeadGap-0.01 {
						t.Errorf("%q at %v, %v wide: part %d starts at %v, the one before ends at %v", key, scale, width, i, part.r.Origin.X, end)
					}
					end = part.r.Origin.X + part.r.Size.W
				}
				if end > width+0.01 {
					t.Errorf("%q at %v: the line is %v wide of %v", key, scale, end, width)
				}
				if got, want := h.parts[0].r.Size.W, min(width/2, agentTitleMin*scale); got < math.Floor(want) {
					t.Errorf("%q at %v, %v wide: the title has %v, want %v", key, scale, width, got, want)
				}
			}
		}
	}
}
