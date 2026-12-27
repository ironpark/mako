//go:build darwin && !ios

package gui

import (
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ebitengine/purego/objc"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggwd"
)

// webSwipe is the gesture over a web view, as AppKit tells of it.
type webSwipe struct {
	intent swipeIntent
	taken  bool // the page's, and not the web view's
}

// NSEventPhase
const (
	nsPhaseBegan     = 1 << 0
	nsPhaseChanged   = 1 << 2
	nsPhaseEnded     = 1 << 3
	nsPhaseCancelled = 1 << 4
)

// scroll takes the next scroll of the gesture, over is whether it is over
// the page's web view, and reports whether to keep it from the web view.
// It calls send with those of a swipe.
func (g *webSwipe) scroll(d ggui.Point, phase, momentum uint, over func() bool, send func(x float64, phase ggui.ScrollPhase)) bool {
	switch {
	case momentum != 0:
		return g.taken // what a swipe threw is no scroll of the web view's
	case phase&nsPhaseBegan != 0:
		*g = webSwipe{}
	case phase&(nsPhaseEnded|nsPhaseCancelled) != 0:
		if g.taken {
			send(0, ggui.ScrollPhaseEnded)
		}
		return g.taken
	case phase&nsPhaseChanged == 0:
		return false // a wheel, or fingers at rest
	}
	if g.taken {
		send(d.X, ggui.ScrollPhaseChanged)
		return true
	}
	g.intent.add(d)
	g.intent.judge()
	if !g.intent.across || !over() {
		return false
	}
	g.taken = true
	send(g.intent.x, ggui.ScrollPhaseBegan)
	return true
}

// Cached Objective-C selectors for the shared scroll-wheel monitor so scroll
// events never re-register selector names on the AppKit main thread.
var (
	swipeSelOnce sync.Once
	swipeSels    struct {
		nsEvent                   objc.Class
		nsApp                     objc.Class
		sharedApplication         objc.SEL
		keyWindow                 objc.SEL
		addLocalMonitor           objc.SEL
		hasPreciseScrollingDeltas objc.SEL
		scrollingDeltaX           objc.SEL
		scrollingDeltaY           objc.SEL
		phase                     objc.SEL
		momentumPhase             objc.SEL
		window                    objc.SEL
		title                     objc.SEL
		utf8String                objc.SEL
		contentView               objc.SEL
		bounds                    objc.SEL
		locationInWindow          objc.SEL
		superview                 objc.SEL
		hitTest                   objc.SEL
		isKindOfClass             objc.SEL
	}
	// Accessed only on the AppKit main thread; resolved lazily because
	// WebKit.framework may load after the first stack mounts.
	wkWebViewClass objc.Class
)

func initSwipeSelectors() {
	swipeSelOnce.Do(func() {
		swipeSels.nsEvent = objc.GetClass("NSEvent")
		swipeSels.nsApp = objc.GetClass("NSApplication")
		swipeSels.sharedApplication = objc.RegisterName("sharedApplication")
		swipeSels.keyWindow = objc.RegisterName("keyWindow")
		swipeSels.addLocalMonitor = objc.RegisterName("addLocalMonitorForEventsMatchingMask:handler:")
		swipeSels.hasPreciseScrollingDeltas = objc.RegisterName("hasPreciseScrollingDeltas")
		swipeSels.scrollingDeltaX = objc.RegisterName("scrollingDeltaX")
		swipeSels.scrollingDeltaY = objc.RegisterName("scrollingDeltaY")
		swipeSels.phase = objc.RegisterName("phase")
		swipeSels.momentumPhase = objc.RegisterName("momentumPhase")
		swipeSels.window = objc.RegisterName("window")
		swipeSels.title = objc.RegisterName("title")
		swipeSels.utf8String = objc.RegisterName("UTF8String")
		swipeSels.contentView = objc.RegisterName("contentView")
		swipeSels.bounds = objc.RegisterName("bounds")
		swipeSels.locationInWindow = objc.RegisterName("locationInWindow")
		swipeSels.superview = objc.RegisterName("superview")
		swipeSels.hitTest = objc.RegisterName("hitTest:")
		swipeSels.isKindOfClass = objc.RegisterName("isKindOfClass:")
	})
}

