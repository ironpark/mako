//go:build darwin && !ios

package gui

import (
	"bytes"
	"image"
	"runtime"
	"testing"
	"unsafe"

	"github.com/ebitengine/purego/objc"
)

// A pasteboard of the test's own takes the PNG as it is.
func TestAPasteboardTakesAnImage(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(objc.RegisterName("new"))
	defer pool.Send(objc.RegisterName("drain"))
	board := objc.ID(objc.GetClass("NSPasteboard")).Send(objc.RegisterName("pasteboardWithUniqueName"))
	defer board.Send(objc.RegisterName("releaseGlobally"))
	want, err := encodePNG(image.NewRGBA(image.Rect(0, 0, 30, 20)))
	if err != nil {
		t.Fatal(err)
	}
	if err := writePasteboardImage(board, want); err != nil {
		t.Fatal(err)
	}
	got := board.Send(objc.RegisterName("dataForType:"), nsString("public.png"))
	if got == 0 {
		t.Fatal("no PNG on it")
	}
	n := objc.Send[uint](got, objc.RegisterName("length"))
	if !bytes.Equal(unsafe.Slice((*byte)(objc.Send[unsafe.Pointer](got, objc.RegisterName("bytes"))), n), want) {
		t.Fatal("another image is on it")
	}
}
