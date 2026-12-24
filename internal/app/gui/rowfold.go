package gui

import (
	"maps"
	"slices"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session killed here folds out of the sidebar's agents, and one brought
// back folds in where it was. The daemon lists neither for some of that time,
// so the row is drawn from what is kept here until its session has settled.

// rowFold is a session's row on its way out of the list, or back in.
type rowFold struct {
	info    *protocol.SessionInfo
	title   string
	printed time.Time
	open    bool // where the row is heading
	turn    int  // which fold this is, so that an earlier one's end leaves it be
	motion  *foldMotion
}

// foldMotion is how far open the row is, shared by all that moves with it.
type foldMotion struct {
	ggui.Motion
	begun bool
}

// progress is called from Layout. The first call starts from the other end.
func (f *foldMotion) progress(env ggui.Env, open bool) float64 {
	if !f.begun {
		f.begun = true
		f.LayoutToggle(env, !open, motionDuration)
	}
	return f.LayoutToggle(env, open, motionDuration)
}

func foldOf(folds []rowFold, id string) (rowFold, bool) {
	i := slices.IndexFunc(folds, func(f rowFold) bool { return f.info.GetId() == id })
	if i < 0 {
		return rowFold{}, false
	}
	return folds[i], true
}

// foldRow sends the session's row out of the list, or back in, from wherever
// it has got to. It stays drawn until settleRow.
func (m *model) foldRow(info *protocol.SessionInfo, open bool) {
	id := info.GetId()
	folds := signal.Peek(m.sessions.Folds)
	f, ok := foldOf(folds, id)
	if !ok {
		f = rowFold{info: info, title: signal.Peek(m.sessions.Titles)[id], printed: signal.Peek(m.sessions.Printed)[id], motion: &foldMotion{}}
	}
	f.open = open
	f.turn++
	signal.Set(m.sessions.Folds, append(withoutFold(folds, id), f))
}

func withoutFold(folds []rowFold, id string) []rowFold {
	return slices.DeleteFunc(slices.Clone(folds), func(f rowFold) bool { return f.info.GetId() == id })
}

// settleRow leaves the session's row to the list again once it has stopped
// moving.
func (m *model) settleRow(id string) {
	f, ok := foldOf(signal.Peek(m.sessions.Folds), id)
	if !ok || m.post == nil {
		return
	}
	post := m.post
	time.AfterFunc(motionDuration, func() {
		post(func() {
			folds := signal.Peek(m.sessions.Folds)
			if now, ok := foldOf(folds, id); ok && now.turn == f.turn {
				signal.Set(m.sessions.Folds, withoutFold(folds, id))
			}
		})
	})
}

// keepRowTime has a session brought back sorted by the time its row was, until
// a poll says otherwise.
func (m *model) keepRowTime(id string) {
	f, ok := foldOf(signal.Peek(m.sessions.Folds), id)
	if !ok || f.printed.IsZero() {
		return
	}
	signal.Update(m.sessions.Printed, func(p map[string]time.Time) map[string]time.Time {
		next := maps.Clone(p)
		if next == nil {
			next = map[string]time.Time{}
		}
		next[id] = f.printed
		return next
	})
}

// withFolding is sessions and those only their folding rows still show.
func withFolding(sessions []*protocol.SessionInfo, folds []rowFold) []*protocol.SessionInfo {
	out := slices.Clip(sessions)
	for _, f := range folds {
		if _, listed := sessionIn(sessions, f.info.GetId()); !listed {
			out = append(out, f.info)
		}
	}
	return out
}

// foldingRow draws child at the share of its height its fold has got to,
// fading with it. It takes no input unless live.
type foldingRow struct {
	child    ggui.Widget
	fold     rowFold
	live     bool
	progress float64
	size     ggui.Size
}

func folding(child ggui.Widget, f rowFold, live bool) ggui.Widget {
	return surface.Widget(&foldingRow{child: child, fold: f, live: live && f.open})
}

func (r *foldingRow) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	r.progress = r.fold.motion.progress(env, r.fold.open)
	c.MinH = 0
	r.size = ggui.MeasureWidget(r.child, c, env)
	return c.Constrain(ggui.Sz(r.size.W, r.size.H*r.progress))
}

func (r *foldingRow) Paint(dst *ggui.Canvas, rect ggui.Rect) {
	if r.progress <= 0 {
		return
	}
	body := dst.Clip(rect)
	if !r.live {
		body = body.Inert()
	}
	// The row's foot stays at the edge it folds to, so it slides under the
	// one above.
	at := ggui.Pt(rect.Origin.X, rect.Origin.Y+rect.Size.H-r.size.H)
	body.Layer(ggui.LayerOptions{Fade: 1 - r.progress, Bounds: rect}, func(layer *ggui.Canvas) {
		layer.Paint(r.child, ggui.Rct(at, r.size))
	})
}
