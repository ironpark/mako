package shaderfx

import (
	"image/color"
	"math"
	"sync"
	"time"

	"github.com/ironpark/ggui"
)

// CursorInfo reports the active terminal cursor's window rectangle, cell size,
// focus state, and color during a paint pass.
type CursorInfo struct {
	Visible  bool
	Focused  bool
	Rect     ggui.Rect
	CellSize ggui.Size
	Color    color.RGBA
}

// CursorSnapshot holds the current and previous terminal cursor positions
// together with the timestamp of the most recent cursor movement.
type CursorSnapshot struct {
	Visible   bool
	Focused   bool
	Current   ggui.Rect
	Previous  ggui.Rect
	CellSize  ggui.Size
	Color     color.RGBA
	PrevColor color.RGBA
	ChangedAt time.Time
}

// CursorTrailWindow is the default duration cursor-reactive shaders keep
// requesting frames after the terminal cursor moves before going idle.
const CursorTrailWindow = 320 * time.Millisecond

// CursorTracker remembers a terminal view's current and previous cursor state
// so cursor-reactive shaders receive smooth motion uniforms without polling.
type CursorTracker struct {
	mu   sync.Mutex
	snap CursorSnapshot
}

// NewCursorTracker creates a new CursorTracker for one terminal view.
func NewCursorTracker() *CursorTracker {
	return &CursorTracker{}
}

// Update records the cursor state observed during terminal paint at timestamp now.
func (t *CursorTracker) Update(info CursorInfo, now time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !info.Visible {
		t.snap.Visible = false
		t.snap.Focused = info.Focused
		if info.CellSize.W > 0 && info.CellSize.H > 0 {
			t.snap.CellSize = info.CellSize
		}
		return
	}
	if !t.snap.Visible && t.snap.Current.Empty() {
		t.snap = CursorSnapshot{
			Visible:   true,
			Focused:   info.Focused,
			Current:   info.Rect,
			Previous:  info.Rect,
			CellSize:  info.CellSize,
			Color:     info.Color,
			PrevColor: info.Color,
			ChangedAt: time.Time{},
		}
		return
	}
	moved := math.Abs(info.Rect.Origin.X-t.snap.Current.Origin.X) > 0.5 ||
		math.Abs(info.Rect.Origin.Y-t.snap.Current.Origin.Y) > 0.5
	if moved {
		t.snap.Previous = t.snap.Current
		t.snap.PrevColor = t.snap.Color
		t.snap.ChangedAt = now
	}
	t.snap.Visible = true
	t.snap.Focused = info.Focused
	t.snap.Current = info.Rect
	if info.CellSize.W > 0 && info.CellSize.H > 0 {
		t.snap.CellSize = info.CellSize
	}
	t.snap.Color = info.Color
}

// Snapshot returns a consistent copy of the tracked cursor state.
func (t *CursorTracker) Snapshot() CursorSnapshot {
	if t == nil {
		return CursorSnapshot{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.snap
}

// Animating reports whether a recent cursor move is still within CursorTrailWindow.
func (s CursorSnapshot) Animating(now time.Time) bool {
	return s.AnimatingFor(now, CursorTrailWindow)
}

// AnimatingFor reports whether a recent cursor move is still within window.
func (s CursorSnapshot) AnimatingFor(now time.Time, window time.Duration) bool {
	if !s.Visible || s.ChangedAt.IsZero() {
		return false
	}
	if window <= 0 {
		window = CursorTrailWindow
	}
	d := now.Sub(s.ChangedAt)
	return d >= 0 && d < window
}
