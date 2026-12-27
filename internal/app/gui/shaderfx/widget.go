package shaderfx

import (
	"image"
	"image/color"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	uitheme "github.com/ironpark/ggui/ui/theme"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/guiprefs"
)

// Apply wraps child with an ordered chain of WGSL post-processing shaders read
// reactively from cfg. When no pass is active, child paints directly with zero
// offscreen layer overhead.
//
// cursor may be non-nil for terminal views to supply live cursor uniforms
// (current/previous rect, cell size, focus, color, and change timestamp).
func Apply(
	catalog *Catalog,
	cfg ggui.Readable[guiprefs.SurfaceShaders],
	catalogVersion ggui.Readable[int],
	cursor *CursorTracker,
	child ggui.Widget,
) ggui.Widget {
	if catalog == nil || cfg == nil {
		return child
	}
	return surface.Widget(&shaderView{
		catalog: catalog,
		cfg:     cfg,
		version: catalogVersion,
		cursor:  cursor,
		child:   child,
	})
}

type shaderView struct {
	catalog *Catalog
	cfg     ggui.Readable[guiprefs.SurfaceShaders]
	version ggui.Readable[int]
	cursor  *CursorTracker
	child   ggui.Widget

	epoch      time.Time
	lastTime   time.Time
	held       bool // the last frame's motion was paused
	frameIndex uint32
	repaired   bool
	// prevFrame retains the previous frame's rendered output ONLY while an
	// active pass reads previous(uv) (for example phosphor afterglow).
	prevFrame *ggfx.Image
	prevSize  image.Point
}

type resolvedPass struct {
	cs   *compiledShader
	pass guiprefs.ShaderPass
}

func (s *shaderView) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	return ggui.MeasureWidget(s.child, c, env)
}

func (s *shaderView) releasePrev() {
	if s.prevFrame != nil {
		s.prevFrame.Deallocate()
		s.prevFrame = nil
		s.prevSize = image.Point{}
	}
}

