package termview

import (
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/gostty"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// A program that asked for focus events hears of the terminal and its
// window gaining and losing the keyboard; one that did not hears nothing.
func TestFocusEventsReachAProgramThatAsks(t *testing.T) {
	link, conn, p := newTestTerminal(t) // the click focused the terminal
	link.typed()
	conn.focusWindow(false)
	if got := link.typed(); got != "" {
		t.Fatalf("unasked, the program was sent %q", got)
	}
	conn.focusWindow(true)

	link.output(t, "\x1b[?1004h")
	waitFor(t, func() bool {
		conn.mu.Lock()
		defer conn.mu.Unlock()
		return conn.vt.Terminal().ModeEnabled(gostty.ModeFocusEvent)
	})
	conn.focusWindow(false)
	conn.focusWindow(false)
	if got := link.typed(); got != "\x1b[O" {
		t.Fatalf("window lost focus: sent %q", got)
	}
	conn.focusWindow(true)
	if got := link.typed(); got != "\x1b[I" {
		t.Fatalf("window gained focus: sent %q", got)
	}
	p.Click(ggui.Pt(400, 20)) // the target above it
	if got := link.typed(); got != "\x1b[O" {
		t.Fatalf("view lost focus: sent %q", got)
	}
}

// The daemon is told the colours the terminal draws with, once until they
// change.
func TestTheDaemonIsToldTheTerminalsColours(t *testing.T) {
	link, _, p := newTestTerminal(t)
	p.Frame()
	p.Frame()
	link.flushed()
	link.mu.Lock()
	defer link.mu.Unlock()
	if len(link.colors) != 1 {
		t.Fatalf("told %d times, want once", len(link.colors))
	}
	c := link.colors[0]
	if c.GetBackground() != rgbOf(skin.Dark.Surface0) || c.GetForeground() != rgbOf(skin.Dark.Fg) || !c.GetDark() || len(c.GetPalette()) != 16 {
		t.Fatalf("told %v", c)
	}
}

func TestKeyGrabbedDefersFocusOutUntilSequenceSwitchesAway(t *testing.T) {
	link := newFakeLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	grabbed := false
	showTerm := ggui.State(true)
	trapOn := ggui.State(false)
	styleFn := func() Style {
		s := defaultStyle()
		s.KeyGrabbed = func() bool { return grabbed }
		return s
	}
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Remount(showTerm, func(build ggui.Build, on bool) ggui.Widget {
			if !on {
				return otherTarget()
			}
			v := NewView(conn, styleFn, true)
			build.OnCleanup(v.Release)
			return newTrapTestStack(surface.Widget(v), trapOn)
		})
	}, ggui.Sz(800, 500))
	t.Cleanup(func() {
		p.Close()
		close(link.in)
		conn.Close()
	})
	p.Frame()
	link.output(t, "\x1b[?1004h")
	waitFor(t, func() bool {
		conn.mu.Lock()
		defer conn.mu.Unlock()
		return conn.vt.Terminal().ModeEnabled(gostty.ModeFocusEvent)
	})
	link.typed()

	// 1. Mount temporary capture trap while KeyGrabbed is true: no transient \x1b[O,
	// and cancelling the trap back to the terminal emits no spurious \x1b[O/\x1b[I.
	grabbed = true
	signal.Set(trapOn, true)
	p.Frame()
	if got := link.typed(); got != "" {
		t.Fatalf("transient grab sent unexpected focus event %q, want empty", got)
	}
	grabbed = false
	signal.Set(trapOn, false)
	p.Frame()
	if got := link.typed(); got != "" {
		t.Fatalf("returning from transient grab sent unexpected focus event %q, want empty", got)
	}

	// 2. Mount temporary capture trap again, then switch away (unmount View)
	// when the completed sequence changes tabs: Release() must flush \x1b[O!
	grabbed = true
	signal.Set(trapOn, true)
	p.Frame()
	if got := link.typed(); got != "" {
		t.Fatalf("second transient grab sent %q, want empty", got)
	}
	grabbed = false
	signal.Set(trapOn, false)
	signal.Set(showTerm, false)
	p.Frame()
	if got := link.typed(); got != "\x1b[O" {
		t.Fatalf("switching away after key grab sent %q, want \\x1b[O", got)
	}
}

type trapTestStack struct {
	child  ggui.Widget
	trapOn *ggui.StateValue[bool]
	owner  struct{}
	sink   trapSinkKey
}

type trapSinkKey struct{}

func (trapSinkKey) HandleKey(ggui.KeyEvent) {}

func newTrapTestStack(child ggui.Widget, trapOn *ggui.StateValue[bool]) ggui.Widget {
	return surface.Widget(&trapTestStack{child: child, trapOn: trapOn})
}

func (s *trapTestStack) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	_ = signal.Get(s.trapOn)
	return ggui.MeasureWidget(s.child, c, env)
}

func (s *trapTestStack) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(s.child, r)
	if signal.Peek(s.trapOn) {
		dst.FocusTrap(&s.owner, nil, func(dst *ggui.Canvas) {
			dst.HitKey(ggui.Rct(r.Origin, ggui.Sz(1, 1)), &s.sink)
		})
	}
}
