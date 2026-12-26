package gui

import (
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestJobShare(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	told := func(state string, done, total uint32, ago time.Duration) *protocol.SessionInfo {
		return &protocol.SessionInfo{State: state, JobProgress: &protocol.JobProgress{Done: done, Total: total, At: protocol.Time(now.Add(-ago))}}
	}
	for name, c := range map[string]struct {
		s    *protocol.SessionInfo
		want float64
	}{
		"none":        {&protocol.SessionInfo{State: protocol.StateRunning}, 0},
		"no session":  {nil, 0},
		"no steps":    {told(protocol.StateRunning, 0, 0, 0), 0},
		"started":     {told(protocol.StateRunning, 0, 4, 0), 0},
		"part way":    {told(protocol.StateRunning, 1, 4, time.Hour), 0.25},
		"quiet":       {told(protocol.StateRunning, 1, 4, staleRowAfter+time.Minute), 0},
		"finished":    {told(protocol.StateRunning, 4, 4, time.Minute), 1},
		"long done":   {told(protocol.StateRunning, 4, 4, fullRowFor+time.Minute), 0},
		"past total":  {told(protocol.StateRunning, 9, 4, 0), 1},
		"not running": {told(protocol.StateExited, 1, 4, 0), 0},
	} {
		if got := jobShare(c.s, now); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// The fill grows to what the agent tells next, goes on growing as its row is
// rebuilt meanwhile, and asks for no more frames once there.
func TestTheRowFillGrowsAsItsRowIsRebuilt(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()
	share, rebuilds := 0.2, ggui.State(0)
	var shown float64
	p := ggui.NewWindowProbe(func() ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			signal.Get(rebuilds)
			return surface.Widget(&rowFill{child: widget.EmptyBox().Size(200, 40), id: "a", fill: rowFillColor(""), share: func() float64 { return share }, painted: func(s float64) { shown = s }})
		})
	}, ggui.Sz(200, 40))
	defer p.Close()
	step := func() ggui.WindowFrame { now = now.Add(16 * time.Millisecond); return p.Step(16 * time.Millisecond) }
	step()
	if shown != 0.2 {
		t.Fatalf("a row first shown fills to %v, want 0.2 at once", shown)
	}
	share = 0.6
	last := shown
	for i := range 12 {
		signal.Set(rebuilds, i+1)
		step()
		if shown < last {
			t.Fatalf("the fill went back from %v to %v", last, shown)
		}
		last = shown
	}
	if last <= 0.2 || last >= 0.6 {
		t.Fatalf("the fill is at %v part way, want between 0.2 and 0.6", last)
	}
	rested := false
	for range 100 {
		if fr := step(); !fr.Next && fr.Wake.IsZero() {
			rested = true
			break
		}
	}
	if !rested || shown != 0.6 {
		t.Fatalf("rested=%v at %v, want at 0.6", rested, shown)
	}
}

// The settings turn the fill off and pick its colour; a colour that is none
// is the theme's green.
func TestTheRowFillFollowsTheSettings(t *testing.T) {
	if p := defaultPrefs(); !p.AgentProgress || rowFillColor(p.AgentProgressColor) != skin.DiffAdded {
		t.Fatal("the fill is not on, in the theme's green, by default")
	}
	p := defaultPrefs()
	p.AgentProgressColor = "nonsense"
	if got := p.normalized().AgentProgressColor; got != "" {
		t.Fatalf("a colour that is none is kept: %q", got)
	}
	p.AgentProgressColor = "#6aa7ff"
	if got := rowFillColor(p.normalized().AgentProgressColor); got != skin.Hex(0x6aa7ff) {
		t.Fatalf("the colour picked is not used: %v", got)
	}
	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(p prefs) prefs { p.AgentProgress = false; return p })
	row := widget.EmptyBox()
	if rowProgress(m, "a", row) != ggui.Widget(row) {
		t.Fatal("a row is filled with the setting off")
	}
}
