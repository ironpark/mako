package gui

import (
	"math"
	"slices"
	"sync/atomic"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/blockview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// A two-finger swipe moves between what a page shows one at a time: the
// options of a plugin, and the tabs of a panel. The page follows the
// fingers as the sidebar's list does between spaces. Unlike that list it
// may scroll sideways itself, and hold long lists: what is in it has a
// scroll first, and only one plainly across is a swipe. A swipe that finds
// no option that way is left to the panel around.

// swipeSlop is how far the fingers go before a scroll is told to be along
// or across.
const swipeSlop = 4

// swipeIntent tells a swipe across from a scroll along, by how far the
// fingers have gone each way since they came down.
type swipeIntent struct {
	x, y   float64 // x with its sign, y without
	along  bool
	across bool
}

func (i *swipeIntent) add(d ggui.Point) {
	i.x += d.X
	i.y += math.Abs(d.Y)
}

func (i *swipeIntent) judge() {
	if i.along || i.across {
		return
	}
	switch x := math.Abs(i.x); {
	case x >= swipeSlop && x > 2*i.y:
		i.across = true
	case i.y >= swipeSlop:
		i.along = true
	}
}

// pageSwipe is a two-finger swipe across a page to the one beside it.
type pageSwipe struct {
	*spaceSwipe
	intent swipeIntent
	phase  ggui.ScrollPhase // of the latest scroll
	window *ggui.Window     // the page's, once laid out in one
	// side is the way of the page beside the one shown that shows too as
	// they move.
	side *ggui.StateValue[int]
	// alone says that no panel around is swiped, as around the sidebar:
	// it takes a wheel's scrolls across too, and gives a little where there
	// is no page.
	alone bool
	// page is where the page last was, for watchPageSwipe, which is told of
	// scrolls on another thread. winFocused mirrors the hosting OS window's
	// focused state for lock-free cross-thread window matching.
	page       atomic.Pointer[pageArea]
	winFocused atomic.Bool
}

// pageArea is the visible rect of a page in a window of size and title.
type pageArea struct {
	rect  ggui.Rect
	size  ggui.Size
	title string
}

// newPageSwipe is a swipe between pages: can says whether there is one
// that way, and move shows it.
func newPageSwipe(m *model, can func(by int) bool, move func(by int)) *pageSwipe {
	s := &pageSwipe{side: ggui.State(1)}
	s.spaceSwipe = &spaceSwipe{can: can, post: m.post, moving: ggui.State(false), move: func(by int) {
		signal.Set(s.side, -by) // the page left goes out the other side
		move(by)
	}}
	return s
}

// area takes the swipe on child.
func (s *pageSwipe) area(child ggui.Widget) ggui.Widget {
	return surface.Widget(&pageSwipeArea{pageSwipe: s, child: child})
}

// areaOverWeb is area, for a child that may hold a web view in the main window.
func (s *pageSwipe) areaOverWeb(m *model, child ggui.Widget) ggui.Widget {
	return s.areaOverWebIn(m, m.window, nil, child)
}

// areaOverWebIn is area, for a child that may hold a web view in win.
// When visible is non-nil and flips false (e.g. enclosing drawer closes or
// an aside covers the panel), the stored pageArea is cleared immediately so
// hidden stacks never intercept swipes.
func (s *pageSwipe) areaOverWebIn(m *model, win *ggui.Window, visible ggui.Readable[bool], child ggui.Widget) ggui.Widget {
	return ggui.Component(func(build ggui.Build) ggui.Widget {
		if win != nil {
			if focused := win.Focused(); focused != nil {
				build.Effect(func(read ggui.Read) ggui.Cleanup {
					s.winFocused.Store(read.Get(focused))
					return nil
				})
			}
			if visible != nil {
				build.Effect(func(read ggui.Read) ggui.Cleanup {
					if !read.Get(visible) {
						s.page.Store(nil)
					}
					return nil
				})
			}
			stop := watchPageSwipe(m, s)
			build.OnCleanup(func() {
				s.page.Store(nil)
				stop()
			})
		}
		return surface.Widget(&pageSwipeArea{pageSwipe: s, child: child, web: win})
	})
}

// pageSwipeArea is where a pageSwipe is taken.
type pageSwipeArea struct {
	*pageSwipe
	child ggui.Widget
	web   *ggui.Window // the window, set to have the swipes over a web view too
}

func (a *pageSwipeArea) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	if h, ok := ggui.LookupHost(); ok {
		a.window, _ = h.(*ggui.Window)
	}
	return ggui.MeasureWidget(a.child, c, env)
}

