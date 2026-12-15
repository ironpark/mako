package gui

import (
	"slices"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

type toastID uint64

type notice struct {
	id      toastID
	message ui.ToastEntry
}

// A window owns its notices even when another window posts them.
type toaster struct {
	next    toastID
	notices *ggui.StateValue[[]notice]
}

func newToaster() *toaster { return &toaster{notices: ggui.State([]notice(nil))} }

func (t *toaster) Len() int { return len(signal.Peek(t.notices)) }

func (t *toaster) Push(msg ui.ToastEntry) toastID {
	t.next++
	id := t.next
	signal.Set(t.notices, append(slices.Clone(signal.Peek(t.notices)), notice{id, msg}))
	return id
}

func (t *toaster) Dismiss(id toastID) {
	old := signal.Peek(t.notices)
	if i := slices.IndexFunc(old, func(n notice) bool { return n.id == id }); i >= 0 {
		signal.Set(t.notices, slices.Delete(slices.Clone(old), i, i+1))
	}
}

func (t *toaster) Close() { signal.Set(t.notices, nil) }

func (t *toaster) Widget() ggui.Widget {
	return widget.EachKeyed(t.notices, func(n notice) toastID { return n.id }, func(b ggui.Build, id toastID, item ggui.Source[notice]) ggui.Widget {
		open := ggui.Controlled(true, func(on bool) {
			if !on {
				t.Dismiss(id)
			}
		})
		b.Present(open, signal.Peek(item).message.Overlay())
		return ggui.Empty()
	}).Unlisted()
}