func (s *shaderView) Paint(dst *ggui.Canvas, r ggui.Rect) {
	cfg := signal.Get(s.cfg)
	if s.version != nil {
		_ = signal.Get(s.version)
	}
	if !cfg.Active() || dst == nil || dst.Image == nil || r.Empty() {
		s.releasePrev()
		dst.Paint(s.child, r)
		return
	}

	var active []resolvedPass
	var wantsAnim, wantsSpatial, wantsCursor, wantsPrev bool
	var maxCursorDur time.Duration
	for _, p := range cfg.Passes {
		if !p.Enabled || p.Shader == "" || p.Intensity <= 0 {
			continue
		}
		cs := s.catalog.resolve(p.Shader)
		if cs == nil || cs.shader == nil {
			continue
		}
		active = append(active, resolvedPass{cs: cs, pass: p})
		if p.Animate && cs.meta.Animated {
			wantsAnim = true
		}
		if cs.meta.Spatial {
			wantsSpatial = true
		}
		if cs.meta.UsesCursor {
			wantsCursor = true
			dur := cs.meta.CursorDuration
			if dur <= 0 {
				dur = CursorTrailWindow
			}
			if dur > maxCursorDur {
				maxCursorDur = dur
			}
		}
		if cs.meta.UsesPrevious {
			wantsPrev = true
		}
	}
	if len(active) == 0 {
		s.releasePrev()
		dst.Paint(s.child, r)
		return
	}
	// Endless motion rests where the window rests its own, as unfocused. What
	// a pass keeps of the frame before would then stay as it was, half faded,
	// so none is kept.
	held := wantsAnim && ggui.DecorativePaused()
	if held {
		wantsPrev = false
	}
	if !wantsPrev {
		s.releasePrev()
	}

	env := dst.Env()
	reduced := env.ReducedMotion()
	var csnap CursorSnapshot
	if wantsCursor && s.cursor != nil {
		csnap = s.cursor.Snapshot()
	}

	// Read ggui.Now() only when a pass genuinely animates (time-animated with
	// motion allowed and not held, or a cursor effect still within its declared
	// duration); otherwise read FrameTime() so static shaders consume zero idle frames.
	now := ggui.FrameTime()
	cursorAnim := wantsCursor && !reduced && csnap.AnimatingFor(now, maxCursorDur+60*time.Millisecond)
	if (wantsAnim && !reduced && !held) || cursorAnim {
		now = ggui.Now()
	}
	if s.epoch.IsZero() {
		s.epoch = now
	}
	// The time since a held frame is not the shader's: moving the epoch past
	// it goes on from where the motion stopped, and keeps a cursor's age.
	if s.held {
		s.epoch = s.epoch.Add(now.Sub(s.lastTime))
	}
	elapsed := float32(max(now.Sub(s.epoch).Seconds(), 0))
	dt := float32(0)
	if !s.lastTime.IsZero() && !s.held {
		if d := now.Sub(s.lastTime).Seconds(); d > 0 && d < 1 {
			dt = float32(d)
		}
	}
	s.lastTime, s.held = now, held
	if !held {
		s.frameIndex++
	}

	dst.Draws(r, 0)

	// If a spatial/warp shader is painted on a partial sub-rect damage pass
	// (e.g. terminal cursor blink), schedule one full-surface repaint so the
	// next frame has complete source pixels.
	phys := dst.Physical(r)
	vis := dst.Physical(dst.Visible(r))
	if wantsSpatial && !vis.Empty() && !vis.In(dst.Image.Bounds()) {
		if !s.repaired {
			s.repaired = true
			ggui.RepaintAll()
			ggui.WakeAt(now.Add(time.Millisecond))
		}
	} else {
		s.repaired = false
	}

	theme := uitheme.Of(env)
	dark := float32(0)
	accentCol := color.Color(theme.Primary)
	bgCol := color.Color(theme.Bg)
	if pal, ok := theme.Get(skin.Key); ok {
		if pal.Dark {
			dark = 1
		}
		if pal.AccentBright.A > 0 {
			accentCol = pal.AccentBright
		}
		if pal.Surface0.A > 0 {
			bgCol = pal.Surface0
		}
	} else if theme.Bg != nil {
		r0, g0, b0, _ := theme.Bg.RGBA()
		if (r0+g0+b0)/3 < 0x8000 {
			dark = 1
		}
	}
	accent := premulRGBA(accentCol)
	bg := premulRGBA(bgCol)
	scale := float32(dst.Scale())
	winFocused := ggui.WindowFocused()

	// A pass draws over the whole image it is given, and a Layer's reaches
	// past its Bounds: clipped, both are the surface alone.
	surf := dst.Clip(r)
	surf.Layer(ggui.LayerOptions{Bounds: r}, func(layer *ggui.Canvas) {
		layer.Paint(s.child, r)
		if layer.Image == nil || layer.Image == surf.Image || layer.Image.Bounds().Empty() {
			return
		}
		// Refresh cursor snapshot after child painted so cursor-reactive
		// shaders see this frame's exact cursor coordinates with zero lag.
		if wantsCursor && s.cursor != nil {
			csnap = s.cursor.Snapshot()
			if !reduced && csnap.AnimatingFor(now, maxCursorDur+60*time.Millisecond) && !cursorAnim {
				_ = ggui.Now()
			}
		}
		b := layer.Image.Bounds()
		sz := b.Size()
		if wantsPrev && s.prevSize != sz {
			s.releasePrev()
		}
		for _, rp := range active {
			passTime := elapsed
			if !rp.pass.Animate || reduced {
				// Keep cursor-reactive shaders' relative time working unless
				// reduced motion is enabled.
				if !rp.cs.meta.UsesCursor || reduced {
					passTime = 0
				}
			}
			var prevImg *ggfx.Image
			if rp.cs.meta.UsesPrevious && s.prevFrame != nil && s.prevSize == sz {
				prevImg = s.prevFrame
			}
			focused := winFocused
			if s.cursor != nil && csnap.Visible {
				focused = winFocused && csnap.Focused
			}
			u := buildUniforms(rp.cs, uniformInput{
				surfacePhys: phys,
				layerBounds: b,
				scale:       scale,
				timeSec:     passTime,
				deltaSec:    dt,
				intensity:   float32(rp.pass.Intensity),
				dark:        dark,
				focused:     focused,
				hasPrevious: prevImg != nil,
				frameIndex:  s.frameIndex,
				epoch:       s.epoch,
				cursor:      csnap,
				accent:      accent,
				background:  bg,
				dst:         dst,
			})
			layer.Layer(ggui.LayerOptions{Bounds: r}, func(out *ggui.Canvas) {
				if out.Image == nil || out.Image == layer.Image || out.Image.Bounds().Empty() {
					return
				}
				drawPass(out.Image, layer.Image, prevImg, rp.cs.shader, u)
				layer.Image.Clear()
			})
		}
		if wantsPrev && sz.X > 0 && sz.Y > 0 {
			if s.prevFrame == nil || s.prevSize != sz {
				s.releasePrev()
				s.prevFrame = ggfx.NewImageWithOptions(image.Rectangle{Max: sz}, &ggfx.NewImageOptions{Unmanaged: true})
				s.prevSize = sz
			}
			op := &ggfx.DrawImageOptions{Blend: ggfx.BlendCopy}
			s.prevFrame.DrawImage(layer.Image, op)
		}
	})
}

