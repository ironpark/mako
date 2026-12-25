//go:build darwin && !ios

package gui

import (
	"math"
	"runtime"
	"structs"
	"unsafe"

	"github.com/ebitengine/purego/objc"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/ggwd"

	"github.com/ironpark/mako/internal/app/gui/surface"
)

// These match AppKit's structures in the C ABI.
type nsPoint struct {
	_    structs.HostLayout
	X, Y float64
}

type nsSize struct {
	_    structs.HostLayout
	W, H float64
}

type nsRect struct {
	_      structs.HostLayout
	Origin nsPoint
	Size   nsSize
}

// lookUpWords lets the words in area be looked up with a force click.
func lookUpWords(m *model, area *widget.SelectionAreaWidget) ggui.Widget {
	return surface.Widget(newLookUpArea(m, area))
}

// lookUpDraft lets the words typed in input, which child shows, be looked
// up with a force click.
func lookUpDraft(m *model, input *widget.TextInputWidget, child ggui.Widget) ggui.Widget {
	return surface.Widget(newLookUpField(m, input, child))
}

// watchLookUps reports force clicks to m, for as long as the app runs. ggui
// has no event for one, so AppKit's own are watched, on its thread. One
// monitor serves every window: which text a press is on, if any, is ggui's
// to say.
func watchLookUps(m *model) func() {
	const (
		leftMouseDown = 1
		pressure      = 34
		mask          = uint64(1)<<leftMouseDown | uint64(1)<<pressure
	)
	var token objc.ID
	ggwd.RunOnMainThread(func() {
		// The press being held: which it is, its window, where it began in
		// that, and how deep it is.
		var down uint64
		var window objc.ID
		var start nsPoint
		var stage int
		handler := objc.NewBlock(func(_ objc.Block, event objc.ID) objc.ID {
			at := objc.Send[nsPoint](event, objc.RegisterName("locationInWindow"))
			if objc.Send[uint](event, objc.RegisterName("type")) == leftMouseDown {
				down, window, start, stage = m.lookUps.downs.Add(1), event.Send(objc.RegisterName("window")), at, 0
				return event
			}
			last := stage
			stage = objc.Send[int](event, objc.RegisterName("stage"))
			if last >= 2 || stage < 2 || window == 0 || event.Send(objc.RegisterName("window")) != window ||
				math.Hypot(at.X-start.X, at.Y-start.Y) > lookUpSlop || !forceClickLooksUp() {
				return event
			}
			bounds := objc.Send[nsRect](window.Send(objc.RegisterName("contentView")), objc.RegisterName("bounds"))
			if bounds.Size.W <= 0 || bounds.Size.H <= 0 {
				return event
			}
			on := window
			f := forceClick{
				down: down,
				at:   ggui.Pt(start.X/bounds.Size.W, 1-start.Y/bounds.Size.H),
				show: func(word string, box ggui.Rect, size ggui.Size) {
					ggwd.RunOnMainThread(func() { showDefinition(on, word, box, size) })
				},
			}
			m.post(func() { m.lookUps.force(f) })
			return event
		})
		defer handler.Release()
		token = objc.ID(objc.GetClass("NSEvent")).Send(objc.RegisterName("addLocalMonitorForEventsMatchingMask:handler:"), mask, handler)
	})
	return func() {
		if token != 0 {
			ggwd.RunOnMainThread(func() { objc.ID(objc.GetClass("NSEvent")).Send(objc.RegisterName("removeMonitor:"), token) })
		}
	}
}

// forceClickLooksUp is the system's Trackpad setting for it, which is on
// until it is first changed.
func forceClickLooksUp() bool {
	defaults, key := objc.ID(objc.GetClass("NSUserDefaults")).Send(objc.RegisterName("standardUserDefaults")), nsString("com.apple.trackpad.forceClick")
	return defaults.Send(objc.RegisterName("objectForKey:"), key) == 0 || objc.Send[bool](defaults, objc.RegisterName("boolForKey:"), key)
}

// showDefinition shows the system's look up of word over box, where it is
// painted in a window of size, on AppKit's thread. It shows nothing once
// another window is in front.
func showDefinition(window objc.ID, word string, box ggui.Rect, size ggui.Size) {
	app := objc.ID(objc.GetClass("NSApplication")).Send(objc.RegisterName("sharedApplication"))
	if window == 0 || app.Send(objc.RegisterName("keyWindow")) != window || size.W <= 0 {
		return
	}
	view := window.Send(objc.RegisterName("contentView"))
	bounds := objc.Send[nsRect](view, objc.RegisterName("bounds"))
	scale := bounds.Size.W / size.W

	// AppKit draws the word again over the one painted. The system's font at
	// the size that makes it as wide covers it at any text size or UI scale.
	pt := fittingSize(word, box.Size.W*scale)
	if pt <= 0 {
		return
	}
	styled, _ := styledWord(word, pt)
	font := systemFont(pt)
	ascent := objc.Send[float64](font, objc.RegisterName("ascender"))
	descent := objc.Send[float64](font, objc.RegisterName("descender")) // below the baseline, so negative
	baseline := box.Center().Y*scale + (ascent+descent)/2
	view.Send(objc.RegisterName("showDefinitionForAttributedString:atPoint:"), styled,
		nsPoint{X: box.Origin.X * scale, Y: bounds.Size.H - baseline})
}

// fittingSize is the size at which word in the system's font is width wide,
// 0 when there is none. The font spaces small text wider, so a size scaled
// from another is only near it.
func fittingSize(word string, width float64) float64 {
	pt := 14.0
	for range 6 {
		_, got := styledWord(word, pt)
		if got <= 0 {
			return 0
		}
		pt *= width / got
	}
	return pt
}

func systemFont(pt float64) objc.ID {
	return objc.ID(objc.GetClass("NSFont")).Send(objc.RegisterName("systemFontOfSize:"), pt)
}

// styledWord is word in the system's font at pt, and how wide it is.
func styledWord(word string, pt float64) (styled objc.ID, width float64) {
	attrs := objc.ID(objc.GetClass("NSDictionary")).Send(objc.RegisterName("dictionaryWithObject:forKey:"), systemFont(pt), nsString("NSFont"))
	styled = objc.ID(objc.GetClass("NSAttributedString")).Send(objc.RegisterName("alloc")).
		Send(objc.RegisterName("initWithString:attributes:"), nsString(word), attrs).Send(objc.RegisterName("autorelease"))
	return styled, objc.Send[nsSize](styled, objc.RegisterName("size")).W
}

func nsString(s string) objc.ID {
	b := append([]byte(s), 0)
	id := objc.ID(objc.GetClass("NSString")).Send(objc.RegisterName("stringWithUTF8String:"), unsafe.Pointer(&b[0]))
	runtime.KeepAlive(b)
	return id
}
