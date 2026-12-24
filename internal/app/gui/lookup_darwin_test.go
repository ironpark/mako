//go:build darwin && !ios

package gui

import (
	"math"
	"runtime"
	"testing"

	"github.com/ebitengine/purego/objc"
)

// The word AppKit draws over the one painted is as wide as asked, at small
// and large text alike, and the view it is asked of can show it.
func TestTheLookedUpWordIsAsWideAsThePaintedOne(t *testing.T) {
	runtime.LockOSThread() // a pool is its thread's
	defer runtime.UnlockOSThread()
	pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(objc.RegisterName("new"))
	defer pool.Send(objc.RegisterName("drain"))
	for _, word := range []string{"ephemeral", "naïve", "단어", "كلمة"} {
		for _, want := range []float64{20, 62, 300} {
			if _, got := styledWord(word, fittingSize(word, want)); math.Abs(got-want) > 0.5 {
				t.Errorf("%q asked to be %v wide is %v", word, want, got)
			}
		}
	}
	view := objc.GetClass("NSView")
	if !objc.Send[bool](objc.ID(view), objc.RegisterName("instancesRespondToSelector:"), objc.RegisterName("showDefinitionForAttributedString:atPoint:")) {
		t.Error("a view cannot show a definition")
	}
}
