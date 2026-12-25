package gui

import (
	"context"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// panelFocusWait is how long a right panel just opened may take to show
// something to type in before the keyboard stays where it is.
const panelFocusWait = 5 * time.Second

// panelFocus is the right panel's wait for the keyboard, from the shortcut
// that opened it until a text box in it has it. UI goroutine only.
type panelFocus struct {
	from     ggui.KeyHandler // what had the keyboard as the panel opened
	fromPane bool            // it was in a pane, whose box may be built anew
	until    time.Time
	painting bool // the panel is being painted
	page     *webTab
	pageKeys ggui.KeyHandler // of page, the first one painted in the panel
	asked    *webTab         // the page being asked for a text box
}

// toggleDetailsByKey opens the right panel with the keyboard in its first
// text box, or closes it, giving the keyboard back to the current pane.
func (m *model) toggleDetailsByKey() {
	signal.Toggle(m.chrome.DetailsOpen)
	if signal.Untrack(func() bool { return m.chrome.panelVisible(true) }) {
		m.layout.panelFocus = &panelFocus{
			from:     shortcutStateFor(m, "").focusedHandler,
			fromPane: len(m.layout.panesWithKeys) > 0,
			until:    time.Now().Add(panelFocusWait),
		}
		ggui.RepaintAll()
		return
	}
	m.layout.panelFocus = nil
	if m.layout.panelHasKeys {
		m.layout.panelHasKeys = false
		m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
	}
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
	f := w.m.layout.panelFocus
	if f != nil {
		f.painting, f.page, f.pageKeys = true, nil, nil
	}
	mark := dst.HitMark()
	dst.Paint(w.child, r)
	w.keys = dst.KeysSince(mark, w.keys[:0])

	w.m.layout.panelHasKeys = false
	for _, h := range w.keys {
		if dst.HasFocus(h) {
			w.m.layout.panelHasKeys = true
		}
	}
	if f == nil {
		return
	}
	f.painting = false
	if !w.m.panelFocusWaits(f) {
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
	if f.page != nil && f.asked != f.page {
		f.asked = f.page
		go w.m.focusPage(f, f.page, f.pageKeys)
	}
}

// panelFocusWaits reports whether f still stands. It ends in time, and when
// the user moves the keyboard elsewhere.
func (m *model) panelFocusWaits(f *panelFocus) bool {
	if m.layout.panelFocus != f {
		return false
	}
	now := shortcutStateFor(m, "").focusedHandler
	stayed := now == f.from || now == f.pageKeys || f.fromPane && len(m.layout.panesWithKeys) > 0
	if time.Now().After(f.until) || !stayed {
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

// pageKeys paints a page, telling the right panel around it, if it waits for
// the keyboard, which key handler is the page's.
type pageKeys struct {
	m     *model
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
	w.keys = dst.KeysSince(mark, w.keys[:0])
	if f := w.m.layout.panelFocus; f != nil && f.painting && f.page == nil && len(w.keys) > 0 {
		f.page, f.pageKeys = w.wt, w.keys[0]
	}
}

func watchPageKeys(m *model, wt *webTab, page ggui.Widget) ggui.Widget {
	return surface.Widget(&pageKeys{m: m, wt: wt, child: page})
}

// focusPageBoxJS focuses the page's first text box, once it shows if the page
// has yet to show it, and reports whether there is one. Boxes left out of the
// tab order are not for typing in right away.
const focusPageBoxJS = `(() => {
	const text = 'textarea, input:not([type]), input:is([type=text], [type=search], [type=url], [type=email], [type=tel], [type=number], [type=password]), [contenteditable=""], [contenteditable=true], [contenteditable=plaintext-only]';
	const boxes = () => [...document.querySelectorAll(text)].filter((el) => el.tabIndex >= 0 && !el.disabled);
	const free = () => !document.activeElement || document.activeElement === document.body;
	if (document.activeElement?.matches(text)) return true;
	if (!boxes().length) return false;
	document.activeElement?.blur();
	const end = Date.now() + 5000;
	const focus = () => {
		if (!free()) return;
		const box = boxes().find((el) => el.checkVisibility({ visibilityProperty: true }) && el.getClientRects().length);
		if (box) box.focus();
		else if (Date.now() < end) setTimeout(focus, 50);
	};
	focus();
	return true;
})()`

// focusPage gives wt's page the keyboard when it has a text box, which a page
// still loading may not have yet. It must run off the UI goroutine.
func (m *model) focusPage(f *panelFocus, wt *webTab, keys ggui.KeyHandler) {
	ctx, cancel := context.WithDeadline(context.Background(), f.until)
	defer cancel()
	for ctx.Err() == nil {
		if got, err := wt.Ctrl.EvalJS(ctx, focusPageBoxJS); err == nil && got == "true" {
			break
		}
		if !m.stillFocusing(ctx, f, nil) {
			return
		}
	}
	// A page sliding in may not take the keyboard at once.
	for m.stillFocusing(ctx, f, func() {
		if signal.Peek(wt.Ctrl.Focused()) {
			m.layout.panelFocus = nil
			return
		}
		ggui.RequestFocus(keys)
	}) {
	}
}

// stillFocusing runs do on the UI goroutine if f still stands, and after a
// moment reports whether it did.
func (m *model) stillFocusing(ctx context.Context, f *panelFocus, do func()) bool {
	waits := false
	if err := m.runOnUI(ctx, func() error {
		if waits = m.panelFocusWaits(f); waits && do != nil {
			do()
			waits = m.layout.panelFocus == f
		}
		return nil
	}); err != nil || !waits {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(50 * time.Millisecond):
		return true
	}
}