// Paint registers the area under what is in it, so that it is left the
// scrolls that nothing there takes.
func (a *pageSwipeArea) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if a.web != nil {
		if vis := dst.Visible(r); !vis.Empty() {
			a.page.Store(&pageArea{rect: vis, size: a.web.Size(), title: a.web.Title()})
		} else {
			a.page.Store(nil)
		}
	}
	dst.HitWithin(r, a)
	dst.HitPointer(r, a)
	dst.Paint(a.child, r)
}

// swipePages draws the one of pages that shown says, and while s moves it
// the one coming in or going out beside it. Each is in one place
// throughout, so a page swiped in is not built again as it lands.
func swipePages(s *pageSwipe, shown ggui.Readable[int], pages []ggui.Widget) ggui.Widget {
	slots := make([]ggui.Widget, len(pages))
	for i, page := range pages {
		there := ggui.Derived(func(read ggui.Read) bool {
			at := read.Get(shown)
			return i == at || read.Get(s.moving) && i == at+read.Get(s.side)
		})
		slots[i] = ggui.Remount(there, func(_ ggui.Build, there bool) ggui.Widget {
			if there {
				return page
			}
			return widget.EmptyBox()
		})
	}
	slide := &swipeSlide{s: s.spaceSwipe}
	return surface.Widget(&swipeStrip{slide: slide, drawn: surface.Widget(slide), shown: shown, slots: slots})
}

type swipeStrip struct {
	slide *swipeSlide
	drawn ggui.Widget // slide
	shown ggui.Readable[int]
	slots []ggui.Widget
}

func (l *swipeStrip) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	size := c.Max()
	for _, w := range l.slots {
		ggui.MeasureWidget(w, ggui.Tight(size), env)
	}
	return size
}

func (l *swipeStrip) Paint(dst *ggui.Canvas, r ggui.Rect) {
	at := signal.Get(l.shown)
	page := func(i int) ggui.Widget {
		if i < 0 || i >= len(l.slots) {
			return widget.EmptyBox()
		}
		return l.slots[i]
	}
	l.slide.prev, l.slide.cur, l.slide.next = page(at-1), page(at), page(at+1)
	dst.Paint(l.drawn, r)
}

// optionsAnswer is how long a plugin has to draw the option swiped to
// before what it last drew is shown again.
const optionsAnswer = 600 * time.Millisecond

// optionSwipe is the swipe between the options of a plugin's block, as the
// All, Unread and Archived of a mailbox. A plugin draws one at a time, so what
// it drew of the old one goes out as the name of the new one comes in, and
// the new one takes its name's place at rest.
type optionSwipe struct {
	*pageSwipe
	options func() ([]blockview.Option, int)
	// hold keeps what the plugin draws under the options as it is now, or
	// lets it follow the plugin again.
	hold func(bool)

	want   string // the option swiped to, while the old one is held
	asked  time.Time
	landed bool // the swipe to want is at rest
	heldAt int  // where the one held is, counted from the one shown
	turns  *ggui.StateValue[int]
}

