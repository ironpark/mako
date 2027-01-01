package blockview

import (
	"image/color"
	"time"

	"github.com/ironpark/ggui"
	uitheme "github.com/ironpark/ggui/ui/theme"

	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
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

// appearOpaqueFloor is the opacity above which an 8-bit fade rounds to opaque
// (255/255); skipping the offscreen layer past this avoids allocating a layer
// for visually imperceptible tail frames and lets nested spinners offload early.
const appearOpaqueFloor = 1 - 1.0/255.0

// appear eases child in as a node new to the tree: from nothing to its height
// and from clear to opaque. Full-pane containers whose height is given by their
// parent (grows) show immediately instead of opening a viewport-sized offscreen
// layer that blocks nested spinners and text carets from compositor offload.
func (v *treeView) appear(parent, id string, child ggui.Widget, grows bool, fresh int) ggui.Widget {
	f := v.form
	if !v.animate || id == "" || grows {
		return child
	}
	m, coming := f.appearing[id]
	if coming {
		if _, moving := m.At(ggui.FrameTime()); !moving && m.Target() == 1 {
			delete(f.appearing, id)
			return child
		}
	} else {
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
	return surface.Widget(&appearing{child: child, motion: m})
}

// appearing is a node coming in: see treeView.appear.
type appearing struct {
	child  ggui.Widget
	motion *ggui.Motion
	at     float64   // how far in the last layout had it
	size   ggui.Size // the child's own
}

func (a *appearing) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	a.at = a.motion.Easing(ggui.EaseOut).LayoutTo(env, 1, appearFor)
	inner := c
	inner.MinH = 0
	a.size = ggui.MeasureWidget(a.child, inner, env)
	return c.Constrain(ggui.Sz(a.size.W, a.size.H*min(max(a.at, 0), 1)))
}

func (a *appearing) Paint(dst *ggui.Canvas, r ggui.Rect) {
	at := min(max(a.at, 0), 1)
	// Re-check live motion progress so a partial paint after appearFor elapsed
	// never keeps an offscreen layer open using a stale Layout value.
	if live, moving := a.motion.At(ggui.FrameTime()); !moving && live >= 1 && r.Size.H >= a.size.H-0.5 {
		at = 1
	}
	if at >= appearOpaqueFloor {
		dst.Paint(a.child, r)
		return
	}
	if at <= 0 {
		return
	}
	// It drops in from a little above as it shows.
	place := ggui.Rct(ggui.Pt(r.Origin.X, r.Origin.Y-4*(1-at)), ggui.Sz(r.Size.W, max(r.Size.H, a.size.H)))
	dst.Clip(r).Layer(ggui.LayerOptions{Fade: 1 - at, Bounds: r}, func(l *ggui.Canvas) { l.Paint(a.child, place) })
}

// tabStrip is an underlined strip of tabs whose underline slides from the
// tab it was under to the one picked, along motions kept in the form. Tabs
// that do not fit side by side take more rows, each but the last with a rule
// under it, as the strip has, for the underline to sit on. The underline
// slides along a row only: to a tab in another it goes at once.
type tabStrip struct {
	tabs   []ggui.Widget
	active int
	gap    float64
	pad    float64 // at either side of the tabs, which the rules run across
	x, w   *ggui.Motion
	y      *ggui.Motion // at rest at the underline's row, to tell when it changes
	line   color.Color
	rule   color.Color // between rows

	resolved, ruled color.Color
	ruleH           float64 // how thick a rule is, as the one under the strip

	rects []ggui.Rect
	rules []float64 // the tops of the rules between rows
	lineX float64
	lineW float64
	lineY float64
}

func (s *tabStrip) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	s.resolved = ggui.ResolveColor(s.line, env)
	s.ruled = ggui.ResolveColor(s.rule, env)
	s.ruleH = uitheme.Of(env).BorderWidth
	s.rects, s.rules = s.rects[:0], s.rules[:0]
	// Measure each label against the whole panel before choosing breaks.
	// Aim for two balanced rows when a single row would hide later tabs.
	room := c.Loosen()
	room.MaxW = max(c.MaxW-2*s.pad, 0)
	var total, height float64
	for _, tab := range s.tabs {
		size := ggui.MeasureWidget(tab, room, env)
		s.rects = append(s.rects, ggui.Rct(ggui.Pt(0, 0), size))
		total += size.W + s.gap
		height = max(height, size.H)
	}
	var x, y, width float64
	for i := range s.rects {
		r := &s.rects[i]
		next := x + r.Size.W
		if x > 0 && (next > room.MaxW || (y == 0 && total-s.gap > room.MaxW && x >= total/2)) {
			x = 0
			y += height
			s.rules = append(s.rules, y)
			y += s.ruleH
		}
		// A row's tabs end together, on its rule.
		r.Origin = ggui.Pt(x, y+height-r.Size.H)
		x += r.Size.W + s.gap
		width = max(width, x-s.gap)
	}
	if len(s.rules) > 0 {
		width = room.MaxW // the rules go from side to side
	}
	if s.active >= 0 && s.active < len(s.rects) {
		at := s.rects[s.active]
		s.lineY = at.Origin.Y + at.Size.H
		slide := tabSlideFor
		if s.y.Target() != s.lineY {
			slide = 0
		}
		s.y.LayoutTo(env, s.lineY, 0)
		s.lineX = s.x.Easing(ggui.EaseOut).LayoutTo(env, at.Origin.X, slide)
		s.lineW = s.w.Easing(ggui.EaseOut).LayoutTo(env, at.Size.W, slide)
	} else {
		s.y.LayoutTo(env, -1, 0)
		s.lineW = 0
	}
	return c.Constrain(ggui.Sz(width+2*s.pad, y+height))
}

func (s *tabStrip) Paint(dst *ggui.Canvas, r ggui.Rect) {
	for i := range s.rules {
		dst.FillRect(s.ruleIn(r, i), s.ruled)
	}
	pad := min(s.pad, r.Size.W/2)
	from := r.Origin.Add(ggui.Pt(pad, 0))
	for i, t := range s.tabs {
		at := s.rects[i]
		dst.Paint(t, ggui.Rct(from.Add(at.Origin), at.Size))
	}
	if s.lineW > 0 {
		dst.FillRect(s.lineIn(r), s.resolved)
	}
}

// ruleIn is the rule under row i, and lineIn the underline, of the strip in r.
func (s *tabStrip) ruleIn(r ggui.Rect, i int) ggui.Rect {
	return ggui.Rct(r.Origin.Add(ggui.Pt(0, s.rules[i])), ggui.Sz(r.Size.W, s.ruleH))
}

func (s *tabStrip) lineIn(r ggui.Rect) ggui.Rect {
	pad := min(s.pad, r.Size.W/2)
	return ggui.Rct(r.Origin.Add(ggui.Pt(pad+s.lineX, s.lineY-2)), ggui.Sz(s.lineW, 2))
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
