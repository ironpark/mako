package mdview

import (
	"cmp"
	"math"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/imganim"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

type animSlotState struct {
	anim        *imganim.Animation
	tex         *ggfx.Image
	uploadedIdx int
	anchor      time.Time
	lastNow     time.Time
	elapsed     time.Duration
}

var animSlot = ggui.NewSlot[*animSlotState]("mdview.anim")

// AnimatedImageWidget plays a decoded imganim.Animation using a single reused
// unmanaged ggfx.Image texture, pausing offscreen, under reduced motion, and
// under idle decorative motion pause.
type AnimatedImageWidget struct {
	anim *imganim.Animation
	alt  string
	w, h float64
	key  any
	env  ggui.Env
}

// AnimatedImage creates a widget that renders anim.
func AnimatedImage(anim *imganim.Animation) *AnimatedImageWidget {
	return &AnimatedImageWidget{anim: anim}
}

func (a *AnimatedImageWidget) Alt(alt string) *AnimatedImageWidget {
	a.alt = alt
	return a
}

func (a *AnimatedImageWidget) Size(w, h float64) *AnimatedImageWidget {
	a.w, a.h = w, h
	return a
}

func (a *AnimatedImageWidget) Key(k any) *AnimatedImageWidget {
	a.key = k
	return a
}

func (a *AnimatedImageWidget) Widget() ggui.Widget {
	return surface.Widget(a)
}

func (a *AnimatedImageWidget) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	a.env = env
	if a.anim == nil || len(a.anim.Frames) == 0 {
		return c.Constrain(ggui.Size{})
	}
	w, h := a.w, a.h
	natW := float64(max(1, a.anim.Natural.X))
	natH := float64(max(1, a.anim.Natural.Y))
	switch {
	case w > 0 && h > 0:
	case w > 0:
		h = natH * w / natW
	case h > 0:
		w = natW * h / natH
	default:
		w, h = natW, natH
		// Scale down proportionally when constrained (e.g. Files preview pane),
		// matching widget.Image behavior.
		scale := 1.0
		if c.MaxW > 0 && !math.IsInf(c.MaxW, 1) && w > c.MaxW {
			scale = min(scale, c.MaxW/w)
		}
		if c.MaxH > 0 && !math.IsInf(c.MaxH, 1) && h > c.MaxH {
			scale = min(scale, c.MaxH/h)
		}
		w, h = w*scale, h*scale
	}
	return c.Constrain(ggui.Sz(w, h))
}

func (a *AnimatedImageWidget) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if dst == nil || a.anim == nil || len(a.anim.Frames) == 0 || r.Size.W <= 0 || r.Size.H <= 0 {
		return
	}
	if a.alt != "" {
		dst.Leaf(r, ggui.SemanticsNode{Role: ggui.RoleImage, Name: a.alt})
	}

	atAnchor := ggui.Anchor{Rect: r, ID: cmp.Or[any](a.key, a.anim)}
	st, ok := dst.Retained(atAnchor, animSlot)
	if !ok || st == nil || st.anim != a.anim {
		if ok && st != nil && st.tex != nil {
			st.tex.Deallocate()
		}
		st = &animSlotState{anim: a.anim, uploadedIdx: -1}
	}
	dst.Retain(atAnchor, animSlot, st)

	decorative := a.anim.Passes == 0
	visible := !dst.Visible(r).Empty()
	reduced := a.env.ReducedMotion()
	idlePaused := decorative && a.env.DecorativePausedOr(ggui.DecorativePaused())

	var idx int
	switch {
	case reduced:
		st.anchor = time.Time{}
		st.lastNow = time.Time{}
		st.elapsed = 0
		idx = 0
	case !visible || idlePaused:
		if !st.anchor.IsZero() && !st.lastNow.IsZero() {
			st.elapsed += max(0, st.lastNow.Sub(st.anchor))
		}
		st.anchor = time.Time{}
		idx, _, _ = a.anim.FrameAt(st.elapsed)
	default:
		now := ggui.FrameTime()
		if st.anchor.IsZero() {
			st.anchor = now
		}
		st.lastNow = now
		curElapsed := st.elapsed + max(0, now.Sub(st.anchor))
		var rem time.Duration
		var finished bool
		idx, rem, finished = a.anim.FrameAt(curElapsed)
		if finished {
			st.elapsed = curElapsed
			st.anchor = time.Time{}
		} else {
			ggui.WakeAt(now.Add(rem))
		}
	}

	if dst.Image == nil {
		return
	}
	frame := a.anim.Frames[idx]
	if frame == nil {
		return
	}
	if st.tex == nil {
		st.tex = ggfx.NewImageWithOptions(frame.Bounds(), &ggfx.NewImageOptions{
			Unmanaged: true,
			Format:    ggfx.PixelFormatRGBA,
		})
		st.uploadedIdx = -1
	}
	if st.uploadedIdx != idx {
		st.tex.WritePixels(frame.Pix)
		st.uploadedIdx = idx
	}
	dst.DrawImage(st.tex, r, ggui.ImageOptions{Fit: ggui.FitFill})
}
