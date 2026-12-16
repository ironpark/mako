package gui

import (
	"fmt"
	"math"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/app/gui/svgdraw"
)

// Keep the thumbnail visible while reading the original from the owning
// node. A late response belongs only to the dialog that requested it.
func (m *model) showChatImage(node, path string, thumb mdview.Image) {
	v := m.showMedia(baseName(path), thumb)
	v.original = thumb.Size
	switch {
	case thumb.SVG != nil:
		return // live vector AST is already resolution-independent
	case thumb.Anim != nil && len(thumb.Anim.Frames) > 0:
		b := thumb.Anim.Frames[0].Bounds()
		if float64(b.Dx()) >= thumb.Size.W && float64(b.Dy()) >= thumb.Size.H {
			return
		}
	case thumb.Img != nil:
		b := thumb.Img.Bounds()
		if float64(b.Dx()) >= thumb.Size.W && float64(b.Dy()) >= thumb.Size.H {
			return
		}
	}
	fetchImage(m, node, path, ggui.Size{}, func(d decodedImage, err error) {
		if signal.Peek(m.files.Viewer) != v {
			return
		}
		if full := asMDImage(d, err); full.Ready() {
			v.setMedia(full)
		} else if !thumb.Ready() {
			signal.Set(v.failed, true)
		}
	})
}

func (m *model) showMedia(name string, media mdview.Image) *imageCanvas {
	v := &imageCanvas{
		name:   name,
		media:  ggui.State(media),
		image:  ggui.State(media.Img),
		zoom:   ggui.State(1.0),
		failed: ggui.State(false),
	}
	signal.Set(m.files.Viewer, v)
	return v
}

func (m *model) showImage(name string, img *ggfx.Image) *imageCanvas {
	var media mdview.Image
	if img != nil {
		b := img.Bounds()
		media = mdview.Image{Img: img, Size: ggui.Sz(float64(b.Dx()), float64(b.Dy()))}
	}
	return m.showMedia(name, media)
}

func (v *imageCanvas) setMedia(media mdview.Image) {
	signal.Set(v.media, media)
	signal.Set(v.image, media.Img)
}

func imageViewer(m *model) ggui.Widget {
	return ggui.View(m.files.Viewer, func(v *imageCanvas) ggui.Widget {
		if v == nil {
			return widget.EmptyBox()
		}
		if m.window != nil {
			signal.OnCleanup(watchImagePinch(m, v))
		}
		closeView := func() { signal.Set(m.files.Viewer, nil) }
		open := ggui.Bind(func(read ggui.Read) bool { return read.Get(m.files.Viewer) == v }, func(turn ggui.UI, b bool) {
			if !b {
				closeView()
			}
		})
		title := ggui.View(v.media, func(media mdview.Image) ggui.Widget {
			name := widget.Text(v.name).Size(13).Weight(ggui.WeightMedium).NoWrap().Ellipsis()
			if !media.Ready() {
				return name
			}
			size := v.mediaSize(media)
			return widget.Column(name, muted(widget.Text(fmt.Sprintf("%.0f × %.0f", size.W, size.H)).Size(11).NoWrap().Ellipsis())).Gap(2)
		})
		controls := widget.Row(
			widget.Expanded(title),
			iconButton("zoom-out", T("Zoom out"), v.zoomOut),
			widget.Box(widget.Center(widget.TextOf(ggui.Map(v.zoom, func(z float64) string { return fmt.Sprintf("%.0f%%", z*100) })).Size(12).NoWrap())).Size(50, 26),
			iconButton("zoom-in", T("Zoom in"), v.zoomIn),
			iconButton("maximize-2", T("Reset zoom"), v.reset),
			iconButton("x", T("Close"), closeView),
		).Gap(4)
		body := ggui.View(v.media, func(media mdview.Image) ggui.Widget {
			if media.Ready() {
				return surface.Widget(v)
			}
			return ggui.View(v.failed, func(failed bool) ggui.Widget {
				if failed {
					return paneNote(T("Not an image this can show."))
				}
				return widget.Center(ui.Spinner())
			})
		})
		panel := widget.Column(widget.Padding(controls, 6, 8, 6, 14), widget.Expanded(widget.Box(body).Fill(skin.Surface0).Radius(8))).Stretch()
		return surface.Present(open, ui.Dialog("", widget.Box(panel).Height(840).Pad(0, 6, 6, 6)).Name(T("Image")).Compact().CloseButton(false).Width(1180))
	})
}

// Zoom is relative to the initial fit. Pan offsets are in viewport points.
type imageCanvas struct {
	ggui.Interactive
	name          string
	media         *ggui.StateValue[mdview.Image]
	image         *ggui.StateValue[*ggfx.Image]
	failed        *ggui.StateValue[bool]
	zoom          *ggui.StateValue[float64]
	rect          ggui.Rect
	original, fit ggui.Size
	pan, last     ggui.Point
	down, lastTap ggui.Point
	lastTapAt     time.Time
	dragged       bool
	env           ggui.Env
}

func (v *imageCanvas) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	v.env = env
	v.Sync()
	return c.Constrain(ggui.Sz(1180, 800))
}

