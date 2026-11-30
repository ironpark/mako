package gui

import (
	"image/color"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/mako/internal/protocol"
)

// A plugin's tree comes whole with every update, and is drawn anew from
// it: a widget built for the last one is gone by the next, and with it any
// motion it had under way. What moves across updates keeps its Motion in
// the block's form, by the id of the node it is for, and the widget built
// for each update eases it on from where the last left it.

const (
	// appearFor is how long a node new to the tree takes to come in.
	appearFor = 180 * time.Millisecond
	// appearMost is how many nodes new to one container at once come in
	// eased; more is a list loaded, which shows at once.
	appearMost = 8
	// tabSlideFor is how long a tab strip's underline takes to move to
	// the tab picked.
	tabSlideFor = 200 * time.Millisecond
	// revealFor is how long a section of the tree takes to fold open or
	// away.
	revealFor = 200 * time.Millisecond
)

// motion is the form's Motion for key. A new one lands on the first
// target it is given, so what is drawn for the first time shows as it is.
func (f *blockForm) motion(key string) *ggui.Motion {
	if f.motions == nil {
		f.motions = map[string]*ggui.Motion{}
	}
	m, ok := f.motions[key]
	if !ok {
		m = &ggui.Motion{}
		f.motions[key] = m
	}
	return m
}

// mark notes that the node id is in the tree drawn now.
func (f *blockForm) mark(id string) {
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	f.seen[id] = true
}

// isNew is that a node id under the node parent is new to the tree: the
// parent was drawn last time and it was not. A tree drawn for the first
// time has nothing new in it; it shows as it is.
func (f *blockForm) isNew(parent, id string) bool {
	return f.seenBefore[parent] && !f.seenBefore[id]
}

// turn makes what was drawn the tree drawn last, for the next draw to
// tell what is new against, and lets go of the motions of what came in
// before and is in by now.
func (f *blockForm) turn() {
	f.seenBefore, f.seen = f.seen, map[string]bool{}
	for k, m := range f.appearing {
		// One not yet laid out is still to start: it is at rest short of
		// its way in.
		if _, moving := m.At(ggui.FrameTime()); !moving && m.Target() == 1 {
			delete(f.appearing, k)
		}
	}
}

// appear eases child in as a node new to the tree: from nothing to its
// height, unless grows says its height is its container's to give, and
// from clear to opaque. It is child as it is when id is not coming in.
func (v *treeView) appear(parent, id string, child ggui.Widget, grows bool, fresh int) ggui.Widget {
	f := v.form
	if !v.animate || id == "" {
		return child
	}
	m, coming := f.appearing[id]
	if !coming {
		if fresh > appearMost || !f.isNew(parent, id) {
			return child
		}
		if f.appearing == nil {
			f.appearing = map[string]*ggui.Motion{}
		}
		m = &ggui.Motion{}
		m.MoveTo(0, time.Time{}, 0)
		f.appearing[id] = m
	}
	return &appearing{child: child, motion: m, grows: grows}
}

// appearing is a node coming in: see treeView.appear.
type appearing struct {
	child  ggui.Widget
	motion *ggui.Motion
	grows  bool
	at     float64   // how far in the last layout had it
	size   ggui.Size // the child's own
}

func (a *appearing) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	a.at = a.motion.Easing(ggui.EaseOut).LayoutTo(env, 1, appearFor)
	if a.grows {
		a.size = a.child.Layout(c, env)
		return a.size
	}
	inner := c
	inner.MinH = 0
	a.size = a.child.Layout(inner, env)
	return c.Constrain(ggui.Sz(a.size.W, a.size.H*min(max(a.at, 0), 1)))
}

func (a *appearing) Paint(dst *ggui.Canvas, r ggui.Rect) {
	at := min(max(a.at, 0), 1)
	if at >= 1 {
		dst.Paint(a.child, r)
		return
	}
	if at <= 0 {
		return
	}
	body := dst
	if !a.grows {
		body = dst.Clip(r)
	}
	// It drops in from a little above as it shows.
	place := ggui.Rct(ggui.Pt(r.Origin.X, r.Origin.Y-4*(1-at)), ggui.Sz(r.Size.W, max(r.Size.H, a.size.H)))
	if a.grows {
		place.Size = r.Size
	}
	body.Layer(ggui.LayerOptions{Fade: 1 - at}, func(l *ggui.Canvas) { l.Paint(a.child, place) })
}

