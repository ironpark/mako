package gui

import (
	"container/list"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/texmath"
)

// Mathematics a page writes in TeX is laid out as a browser would have it
// (texmath), off the window's goroutine, and drawn in the page's own text.
// A formula is laid out once for the window, whatever size and colour it
// is drawn in, and kept: a page drawn again finds its formulas as they
// were.

// formulaCacheCount is how many formulas are kept, those used longest ago
// let go of first.
const formulaCacheCount = 1024

// formulaCache is the formulas laid out, by their TeX. Its zero value is
// empty.
type formulaCache struct {
	kept *list.List // of *cachedFormula, the last used first
	keys map[formulaKey]*list.Element
}

type formulaKey struct {
	src     string
	display bool
}

type cachedFormula struct {
	key     formulaKey
	formula *ggui.StateValue[mdview.Formula]
}

// get is the formula under key, and whether it was kept: one that was not
// is kept from now, loading.
func (c *formulaCache) get(key formulaKey) (*ggui.StateValue[mdview.Formula], bool) {
	if c.keys == nil {
		c.kept, c.keys = list.New(), map[formulaKey]*list.Element{}
	}
	if el, ok := c.keys[key]; ok {
		c.kept.MoveToFront(el)
		return el.Value.(*cachedFormula).formula, true
	}
	f := &cachedFormula{key: key, formula: ggui.State(mdview.Formula{Loading: true})}
	c.keys[key] = c.kept.PushFront(f)
	for c.kept.Len() > formulaCacheCount {
		last := c.kept.Back()
		c.kept.Remove(last)
		delete(c.keys, last.Value.(*cachedFormula).key)
	}
	return f.formula, false
}

// Math is the formula src lays out.
func (h pageHost) Math(src string, display bool) *ggui.StateValue[mdview.Formula] {
	m := h.m
	f, kept := m.formulas.get(formulaKey{src, display})
	if !kept {
		go func() {
			l, err := texmath.Layout(src, display)
			m.post(func() {
				if err != nil {
					signal.Set(f, mdview.Formula{Err: err.Error()})
					return
				}
				signal.Set(f, mdview.Formula{List: l})
			})
		}()
	}
	return f
}
