package shaderfx

import (
	"embed"
	"fmt"
)

//go:embed presets/*.wgsl
var embeddedPresetsFS embed.FS

func mustEmbeddedPreset(filename string) string {
	b, err := embeddedPresetsFS.ReadFile("presets/" + filename)
	if err != nil {
		panic(fmt.Sprintf("shaderfx: missing embedded preset %q: %v", filename, err))
	}
	return string(b)
}

// Preset describes a built-in WGSL shader bundled with Mako.
type Preset struct {
	ID          string
	Name        string
	Description string
	Category    string
	DefaultAnim bool
	Source      string
}

// BuiltinPresets returns all built-in shader presets in display order.
func BuiltinPresets() []Preset {
	out := make([]Preset, len(builtinPresets))
	copy(out, builtinPresets)
	return out
}

// PresetByID returns the built-in preset with id, if any.
func PresetByID(id string) (Preset, bool) {
	for _, p := range builtinPresets {
		if p.ID == id {
			return p, true
		}
	}
	return Preset{}, false
}

// SampleCustomShader is written when a user creates a starter WGSL file in ~/.mako/shaders/.
const SampleCustomShader = `// @name Custom Warm Glow
// @description Example Mako WGSL post-processing shader. Edit and click Reload in Settings ▸ Appearance.
// @animated true
// @spatial true
//
// Both Mako WGSL (fn fragment(v: Vertex) -> vec4f) and tron-terminal WGSL
// (fn shade(uv: vec2<f32>, frag_coord: vec2<f32>) -> vec4<f32>) are supported!
//
// Available Mako prelude uniforms & helpers:
//   mako.rect              vec4f(origin.x, origin.y, width, height) in physical pixels
//   mako.params            vec4f(time_sec, delta_sec, intensity [0..1], dpi_scale)
//   mako.flags             vec4f(dark_mode, has_cursor, cursor_change_time, frame_index)
//   mako.cursor            vec4f(x, y, w, h) current terminal cursor (physical px)
//   mako.prev_cursor       vec4f(x, y, w, h) previous terminal cursor (physical px)
//   mako.cursor_color      vec4f premultiplied cursor RGBA
//   mako.prev_cursor_color vec4f premultiplied previous cursor RGBA
//   mako.accent_color      vec4f active theme accent RGBA
//
//   surface_pos(v)             -> vec2f pixel position inside surface
//   surface_uv(v)              -> vec2f normalized [0, 1] UV inside surface
//   sample_surface(uv)         -> vec4f bilinear sample (transparent outside [0, 1])
//   sample_surface_clamp(uv)   -> vec4f bilinear sample clamped to edge
//   sample_pixel(p)            -> vec4f exact sample at surface-local pixel p
//   cursor_uv() / prev_cursor_uv() / time_since_cursor_move()

fn fragment(v: Vertex) -> vec4f {
	let uv = surface_uv(v);
	let base = src0_at(v.src_pos);
	let strength = mako.params.z;
	let pulse = 0.5 + 0.5 * sin(mako.params.x * 1.6);
	let centered = uv - vec2f(0.5);
	let vig = clamp(1.0 - dot(centered, centered) * (0.45 * strength), 0.25, 1.0);
	let warm = vec3f(1.0 + 0.06 * strength * pulse, 1.0, 1.0 - 0.05 * strength);
	return vec4f(base.rgb * warm * vig, base.a);
}
`

