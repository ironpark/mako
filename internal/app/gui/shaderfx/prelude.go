// Package shaderfx compiles and composites WGSL post-processing shaders over
// ggui widget subtrees (terminals, chat views, and windows) using ggfx.
package shaderfx

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// makoPrelude is prepended to WGSL shaders that define fn fragment(v: Vertex)
// without declaring their own @group(1) uniform binding.
const makoPrelude = `
struct MakoUniforms {
	// Surface rect relative to src0_origin() in physical pixels: (origin.x, origin.y, width, height)
	rect: vec4f,
	// (time_seconds, delta_seconds, intensity [0..1], scale_factor)
	params: vec4f,
	// (dark_mode [0|1], has_cursor [0|1], cursor_time_seconds, frame_index)
	flags: vec4f,
	// Current terminal cursor in physical pixels relative to rect.xy: (x, y, width, height)
	cursor: vec4f,
	// Previous terminal cursor in physical pixels relative to rect.xy: (x, y, width, height)
	prev_cursor: vec4f,
	// Current cursor premultiplied RGBA color
	cursor_color: vec4f,
	// Previous cursor premultiplied RGBA color
	prev_cursor_color: vec4f,
	// Active theme accent RGBA color
	accent_color: vec4f,
}
@group(1) @binding(0) var<uniform> mako: MakoUniforms;

// surface_pos returns the fragment's position in physical pixels relative to
// the target surface's top-left corner.
fn surface_pos(v: Vertex) -> vec2f {
	return (v.src_pos - src0_origin()) - mako.rect.xy;
}

// surface_uv returns the fragment's normalized [0, 1] coordinate across the surface.
fn surface_uv(v: Vertex) -> vec2f {
	return surface_pos(v) / max(mako.rect.zw, vec2f(1.0));
}

// uv_to_src0 converts a normalized surface UV in [0, 1] into src0 texture pixels.
fn uv_to_src0(uv: vec2f) -> vec2f {
	return src0_origin() + mako.rect.xy + uv * mako.rect.zw;
}

// sample_pixel returns the exact source pixel at surface-local physical offset p.
fn sample_pixel(p: vec2f) -> vec4f {
	return src0_at(src0_origin() + mako.rect.xy + p);
}

// sample_bilinear_clamp samples src0 bilinearly at texture-pixel coordinate p, clamped
// to the valid src0 bounds so neighborhood filters never bleed transparent fringes.
fn sample_bilinear_clamp(p: vec2f) -> vec4f {
	let lo = src0_origin() + vec2f(0.5);
	let hi = src0_origin() + max(src0_size() - vec2f(0.5), vec2f(0.5));
	let q = clamp(p, lo, hi) - vec2f(0.5);
	let base = floor(q);
	let f = clamp(q - base, vec2f(0.0), vec2f(1.0));
	let p00 = clamp(base + vec2f(0.5), lo, hi);
	let p10 = clamp(base + vec2f(1.5, 0.5), lo, hi);
	let p01 = clamp(base + vec2f(0.5, 1.5), lo, hi);
	let p11 = clamp(base + vec2f(1.5, 1.5), lo, hi);
	let top = mix(src0_at(p00), src0_at(p10), f.x);
	let bot = mix(src0_at(p01), src0_at(p11), f.x);
	return mix(top, bot, f.y);
}

// sample_surface bilinearly samples the rendered surface at normalized UV in [0, 1],
// returning transparent black outside [0, 1].
fn sample_surface(uv: vec2f) -> vec4f {
	if (uv.x < 0.0 || uv.x > 1.0 || uv.y < 0.0 || uv.y > 1.0) {
		return vec4f(0.0);
	}
	return sample_bilinear_clamp(uv_to_src0(uv));
}

// sample_surface_clamp bilinearly samples the rendered surface at normalized UV,
// clamping out-of-range coordinates to the edge pixels.
fn sample_surface_clamp(uv: vec2f) -> vec4f {
	return sample_bilinear_clamp(uv_to_src0(clamp(uv, vec2f(0.0), vec2f(1.0))));
}

// cursor_uv returns the current terminal cursor rect (x, y, w, h) in normalized [0, 1] UVs.
fn cursor_uv() -> vec4f {
	let inv = 1.0 / max(mako.rect.zw, vec2f(1.0));
	return vec4f(mako.cursor.xy * inv, mako.cursor.zw * inv);
}

// prev_cursor_uv returns the previous terminal cursor rect (x, y, w, h) in normalized [0, 1] UVs.
fn prev_cursor_uv() -> vec4f {
	let inv = 1.0 / max(mako.rect.zw, vec2f(1.0));
	return vec4f(mako.prev_cursor.xy * inv, mako.prev_cursor.zw * inv);
}

// time_since_cursor_move returns elapsed seconds since the terminal cursor last moved.
fn time_since_cursor_move() -> f32 {
	return max(mako.params.x - mako.flags.z, 0.0);
}
`

