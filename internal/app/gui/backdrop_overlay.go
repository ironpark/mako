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

// Paint the child once, preserving its input regions. A screen that cannot
// be sampled needs an intermediate layer only for non-normal blends.
func paintImageOverlay(dst *ggui.Canvas, r ggui.Rect, child, picture ggui.Widget, mode string, opacity float64) {
	index := slices.Index(backdropModes, mode)
	if dst == nil || dst.Image == nil || opacity <= 0 {
		dst.Paint(child, r)
		if opacity > 0 {
			dst.Paint(picture, r)
		}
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

func compositeOverlay(dst *ggui.Canvas, r ggui.Rect, picture ggui.Widget, mode int, opacity float64) {
	target := dst.Clip(r)
	if target.Image == nil || target.Image.Bounds().Empty() {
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

// Work in straight colour, then premultiply the blended source. The
// canvas supplies the final source-over operation and the user's opacity.
const overlaySource = `
struct Uniforms { mode: i32, }
@group(1) @binding(0) var<uniform> u: Uniforms;

fn blend(b: vec3f, s: vec3f) -> vec3f {
    let one = vec3f(1.0);
    if (u.mode == 1) { return b * s; }
    if (u.mode == 2) { return b + s - b * s; }
    if (u.mode == 3) {
        return select(2.0 * b * s, one - 2.0 * (one - b) * (one - s), b > vec3f(0.5));
    }
    if (u.mode == 4) {
        let d = select(((16.0 * b - vec3f(12.0)) * b + vec3f(4.0)) * b, sqrt(b), b > vec3f(0.25));
        return select(b - (one - 2.0 * s) * b * (one - b), b + (2.0 * s - one) * (d - b), s > vec3f(0.5));
    }
    if (u.mode == 5) { return min(b,s); }
    if (u.mode == 6) { return max(b,s); }
    return abs(b-s);
}
fn fragment(v: Vertex) -> vec4f {
    let base = src0_at(v.src_pos);
    let src = src1_at_from_src0(v.src_pos);
    if (src.a == 0.0 || base.a == 0.0) { return src; }
    let b = base.rgb / base.a;
    let s = src.rgb / src.a;
    return vec4f(mix(s, blend(b,s), base.a) * src.a, src.a);
}
`
