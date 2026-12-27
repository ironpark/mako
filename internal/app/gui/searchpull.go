package gui

import (
	"math"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// Two fingers down over the top of the sidebar pull the search of the chats
// out from above its pages, as a phone's home screen does: the pages follow
// the fingers and the field comes into the room they leave. Let go far
// enough down, the search opens and takes the keyboard; short of that, the
// pages go back. They stay under the field, and in use, until something is
// typed: then what is found takes their place. Two fingers up over the header,
// the field or the pages under it put it away.
//
// Only a scroll that says where the fingers are on their way is a pull. A
// wheel's does not, nor does any on Windows or X11, touchpads' included: there
// the shortcut and the command palette open the search.

const (
	// pullCommit is how much of the field is to show for it to open, and
	// pullEdge how much of the fingers' way the pages go past it.
	pullCommit = 0.6
	pullEdge   = 0.25
	pullSettle = 260 * time.Millisecond
)

// searchPull lays the sidebar's header over its page, with the search
// between them.
type searchPull struct {
	search          *chatSearch
	header, page    ggui.Widget
	field, results  ggui.Widget
	near            *ggui.StateValue[bool]          // the search shows, or is on its way
	menu            *ggui.Rect                      // the sidebar's pages, as last painted
	menuScroll      func() *widget.ScrollController // the pages' scroll, nil when short
	window          *ggui.Window
	env             ggui.Env
	at              ggui.Rect
	headerH, fieldH float64
	pageH           float64

	intent  swipeIntent
	down    float64 // how far down the fingers went, up below 0
	phase   ggui.ScrollPhase
	paired  bool // the latest scroll was the way across of two
	allowed bool // the gesture began where the search is pulled from
	active  bool
	coast   bool        // what the fingers threw is let go
	drag    float64     // how far they have the field, while active
	place   ggui.Motion // how far the field is out, let go
	cover   ggui.Motion // 1 while the results are over the page
}

func newSearchPull(search *chatSearch, header, page ggui.Widget, menu *ggui.Rect, menuScroll func() *widget.ScrollController) ggui.Widget {
	p := &searchPull{search: search, header: header, page: page, near: ggui.State(false), menu: menu, menuScroll: menuScroll}
	// Opened by other means than a pull, the field comes out by itself.
	signal.Watch(search.open, func(open bool) {
		if open {
			signal.Set(p.near, true)
		}
	})
	shown := ggui.Combine(p.near, search.open, func(near, open bool) bool { return near || open })
	p.field = ggui.If(shown, search.field)
	p.results = ggui.If(shown, search.results)
	return surface.Widget(p)
}

func (p *searchPull) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	if h, ok := ggui.LookupHost(); ok {
		p.window, _ = h.(*ggui.Window)
	}
	p.env = env
	open := signal.Get(p.search.open)
	signal.Get(p.search.typed)
	w, h := c.MaxW, c.MaxH
	free := ggui.Constraints{MinW: w, MaxW: w, MaxH: ggui.Unbounded}
	p.headerH = ggui.MeasureWidget(p.header, free, env).H
	if signal.Get(p.near) || open {
		p.fieldH = ggui.MeasureWidget(p.field, free, env).H
	}
	body := max(h-p.headerH, 0)
	// Under the open field the page is shorter, its foot still in sight.
	p.pageH = body
	if open {
		p.pageH = max(body-p.fieldH, 0)
	}
	ggui.MeasureWidget(p.page, ggui.Tight(ggui.Sz(w, p.pageH)), env)
	ggui.MeasureWidget(p.results, ggui.Tight(ggui.Sz(w, max(body-p.fieldH, 0))), env)
	return c.Constrain(ggui.Sz(w, h))
}

func (p *searchPull) Paint(dst *ggui.Canvas, r ggui.Rect) {
	p.at = r
	dst.HitWithin(r, p)
	dst.HitPointer(r, p)
	open := signal.Peek(p.search.open)
	out, cover := p.offset(ggui.FrameTime(), open)
	out = math.Round(out*dst.Scale()) / dst.Scale()

	w := r.Size.W
	top := r.Origin.Y + p.headerH
	body := ggui.Rct(ggui.Pt(r.Origin.X, top), ggui.Sz(w, max(r.Size.H-p.headerH, 0)))
	clip := dst.Clip(body)
	if cover < 1 {
		below := ggui.Rct(ggui.Pt(r.Origin.X, top+out), ggui.Sz(w, p.pageH))
		if cover > 0 {
			clip.Inert().Layer(ggui.LayerOptions{Fade: cover, Bounds: body}, func(l *ggui.Canvas) { l.Paint(p.page, below) })
		} else {
			clip.Paint(p.page, below)
		}
	}
	if out > 0 && p.fieldH > 0 {
		// The field is uncovered from its foot up, fading in as it comes.
		at := ggui.Rct(ggui.Pt(r.Origin.X, top+min(out-p.fieldH, 0)), ggui.Sz(w, p.fieldH))
		into := clip
		if !open {
			into = clip.Inert()
		}
		if fade := 1 - min(out/p.fieldH, 1); fade > 0 {
			into.Layer(ggui.LayerOptions{Fade: fade, Bounds: body}, func(l *ggui.Canvas) { l.Paint(p.field, at) })
		} else {
			into.Paint(p.field, at)
		}
	}
	if cover > 0 {
		at := ggui.Rct(ggui.Pt(r.Origin.X, top+p.fieldH), ggui.Sz(w, max(body.Size.H-p.fieldH, 0)))
		into := clip
		if !p.covers(open) {
			into = clip.Inert()
		}
		if cover < 1 {
			into.Layer(ggui.LayerOptions{Fade: 1 - cover, Bounds: body}, func(l *ggui.Canvas) { l.Paint(p.results, at) })
		} else {
			into.Paint(p.results, at)
		}
	}
	dst.Paint(p.header, ggui.Rct(r.Origin, ggui.Sz(w, p.headerH)))
	if open {
		dst.OnEscape(p.search.hide)
	}
}

