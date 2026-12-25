//go:build darwin && !ios

package gui

import (
	"errors"
	"runtime"
	"unsafe"

	"github.com/ebitengine/purego/objc"
)

// nativeImageCopy is whether writeNativeImage can copy.
const nativeImageCopy = true

// writeNativeImage puts data, a PNG, on the general pasteboard.
func writeNativeImage(data []byte) error {
	return writePasteboardImage(objc.ID(objc.GetClass("NSPasteboard")).Send(objc.RegisterName("generalPasteboard")), data)
}

func writePasteboardImage(board objc.ID, data []byte) error {
	if len(data) == 0 {
		return errNotAnImage()
	}
	runtime.LockOSThread() // a pool is its thread's
	defer runtime.UnlockOSThread()
	pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(objc.RegisterName("new"))
	defer pool.Send(objc.RegisterName("drain"))
	held := objc.ID(objc.GetClass("NSData")).Send(objc.RegisterName("dataWithBytes:length:"), unsafe.Pointer(&data[0]), uint(len(data)))
	runtime.KeepAlive(data)
	board.Send(objc.RegisterName("clearContents"))
	if !objc.Send[bool](board, objc.RegisterName("setData:forType:"), held, nsString("public.png")) {
		return errors.New("the clipboard did not take it")
	}
	return nil
}