type pageSwipeEntry struct {
	m    *model
	s    *pageSwipe
	dead atomic.Bool
}

func (e *pageSwipeEntry) send(x float64, p ggui.ScrollPhase) {
	if e.m.post == nil || e.dead.Load() {
		return
	}
	e.m.post(func() {
		if !e.dead.Load() {
			e.s.overWeb(x, p)
		}
	})
}

// pageSwipeRegistry multiplexes a single process-wide AppKit scroll-wheel local
// monitor across every mounted multi-tab stack so mounting, moving, or
// splitting stacks never stalls on synchronous ggwd.RunOnMainThread roundtrips.
// At most one entry owns a given trackpad gesture.
type pageSwipeRegistry struct {
	count    atomic.Int32
	mu       sync.Mutex
	entries  []*pageSwipeEntry
	snapshot []*pageSwipeEntry // AppKit main thread only

	// Active trackpad gesture state (AppKit main thread only).
	intent swipeIntent
	owner  *pageSwipeEntry
	ended  bool
}

var (
	sharedPageSwipes     pageSwipeRegistry
	pageSwipeMonitorOnce sync.Once
)

func (r *pageSwipeRegistry) add(m *model, s *pageSwipe) *pageSwipeEntry {
	entry := &pageSwipeEntry{m: m, s: s}
	r.mu.Lock()
	r.entries = append(r.entries, entry)
	r.count.Store(int32(len(r.entries)))
	r.mu.Unlock()
	return entry
}

func (r *pageSwipeRegistry) remove(entry *pageSwipeEntry) {
	entry.dead.Store(true)
	r.mu.Lock()
	r.entries = slices.DeleteFunc(r.entries, func(e *pageSwipeEntry) bool { return e == entry })
	r.count.Store(int32(len(r.entries)))
	r.mu.Unlock()
}

func (r *pageSwipeRegistry) dispatch(d ggui.Point, phase, momentum uint, over func(*pageSwipeEntry, *pageArea) bool) bool {
	switch {
	case momentum != 0:
		return r.owner != nil // consume momentum thrown by a claimed swipe
	case phase&nsPhaseBegan != 0:
		r.intent = swipeIntent{}
		r.owner = nil
		r.ended = false
	case phase&(nsPhaseEnded|nsPhaseCancelled) != 0:
		if r.owner != nil {
			if !r.ended {
				r.owner.send(0, ggui.ScrollPhaseEnded)
				r.ended = true
			}
			if r.owner.dead.Load() {
				r.owner = nil
				return false
			}
			return true
		}
		return false
	case phase&nsPhaseChanged == 0:
		return false // a wheel, or fingers at rest
	}
	if r.owner != nil {
		if r.ended {
			return false
		}
		if r.owner.dead.Load() {
			r.owner = nil
			return false
		}
		r.owner.send(d.X, ggui.ScrollPhaseChanged)
		return true
	}
	if r.count.Load() == 0 {
		return false
	}
	r.intent.add(d)
	r.intent.judge()
	if !r.intent.across {
		return false
	}

	r.mu.Lock()
	if len(r.entries) == 0 {
		r.mu.Unlock()
		return false
	}
	r.snapshot = append(r.snapshot[:0], r.entries...)
	snap := r.snapshot
	r.mu.Unlock()

	var picked *pageSwipeEntry
	for _, entry := range snap {
		if entry.dead.Load() {
			continue
		}
		if over(entry, entry.s.page.Load()) {
			picked = entry
			break
		}
	}
	clear(snap)
	if picked == nil {
		return false
	}
	r.owner = picked
	picked.send(r.intent.x, ggui.ScrollPhaseBegan)
	return true
}

