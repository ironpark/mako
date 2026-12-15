package skin

import (
	"image/color"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
)

var AlwaysShowScrollbars = ggui.NewEnvKey[bool]("always show scrollbars")

const (
	scrollbarHold = 650 * time.Millisecond
	scrollbarFade = 250 * time.Millisecond
)

// Scroll leaves layout, clipping, hit testing and dragging to ggui. Its thumb
// reads the fade of this viewport, independently of any nested scrolls.
func Scroll(child ggui.Widget) *widget.ScrollWidget {
	content := &scrollContent{child: child}
	return widget.Scroll(ggui.FromFuncs(content.Layout, content.Paint)).Bar(&content.ink)
}

type scrollContent struct {
	child    ggui.Widget
	ink      scrollbarInk
	env      ggui.Env
	viewport widget.ScrollViewport
}

func (s *scrollContent) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	v, _ := widget.ScrollViewportOf(env)
	if v.Offset != s.viewport.Offset {
		s.ink.show()
	}
	s.env, s.viewport = env, v
	return ggui.MeasureWidget(s.child, c, env)
}

func (s *scrollContent) Paint(dst *ggui.Canvas, r ggui.Rect) {
	port, _ := widget.ScrollWindowOf(s.env)
	style := s.env.ScrollStyle()
	lane := max(10, max(style.Thickness, style.HoverThickness)+2*style.Margin)
	track := port
	overflow := r.Size.H > port.Size.H
	if s.viewport.Horizontal {
		track.Origin.Y += max(0, track.Size.H-lane)
		track.Size.H = min(track.Size.H, lane)
		overflow = r.Size.W > port.Size.W
	} else {
		track.Origin.X += max(0, track.Size.W-lane)
		track.Size.W = min(track.Size.W, lane)
	}
	always, _ := s.env.Get(AlwaysShowScrollbars)
	if overflow && !always {
		s.ink.hover(dst.PointerIn(track) || s.ink.hovered && dst.PointerPressed())
	}
	dst.Paint(s.child, r)
}

// ScrollControls supplies the same policy to controls whose scrolling is
// internal to ggui, such as multiline inputs and popup lists.
func ScrollControls(child ggui.Widget) ggui.Widget {
	s := &scrollControls{child: child}
	return ggui.FromFuncs(s.Layout, s.Paint)
}

type scrollControls struct {
	child ggui.Widget
	ink   scrollbarInk
}

func (s *scrollControls) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	style := env.ScrollStyle()
	style.Color = &s.ink
	return ggui.MeasureWidget(s.child, c, env.With(ggui.ScrollStyleKey, style))
}

func (s *scrollControls) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.ObserveInput(r, s.ink.show)
	dst.Paint(s.child, r)
}

type scrollbarInk struct {
	until   time.Time
	hovered bool
}

func (s *scrollbarInk) show() { s.until = ggui.FrameTime().Add(scrollbarHold) }

func (s *scrollbarInk) hover(active bool) {
	if s.hovered && !active {
		s.show()
	}
	s.hovered = active
}

func (s *scrollbarInk) RGBA() (r, g, b, a uint32) { return s.Resolve(ggui.Env{}).RGBA() }

func (s *scrollbarInk) Resolve(env ggui.Env) color.Color {
	always, _ := env.Get(AlwaysShowScrollbars)
	if always || s.hovered {
		return Surface3.Resolve(env)
	}
	now := ggui.FrameTime()
	if now.Before(s.until) {
		ggui.WakeAt(s.until)
		return Surface3.Resolve(env)
	}
	remaining := s.until.Add(scrollbarFade).Sub(now)
	if remaining <= 0 || env.ReducedMotion() {
		return color.Transparent
	}
	ggui.Now()
	return Surface3.Alpha(float64(remaining) / float64(scrollbarFade)).Resolve(env)
}
