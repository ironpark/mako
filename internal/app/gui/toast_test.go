package gui

import (
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
)

func TestWindowNoticesExpireAndDismissIndependently(t *testing.T) {
	notices := newToaster()
	p := ggui.ProbeBuilder(notices.Widget, ggui.Sz(600, 400))
	defer p.Close()
	p.Advance(0)
	notices.Push(ui.Toast("Saved", "").Duration(time.Second))
	pending := notices.Push(ui.Toast("Uploading", "").Duration(0))
	p.Frame()
	check := func(title string, want bool) {
		t.Helper()
		if _, shown := p.Semantics().Find(ggui.RoleText, title); shown != want {
			t.Fatalf("%q visible = %v, want %v\n%s", title, shown, want, p.Semantics().String())
		}
	}
	check("Saved", true)
	check("Uploading", true)
	p.Advance(time.Second)
	check("Saved", false)
	check("Uploading", true)
	if notices.Len() != 1 {
		t.Fatalf("got %d notices after expiry, want 1", notices.Len())
	}
	notices.Dismiss(pending)
	p.Frame()
	check("Uploading", false)
}