type uniformInput struct {
	surfacePhys image.Rectangle
	layerBounds image.Rectangle
	scale       float32
	timeSec     float32
	deltaSec    float32
	intensity   float32
	dark        float32
	focused     bool
	hasPrevious bool
	frameIndex  uint32
	epoch       time.Time
	cursor      CursorSnapshot
	accent      [4]float32
	background  [4]float32
	dst         *ggui.Canvas
}

func buildUniforms(cs *compiledShader, in uniformInput) *ggfx.Uniforms {
	if cs.mask == 0 {
		return nil
	}
	if cs.meta.TronCompat {
		return buildTronUniforms(cs, in)
	}
	return buildMakoUniforms(cs, in)
}

func buildMakoUniforms(cs *compiledShader, in uniformInput) *ggfx.Uniforms {
	u := cs.shader.NewUniforms()
	if cs.mask&uRect != 0 {
		u.SetSlice("rect", []float32{
			float32(in.surfacePhys.Min.X - in.layerBounds.Min.X),
			float32(in.surfacePhys.Min.Y - in.layerBounds.Min.Y),
			float32(max(in.surfacePhys.Dx(), 1)),
			float32(max(in.surfacePhys.Dy(), 1)),
		})
	}
	if cs.mask&uParams != 0 {
		u.SetSlice("params", []float32{
			in.timeSec,
			in.deltaSec,
			in.intensity,
			in.scale,
		})
	}
	if cs.mask&uFlags != 0 {
		hasCursor := float32(0)
		cursorTime := float32(-1000)
		if in.cursor.Visible {
			hasCursor = 1
			if !in.cursor.ChangedAt.IsZero() && !in.epoch.IsZero() {
				cursorTime = float32(in.cursor.ChangedAt.Sub(in.epoch).Seconds())
			}
		}
		u.SetSlice("flags", []float32{
			in.dark,
			hasCursor,
			cursorTime,
			float32(in.frameIndex),
		})
	}
	if cs.mask&uCursor != 0 {
		u.SetSlice("cursor", cursorRelativeRect(in.dst, in.cursor.Current, in.surfacePhys))
	}
	if cs.mask&uPrevCursor != 0 {
		u.SetSlice("prev_cursor", cursorRelativeRect(in.dst, in.cursor.Previous, in.surfacePhys))
	}
	if cs.mask&uCursorColor != 0 {
		c := premulRGBA(in.cursor.Color)
		u.SetSlice("cursor_color", c[:])
	}
	if cs.mask&uPrevCursorColor != 0 {
		c := premulRGBA(in.cursor.PrevColor)
		u.SetSlice("prev_cursor_color", c[:])
	}
	if cs.mask&uAccentColor != 0 {
		u.SetSlice("accent_color", in.accent[:])
	}
	return u
}