func installPageSwipeMonitor() {
	const scrollWheelMask = uint64(1) << 22
	initSwipeSelectors()
	ggwd.RunOnMainThread(func() {
		handler := objc.NewBlock(func(_ objc.Block, event objc.ID) objc.ID {
			if sharedPageSwipes.count.Load() == 0 && sharedPageSwipes.owner == nil {
				return event
			}
			if !objc.Send[bool](event, swipeSels.hasPreciseScrollingDeltas) {
				return event
			}
			d := ggui.Pt(
				objc.Send[float64](event, swipeSels.scrollingDeltaX),
				objc.Send[float64](event, swipeSels.scrollingDeltaY),
			)
			phase := objc.Send[uint](event, swipeSels.phase)
			momentum := objc.Send[uint](event, swipeSels.momentumPhase)
			var winInfo pageWinInfo
			var winResolved bool
			if sharedPageSwipes.dispatch(d, phase, momentum, func(e *pageSwipeEntry, page *pageArea) bool {
				if page == nil {
					return false
				}
				if !winResolved {
					winInfo = eventPageWinInfo(event)
					winResolved = true
				}
				return winInfo.overWeb && matchPageArea(page, e.s.winFocused.Load(), winInfo)
			}) {
				return 0
			}
			return event
		})
		defer handler.Release()
		objc.ID(swipeSels.nsEvent).Send(swipeSels.addLocalMonitor, scrollWheelMask, handler)
	})
}

// watchPageSwipe hands s the swipes over a web view in its page. The system
// gives a web view its scrolls past ggui, so AppKit's own are watched, on
// its thread, via a single shared local monitor.
func watchPageSwipe(m *model, s *pageSwipe) func() {
	entry := sharedPageSwipes.add(m, s)
	pageSwipeMonitorOnce.Do(installPageSwipeMonitor)
	return func() {
		sharedPageSwipes.remove(entry)
	}
}

type pageWinInfo struct {
	size    ggui.Size
	at      ggui.Point // top-left window coordinates
	title   string
	isKey   bool
	overWeb bool
}

func matchPageArea(page *pageArea, entryFocused bool, ev pageWinInfo) bool {
	if page == nil || page.rect.Empty() {
		return false
	}
	if entryFocused != ev.isKey {
		return false
	}
	if page.title != "" && ev.title != "" && page.title != ev.title {
		return false
	}
	if math.Abs(ev.size.W-page.size.W) > 1 || math.Abs(ev.size.H-page.size.H) > 1 {
		return false
	}
	return page.rect.Contains(ev.at)
}

// eventPageWinInfo resolves the AppKit window geometry, focus state, title, and
// WKWebView hit test once per recognized horizontal swipe gesture.
func eventPageWinInfo(event objc.ID) pageWinInfo {
	window := event.Send(swipeSels.window)
	if wkWebViewClass == 0 {
		wkWebViewClass = objc.GetClass("WKWebView")
	}
	if window == 0 || wkWebViewClass == 0 {
		return pageWinInfo{}
	}
	content := window.Send(swipeSels.contentView)
	if content == 0 {
		return pageWinInfo{}
	}
	size := objc.Send[nsRect](content, swipeSels.bounds).Size
	at := objc.Send[nsPoint](event, swipeSels.locationInWindow)
	superview := content.Send(swipeSels.superview)
	if superview == 0 {
		return pageWinInfo{}
	}
	overWeb := false
	view := superview.Send(swipeSels.hitTest, at)
	for ; view != 0; view = view.Send(swipeSels.superview) {
		if objc.Send[bool](view, swipeSels.isKindOfClass, wkWebViewClass) {
			overWeb = true
			break
		}
	}
	if !overWeb {
		return pageWinInfo{}
	}
	isKey := false
	if swipeSels.nsApp != 0 {
		app := objc.ID(swipeSels.nsApp).Send(swipeSels.sharedApplication)
		isKey = app != 0 && app.Send(swipeSels.keyWindow) == window
	}
	var title string
	if nsTitle := window.Send(swipeSels.title); nsTitle != 0 {
		title = objc.Send[string](nsTitle, swipeSels.utf8String)
	}
	return pageWinInfo{
		size:    ggui.Sz(size.W, size.H),
		at:      ggui.Pt(at.X, size.H-at.Y),
		title:   title,
		isKey:   isKey,
		overWeb: true,
	}
}
