package gui

import (
	"os"
	"path/filepath"
	"sync"

	"github.com/ggstaxx/ggtex/ratex"
	"github.com/ggstaxx/ggtex/texview"
	"github.com/ironpark/ggui"
)

// Mathematics a page writes in TeX is laid out as a browser would have it
// (ggtex), off the window's goroutine, and drawn in the page's own text.
// A formula is laid out once for the window, whatever size and colour it
// is drawn in, and kept: a page drawn again finds its formulas as they
// were.

// formulaCacheCount is how many formulas are kept, those used longest ago
// let go of first.
const formulaCacheCount = 1024

// typesetter is what lays formulas out, one for the process. What it
// compiles the first time on a machine is kept for the next start.
var typesetter = sync.OnceValue(func() *ratex.Engine {
	var o ratex.Options
	if dir, err := os.UserCacheDir(); err == nil {
		o.CacheDir = filepath.Join(dir, "mako", "ratex")
	}
	return ratex.New(o)
})

// Math is the formula src lays out; nil for a host of no window, or of
// one that takes nothing back yet, which shows the formula as written.
func (h pageHost) Math(src string, display bool) *ggui.StateValue[texview.Result] {
	m := h.m
	if m == nil || m.post == nil {
		return nil
	}
	if m.formulas == nil {
		m.formulas = texview.NewCache(typesetter(), func(fn func(ggui.UI)) bool {
			// The window as it is when the formula is laid out, which may
			// by then take nothing back.
			post := m.post
			if post == nil {
				return false
			}
			post(func() { ggui.RunAction(fn) })
			return true
		}, formulaCacheCount)
	}
	return m.formulas.Get(src, display)
}