func buildTronUniforms(cs *compiledShader, in uniformInput) *ggfx.Uniforms {
	u := cs.shader.NewUniforms()
	surfW := float32(max(in.surfacePhys.Dx(), 1))
	surfH := float32(max(in.surfacePhys.Dy(), 1))
	if cs.mask&uTronMakoRect != 0 {
		u.SetSlice("mako_rect", []float32{
			float32(in.surfacePhys.Min.X - in.layerBounds.Min.X),
			float32(in.surfacePhys.Min.Y - in.layerBounds.Min.Y),
			surfW,
			surfH,
		})
	}
	if cs.mask&uTronMakoCtrl != 0 {
		hasPrev := float32(0)
		if in.hasPrevious {
			hasPrev = 1
		}
		u.SetSlice("mako_ctrl", []float32{in.intensity, hasPrev, in.scale, 0})
	}
	if cs.mask&uTronResolution != 0 {
		u.SetSlice("resolution", []float32{surfW, surfH})
	}
	if cs.mask&uTronTime != 0 {
		u.Set("time", in.timeSec)
	}
	if cs.mask&uTronFrame != 0 {
		u.Set("frame", in.frameIndex)
	}
	if cs.mask&uTronCursor != 0 {
		if in.cursor.Visible {
			u.SetSlice("cursor", cursorRelativeRect(in.dst, in.cursor.Current, in.surfacePhys))
		} else {
			u.SetSlice("cursor", []float32{0, 0, 0, 0})
		}
	}
	if cs.mask&uTronPrevCursor != 0 {
		if in.cursor.Visible && !in.cursor.Previous.Empty() {
			u.SetSlice("previous_cursor", cursorRelativeRect(in.dst, in.cursor.Previous, in.surfacePhys))
		} else {
			u.SetSlice("previous_cursor", []float32{0, 0, 0, 0})
		}
	}
	if cs.mask&uTronCellSize != 0 {
		cw := float32(in.cursor.CellSize.W) * in.scale
		ch := float32(in.cursor.CellSize.H) * in.scale
		if cw <= 0 {
			cw = 8 * in.scale
		}
		if ch <= 0 {
			ch = 16 * in.scale
		}
		u.SetSlice("cell_size", []float32{cw, ch})
	}
	if cs.mask&uTronFocused != 0 {
		f := float32(0)
		if in.focused {
			f = 1
		}
		u.Set("focused", f)
	}
	if cs.mask&uTronBackground != 0 {
		u.SetSlice("background", in.background[:])
	}
	if cs.mask&uTronCursorChangeTime != 0 {
		cursorTime := float32(-1000)
		if in.cursor.Visible && !in.cursor.ChangedAt.IsZero() && !in.epoch.IsZero() {
			cursorTime = float32(in.cursor.ChangedAt.Sub(in.epoch).Seconds())
		}
		u.Set("cursor_change_time", cursorTime)
	}
	return u
}

func cursorRelativeRect(dst *ggui.Canvas, r ggui.Rect, surfacePhys image.Rectangle) []float32 {
	if dst == nil || r.Empty() {
		return []float32{0, 0, 0, 0}
	}
	pr := dst.Physical(r)
	return []float32{
		float32(pr.Min.X - surfacePhys.Min.X),
		float32(pr.Min.Y - surfacePhys.Min.Y),
		float32(max(pr.Dx(), 0)),
		float32(max(pr.Dy(), 0)),
	}
}

func drawPass(out, src, prev *ggfx.Image, shader *ggfx.Shader, u *ggfx.Uniforms) {
	op := &ggfx.DrawRectShaderOptions{Uniforms: u, Blend: ggfx.BlendCopy}
	op.Images[0] = src
	if prev != nil {
		op.Images[1] = prev
	}
	b := out.Bounds()
	op.GeoM.Translate(float64(b.Min.X), float64(b.Min.Y))
	out.DrawRectShader(b.Dx(), b.Dy(), shader, op)
}

func premulRGBA(c color.Color) [4]float32 {
	if c == nil {
		return [4]float32{0, 0, 0, 0}
	}
	r, g, b, a := c.RGBA()
	return [4]float32{
		float32(r) / 0xffff,
		float32(g) / 0xffff,
		float32(b) / 0xffff,
		float32(a) / 0xffff,
	}
}
