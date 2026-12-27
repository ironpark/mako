//go:build darwin && !ios

package gui

import (
	"slices"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/wire/config"
)

// A web view keeps its scrolls, but for a swipe across: that one is the
// page's from where it is told apart to the end of its momentum.
func TestAWebViewIsLeftAllButSwipes(t *testing.T) {
	over := true
	var g webSwipe
	var sent []float64
	var phases []ggui.ScrollPhase
	scroll := func(x, y float64, phase, momentum uint) bool {
		return g.scroll(ggui.Pt(x, y), phase, momentum, func() bool { return over }, func(x float64, p ggui.ScrollPhase) {
			sent, phases = append(sent, x), append(phases, p)
		})
	}
	took := []bool{
		scroll(-3, 0, nsPhaseBegan, 0), scroll(-4, 1, nsPhaseChanged, 0), scroll(-9, 0, nsPhaseChanged, 0),
		scroll(-20, 5, nsPhaseChanged, 0), scroll(0, 0, nsPhaseEnded, 0), scroll(-8, 0, 0, nsPhaseBegan),
	}
	if !slices.Equal(took, []bool{false, true, true, true, true, true}) || !slices.Equal(sent, []float64{-7, -9, -20, 0}) ||
		!slices.Equal(phases, []ggui.ScrollPhase{ggui.ScrollPhaseBegan, ggui.ScrollPhaseChanged, ggui.ScrollPhaseChanged, ggui.ScrollPhaseEnded}) {
		t.Fatalf("took %v, sent %v %v", took, sent, phases)
	}
	sent = nil
	for _, d := range []ggui.Point{{X: 1, Y: 9}, {X: 60, Y: 0}, {X: 0, Y: 30}} {
		if scroll(d.X, d.Y, pick(d.X == 1, uint(nsPhaseBegan), nsPhaseChanged), 0) {
			t.Fatal("a scroll down was taken")
		}
	}
	over = false
	if scroll(-30, 0, nsPhaseBegan, 0) || scroll(-30, 0, nsPhaseEnded, 0) || scroll(-30, 0, 0, nsPhaseChanged) || scroll(-30, 0, 0, 0) || sent != nil {
		t.Fatalf("a scroll elsewhere, or a wheel's, was taken: %v", sent)
	}
}

