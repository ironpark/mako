//go:build darwin && !ios

package gui

import (
	"github.com/ebitengine/purego/objc"
	"github.com/ironpark/ggwd"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

// ggui exposes scroll deltas but not AppKit's distinct magnify event.
// Scope the monitor to this dialog and its window, on AppKit's thread.
func watchImagePinch(m *model, v *imageCanvas) func() {
	var token objc.ID
	ggwd.RunOnMainThread(func() {
		app := objc.ID(objc.GetClass("NSApplication")).Send(objc.RegisterName("sharedApplication"))
		window := app.Send(objc.RegisterName("keyWindow"))
		if window == 0 {
			return
		}
		handler := objc.NewBlock(func(_ objc.Block, event objc.ID) objc.ID {
			if event.Send(objc.RegisterName("window")) != window {
				return event
			}
			delta := objc.Send[float64](event, objc.RegisterName("magnification"))
			m.post(func() {
				if signal.Peek(m.files.Viewer) != v {
					return
				}
				at := v.rect.Center()
				if v.Hovered {
					at = v.last
				}
				v.scale(1+delta, at)
			})
			return 0
		})
		defer handler.Release()
		const magnifyMask = uint64(1) << 30
		token = objc.ID(objc.GetClass("NSEvent")).Send(objc.RegisterName("addLocalMonitorForEventsMatchingMask:handler:"), magnifyMask, handler)
	})
	return func() {
		if token != 0 {
			ggwd.RunOnMainThread(func() { objc.ID(objc.GetClass("NSEvent")).Send(objc.RegisterName("removeMonitor:"), token) })
		}
	}
}
