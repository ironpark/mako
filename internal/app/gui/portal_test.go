package gui

import (
	"github.com/ironpark/ggui"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"testing"
)

func TestPortalShareDialog(t *testing.T) {
	m := &model{Tunnels: newTunnelState()}
	s := &m.Tunnels.portal
	p := ggui.ProbeBuilder(func() ggui.Widget { return portalDialog(m) }, ggui.Sz(640, 480))
	defer p.Close()
	p.Frame()
	signal.Set(s.open, true)
	p.Advance(2 * motionDuration)
	if _, ok := p.Find(T("Expires after")); !ok {
		t.Fatal("missing invite lifetime")
	}
	for _, tc := range []struct{ input, want string }{{"alice,bob", T("Enter one reviewer name without spaces or commas.")}, {"alice", T("This forward is no longer available.")}} {
		signal.Set(s.reviewer, tc.input)
		p.Frame()
		btn, ok := p.FindRole(ggui.RoleButton, T("Share via Portal"))
		if !ok {
			t.Fatal("missing share action")
		}
		p.Click(btn.Rect.Center())
		p.Frame()
		if got := signal.Peek(s.problem); got != tc.want || !signal.Peek(s.open) {
			t.Fatalf("%q: got %q, want %q", tc.input, got, tc.want)
		}
	}
}
