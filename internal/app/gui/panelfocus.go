package gui

import (
	"context"
	"slices"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// panelFocusWait is how long a right panel just opened may take to show
// something to type in before the keyboard stays where it is.
const panelFocusWait = 5 * time.Second

// panelFocus is the right panel's wait for the keyboard, from the shortcut
// that opened it until a text box in it has it, or the user goes on with
// something else. UI goroutine only.
type panelFocus struct {
	from     ggui.KeyHandler // what had the keyboard as the panel opened
	pane     paneRef         // the pane it was in, if one, whose box may be built anew
	host     ggui.Host       // the main window
	until    time.Time
	page     *webTab         // the panel's page, being asked for a text box
	pageKeys ggui.KeyHandler // that page's
}

// toggleDetailsByKey opens the right panel with the keyboard in its first
// text box, or closes it, giving the keyboard back to the current pane.
func (m *model) toggleDetailsByKey() {
	signal.Toggle(m.chrome.DetailsOpen)
	m.layout.panelFocus = nil
	st := shortcutStateFor(m, "")
	focused := st.focusedHandler
	current := paneRef{Key: m.ws.layoutKey, GroupID: m.layout.peekFocusGroup()}
	if m.detailsShown() {
		f := &panelFocus{from: focused, host: st.host, until: time.Now().Add(panelFocusWait)}
		if m.layout.panesWithKeys[current] {
			f.pane = current
		}
		m.layout.panelFocus = f
		ggui.RepaintAll()
		return
	}
	if focused != nil && slices.Contains(m.layout.panelKeys, focused) {
		m.requestPaneKeyboardFocus("", current.Key, current.GroupID)
	}
}

func (m *model) detailsShown() bool {
	return signal.Untrack(func() bool { return m.chrome.panelVisible(true) })
}

// panelKeys paints the right panel, and gives its first text box the
// keyboard when the panel was opened for it.
type panelKeys struct {
	m     *model
	child ggui.Widget
	keys  []ggui.KeyHandler
}

func (w *panelKeys) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	return ggui.MeasureWidget(w.child, c, env)
}

func (w *panelKeys) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if dst == nil {
		return
	}
	if !dst.TakesInput() {
		// Painted in part, a frame registers no key handlers.
		dst.Paint(w.child, r)
		return
	}
	mark := dst.HitMark()
	dst.Paint(w.child, r)
	w.keys = dst.KeysSince(mark, w.keys[:0])
	w.m.layout.panelKeys = w.keys

	f := w.m.layout.panelFocus
	if f == nil || !w.m.panelFocusWaits(f) {
		return
	}
	for _, h := range w.keys {
		if isTextBox(h) {
			// Asked again until it has it: a frame painted twice drops the
			// first paint's request.
			if dst.HasFocus(h) {
				w.m.layout.panelFocus = nil
			} else {
				dst.RequestFocus(h)
				ggui.RepaintAll()
			}
			return
		}
	}
	page, keys := w.m.web.pageOf(w.keys)
	asked := f.page
	f.page, f.pageKeys = page, keys
	if page != nil && page != asked {
		go w.m.focusPage(f, page)
	}
}

// panelFocusWaits reports whether f still stands. It ends in time, as the
// panel closes, and when the user moves the keyboard elsewhere.
func (m *model) panelFocusWaits(f *panelFocus) bool {
	if m.layout.panelFocus != f {
		return false
	}
	now := shortcutStateFor(m, "").focusedHandler
	stayed := now == f.from || f.pageKeys != nil && now == f.pageKeys || m.layout.panesWithKeys[f.pane]
	if time.Now().After(f.until) || !stayed || !m.detailsShown() {
		m.layout.panelFocus = nil
		return false
	}
	return true
}

func isTextBox(h ggui.KeyHandler) bool {
	d, ok := h.(ggui.Describer)
	if !ok {
		return false
	}
	n := d.Describe()
	return n.Role == ggui.RoleTextField && !n.Disabled
}

// pageOf returns the first page among keys, the handlers painted in the
// right panel, and which of them is the page's.
func (wm *webManager) pageOf(keys []ggui.KeyHandler) (*webTab, ggui.KeyHandler) {
	if wm == nil {
		return nil, nil
	}
	for _, h := range keys {
		for _, tabs := range []map[string]*webTab{wm.panelTabs, wm.blockTabs} {
			for _, wt := range tabs {
				if wt.keys == h && wt.Ctrl != nil && !wt.Ctrl.Closed() {
					return wt, h
				}
			}
		}
	}
	return nil, nil
}

// pageKeys paints a page, noting on it which key handler is the page's.
type pageKeys struct {
	wt    *webTab
	child ggui.Widget
	keys  []ggui.KeyHandler
}

func (w *pageKeys) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	return ggui.MeasureWidget(w.child, c, env)
}

func (w *pageKeys) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if dst == nil {
		return
	}
	mark := dst.HitMark()
	dst.Paint(w.child, r)
	if w.keys = dst.KeysSince(mark, w.keys[:0]); len(w.keys) > 0 {
		w.wt.keys = w.keys[0]
	}
}

func watchPageKeys(wt *webTab, page ggui.Widget) ggui.Widget {
	return surface.Widget(&pageKeys{wt: wt, child: page})
}

// focusPageBoxJS focuses the page's first text box that shows, unless one has
// the page's focus, and reports whether one has it now. It leaves nothing
// running in the page, which could move the focus once the user has gone on.
// Boxes left out of the tab order are not for typing in right away.
const focusPageBoxJS = `(() => {
	const text = 'textarea, input:not([type]), input:is([type=text], [type=search], [type=url], [type=email], [type=tel], [type=number], [type=password]), [contenteditable=""], [contenteditable=true], [contenteditable=plaintext-only]';
	if (document.activeElement?.matches(text)) return true;
	const box = [...document.querySelectorAll(text)].find((el) => el.tabIndex >= 0 && !el.disabled &&
		el.checkVisibility({ visibilityProperty: true }) && el.getClientRects().length);
	box?.focus();
	return !!box && document.activeElement === box;
})()`

// focusPage gives wt's page, in the right panel, the keyboard once it shows a
// text box, which a page still loading may not yet. It must run off the UI
// goroutine.
func (m *model) focusPage(f *panelFocus, wt *webTab) {
	ctx, cancel := context.WithDeadline(context.Background(), f.until)
	defer cancel()
	for m.stillFocusing(ctx, f, wt, nil) {
		if got, err := wt.Ctrl.EvalJS(ctx, focusPageBoxJS); err == nil && got == "true" {
			break
		}
	}
	// A page sliding in may not take the keyboard at once.
	for m.stillFocusing(ctx, f, wt, func() {
		if signal.Peek(wt.Ctrl.Focused()) {
			m.layout.panelFocus = nil
			return
		}
		ggui.RequestFocus(f.pageKeys)
	}) {
	}
}

// stillFocusing runs do on the UI goroutine if f still stands and wt is still
// the panel's page, and after a moment reports whether it did. It posts to the
// main window rather than to the app: ggui.RequestFocus asks the window whose
// turn it is.
func (m *model) stillFocusing(ctx context.Context, f *panelFocus, wt *webTab, do func()) bool {
	stands := make(chan bool, 1)
	f.host.Post(func() {
		ok := ctx.Err() == nil && m.panelFocusWaits(f) && f.page == wt
		if ok && do != nil {
			do()
			ok = m.layout.panelFocus == f
		}
		stands <- ok
	})
	select {
	case ok := <-stands:
		if !ok {
			return false
		}
	case <-ctx.Done():
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(50 * time.Millisecond):
		return true
	}
}
