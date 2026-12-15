package skin

import (
	"image/color"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

// sampleThumb observes the color the native scrollbar resolved on each frame.
type sampleThumb struct {
	*scrollbarInk
	alpha uint32
}

func (s *sampleThumb) Resolve(env ggui.Env) color.Color {
	c := s.scrollbarInk.Resolve(env)
	_, _, _, s.alpha = c.RGBA()
	return c
}

func TestScrollbarFadesAndComesToRest(t *testing.T) {
	for _, horizontal := range []bool{false, true} {
		always := ggui.State(false)
		var controller widget.ScrollController
		content := &scrollContent{child: widget.EmptyBox().Size(800, 800)}
		thumb := &sampleThumb{scrollbarInk: &content.ink}
		p := ggui.NewWindowProbe(func() ggui.Widget {
			scroll := widget.Scroll(ggui.FromFuncs(content.Layout, content.Paint)).Bar(thumb).Gutter().Controller(&controller)
			if horizontal {
				scroll.Horizontal()
			}
			return ggui.Reactive(func() ggui.Widget {
				return ggui.Provide(AlwaysShowScrollbars, signal.Get(always), scroll)
			})
		}, ggui.Sz(100, 100))
		p.Step(0)
		controller.JumpTo(40)
		p.Step(time.Millisecond)
		if thumb.alpha != 0xffff {
			t.Fatalf("moving thumb alpha = %d", thumb.alpha)
		}
		for range 8 {
			p.Step(100 * time.Millisecond)
		}
		if thumb.alpha == 0 || thumb.alpha == 0xffff {
			t.Fatalf("fading thumb alpha = %d", thumb.alpha)
		}
		for range 4 {
			p.Step(100 * time.Millisecond)
		}
		if f := p.Step(time.Millisecond); thumb.alpha != 0 || f.Next || !f.Wake.IsZero() {
			t.Fatalf("idle thumb alpha = %d, frame = %+v", thumb.alpha, f)
		}
		signal.Set(always, true)
		p.Step(time.Millisecond)
		if thumb.alpha != 0xffff || controller.Offset() != 40 {
			t.Fatalf("always-visible alpha = %d, offset = %v", thumb.alpha, controller.Offset())
		}
		p.Close()
	}
}