// tronCompatPrelude adapts tron-terminal WGSL shaders (defining
// `fn shade(uv: vec2<f32>, frag_coord: vec2<f32>) -> vec4<f32>`) directly onto
// ggfx without requiring any rewrite of the shader body.
const tronCompatPrelude = `
struct TronUniforms {
	// Surface rect relative to src0_origin() in physical pixels: (origin.x, origin.y, width, height)
	mako_rect: vec4<f32>,
	// (intensity [0..1], has_previous [0|1], scale, _pad)
	mako_ctrl: vec4<f32>,
	// Surface size in physical pixels.
	resolution: vec2<f32>,
	// Seconds since effect started.
	time: f32,
	// Frames rendered since the shader chain started.
	frame: u32,
	// Cursor rectangle in surface-local physical pixels: x, y, width, height. Zero size when hidden.
	cursor: vec4<f32>,
	// Cell size in physical pixels.
	cell_size: vec2<f32>,
	// 1.0 when the window/surface is focused.
	focused: f32,
	_padding: f32,
	// Background color, premultiplied.
	background: vec4<f32>,
	// Cursor rectangle before the last cursor change.
	previous_cursor: vec4<f32>,
	// Value of time when the cursor rectangle last changed.
	cursor_change_time: f32,
	scene: u32,
	progress: f32,
	progress_state: u32,
	params: vec4<f32>,
}
@group(1) @binding(0) var<uniform> tron: TronUniforms;

fn mako_tron_bilinear_src0(p: vec2<f32>) -> vec4<f32> {
	let lo = src0_origin() + vec2<f32>(0.5);
	let hi = src0_origin() + max(src0_size() - vec2<f32>(0.5), vec2<f32>(0.5));
	let q = clamp(p, lo, hi) - vec2<f32>(0.5);
	let base = floor(q);
	let f = clamp(q - base, vec2<f32>(0.0), vec2<f32>(1.0));
	let p00 = clamp(base + vec2<f32>(0.5), lo, hi);
	let p10 = clamp(base + vec2<f32>(1.5, 0.5), lo, hi);
	let p01 = clamp(base + vec2<f32>(0.5, 1.5), lo, hi);
	let p11 = clamp(base + vec2<f32>(1.5, 1.5), lo, hi);
	let top = mix(src0_at(p00), src0_at(p10), f.x);
	let bot = mix(src0_at(p01), src0_at(p11), f.x);
	return mix(top, bot, f.y);
}

fn mako_tron_bilinear_src1(p: vec2<f32>) -> vec4<f32> {
	let lo = src1_origin() + vec2<f32>(0.5);
	let hi = src1_origin() + max(src1_size() - vec2<f32>(0.5), vec2<f32>(0.5));
	let q = clamp(p, lo, hi) - vec2<f32>(0.5);
	let base = floor(q);
	let f = clamp(q - base, vec2<f32>(0.0), vec2<f32>(1.0));
	let p00 = clamp(base + vec2<f32>(0.5), lo, hi);
	let p10 = clamp(base + vec2<f32>(1.5, 0.5), lo, hi);
	let p01 = clamp(base + vec2<f32>(0.5, 1.5), lo, hi);
	let p11 = clamp(base + vec2<f32>(1.5, 1.5), lo, hi);
	let top = mix(src1_at(p00), src1_at(p10), f.x);
	let bot = mix(src1_at(p01), src1_at(p11), f.x);
	return mix(top, bot, f.y);
}

fn terminal(uv: vec2<f32>) -> vec4<f32> {
	let cuv = clamp(uv, vec2<f32>(0.0), vec2<f32>(1.0));
	return mako_tron_bilinear_src0(src0_origin() + tron.mako_rect.xy + cuv * tron.mako_rect.zw);
}

fn previous(uv: vec2<f32>) -> vec4<f32> {
	if (tron.mako_ctrl.y < 0.5) {
		return vec4<f32>(0.0);
	}
	let cuv = clamp(uv, vec2<f32>(0.0), vec2<f32>(1.0));
	return mako_tron_bilinear_src1(src1_origin() + cuv * src1_size());
}
`

