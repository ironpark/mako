package gui

import (
	"slices"
	"sync"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
)

type backdropOverlay struct {
	Enabled bool   `json:"enabled"`
	Mode    string `json:"mode"`
}

// In shader order. Normal is the canvas's ordinary source-over operation.
var backdropModes = []string{"normal", "multiply", "screen", "overlay", "soft-light", "darken", "lighten", "difference"}

// Fixed-function GPU blend states for modes that do not need to sample the
// destination framebuffer as a shader texture, avoiding an offscreen layer.
//
// For premultiplied source (S_k, a_k) = opacity * (S, a_s) and destination
// (B, a_b):
//   - screen:   out_rgb = S_k + B*(1 - S_k),         out_a = a_k + a_b*(1 - a_k)
//     (exact W3C screen compositing for every a_b in [0, 1])
//   - multiply: out_rgb = S_k*B + B*(1 - a_k),       out_a = a_k + a_b*(1 - a_k)
//     (exact W3C multiply compositing over Mako's opaque surfaces, a_b == 1)
var (
	backdropBlendMultiply = ggfx.Blend{
		BlendFactorSourceRGB:        ggfx.BlendFactorDestinationColor,
		BlendFactorDestinationRGB:   ggfx.BlendFactorOneMinusSourceAlpha,
		BlendOperationRGB:           ggfx.BlendOperationAdd,
		BlendFactorSourceAlpha:      ggfx.BlendFactorOne,
		BlendFactorDestinationAlpha: ggfx.BlendFactorOneMinusSourceAlpha,
		BlendOperationAlpha:         ggfx.BlendOperationAdd,
	}
	backdropBlendScreen = ggfx.Blend{
		BlendFactorSourceRGB:        ggfx.BlendFactorOne,
		BlendFactorDestinationRGB:   ggfx.BlendFactorOneMinusSourceColor,
		BlendOperationRGB:           ggfx.BlendOperationAdd,
		BlendFactorSourceAlpha:      ggfx.BlendFactorOne,
		BlendFactorDestinationAlpha: ggfx.BlendFactorOneMinusSourceAlpha,
		BlendOperationAlpha:         ggfx.BlendOperationAdd,
	}
)

func overlayHardwareBlend(mode int) (ggfx.Blend, bool) {
	switch mode {
	case 1:
		return backdropBlendMultiply, true
	case 2:
		return backdropBlendScreen, true
	default:
		return ggfx.Blend{}, false
	}
}

// Paint the child once, preserving its input regions. When ready carries the
// decoded backdrop texture, normal, multiply, and screen overlays draw directly
// with zero offscreen layers (fixed-function GPU blend states) and remaining
// shader blend modes use a single clipped layer instead of nested full-window
// src + result layers. A screen that cannot be sampled still needs an
// intermediate layer for shader-only blend modes.
func paintImageOverlay(dst *ggui.Canvas, r ggui.Rect, child, picture ggui.Widget, ready *backdropReady, mode string, opacity float64) {
	index := slices.Index(backdropModes, mode)
	if dst == nil || dst.Image == nil || opacity <= 0 {
		dst.Paint(child, r)
		if opacity > 0 {
			dst.Paint(picture, r)
		}
		return
	}
	if ready != nil {
		if ready.tex == nil || ready.natural.W <= 0 || ready.natural.H <= 0 {
			// Still loading or failed to decode: paint child without allocating
			// unused full-window overlay layers.
			dst.Paint(child, r)
			return
		}
		if index <= 0 {
			dst.Paint(child, r)
			paintBackdropDirect(dst, r, ready.tex, ready.b, ready.natural, opacity)
			return
		}
		room := ready.b.room(r)
		if room.Empty() {
			dst.Paint(child, r)
			return
		}
		at := ready.b.place(ready.natural, room)
		cover := room.Intersect(r)
		if ready.b.Fit != "repeat" {
			cover = cover.Intersect(at)
		}
		if cover.Empty() {
			dst.Paint(child, r)
			return
		}
		if blend, ok := overlayHardwareBlend(index); ok {
			dst.Paint(child, r)
			compositeOverlayTexBlend(dst, cover, ready.tex, ready.b.Fit == "repeat", at, room, blend, opacity)
			return
		}
		if !dst.Image.CanBeSource() {
			dst.Layer(ggui.LayerOptions{Bounds: r}, func(layer *ggui.Canvas) {
				layer.Paint(child, r)
				compositeOverlayTex(layer, cover, ready.tex, ready.b.Fit == "repeat", at, room, index, opacity)
			})
			return
		}
		dst.Paint(child, r)
		compositeOverlayTex(dst, cover, ready.tex, ready.b.Fit == "repeat", at, room, index, opacity)
		return
	}
	if index > 0 && !dst.Image.CanBeSource() {
		dst.Layer(ggui.LayerOptions{Bounds: r}, func(layer *ggui.Canvas) {
			layer.Paint(child, r)
			compositeOverlay(layer, r, picture, index, opacity)
		})
		return
	}
	dst.Paint(child, r)
	compositeOverlay(dst, r, picture, index, opacity)
}

