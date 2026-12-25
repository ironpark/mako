//go:build darwin && !ios

package gui

import (
	"slices"
	"testing"

	"github.com/ironpark/ggui"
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
