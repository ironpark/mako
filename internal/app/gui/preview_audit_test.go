package gui

import (
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
)

// The audit finds a label its place is too narrow for, and one drawn over
// another, and nothing in a label that fits.
func TestTheLayoutAuditFindsTextThatDoesNotFit(t *testing.T) {
	audit := func(w ggui.Widget) []string {
		a := &layoutAudit{}
		p := ggui.NewProbe(w, ggui.Sz(300, 200))
		defer p.Close()
		p.OnInspect(a.observe)
		p.Frame()
		a.check("shot")
		var kinds []string
		for _, f := range a.out {
			kinds = append(kinds, f.Kind+" "+f.Text)
		}
		return kinds
	}
	if got := audit(widget.Text("Refresh")); len(got) != 0 {
		t.Errorf("a label that fits: %q", got)
	}
	if got := audit(widget.Box(widget.Text("Open folder")).Width(50)); len(got) != 1 || got[0] != "wrapped Open folder" {
		t.Errorf("a label too wide: %q", got)
	}
	if got := audit(widget.Stack(widget.Text("Reload"), widget.Text("Refresh"))); len(got) != 1 || got[0] != "overlap Reload" {
		t.Errorf("one label over another: %q", got)
	}
}