var builtinPresets = []Preset{
	// --- CRT & Retro ---
	{
		ID:          "crt",
		Name:        "CRT",
		Category:    "CRT & Retro",
		Description: "Classic CRT barrel distortion, scanlines, and edge vignette.",
		DefaultAnim: false,
		Source:      mustEmbeddedPreset("crt.wgsl"),
	},
	{
		ID:          "bettercrt",
		Name:        "Better CRT",
		Category:    "CRT & Retro",
		Description: "Curved CRT glass with phosphor scanlines, shadow mask, and subtle reflection.",
		DefaultAnim: false,
		Source:      mustEmbeddedPreset("bettercrt.wgsl"),
	},
	{
		ID:          "crt_lottes",
		Name:        "CRT Lottes",
		Category:    "CRT & Retro",
		Description: "Timothy Lottes CRT beam scanlines and aperture grille emulation.",
		DefaultAnim: false,
		Source:      mustEmbeddedPreset("crt-lottes.wgsl"),
	},
	{
		ID:          "in_game_crt",
		Name:        "In-Game CRT",
		Category:    "CRT & Retro",
		Description: "Arcade CRT monitor with curvature, bloom, noise, and scanlines.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("in-game-crt.wgsl"),
	},
	{
		ID:          "retro_terminal",
		Name:        "Retro Terminal",
		Category:    "CRT & Retro",
		Description: "Vintage curved monochrome CRT terminal display.",
		DefaultAnim: false,
		Source:      mustEmbeddedPreset("retro-terminal.wgsl"),
	},
	{
		ID:          "tft",
		Name:        "TFT LCD",
		Category:    "CRT & Retro",
		Description: "Sub-pixel RGB LCD matrix grid.",
		DefaultAnim: false,
		Source:      mustEmbeddedPreset("tft.wgsl"),
	},
	{
		ID:          "scanlines",
		Name:        "Scanlines",
		Category:    "CRT & Retro",
		Description: "Crisp horizontal scanlines with optional subtle rolling refresh bar and no geometric distortion.",
		DefaultAnim: false,
		Source: `// @name Scanlines
// @animated true
// @spatial false
fn fragment(v: Vertex) -> vec4f {
	let base = src0_at(v.src_pos);
	let s = clamp(mako.params.z, 0.0, 1.0);
	let p = surface_pos(v);
	let uv = surface_uv(v);
	let pitch = max(2.0 * mako.params.w, 2.0);
	let wave = 0.5 + 0.5 * sin((p.y / pitch) * 6.2831853);
	let scan = 1.0 - (0.28 * s) * (1.0 - wave);
	let t = mako.params.x;
	let sweep = 1.0 + (0.045 * s) * exp(-pow(fract(uv.y - t * 0.18) - 0.5, 2.0) * 90.0);
	return vec4f(base.rgb * scan * sweep, base.a);
}
`,
	},
	{
		ID:          "retro_green",
		Name:        "Retro Green Phosphor",
		Category:    "CRT & Retro",
		Description: "Classic P31 monochrome green terminal look with subtle scanlines.",
		DefaultAnim: false,
		Source: `// @name Retro Green Phosphor
// @animated false
// @spatial false
fn fragment(v: Vertex) -> vec4f {
	let base = src0_at(v.src_pos);
	let s = clamp(mako.params.z, 0.0, 1.0);
	let p = surface_pos(v);
	let lum = dot(base.rgb, vec3f(0.299, 0.587, 0.114));
	let mono = vec3f(lum * 0.24, min(lum * 1.18, 1.0), lum * 0.36);
	let pitch = max(2.0 * mako.params.w, 2.0);
	let scan = 1.0 - (0.14 * s) * (0.5 - 0.5 * sin((p.y / pitch) * 6.2831853));
	let out_rgb = mix(base.rgb, mono, s) * scan;
	return vec4f(out_rgb, base.a);
}
`,
	},
	{
		ID:          "retro_amber",
		Name:        "Retro Amber Phosphor",
		Category:    "CRT & Retro",
		Description: "Warm P3 monochrome amber terminal grading with subtle scanlines.",
		DefaultAnim: false,
		Source: `// @name Retro Amber Phosphor
// @animated false
// @spatial false
fn fragment(v: Vertex) -> vec4f {
	let base = src0_at(v.src_pos);
	let s = clamp(mako.params.z, 0.0, 1.0);
	let p = surface_pos(v);
	let lum = dot(base.rgb, vec3f(0.299, 0.587, 0.114));
	let mono = vec3f(min(lum * 1.22, 1.0), lum * 0.76, lum * 0.16);
	let pitch = max(2.0 * mako.params.w, 2.0);
	let scan = 1.0 - (0.14 * s) * (0.5 - 0.5 * sin((p.y / pitch) * 6.2831853));
	let out_rgb = mix(base.rgb, mono, s) * scan;
	return vec4f(out_rgb, base.a);
}
`,
	},
	{
		ID:          "afterglow",
		Name:        "Phosphor Afterglow",
		Category:    "CRT & Retro",
		Description: "Phosphor persistence that softly fades text across frames.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("afterglow.wgsl"),
	},

	// --- Glow, Color & Lighting ---
	{
		ID:          "bloom",
		Name:        "Bloom",
		Category:    "Glow & Color",
		Description: "Neon phosphor glow around bright text and highlights.",
		DefaultAnim: false,
		Source:      mustEmbeddedPreset("bloom.wgsl"),
	},
	{
		ID:          "bloom_spiral",
		Name:        "Bloom Spiral",
		Category:    "Glow & Color",
		Description: "Soft wide luminance bloom over bright characters.",
		DefaultAnim: false,
		Source:      mustEmbeddedPreset("bloom-spiral.wgsl"),
	},
	{
		ID:          "chromatic",
		Name:        "Chromatic Aberration",
		Category:    "Glow & Color",
		Description: "Subtle red/blue lens fringe strongest toward the edges while keeping the center sharp.",
		DefaultAnim: false,
		Source: `// @name Chromatic Aberration
// @animated false
// @spatial true
fn fragment(v: Vertex) -> vec4f {
	let uv = surface_uv(v);
	let s = clamp(mako.params.z, 0.0, 1.0);
	let centered = uv - vec2f(0.5);
	let dist = length(centered);
	let shift = centered * (0.009 * s * (0.25 + dist));
	let r = sample_surface_clamp(uv + shift).r;
	let gSample = src0_at(v.src_pos);
	let b = sample_surface_clamp(uv - shift).b;
	return vec4f(r, gSample.g, b, gSample.a);
}
`,
	},
	{
		ID:          "vignette",
		Name:        "Film Vignette & Grain",
		Category:    "Glow & Color",
		Description: "Subtle edge darkening with organic film grain — suited for chat, terminals, or the whole window.",
		DefaultAnim: true,
		Source: `// @name Film Vignette & Grain
// @animated true
// @spatial false
fn hash12(p: vec2f) -> f32 {
	var p3 = fract(vec3f(p.xyx) * 0.1031);
	p3 += dot(p3, p3.yzx + vec3f(33.33));
	return fract((p3.x + p3.y) * p3.z);
}

fn fragment(v: Vertex) -> vec4f {
	let base = src0_at(v.src_pos);
	let uv = surface_uv(v);
	let s = clamp(mako.params.z, 0.0, 1.0);
	let centered = uv - vec2f(0.5);
	let vig = clamp(1.0 - dot(centered, centered) * (0.75 * s), 0.35, 1.0);
	let seed = surface_pos(v) + vec2f(floor(mako.params.x * 24.0) * 17.0);
	let grain = (hash12(seed) - 0.5) * (0.045 * s);
	let out_rgb = clamp(base.rgb * vig + vec3f(grain) * base.a, vec3f(0.0), vec3f(1.0));
	return vec4f(out_rgb, base.a);
}
`,
	},
	{
		ID:          "dither",
		Name:        "Ordered Dither",
		Category:    "Glow & Color",
		Description: "Bayer ordered dithering quantization for a retro low-color look.",
		DefaultAnim: false,
		Source:      mustEmbeddedPreset("dither.wgsl"),
	},
	{
		ID:          "negative",
		Name:        "Negative",
		Category:    "Glow & Color",
		Description: "Invert RGB colors across the surface.",
		DefaultAnim: false,
		Source:      mustEmbeddedPreset("negative.wgsl"),
	},
	{
		ID:          "spotlight",
		Name:        "Spotlight",
		Category:    "Glow & Color",
		Description: "Moving soft spotlight illuminating the surface.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("spotlight.wgsl"),
	},
	{
		ID:          "gradient_background",
		Name:        "Gradient Background",
		Category:    "Glow & Color",
		Description: "Rich static color gradient blended into dark background regions.",
		DefaultAnim: false,
		Source:      mustEmbeddedPreset("gradient-background.wgsl"),
	},
	{
		ID:          "animated_gradient",
		Name:        "Animated Gradient",
		Category:    "Glow & Color",
		Description: "Slowly shifting ambient color gradient behind dark text regions.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("animated-gradient-shader.wgsl"),
	},

	// --- Cursor FX (Terminal) ---
	{
		ID:          "cursor_glow",
		Name:        "Cursor Glow",
		Category:    "Cursor FX",
		Description: "Pulsing soft neon glow around the active terminal cursor.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("cursor-glow.wgsl"),
	},
	{
		ID:          "cursor_trail",
		Name:        "Cursor Trail",
		Category:    "Cursor FX",
		Description: "Clean fading smear connecting the previous and current terminal cursor.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("cursor-trail.wgsl"),
	},
	{
		ID:          "cursor_sweep",
		Name:        "Cursor Sweep",
		Category:    "Cursor FX",
		Description: "Trail that shrinks smoothly from the previous cursor position into the new one.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("cursor-sweep.wgsl"),
	},
	{
		ID:          "cursor_tail",
		Name:        "Cursor Tail",
		Category:    "Cursor FX",
		Description: "Tapered comet tail following rapid terminal cursor jumps.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("cursor-tail.wgsl"),
	},
	{
		ID:          "cursor_warp",
		Name:        "Cursor Warp",
		Category:    "Cursor FX",
		Description: "Elastic smear warping between the previous and current cursor positions.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("cursor-warp.wgsl"),
	},
	{
		ID:          "ripple_cursor",
		Name:        "Cursor Ripple",
		Category:    "Cursor FX",
		Description: "Expanding circular ripple ring emitted when the cursor moves.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("ripple-cursor.wgsl"),
	},
	{
		ID:          "ripple_rectangle_cursor",
		Name:        "Cursor Rectangle Ripple",
		Category:    "Cursor FX",
		Description: "Expanding rectangular outline pulse emitted from cursor movement.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("ripple-rectangle-cursor.wgsl"),
	},
	{
		ID:          "sonic_boom_cursor",
		Name:        "Cursor Sonic Boom",
		Category:    "Cursor FX",
		Description: "Sharp circular shockwave burst when jumping the cursor.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("sonic-boom-cursor.wgsl"),
	},
	{
		ID:          "rectangle_boom_cursor",
		Name:        "Cursor Rectangle Boom",
		Category:    "Cursor FX",
		Description: "Sharp rectangular shockwave burst when jumping the cursor.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("rectangle-boom-cursor.wgsl"),
	},
	{
		ID:          "party_sparks",
		Name:        "Cursor Party Sparks",
		Category:    "Cursor FX",
		Description: "Colorful spark burst emitted at the cursor when it moves.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("party-sparks.wgsl"),
	},

	// --- Distortion & Glitch ---
	{
		ID:          "glitchy",
		Name:        "Glitchy",
		Category:    "Distortion & Glitch",
		Description: "Periodic VHS tracking glitches and RGB horizontal splits.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("glitchy.wgsl"),
	},
	{
		ID:          "glow_rgbsplit_twitchy",
		Name:        "Twitchy RGB Glow",
		Category:    "Distortion & Glitch",
		Description: "Oklab text glow paired with twitchy RGB channel splits.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("glow-rgbsplit-twitchy.wgsl"),
	},
	{
		ID:          "sin_interference",
		Name:        "Sine Interference",
		Category:    "Distortion & Glitch",
		Description: "Rolling sinusoidal signal interference distortion.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("sin-interference.wgsl"),
	},
	{
		ID:          "drunkard",
		Name:        "Drunkard Sway",
		Category:    "Distortion & Glitch",
		Description: "Gentle double-vision sway distortion.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("drunkard.wgsl"),
	},
	{
		ID:          "water",
		Name:        "Water Ripples",
		Category:    "Distortion & Glitch",
		Description: "Subtle animated liquid surface ripples.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("water.wgsl"),
	},
	{
		ID:          "underwater",
		Name:        "Underwater Caustics",
		Category:    "Distortion & Glitch",
		Description: "Shimmering underwater light caustics and refraction.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("underwater.wgsl"),
	},

	// --- Ambient Backgrounds & Scenes ---
	{
		ID:          "starfield",
		Name:        "Starfield",
		Category:    "Ambient Scenes",
		Description: "White stars flying toward you behind dark parts of the surface.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("starfield.wgsl"),
	},
	{
		ID:          "starfield_dark",
		Name:        "Starfield Dark",
		Category:    "Ambient Scenes",
		Description: "Subtle low-contrast starfield tuned for high text legibility.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("starfield-dark.wgsl"),
	},
	{
		ID:          "starfield_colors",
		Name:        "Starfield Colors",
		Category:    "Ambient Scenes",
		Description: "Multi-colored warp starfield behind dark regions.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("starfield-colors.wgsl"),
	},
	{
		ID:          "galaxy",
		Name:        "Galaxy Nebula",
		Category:    "Ambient Scenes",
		Description: "Deep-space nebula and swirling galaxy stars.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("galaxy.wgsl"),
	},
	{
		ID:          "inside_the_matrix",
		Name:        "Inside the Matrix",
		Category:    "Ambient Scenes",
		Description: "3D falling digital rain corridor.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("inside-the-matrix.wgsl"),
	},
	{
		ID:          "matrix_hallway",
		Name:        "Matrix Hallway",
		Category:    "Ambient Scenes",
		Description: "Neon green cybernetic perspective grid hallway.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("matrix-hallway.wgsl"),
	},
	{
		ID:          "just_snow",
		Name:        "Snowfall",
		Category:    "Ambient Scenes",
		Description: "Soft parallax falling snow flakes.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("just-snow.wgsl"),
	},
	{
		ID:          "sparks_from_fire",
		Name:        "Fire Embers",
		Category:    "Ambient Scenes",
		Description: "Rising glowing embers drifting upward.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("sparks-from-fire.wgsl"),
	},
	{
		ID:          "smoke_and_ghost",
		Name:        "Smoke & Ghost",
		Category:    "Ambient Scenes",
		Description: "Atmospheric drifting smoke wisps.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("smoke-and-ghost.wgsl"),
	},
	{
		ID:          "cineshader_lava",
		Name:        "Lava Metaballs",
		Category:    "Ambient Scenes",
		Description: "Raymarched glowing lava lamp metaballs.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("cineshader-lava.wgsl"),
	},
	{
		ID:          "cubes",
		Name:        "Floating Cubes",
		Category:    "Ambient Scenes",
		Description: "Rotating 3D wireframe/shaded floating cubes.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("cubes.wgsl"),
	},
	{
		ID:          "gears_and_belts",
		Name:        "Gears & Belts",
		Category:    "Ambient Scenes",
		Description: "Procedural interlocking clockwork gears and belts.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("gears-and-belts.wgsl"),
	},
	{
		ID:          "fireworks",
		Name:        "Fireworks",
		Category:    "Ambient Scenes",
		Description: "Bursting celebratory fireworks over the background.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("fireworks.wgsl"),
	},
	{
		ID:          "fireworks_rockets",
		Name:        "Fireworks Rockets",
		Category:    "Ambient Scenes",
		Description: "Ascending firework rockets with glowing trails.",
		DefaultAnim: true,
		Source:      mustEmbeddedPreset("fireworks-rockets.wgsl"),
	},
}