func (v *imageCanvas) Paint(dst *ggui.Canvas, r ggui.Rect) {
	v.rect = r
	media := signal.Peek(v.media)
	if !media.Ready() {
		return
	}
	natural := v.mediaSize(media)
	w, h := max(natural.W, 1), max(natural.H, 1)
	fit := min(1, r.Size.W/w, r.Size.H/h)
	v.fit = ggui.Sz(w*fit, h*fit)
	z := signal.Peek(v.zoom)
	v.clampPan(z)
	size := ggui.Sz(v.fit.W*z, v.fit.H*z)
	center := r.Center()
	at := ggui.Pt(center.X+v.pan.X-size.W/2, center.Y+v.pan.Y-size.H/2)
	v.Hit(dst, r, v, ggui.CursorShapeMove)
	dst.Shortcut(imageZoomIn, v.zoomIn)
	dst.Shortcut(imageZoomOut, v.zoomOut)
	dst.Shortcut(imageZoomReset, v.reset)
	clip := dst.Clip(r)
	bounds := ggui.Rct(at, size)
	switch {
	case media.Anim != nil || media.SVG != nil:
		w := mdview.RenderMediaKeyed(media, v.name, size.W, size.H, v)
		ggui.MeasureWidget(w, ggui.Tight(size), v.env)
		clip.Paint(w, bounds)
	case media.Img != nil:
		clip.Leaf(bounds, ggui.SemanticsNode{Role: ggui.RoleImage, Name: v.name})
		clip.DrawImage(media.Img, bounds, ggui.ImageOptions{Fit: ggui.FitFill})
		if len(media.Labels) > 0 {
			labels := &svgdraw.Labels{Texts: media.Labels, Origin: media.Origin, Scale: size.W / w}
			labels.Layout(ggui.Tight(size), v.env)
			labels.Paint(clip, bounds)
		}
	}
}

func (v *imageCanvas) clampPan(z float64) {
	dx := max(0, (v.fit.W*z-v.rect.Size.W)/2)
	dy := max(0, (v.fit.H*z-v.rect.Size.H)/2)
	v.pan = ggui.Pt(max(-dx, min(dx, v.pan.X)), max(-dy, min(dy, v.pan.Y)))
}

func (v *imageCanvas) scale(factor float64, at ggui.Point) {
	v.lastTapAt = time.Time{}
	old := signal.Peek(v.zoom)
	z := min(32, max(.1, old*factor))
	c := v.rect.Center()
	// Hold the image point under the pointer still as the scale changes.
	v.pan.X += (at.X - c.X - v.pan.X) * (1 - z/old)
	v.pan.Y += (at.Y - c.Y - v.pan.Y) * (1 - z/old)
	v.clampPan(z)
	signal.Set(v.zoom, z)
	ggui.Invalidate(v.env)
}

func (v *imageCanvas) reset() {
	v.lastTapAt = time.Time{}
	v.pan = ggui.Point{}
	signal.Set(v.zoom, 1)
	ggui.Invalidate(v.env)
}

func (v *imageCanvas) CaptureDrag() bool { return true }
func (v *imageCanvas) HandlePointer(ev ggui.PointerEvent) bool {
	const tapRadius = 8
	// ggui also sends PointerTap after a drag ending inside the canvas.
	if (ev.Kind == ggui.PointerDrag || ev.Kind == ggui.PointerUp) &&
		math.Hypot(ev.Pos.X-v.down.X, ev.Pos.Y-v.down.Y) > tapRadius {
		v.dragged = true
		v.lastTapAt = time.Time{}
	}
	switch ev.Kind {
	case ggui.PointerMove, ggui.PointerEnter:
		if !v.Pressed {
			v.last = ev.Pos
		}
	case ggui.PointerDown:
		v.down, v.last, v.dragged = ev.Pos, ev.Pos, false
	case ggui.PointerTap:
		if v.dragged || ev.Button != ggui.MouseButtonLeft {
			v.lastTapAt = time.Time{}
			return true
		}
		now := ggui.ClockTime()
		if now.Sub(v.lastTapAt) <= doubleTap && math.Hypot(ev.Pos.X-v.lastTap.X, ev.Pos.Y-v.lastTap.Y) <= tapRadius {
			v.reset()
		} else {
			v.lastTap, v.lastTapAt = ev.Pos, now
		}
		return true
	case ggui.PointerDrag:
		if !v.Pressed {
			return false
		}
		v.pan.X += ev.Pos.X - v.last.X
		v.pan.Y += ev.Pos.Y - v.last.Y
		v.last = ev.Pos
		v.clampPan(signal.Peek(v.zoom))
		ggui.Invalidate(v.env)
		return true
	case ggui.PointerScroll:
		v.lastTapAt = time.Time{}
		if ev.ScrollPixels && !ev.Mods.Ctrl && !ev.Mods.Meta {
			v.pan.X += ev.Scroll.X
			v.pan.Y += ev.Scroll.Y
			v.clampPan(signal.Peek(v.zoom))
			ggui.Invalidate(v.env)
		} else {
			speed := .16
			if ev.ScrollPixels {
				speed = .008
			}
			v.scale(math.Exp(ev.Scroll.Y*speed), ev.Pos)
		}
		return true
	}
	return v.Pointer(ev, nil)
}

func (v *imageCanvas) mediaSize(media mdview.Image) ggui.Size {
	if v.original.W > 0 && v.original.H > 0 {
		return v.original
	}
	if media.Size.W > 0 && media.Size.H > 0 {
		return media.Size
	}
	if media.Anim != nil {
		return ggui.Sz(float64(media.Anim.Natural.X), float64(media.Anim.Natural.Y))
	}
	if media.Img != nil {
		b := media.Img.Bounds()
		return ggui.Sz(float64(b.Dx()), float64(b.Dy()))
	}
	return ggui.Size{}
}

var (
	imageZoomIn    = ggui.MustChord("cmd+=")
	imageZoomOut   = ggui.MustChord("cmd+-")
	imageZoomReset = ggui.MustChord("cmd+0")
)

func (v *imageCanvas) zoomIn()                    { v.scale(1.25, v.rect.Center()) }
func (v *imageCanvas) zoomOut()                   { v.scale(.8, v.rect.Center()) }
func (v *imageCanvas) HandleKey(ev ggui.KeyEvent) { v.Keyboard(ev, nil) }
