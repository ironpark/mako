package skin

import (
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

func TestScrollbarFadesAndComesToRest(t *testing.T) {
	for _, horizontal := range []bool{false, true} {
		always := ggui.State(false)
		var controller widget.ScrollController
		p := ggui.NewWindowProbe(func() ggui.Widget {
			scroll := Scroll(widget.EmptyBox().Size(800, 800)).Gutter().Controller(&controller)
			if horizontal {
				scroll.Horizontal()
			}
			return ggui.Reactive(func() ggui.Widget {
				return ggui.Provide(AlwaysShowScrollbars, signal.Get(always), scroll)
			})
		}, ggui.Sz(100, 100))
		p.Step(0)
		controller.JumpTo(40)
		if f := p.Step(time.Millisecond); f.Wake.IsZero() {
			t.Fatalf("horizontal=%v: expected hold wake after scroll", horizontal)
		}
		for range 8 {
			p.Step(100 * time.Millisecond)
		}
		for range 4 {
			p.Step(100 * time.Millisecond)
		}
		if f := p.Step(time.Millisecond); f.Next || !f.Wake.IsZero() {
			t.Fatalf("idle scroll frame = %+v", f)
		}
		signal.Set(always, true)
		p.Step(time.Millisecond)
		if controller.Offset() != 40 {
			t.Fatalf("always-visible offset = %v", controller.Offset())
		}
		p.Close()
	}
}