// revealing is a section's body folding open or away by its node's motion
// in the form, so that an update arriving while it moves does not start it
// over: see blockForm.motion.
type revealing struct {
	child  ggui.Widget
	open   ggui.Readable[bool]
	motion *ggui.Motion
	shown  bool
	at     float64
	size   ggui.Size
}

func (r *revealing) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	r.shown = r.open.Get()
	r.at = r.motion.Easing(ggui.EaseOut).LayoutToggle(env, r.shown, revealFor)
	r.size = ggui.Size{}
	if !r.shown && r.at <= 0 {
		return c.Constrain(ggui.Size{})
	}
	inner := c
	inner.MinH = 0
	r.size = r.child.Layout(inner, env)
	return c.Constrain(ggui.Sz(r.size.W, r.size.H*max(r.at, 0)))
}

func (r *revealing) Paint(dst *ggui.Canvas, rect ggui.Rect) {
	if r.at <= 0 {
		return
	}
	body := dst.Clip(rect)
	if !r.shown {
		body = body.Inert()
	}
	body.Paint(r.child, ggui.Rct(rect.Origin, r.size))
}

// tabStrip is an underlined strip of tabs whose underline slides from the
// tab it was under to the one picked, along motions kept in the form.
type tabStrip struct {
	tabs   []ggui.Widget
	active int
	gap    float64
	x, w   *ggui.Motion
	line   color.Color

	resolved color.Color
	rects    []ggui.Rect
	lineX    float64
	lineW    float64
}

func (s *tabStrip) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	s.resolved = ggui.ResolveColor(s.line, env)
	s.rects = s.rects[:0]
	x, h := 0.0, 0.0
	loose := ggui.Constraints{MaxW: c.MaxW, MaxH: c.MaxH}
	sizes := make([]ggui.Size, len(s.tabs))
	for i, t := range s.tabs {
		if i > 0 {
			x += s.gap
		}
		sizes[i] = t.Layout(ggui.Constraints{MaxW: max(loose.MaxW-x, 0), MaxH: loose.MaxH}, env)
		s.rects = append(s.rects, ggui.Rct(ggui.Pt(x, 0), sizes[i]))
		x += sizes[i].W
		h = max(h, sizes[i].H)
	}
	// Each tab at the strip's height, its label centered as a row's are.
	for i := range s.rects {
		s.rects[i].Origin.Y = (h - sizes[i].H) / 2
	}
	if s.active >= 0 && s.active < len(s.rects) {
		at := s.rects[s.active]
		s.lineX = s.x.Easing(ggui.EaseOut).LayoutTo(env, at.Origin.X, tabSlideFor)
		s.lineW = s.w.Easing(ggui.EaseOut).LayoutTo(env, at.Size.W, tabSlideFor)
	} else {
		s.lineW = 0
	}
	return c.Constrain(ggui.Sz(x, h))
}

func (s *tabStrip) Paint(dst *ggui.Canvas, r ggui.Rect) {
	for i, t := range s.tabs {
		at := s.rects[i]
		dst.Paint(t, ggui.Rct(r.Origin.Add(at.Origin), at.Size))
	}
	if s.lineW > 0 {
		dst.FillRect(ggui.Rct(ggui.Pt(r.Origin.X+s.lineX, r.Origin.Y+r.Size.H-2), ggui.Sz(s.lineW, 2)), s.resolved)
	}
}

// freshChildren is how many of n's children are new to the tree.
func (v *treeView) freshChildren(n *protocol.UiNode) int {
	if !v.animate || !v.form.seenBefore[n.GetId()] {
		return 0
	}
	fresh := 0
	for _, c := range n.GetChildren() {
		// A context menu or a dialog is not drawn in line: it neither
		// comes in nor counts.
		if c.GetKind() == "dialog" || c.GetKind() == "menu" && c.GetVariant() == "context" {
			continue
		}
		if !v.form.seenBefore[c.GetId()] {
			fresh++
		}
	}
	return fresh
}