const tronCompatBlurPlain = `
fn mako_tron_blur_tap(uv: vec2<f32>) -> vec4<f32> {
	return terminal(uv);
}
`

const tronCompatBlurWithSource = `
fn mako_tron_blur_tap(uv: vec2<f32>) -> vec4<f32> {
	return blur_source(terminal(uv));
}
`

const tronCompatBlurBody = `
fn terminal_blur(uv: vec2<f32>, radius: f32) -> vec4<f32> {
	let r = max(radius, 1.0);
	let step = r / max(tron.mako_rect.zw, vec2<f32>(1.0));
	let half_step = step * 0.5;
	var acc = mako_tron_blur_tap(uv) * 0.20;
	acc += mako_tron_blur_tap(uv + vec2<f32>( half_step.x, 0.0)) * 0.10;
	acc += mako_tron_blur_tap(uv + vec2<f32>(-half_step.x, 0.0)) * 0.10;
	acc += mako_tron_blur_tap(uv + vec2<f32>(0.0,  half_step.y)) * 0.10;
	acc += mako_tron_blur_tap(uv + vec2<f32>(0.0, -half_step.y)) * 0.10;
	acc += mako_tron_blur_tap(uv + vec2<f32>( step.x, 0.0)) * 0.05;
	acc += mako_tron_blur_tap(uv + vec2<f32>(-step.x, 0.0)) * 0.05;
	acc += mako_tron_blur_tap(uv + vec2<f32>(0.0,  step.y)) * 0.05;
	acc += mako_tron_blur_tap(uv + vec2<f32>(0.0, -step.y)) * 0.05;
	acc += mako_tron_blur_tap(uv + vec2<f32>( step.x,  step.y) * 0.7071) * 0.05;
	acc += mako_tron_blur_tap(uv + vec2<f32>(-step.x,  step.y) * 0.7071) * 0.05;
	acc += mako_tron_blur_tap(uv + vec2<f32>( step.x, -step.y) * 0.7071) * 0.05;
	acc += mako_tron_blur_tap(uv + vec2<f32>(-step.x, -step.y) * 0.7071) * 0.05;
	return acc;
}
`

const tronCompatEpilogue = `
fn fragment(v: Vertex) -> vec4<f32> {
	let frag_coord = (v.src_pos - src0_origin()) - tron.mako_rect.xy;
	let uv = frag_coord / max(tron.mako_rect.zw, vec2<f32>(1.0));
	let base = src0_at(v.src_pos);
	let shaded = shade(uv, frag_coord);
	let out_alpha = min(shaded.a, max(base.a, max(shaded.r, max(shaded.g, shaded.b))));
	let premul = vec4<f32>(min(shaded.rgb, vec3<f32>(out_alpha)), out_alpha);
	return mix(base, premul, clamp(tron.mako_ctrl.x, 0.0, 1.0));
}
`

// Metadata describes parsed comment directives and inferred runtime traits of a WGSL shader.
type Metadata struct {
	Name           string
	Description    string
	Animated       bool          // reads continuous time/frame or declares // @animated
	Spatial        bool          // samples neighbors/warped coordinates or declares // @spatial
	UsesCursor     bool          // reads terminal cursor uniforms or declares // @cursor
	UsesPrevious   bool          // reads previous(uv) frame buffer (e.g. phosphor afterglow)
	TronCompat     bool          // shader uses tron-terminal fn shade(uv, frag_coord) convention
	HasBlurSource  bool          // tron shader defines fn blur_source(color)
	RawUniforms    bool          // shader declares its own @group(1) binding (skip prelude)
	CursorDuration time.Duration // optional TRON_CURSOR_DURATION for cursor-reactive shaders
}

var (
	reGroup1Binding   = regexp.MustCompile(`@group\s*\(\s*1\s*\)`)
	reDirective       = regexp.MustCompile(`^\s*//\s*@([a-zA-Z0-9_-]+)(?:\s+(.*))?$`)
	reTronShadeFn     = regexp.MustCompile(`\bfn\s+shade\s*\(`)
	reFragmentFn      = regexp.MustCompile(`\bfn\s+fragment\s*\(`)
	reBlurSourceFn    = regexp.MustCompile(`\bfn\s+blur_source\s*\(`)
	reCursorDuration  = regexp.MustCompile(`const\s+TRON_CURSOR_DURATION\s*:\s*f32\s*=\s*([0-9]+(?:\.[0-9]+)?)\s*;`)
	rePreviousCall    = regexp.MustCompile(`\bprevious\s*\(`)
	reTerminalBlurCal = regexp.MustCompile(`\bterminal_blur\s*\(`)
)

