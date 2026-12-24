//go:build darwin && !ios

package gui

import (
	"math"
	"runtime"
	"structs"
	"time"
	"unsafe"

	"github.com/ebitengine/purego/objc"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggwd"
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

// watchLookUp looks up the word pressed in a on a force click. ggui has no
// event for one, so AppKit's own are watched, on its thread, for as long as
// a is shown.
func watchLookUp(m *model, a *lookUpArea) func() {
	const (
		leftMouseUp = 2
		pressure    = 34
		mask        = uint64(1)<<leftMouseUp | uint64(1)<<pressure
		// How far the pointer may stray before a press is a drag, in points.
		slop = 4
		// The release reaches the link pressed after it is seen here.
		settle = 300 * time.Millisecond
	)
	var token objc.ID
	ggwd.RunOnMainThread(func() {
		var stage int
		var start nsPoint
		handler := objc.NewBlock(func(_ objc.Block, event objc.ID) objc.ID {
			if objc.Send[uint](event, objc.RegisterName("type")) == leftMouseUp {
				stage = 0
				time.AfterFunc(settle, func() { m.post(func() { m.lookedUp = false }) })
				m.post(func() { a.pressed = false })
				return event
			}
			last := stage
			stage = objc.Send[int](event, objc.RegisterName("stage"))
			at := objc.Send[nsPoint](event, objc.RegisterName("locationInWindow"))
			if last == 0 {
				start = at
			}
			if last >= 2 || stage < 2 || math.Hypot(at.X-start.X, at.Y-start.Y) > slop || !forceClickLooksUp() {
				return event
			}
			window := event.Send(objc.RegisterName("window"))
			m.post(func() {
				word, box, ok := a.pressedWord()
				if !ok {
					return
				}
				m.lookedUp = true
				size := a.size
				ggwd.RunOnMainThread(func() { showDefinition(window, word, box, size) })
			})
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

// forceClickLooksUp is the system's Trackpad setting for it.
func forceClickLooksUp() bool {
	defaults := objc.ID(objc.GetClass("NSUserDefaults")).Send(objc.RegisterName("standardUserDefaults"))
	return objc.Send[bool](defaults, objc.RegisterName("boolForKey:"), nsString("com.apple.trackpad.forceClick"))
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