func TestPageSwipeRegistryMultiplexesAndIgnoresDeadEntries(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	var queued []func()
	m.post = func(fn func()) { queued = append(queued, fn) }
	drain := func() {
		for len(queued) > 0 {
			batch := queued
			queued = nil
			for _, fn := range batch {
				fn()
			}
		}
	}

	var moved1, moved2 int
	s1 := newPageSwipe(m, func(int) bool { return true }, func(by int) { moved1 += by })
	s2 := newPageSwipe(m, func(int) bool { return true }, func(by int) { moved2 += by })
	area1 := &pageArea{rect: ggui.Rct(ggui.Pt(0, 0), ggui.Sz(300, 300)), size: ggui.Sz(1200, 800)}
	area2 := &pageArea{rect: ggui.Rct(ggui.Pt(0, 300), ggui.Sz(300, 300)), size: ggui.Sz(1200, 800)}
	s1.at = area1.rect
	s2.at = area2.rect
	s1.page.Store(area1)
	s2.page.Store(area2)

	var reg pageSwipeRegistry
	e1 := reg.add(m, s1)
	e2 := reg.add(m, s2)
	if reg.count.Load() != 2 {
		t.Fatalf("count = %d, want 2", reg.count.Load())
	}

	// Swipe targeting area2 is delivered exclusively to s2.
	overArea2 := func(_ *pageSwipeEntry, a *pageArea) bool { return a == area2 }
	if reg.dispatch(ggui.Pt(-2, 0), nsPhaseBegan, 0, overArea2) {
		t.Fatal("below slop event should not be consumed")
	}
	if !reg.dispatch(ggui.Pt(-10, 0), nsPhaseChanged, 0, overArea2) {
		t.Fatal("swipe across area2 was not consumed")
	}
	// Moving the pointer over area1 mid-gesture must NOT let s1 steal or double-claim it.
	overArea1 := func(_ *pageSwipeEntry, a *pageArea) bool { return a == area1 }
	if !reg.dispatch(ggui.Pt(-120, 0), nsPhaseChanged, 0, overArea1) {
		t.Fatal("continuation was not consumed by existing gesture owner")
	}
	if !reg.dispatch(ggui.Pt(0, 0), nsPhaseEnded, 0, overArea1) {
		t.Fatal("ended was not consumed")
	}
	// Momentum after a claimed swipe is still consumed without switching again.
	if !reg.dispatch(ggui.Pt(-40, 0), 0, nsPhaseBegan, overArea1) {
		t.Fatal("momentum after claimed swipe was not consumed")
	}
	drain()
	if moved1 != 0 || moved2 != 1 {
		t.Fatalf("moved = (%d, %d), want (0, 1)", moved1, moved2)
	}

	// Removing an entry mid-gesture prevents queued callbacks from firing on it.
	reg.dispatch(ggui.Pt(-2, 0), nsPhaseBegan, 0, overArea2)
	reg.dispatch(ggui.Pt(-120, 0), nsPhaseChanged, 0, overArea2)
	reg.dispatch(ggui.Pt(0, 0), nsPhaseEnded, 0, overArea2)
	reg.remove(e2)
	drain()
	if moved2 != 1 {
		t.Fatalf("dead entry still moved page: moved2=%d, want 1", moved2)
	}

	reg.remove(e1)
	if reg.count.Load() != 0 {
		t.Fatalf("count = %d after removing all entries, want 0", reg.count.Load())
	}
	if reg.dispatch(ggui.Pt(-100, 0), nsPhaseBegan, 0, func(*pageSwipeEntry, *pageArea) bool { return true }) {
		t.Fatal("empty registry consumed event")
	}
}

func TestMatchPageAreaEqualSizedWindowsAndHidden(t *testing.T) {
	rect := ggui.Rct(ggui.Pt(820, 38), ggui.Sz(360, 722))
	size := ggui.Sz(1180, 760)
	pt := ggui.Pt(950, 200)

	mainArea := &pageArea{rect: rect, size: size, title: "mako"}
	workArea := &pageArea{rect: rect, size: size, title: "Work — mako"}
	personalArea := &pageArea{rect: rect, size: size, title: "Personal — mako"}

	// Event in the focused Work window matches ONLY Work (not equal-sized unfocused Main or Personal).
	evWork := pageWinInfo{size: size, at: pt, title: "Work — mako", isKey: true, overWeb: true}
	if matchPageArea(mainArea, false, evWork) {
		t.Fatal("unfocused equal-sized Main window matched focused Work event")
	}
	if !matchPageArea(workArea, true, evWork) {
		t.Fatal("focused Work window failed to match its own event")
	}
	if matchPageArea(personalArea, false, evWork) {
		t.Fatal("unfocused Personal window matched focused Work event")
	}

	// Unfocused scroll over Personal (while Work is focused) matches ONLY Personal by title.
	evPersonalUnfocused := pageWinInfo{size: size, at: pt, title: "Personal — mako", isKey: false, overWeb: true}
	if matchPageArea(mainArea, false, evPersonalUnfocused) {
		t.Fatal("wrong unfocused window (Main) matched Personal event")
	}
	if !matchPageArea(personalArea, false, evPersonalUnfocused) {
		t.Fatal("unfocused Personal window failed to match its own event")
	}

	// Hidden stack (nil or empty rect) never matches.
	if matchPageArea(nil, true, evWork) {
		t.Fatal("nil pageArea matched event")
	}
	if matchPageArea(&pageArea{rect: ggui.Rect{}, size: size, title: "Work — mako"}, true, evWork) {
		t.Fatal("empty pageArea matched event")
	}
}