// covers reports whether the results are to be over the page.
func (p *searchPull) covers(open bool) bool { return open && signal.Peek(p.search.typed) }

// offset is how far the field is out at now, and how much the results cover
// the page.
func (p *searchPull) offset(now time.Time, open bool) (out, cover float64) {
	settle := p.env.Motion(pullSettle)
	p.cover.MoveTo(pick(p.covers(open), 1.0, 0), now, settle)
	cover = p.cover.Value(now)
	if p.active {
		return p.drag, cover
	}
	p.place.MoveTo(pick(open, p.fieldH, 0), now, settle)
	out = p.place.Value(now)
	if out == 0 && cover == 0 && !open && signal.Peek(p.near) {
		p.search.m.post(func() {
			if !p.active && !signal.Peek(p.search.open) {
				signal.Set(p.near, false)
			}
		})
	}
	return out, cover
}

// HandlePointerWithin sees every scroll headed into the sidebar, and keeps
// those of a pull.
func (p *searchPull) HandlePointerWithin(ev ggui.PointerEvent) bool {
	if ev.Kind != ggui.PointerScroll || !ev.ScrollPixels {
		return false
	}
	return p.follow(ev.Pos, ev.Scroll, ev.ScrollPhase)
}

func (p *searchPull) HandlePointer(ggui.PointerEvent) bool { return false }

// follow tells a pull from the other scrolls, as pageSwipe.follow does a
// swipe across: a scroll both ways comes as two, the way across first, and
// a frame's scrolls come as one, in the phase of the last.
func (p *searchPull) follow(pos, d ggui.Point, phase ggui.ScrollPhase) bool {
	if phase == ggui.ScrollPhaseMomentum || phase == ggui.ScrollPhaseMomentumEnded {
		return p.coast
	}
	if phase == ggui.ScrollPhaseNone {
		return false // no gesture: a wheel, or a window system that tells of none
	}
	moved := d != (ggui.Point{})
	if phase == ggui.ScrollPhaseBegan && p.phase != ggui.ScrollPhaseBegan ||
		phase == ggui.ScrollPhaseEnded && moved && !fingersMove(p.phase) && !p.paired {
		p.intent, p.down, p.coast = swipeIntent{}, 0, false
		p.allowed = p.from(pos)
	}
	p.phase, p.paired = phase, d.X != 0 && d.Y == 0
	if !p.active {
		p.intent.add(d)
		p.down += d.Y
		// The way along of this scroll, if any, is yet to come.
		if d.X == 0 {
			p.intent.judge()
		}
		open := signal.Peek(p.search.open)
		if !p.allowed || !p.intent.along || p.down < 0 != open {
			return false
		}
		p.active, p.coast = true, true
		if c := p.menuScroll(); c != nil && c.Offset() > 0 && c.Offset() < swipeSlop {
			c.JumpTo(0)
		}
		signal.Set(p.near, true)
		p.drag = p.place.Value(ggui.FrameTime())
		d.Y = p.down - math.Copysign(min(math.Abs(p.down), swipeSlop)-1, p.down)
	}
	p.pull(d.Y)
	if phase == ggui.ScrollPhaseEnded {
		p.release()
	}
	if p.window != nil {
		p.window.RepaintRect(p.at)
	}
	return true
}

// from reports whether a pull may begin at pos: over the header and the
// pages at their top, or once the field is out, over it and the visible
// pages under it at any scroll offset.
func (p *searchPull) from(pos ggui.Point) bool {
	open := signal.Peek(p.search.open)
	if open && pos.Y < p.at.Origin.Y+p.headerH+p.fieldH {
		return true
	}
	if p.covers(open) || pos.Y >= p.menu.Origin.Y+p.menu.Size.H {
		return false
	}
	return open || menuAtTop(p.menuScroll())
}

// pull moves the field by y, less and less of it past its place.
func (p *searchPull) pull(y float64) {
	h := p.reach()
	raw := p.drag
	if raw > h {
		raw = h + (raw-h)/pullEdge
	}
	raw = max(raw+y, 0)
	if raw > h {
		raw = h + (raw-h)*pullEdge
	}
	p.drag = raw
}

// reach is the field's height, or near it before it was ever laid out.
func (p *searchPull) reach() float64 {
	if p.fieldH > 0 {
		return p.fieldH
	}
	return 46
}

// release opens the search or puts it away, by how far it is out.
func (p *searchPull) release() {
	p.active = false
	p.place.MoveTo(p.drag, ggui.FrameTime(), 0)
	if p.drag >= p.reach()*pullCommit {
		p.search.show()
	} else {
		p.search.hide()
	}
}

// notedRect paints child, noting where.
func notedRect(child ggui.Widget, at *ggui.Rect) ggui.Widget {
	return surface.Widget(&markedRow{child: child, note: func(r ggui.Rect) { *at = r }})
}

// menuAtTop reports whether a scroll is at its top (within pre-slop drift),
// one gone included.
func menuAtTop(c *widget.ScrollController) bool { return c == nil || c.Offset() < swipeSlop }