func compositeOverlayTexBlend(dst *ggui.Canvas, cover ggui.Rect, tex *ggfx.Image, repeat bool, at, room ggui.Rect, blend ggfx.Blend, opacity float64) {
	target := dst.Clip(cover)
	if target.Image == nil || target.Image.Bounds().Empty() || tex == nil || opacity <= 0 {
		return
	}
	srcB := tex.Bounds()
	sw, sh := float64(srcB.Dx()), float64(srcB.Dy())
	if sw <= 0 || sh <= 0 {
		return
	}
	drawTile := func(rect ggui.Rect) {
		if rect.Empty() || rect.Intersect(cover).Empty() {
			return
		}
		var op ggfx.DrawImageOptions
		op.Filter = ggfx.FilterLinear
		op.Blend = blend
		if opacity < 1 {
			op.ColorScale.ScaleAlpha(float32(opacity))
		}
		op.GeoM.Scale(rect.Size.W/sw, rect.Size.H/sh)
		op.GeoM.Concat(target.Geo(rect.Origin))
		target.Image.DrawImage(tex, &op)
	}
	if !repeat {
		drawTile(at)
		return
	}
	for tile := range tiles(at, room) {
		drawTile(tile)
	}
}

func compositeOverlayTex(dst *ggui.Canvas, cover ggui.Rect, tex *ggfx.Image, repeat bool, at, room ggui.Rect, mode int, opacity float64) {
	target := dst.Clip(cover)
	if target.Image == nil || target.Image.Bounds().Empty() {
		return
	}
	scale := dst.Scale()
	target.Layer(ggui.LayerOptions{Fade: 1 - opacity}, func(result *ggui.Canvas) {
		drawOverlayBlendTex(result.Image, target.Image, tex, mode, scale, at, room, repeat)
	})
}

func compositeOverlay(dst *ggui.Canvas, r ggui.Rect, picture ggui.Widget, mode int, opacity float64) {
	target := dst.Clip(r)
	if target.Image == nil || target.Image.Bounds().Empty() {
		return
	}
	if mode <= 0 && opacity >= 1 {
		target.Paint(picture, r)
		return
	}
	target.Layer(ggui.LayerOptions{Fade: 1 - opacity}, func(src *ggui.Canvas) {
		src.Paint(picture, r)
		if mode <= 0 {
			return
		}
		// The shader reads both layers, so write into a third texture. Replace
		// the picture with the result before the outer layer applies opacity.
		src.Layer(ggui.LayerOptions{}, func(result *ggui.Canvas) {
			drawOverlayBlend(result.Image, target.Image, src.Image, mode)
			src.Image.Clear()
		})
	})
}