// ParseMetadata inspects WGSL source comments and uniform references to infer
// display metadata and runtime scheduling requirements.
func ParseMetadata(src string) Metadata {
	var md Metadata
	md.RawUniforms = reGroup1Binding.MatchString(src)
	md.TronCompat = !md.RawUniforms && reTronShadeFn.MatchString(src) && !reFragmentFn.MatchString(src)
	md.HasBlurSource = md.TronCompat && reBlurSourceFn.MatchString(src)
	md.UsesPrevious = md.TronCompat && rePreviousCall.MatchString(src)

	if m := reCursorDuration.FindStringSubmatch(src); len(m) == 2 {
		if sec, err := strconv.ParseFloat(m[1], 64); err == nil && sec > 0 && sec <= 10 {
			md.CursorDuration = time.Duration(sec * float64(time.Second))
		}
	}

	var sawAnimated, sawSpatial, sawCursor bool
	for line := range strings.SplitSeq(src, "\n") {
		m := reDirective.FindStringSubmatch(line)
		if len(m) == 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(m[1]))
		val := strings.TrimSpace(m[2])
		switch key {
		case "name":
			if val != "" && md.Name == "" {
				md.Name = val
			}
		case "description", "desc":
			if val != "" && md.Description == "" {
				md.Description = val
			}
		case "animated", "animate":
			sawAnimated = true
			md.Animated = parseDirectiveBool(val, true)
		case "spatial", "fullframe":
			sawSpatial = true
			md.Spatial = parseDirectiveBool(val, true)
		case "cursor":
			sawCursor = true
			md.UsesCursor = parseDirectiveBool(val, true)
		}
	}

	if !sawCursor {
		if md.TronCompat {
			md.UsesCursor = strings.Contains(src, "tron.cursor") ||
				strings.Contains(src, "tron.previous_cursor") ||
				strings.Contains(src, "tron.cursor_change_time")
		} else {
			md.UsesCursor = strings.Contains(src, "mako.cursor") ||
				strings.Contains(src, "mako.prev_cursor") ||
				strings.Contains(src, "cursor_uv(") ||
				strings.Contains(src, "prev_cursor_uv(") ||
				strings.Contains(src, "time_since_cursor_move(")
		}
	}
	if !sawAnimated {
		if md.TronCompat {
			// Cursor-only tron shaders declare TRON_CURSOR_DURATION and read tron.time
			// solely to compute elapsed time since tron.cursor_change_time; they animate
			// on cursor movement rather than continuously at 60fps.
			if md.CursorDuration > 0 && md.UsesCursor {
				md.Animated = false
			} else {
				md.Animated = strings.Contains(src, "tron.time") ||
					strings.Contains(src, "tron.frame") ||
					md.UsesPrevious
			}
		} else {
			md.Animated = strings.Contains(src, "mako.params.x") ||
				strings.Contains(src, "mako.params.y") ||
				strings.Contains(src, "mako.flags.w")
		}
	}
	if !sawSpatial {
		if md.TronCompat {
			md.Spatial = true
		} else {
			md.Spatial = strings.Contains(src, "sample_surface") ||
				strings.Contains(src, "sample_bilinear") ||
				strings.Contains(src, "sample_pixel") ||
				md.UsesCursor
		}
	}
	return md
}

func parseDirectiveBool(val string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "", "true", "1", "yes", "on":
		return def
	case "false", "0", "no", "off":
		return false
	default:
		return def
	}
}

// WrapSource prepends the matching WGSL prelude (Mako or tron-terminal compatibility)
// unless the shader declares its own @group(1) uniform block.
func WrapSource(src string) string {
	if reGroup1Binding.MatchString(src) {
		return src
	}
	if reTronShadeFn.MatchString(src) && !reFragmentFn.MatchString(src) {
		var b strings.Builder
		b.WriteString(tronCompatPrelude)
		b.WriteByte('\n')
		b.WriteString(src)
		b.WriteByte('\n')
		if reTerminalBlurCal.MatchString(src) {
			if reBlurSourceFn.MatchString(src) {
				b.WriteString(tronCompatBlurWithSource)
			} else {
				b.WriteString(tronCompatBlurPlain)
			}
			b.WriteString(tronCompatBlurBody)
		}
		b.WriteString(tronCompatEpilogue)
		return b.String()
	}
	return makoPrelude + "\n" + src
}
