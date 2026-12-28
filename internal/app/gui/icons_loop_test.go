package gui

import (
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A working dot breathes in the compositor where the window can hand it
// there: the window then asks for no frames, and a rebuild keeps the loop
// the compositor already runs. Where it cannot, it breathes by frames.
func TestAWorkingDotBreathesInTheCompositor(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	state := ggui.State(dotWorking)
	rebuilds := ggui.State(0)
	build := func() ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			signal.Get(rebuilds)
			st := signal.Get(state)
			return widget.Box(widget.Center(surface.Widget(&activityDot{state: func() dotState { return st }}))).Size(19, 19)
		})
	}

	p := ggui.NewWindowProbe(build, ggui.Sz(60, 40))
	defer p.Close()
	var loops []ggui.MotionLayer
	p.SetMotionHook(func(l []ggui.MotionLayer) bool { loops = slices.Clone(l); return true })

	fr := p.Step(0)
	if fr.Next || !fr.Wake.IsZero() {
		t.Fatalf("a dot breathing in the compositor asked Next=%v Wake=%v, want no frames", fr.Next, fr.Wake)
	}
	if len(loops) != 1 || len(loops[0].Tracks) != 1 || loops[0].Tracks[0].Property != ggui.MotionOpacity || loops[0].Tracks[0].Duration != glowPeriod {
		t.Fatalf("loops %+v, want one pulse of a breath", loops)
	}
	// Half a breath from its start the dot is at its brightest, as a pulse
	// is when it starts: the pulse began half a breath ago.
	if began := loops[0].Tracks[0].Begin; !began.Equal(now.Add(-glowPeriod / 2)) {
		t.Errorf("pulse began %v at a breath's start, want %v", began, now.Add(-glowPeriod/2))
	}
	id := loops[0].ID

	signal.Set(rebuilds, 1) // a rebuild with nothing changed
	p.Step(16 * time.Millisecond)
	if len(loops) != 1 || loops[0].ID != id {
		t.Fatalf("a rebuild made loop %+v, want the one the compositor runs (%d)", loops, id)
	}

	signal.Set(state, dotWaiting)
	p.Step(16 * time.Millisecond)
	if len(loops) != 0 {
		t.Fatalf("a waiting dot left %d loops, want none", len(loops))
	}

	// A window that cannot hand it over breathes it by frames.
	q := ggui.NewWindowProbe(build, ggui.Sz(60, 40))
	defer q.Close()
	signal.Set(state, dotWorking)
	q.SetFocused(true)
	if fr := q.Step(0); !fr.Next && fr.Wake.IsZero() {
		t.Fatal("without a compositor the dot asked for no next frame: it would not breathe")
	}
}

// The dots of a team on its lead's tab sit side by side: the halos of
// agents at work stay clear of each other.
func TestATeamsWorkingDotsKeepTheirHalosApart(t *testing.T) {
	var kids []*protocol.SessionInfo
	for _, id := range []string{"a", "b", "c"} {
		kids = append(kids, &protocol.SessionInfo{Id: id, State: protocol.StateRunning, Status: protocol.AgentWorking})
	}
	m := newIdleTestModel(t, kids, nil)

	p := ggui.NewWindowProbe(func() ggui.Widget { return widget.Center(familyMarks(m, kids)) }, ggui.Sz(120, 40))
	defer p.Close()
	var loops []ggui.MotionLayer
	p.SetMotionHook(func(l []ggui.MotionLayer) bool { loops = slices.Clone(l); return true })
	p.Step(0)

	if len(loops) != len(kids) {
		t.Fatalf("%d halos, want %d", len(loops), len(kids))
	}
	for i, l := range loops {
		for _, o := range loops[:i] {
			if l.Frame.Overlaps(o.Frame) {
				t.Errorf("halo %v overlaps %v", l.Frame, o.Frame)
			}
		}
	}
}

func TestActivityDotThemeChange(t *testing.T) {
	dot := &activityDot{}
	for _, pal := range []skin.Palette{skin.Light, skin.Dark} {
		dot.Layout(ggui.Constraints{}, skin.Theme(pal).Apply(ggui.Env{}))
		if got := dot.colors[dotWorking]; got != pal.DotRunning {
			t.Errorf("%s working dot = %v, want %v", pal.Name, got, pal.DotRunning)
		}
		if got := dot.colors[dotDone]; got != pal.DotDone {
			t.Errorf("%s finished dot = %v, want %v", pal.Name, got, pal.DotDone)
		}
	}
}