func newOptionSwipe(m *model, options func() ([]blockview.Option, int), hold func(bool)) *optionSwipe {
	s := &optionSwipe{options: options, hold: hold, turns: ggui.State(0)}
	s.pageSwipe = newPageSwipe(m, func(by int) bool { o, ok := s.beside(by); return ok && !o.Disabled }, func(by int) {
		o, ok := s.beside(by)
		if !ok {
			return
		}
		if s.want == "" {
			s.heldAt = 0
			s.hold(true)
		}
		s.heldAt -= by
		s.want, s.asked, s.landed = o.ID, time.Now(), false
		signal.Update(s.turns, func(n int) int { return n + 1 })
		o.Pick()
		time.AfterFunc(optionsAnswer, func() { m.post(s.show) })
	})
	s.rest = func() { s.landed = true; s.show() }
	return s
}

// beside is the option by from the one shown, or from the one swiped to.
func (s *optionSwipe) beside(by int) (blockview.Option, bool) {
	opts, at := s.options()
	if at < 0 {
		return blockview.Option{}, false
	}
	if i := slices.IndexFunc(opts, func(o blockview.Option) bool { return o.ID == s.want }); i >= 0 {
		at = i
	}
	if at += by; at < 0 || at >= len(opts) {
		return blockview.Option{}, false
	}
	return opts[at], true
}

// show has the option swiped to take its name's place, once it is at rest
// and the plugin has drawn it, or taken too long to.
func (s *optionSwipe) show() {
	if s.want == "" || !s.landed || s.active {
		return
	}
	if opts, at := s.options(); at >= 0 && opts[at].ID != s.want && time.Since(s.asked) < optionsAnswer {
		return
	}
	s.want = ""
	s.hold(false)
	signal.Update(s.turns, func(n int) int { return n + 1 })
}

// body is what the plugin draws under its options, moved by the swipe.
func (s *optionSwipe) body(child ggui.Widget) ggui.Widget {
	slide := &swipeSlide{s: s.spaceSwipe}
	return s.area(surface.Widget(&optionSlide{s: s, child: child, names: [3]ggui.Widget{s.name(-1), s.name(0), s.name(1)}, slide: slide, drawn: surface.Widget(slide)}))
}

// name stands for the option by from the one shown while a swipe moves.
func (s *optionSwipe) name(by int) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		signal.Get(s.turns)
		o, ok := s.beside(by)
		if !signal.Get(s.moving) && s.want == "" || !ok {
			return widget.EmptyBox()
		}
		return widget.Center(widget.Text(o.Label).Size(15).Weight(ggui.WeightMedium).Color(skin.Muted).NoWrap())
	})
}

type optionSlide struct {
	s     *optionSwipe
	child ggui.Widget
	names [3]ggui.Widget // of the options before, at and after the one shown
	slide *swipeSlide
	drawn ggui.Widget // slide
}

func (l *optionSlide) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	size := ggui.MeasureWidget(l.child, c, env)
	for _, w := range l.names {
		ggui.MeasureWidget(w, ggui.Tight(size), env)
	}
	return size
}

func (l *optionSlide) Paint(dst *ggui.Canvas, r ggui.Rect) {
	at := 0
	if l.s.want != "" {
		at = l.s.heldAt
	}
	page := func(by int) ggui.Widget {
		if by == at {
			return l.child
		}
		return l.names[by+1]
	}
	l.slide.prev, l.slide.cur, l.slide.next = page(-1), page(0), page(1)
	dst.Paint(l.drawn, r)
}

// HandlePointerWithin sees every scroll headed into the page: it notes
// which way one goes, and once it is a swipe keeps the rest of it.
func (s *pageSwipe) HandlePointerWithin(ev ggui.PointerEvent) bool {
	if ev.Kind != ggui.PointerScroll || !ev.ScrollPixels {
		return false
	}
	return s.follow(ev.Scroll, ev.ScrollPhase, ev.Mods.Shift)
}

