package shaderfx

import (
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/guiprefs"
)

// An animated shader rests where the window's decorations do, asking for no
// frames, and goes on from where it was: neither the time it rested nor a
// repaint for something else while it does moves it.
func TestAnimatedShaderRestsWithTheWindow(t *testing.T) {
	const frame = 16 * time.Millisecond
	for _, tc := range []struct {
		name        string
		rest, awake func(p *ggui.WindowProbe)
	}{
		{"unfocused", func(p *ggui.WindowProbe) { p.SetFocused(false) }, func(p *ggui.WindowProbe) { p.SetFocused(true) }},
		{"left alone", func(p *ggui.WindowProbe) { p.Idle(frame, 11*time.Second) }, func(p *ggui.WindowProbe) { p.Move(ggui.Pt(5, 5)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			label := ggui.State("x")
			view := &shaderView{
				catalog: NewCatalog(func() (string, error) { return t.TempDir(), nil }),
				cfg: ggui.State(guiprefs.SurfaceShaders{Enabled: true, Passes: []guiprefs.ShaderPass{
					{Shader: "animated_gradient", Enabled: true, Animate: true, Intensity: 1},
					{Shader: "afterglow", Enabled: true, Animate: true, Intensity: 1},
				}}),
				child: ggui.View(label, func(s string) ggui.Widget { return widget.Box(widget.Text(s)).Size(300, 200) }),
			}
			playhead := func() time.Duration { return view.lastTime.Sub(view.epoch) }
			p := ggui.NewWindowProbe(func() ggui.Widget { return surface.Widget(view) }, ggui.Sz(300, 200))
			defer p.Close()
			p.Window().SetIdleMotion(ggui.IdleMotion{Unfocused: true, After: 10 * time.Second})
			p.SetFocused(true)
			p.Step(0)
			if n := len(p.Idle(frame, time.Second)); n < 50 || playhead() < 900*time.Millisecond {
				t.Fatalf("in 1 s the shader drew %d frames and moved %v", n, playhead())
			}
			if view.prevFrame == nil {
				t.Fatal("the afterglow keeps no frame")
			}

			tc.rest(p)
			p.Step(frame)
			at := playhead()
			if n := len(p.Idle(frame, 10*time.Second)); n != 0 {
				t.Fatalf("at rest, the shader asked for %d frames", n)
			}
			if view.prevFrame != nil {
				t.Fatal("at rest, the afterglow of an earlier frame still shows")
			}
			signal.Set(label, "y")
			p.Step(frame)
			if playhead() != at {
				t.Fatalf("a repaint at rest moved the shader from %v to %v", at, playhead())
			}

			tc.awake(p)
			p.Step(frame)
			if moved := playhead() - at; moved < 0 || moved > 2*frame {
				t.Fatalf("awake, the shader jumped %v", moved)
			}
			if n := len(p.Idle(frame, time.Second)); n < 50 {
				t.Fatalf("awake, the shader drew %d frames in 1 s", n)
			}
		})
	}
}