func drawOverlayBlendTex(out, base, src *ggfx.Image, mode int, scale float64, at, room ggui.Rect, repeat bool) {
	b := out.Bounds()
	if b.Empty() || base == nil || src == nil {
		return
	}
	if base.Bounds() != b {
		base = base.SubImage(b).(*ggfx.Image)
		if base.Bounds().Empty() {
			return
		}
	}
	tileSz := at.Size
	if repeat {
		tileSz = tileSize(at, room)
	}
	if tileSz.W <= 0 || tileSz.H <= 0 || scale <= 0 {
		return
	}
	shader := overlayTexShader()
	u := shader.NewUniforms()
	baseMin := [2]float32{float32(b.Min.X), float32(b.Min.Y)}
	tileMin := [2]float32{float32(at.Origin.X * scale), float32(at.Origin.Y * scale)}
	tileSzPx := [2]float32{float32(tileSz.W * scale), float32(tileSz.H * scale)}
	u.SetSlice("base_min", baseMin[:])
	u.SetSlice("tile_min", tileMin[:])
	u.SetSlice("tile_size", tileSzPx[:])
	u.Set("mode", int32(mode))
	u.SetBool("repeat", repeat)

	x0, y0 := float32(b.Min.X), float32(b.Min.Y)
	x1, y1 := float32(b.Max.X), float32(b.Max.Y)
	vs := [4]ggfx.Vertex{
		{DstX: x0, DstY: y0, SrcX: x0, SrcY: y0, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX: x1, DstY: y0, SrcX: x1, SrcY: y0, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX: x0, DstY: y1, SrcX: x0, SrcY: y1, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
		{DstX: x1, DstY: y1, SrcX: x1, SrcY: y1, ColorR: 1, ColorG: 1, ColorB: 1, ColorA: 1},
	}
	is := [6]uint16{0, 1, 2, 1, 3, 2}
	op := &ggfx.DrawTrianglesShaderOptions{Uniforms: u, Blend: ggfx.BlendCopy}
	op.Images[0], op.Images[1] = base, src
	out.DrawTrianglesShader(vs[:], is[:], shader, op)
}

func drawOverlayBlend(out, base, src *ggfx.Image, mode int) {
	shader := overlayShader()
	u := shader.NewUniforms()
	u.Set("mode", int32(mode))
	op := &ggfx.DrawRectShaderOptions{Uniforms: u, Blend: ggfx.BlendCopy}
	op.Images[0], op.Images[1] = base, src
	b := out.Bounds()
	op.GeoM.Translate(float64(b.Min.X), float64(b.Min.Y))
	out.DrawRectShader(b.Dx(), b.Dy(), shader, op)
}

var overlayShader = sync.OnceValue(func() *ggfx.Shader {
	shader, err := ggfx.NewShader([]byte(overlaySource))
	if err != nil {
		panic(err)
	}
	return shader
})

var overlayTexShader = sync.OnceValue(func() *ggfx.Shader {
	shader, err := ggfx.NewShader([]byte(overlayTexSource))
	if err != nil {
		panic(err)
	}
	return shader
})

// Work in straight colour, then premultiply the blended source. The
// canvas supplies the final source-over operation and the user's opacity.
const overlayBlendFn = `
fn blend(b: vec3f, s: vec3f, mode: i32) -> vec3f {
    let one = vec3f(1.0);
    if (mode == 1) { return b * s; }
    if (mode == 2) { return b + s - b * s; }
    if (mode == 3) {
        return select(2.0 * b * s, one - 2.0 * (one - b) * (one - s), b > vec3f(0.5));
    }
    if (mode == 4) {
        let d = select(((16.0 * b - vec3f(12.0)) * b + vec3f(4.0)) * b, sqrt(b), b > vec3f(0.25));
        return select(b - (one - 2.0 * s) * b * (one - b), b + (2.0 * s - one) * (d - b), s > vec3f(0.5));
    }
    if (mode == 5) { return min(b,s); }
    if (mode == 6) { return max(b,s); }
    return abs(b-s);
}
`

const overlaySource = `
struct Uniforms { mode: i32, }
@group(1) @binding(0) var<uniform> u: Uniforms;
` + overlayBlendFn + `
fn fragment(v: Vertex) -> vec4f {
    let base = src0_at(v.src_pos);
    let src = src1_at_from_src0(v.src_pos);
    if (src.a == 0.0 || base.a == 0.0) { return src; }
    let b = base.rgb / base.a;
    let s = src.rgb / src.a;
    return vec4f(mix(s, blend(b,s,u.mode), base.a) * src.a, src.a);
}
`

const overlayTexSource = `
struct Uniforms {
    base_min: vec2f,
    tile_min: vec2f,
    tile_size: vec2f,
    mode: i32,
    repeat: i32,
}
@group(1) @binding(0) var<uniform> u: Uniforms;
` + overlayBlendFn + `
fn sample_src1(pos: vec2f) -> vec4f {
    let origin = src1_origin();
    let size = src1_size();
    let hi = max(size - vec2f(1.0), vec2f(0.0));
    let f = pos - vec2f(0.5);
    var i0 = floor(f);
    var i1 = i0 + vec2f(1.0);
    let rate = f - i0;
    if (u.repeat != 0) {
        i0 = clamp(i0 - size * floor(i0 / size), vec2f(0.0), hi);
        i1 = clamp(i1 - size * floor(i1 / size), vec2f(0.0), hi);
    } else {
        i0 = clamp(i0, vec2f(0.0), hi);
        i1 = clamp(i1, vec2f(0.0), hi);
    }
    let half = vec2f(0.5);
    let c0 = src1_at(origin + i0 + half);
    let c1 = src1_at(origin + vec2f(i1.x, i0.y) + half);
    let c2 = src1_at(origin + vec2f(i0.x, i1.y) + half);
    let c3 = src1_at(origin + i1 + half);
    return mix(mix(c0, c1, rate.x), mix(c2, c3, rate.x), rate.y);
}
fn fragment(v: Vertex) -> vec4f {
    let base = src0_at(v.src_pos);
    let win_pos = (v.src_pos - src0_origin()) + u.base_min;
    var uv = (win_pos - u.tile_min) / u.tile_size;
    if (u.repeat != 0) {
        uv = fract(uv);
    } else if (uv.x < 0.0 || uv.y < 0.0 || uv.x > 1.0 || uv.y > 1.0) {
        return vec4f(0.0);
    }
    let src = sample_src1(uv * src1_size());
    if (src.a == 0.0 || base.a == 0.0) { return src; }
    let b = base.rgb / base.a;
    let s = src.rgb / src.a;
    return vec4f(mix(s, blend(b,s,u.mode), base.a) * src.a, src.a);
}
`