// HandlePointer takes the scroll across that nothing in the page did. One
// with Shift held is no swipe: macOS turns a wheel's notches down into
// notches across then.
func (s *pageSwipe) HandlePointer(ev ggui.PointerEvent) bool {
	switch {
	case ev.Kind != ggui.PointerScroll || ev.Scroll.X == 0 || ev.Mods.Shift:
		return false
	case !ev.ScrollPixels || ev.ScrollPhase == ggui.ScrollPhaseNone:
		return s.alone && s.drive(ev.Scroll.X, ev.ScrollPhase, ev.ScrollPixels)
	case ev.ScrollPhase == ggui.ScrollPhaseEnded:
		return s.lifted()
	case !s.intent.across || !fingersMove(ev.ScrollPhase) || !s.alone && !s.can(pick(s.intent.x < 0, 1, -1)):
		return false
	}
	s.begin()
	return true
}

// lifted takes a scroll across that came in one frame with the lift, as a
// swipe or its start does after a slow one. The way along is yet to come,
// so what it was is told once the frame's scrolls are in.
func (s *pageSwipe) lifted() bool {
	if s.intent.along || !s.alone && !s.can(pick(s.intent.x < 0, 1, -1)) {
		return false
	}
	s.post(func() {
		if s.intent.judge(); s.intent.across && !s.active {
			s.begin()
			s.drive(0, ggui.ScrollPhaseEnded, true)
		}
	})
	return true
}

func fingersMove(p ggui.ScrollPhase) bool {
	return p == ggui.ScrollPhaseBegan || p == ggui.ScrollPhaseChanged
}

// follow takes the scrolls of a swipe under way until the fingers lift,
// and reports whether one is.
func (s *pageSwipe) follow(d ggui.Point, phase ggui.ScrollPhase, shift bool) bool {
	// A scroll both ways comes as two, each saying the fingers came down.
	// All of one in a frame says only that they lifted, the way across first.
	if phase == ggui.ScrollPhaseBegan && s.phase != ggui.ScrollPhaseBegan ||
		phase == ggui.ScrollPhaseEnded && d.X != 0 && !fingersMove(s.phase) {
		s.intent = swipeIntent{}
	}
	s.phase = phase
	if s.active {
		if shift {
			if phase == ggui.ScrollPhaseEnded {
				s.drive(0, phase, true)
				return true
			}
			return false
		}
		s.drive(d.X, phase, true)
		return true
	}
	if shift {
		return false
	}
	if fingersMove(phase) || phase == ggui.ScrollPhaseEnded {
		// The way across comes first of the two, so what came before it is
		// whole, and what it adds is not until the way along has.
		if d.X != 0 {
			s.intent.judge()
		}
		s.intent.add(d)
		if d.X == 0 {
			s.intent.judge()
		}
	}
	return false
}

// begin starts the swipe, but for the way the fingers went to be told from
// a scroll along, which the page would jump by.
func (s *pageSwipe) begin() {
	s.vertical = false
	s.drive(s.intent.x-math.Copysign(min(math.Abs(s.intent.x), swipeSlop)-1, s.intent.x), ggui.ScrollPhaseChanged, true)
}

// drive moves the page by x, and has it painted: a scroll over the options
// above it has only those painted again.
func (s *pageSwipe) drive(x float64, phase ggui.ScrollPhase, pixels bool) bool {
	took := s.scroll(ggui.Pt(x, 0), phase, pixels)
	if s.active {
		signal.Set(s.side, pick(s.drag < 0, 1, -1))
	}
	if s.window != nil {
		s.window.RepaintRect(s.spaceSwipe.at)
	}
	return took
}

// overWeb is a scroll that watchPageSwipe took from a web view, which has
// its scrolls from the system: one of a swipe, x from its start or since
// the last.
func (s *pageSwipe) overWeb(x float64, phase ggui.ScrollPhase) {
	if phase == ggui.ScrollPhaseBegan {
		s.intent = swipeIntent{x: x, across: true}
		s.begin()
	} else if s.active {
		s.drive(x, phase, true)
	}
}
