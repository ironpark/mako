package gui

import (
	"math"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// Two fingers up over the sidebar's agents, at the end of their list, pull the
// archive up from the foot of the sidebar, the opposite of the search
// (searchpull.go). It is as tall as what is in it. Two fingers down over it, at
// its top, or over the agents above it, put it away, as Escape and its button do.

const (
	// archiveShare is how much of the sidebar's pages the archive covers at
	// most, archiveCommit how far the fingers pull it for it to open or go, no
	// more than half its height, and archiveHeight that height before it was
	// ever laid out.
	archiveShare  = 0.6
	archiveCommit = 60.0
	archiveHeight = 100.0
)

// archivePull lays the archive over the foot of the sidebar's page.
type archivePull struct {
	archive      *chatArchive
	page, sheet  ggui.Widget
	near         *ggui.StateValue[bool] // the archive shows, or is on its way
	agents       *ggui.Rect             // the agents, as last painted
	agentsScroll func() *widget.ScrollController
	window       *ggui.Window
	env          ggui.Env
	at           ggui.Rect
	sheetH       float64

	edgePull
}

func newArchivePull(archive *chatArchive, page ggui.Widget, agents *ggui.Rect, agentsScroll func() *widget.ScrollController) ggui.Widget {
	p := &archivePull{archive: archive, page: page, near: ggui.State(false), agents: agents, agentsScroll: agentsScroll, sheetH: archiveHeight}
	p.edgePull = edgePull{
		way: -1, opened: p.open, from: p.from, begin: func() { signal.Set(p.near, true) },
		reach: func() float64 { return p.sheetH },
		stays: func(drag float64) bool {
			commit := min(archiveCommit, p.sheetH/2)
			return drag >= pick(p.open(), p.sheetH-commit, commit)
		},
		show: archive.show, hide: archive.hide,
	}
	signal.Watch(archive.open, func(open bool) {
		if open {
			signal.Set(p.near, true)
		}
	})
	// The search takes the archive's place.
	signal.Watch(archive.m.chatSearch.open, func(open bool) {
		if open {
			archive.hide()
		}
	})
	shown := ggui.Combine(p.near, archive.open, func(near, open bool) bool { return near || open })
	p.sheet = ggui.If(shown, archive.view)
	return surface.Widget(p)
}

func (p *archivePull) open() bool { return signal.Peek(p.archive.open) }

func (p *archivePull) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	if h, ok := ggui.LookupHost(); ok {
		p.window, _ = h.(*ggui.Window)
	}
	p.env = env
	signal.Get(p.archive.open)
	w, h := c.MaxW, c.MaxH
	ggui.MeasureWidget(p.page, ggui.Tight(ggui.Sz(w, h)), env)
	sheet := ggui.MeasureWidget(p.sheet, ggui.Constraints{MinW: w, MaxW: w, MaxH: math.Round(h * archiveShare)}, env)
	if sheet.H > 0 { // it is there
		p.sheetH = math.Ceil(sheet.H)
	}
	return c.Constrain(ggui.Sz(w, h))
}

func (p *archivePull) Paint(dst *ggui.Canvas, r ggui.Rect) {
	p.at = r
	dst.HitWithin(r, p)
	dst.HitPointer(r, p)
	open := p.open()
	out := math.Round(p.offset(ggui.FrameTime(), open)*dst.Scale()) / dst.Scale()
	if out <= 0 {
		dst.Paint(p.page, r)
		return
	}
	// The archive has no ground of its own, so the page ends where it begins.
	w, left := r.Size.W, max(r.Size.H-out, 0)
	dst.Clip(ggui.Rct(r.Origin, ggui.Sz(w, left))).Paint(p.page, r)
	foot := ggui.Rct(ggui.Pt(r.Origin.X, r.Origin.Y+left), ggui.Sz(w, r.Size.H-left))
	into := dst.Clip(foot)
	if !open {
		into = into.Inert()
	}
	into.Paint(p.sheet, ggui.Rct(foot.Origin, ggui.Sz(w, p.sheetH)))
	if open {
		dst.OnEscape(p.archive.hide)
	}
}

// offset is how far the archive is out at now.
func (p *archivePull) offset(now time.Time, open bool) float64 {
	if p.active {
		return p.drag
	}
	p.place.MoveTo(pick(open, p.sheetH, 0), now, p.env.Motion(pullSettle))
	out := p.place.Value(now)
	if out == 0 && !open && signal.Peek(p.near) {
		p.archive.m.post(func() {
			if !p.active && !p.open() {
				signal.Set(p.near, false)
			}
		})
	}
	return out
}

// HandlePointerWithin sees every scroll headed into the sidebar's pages, and
// keeps those of a pull.
func (p *archivePull) HandlePointerWithin(ev ggui.PointerEvent) bool {
	if ev.Kind != ggui.PointerScroll || !ev.ScrollPixels || !p.follow(ev.Pos, ev.Scroll, ev.ScrollPhase) {
		return false
	}
	if p.window != nil {
		p.window.RepaintRect(p.at)
	}
	return true
}

func (p *archivePull) HandlePointer(ggui.PointerEvent) bool { return false }

// from reports whether a pull may begin at pos: over the agents at the end of
// their list, or once it is out, over it or the agents above it at their top,
// and not while the search is.
func (p *archivePull) from(pos ggui.Point) bool {
	if p.open() {
		if pos.Y >= p.at.Origin.Y+p.at.Size.H-p.sheetH {
			return menuAtTop(&p.archive.scroll)
		}
		return p.agents.Contains(pos) && menuAtTop(p.agentsScroll())
	}
	if signal.Peek(p.archive.m.chatSearch.open) || !p.agents.Contains(pos) {
		return false
	}
	c := p.agentsScroll()
	return c == nil || c.MaxOffset()-c.Offset() < swipeSlop
}
