package gui

import (
	"sync"

	"github.com/ironpark/ggui"
)

// windowRegistry tracks open secondary OS windows (detached split panes and
// independent Space windows) so background workers can schedule repaints
// across goroutines without touching UI-goroutine-only layout state.
//
// All methods are safe for concurrent use from any goroutine.
type windowRegistry struct {
	mu   sync.RWMutex
	wins map[*ggui.Window]struct{}
}

func newWindowRegistry() *windowRegistry {
	return &windowRegistry{wins: map[*ggui.Window]struct{}{}}
}

// register adds w to the registry. Nil windows are ignored.
func (r *windowRegistry) register(w *ggui.Window) {
	if r == nil || w == nil {
		return
	}
	r.mu.Lock()
	if r.wins == nil {
		r.wins = map[*ggui.Window]struct{}{}
	}
	r.wins[w] = struct{}{}
	r.mu.Unlock()
}

// unregister removes w from the registry. Nil windows are ignored.
func (r *windowRegistry) unregister(w *ggui.Window) {
	if r == nil || w == nil {
		return
	}
	r.mu.Lock()
	delete(r.wins, w)
	r.mu.Unlock()
}

// snapshot returns a point-in-time slice of all registered secondary windows.
func (r *windowRegistry) snapshot() []*ggui.Window {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	if len(r.wins) == 0 {
		r.mu.RUnlock()
		return nil
	}
	wins := make([]*ggui.Window, 0, len(r.wins))
	for w := range r.wins {
		wins = append(wins, w)
	}
	r.mu.RUnlock()
	return wins
}

// repaintAll schedules a repaint on every currently registered secondary window.
func (r *windowRegistry) repaintAll() {
	for _, w := range r.snapshot() {
		w.Repaint()
	}
}
