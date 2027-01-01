package gui

import "testing"

// The title of an agent's row keeps its room whatever stands beside it, and
// the tag gives way before the time does.
func FuzzAgentHead(f *testing.F) {
	f.Add(uint16(110), uint16(200), uint16(90), uint16(24), uint16(30))
	f.Add(uint16(300), uint16(80), uint16(140), uint16(24), uint16(30))
	f.Add(uint16(60), uint16(20), uint16(0), uint16(0), uint16(40))
	f.Fuzz(func(t *testing.T, line, title, tag, when, key uint16) {
		width := float64(line % 600)
		natural := func(v uint16) float64 { return float64(v % 400) }
		titleW, tagW, whenW, keyW := natural(title), natural(tag), natural(when), natural(key)
		room, timed := fitAgentHead(width, titleW, tagW, whenW, keyW)

		need := min(titleW, agentTitleMin)
		left := width - agentHeadTaken(keyW)
		if timed {
			left -= agentHeadTaken(whenW)
		}
		if (room > 0 || timed) && left-agentHeadTaken(room) < need {
			t.Fatalf("the title has %v, want at least %v", left-agentHeadTaken(room), need)
		}
		if room > 0 && (room > min(tagW, agentTagMax) || room < min(tagW, agentTagMin)) {
			t.Fatalf("the tag has %v of %v", room, tagW)
		}
		if room > 0 && !timed {
			t.Fatal("the time gave way before the tag")
		}
		// Nothing gives way that there is room for.
		if !timed && left-agentHeadTaken(whenW) >= need {
			t.Fatalf("no time, with %v left for a title of %v", left, need)
		}
		if full := min(tagW, agentTagMax); timed && room < full && left-agentHeadTaken(full) >= need {
			t.Fatalf("the tag has %v of %v, with %v left for a title of %v", room, full, left, need)
		}
	})
}
