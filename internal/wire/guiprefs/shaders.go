package guiprefs

import (
	"math"
	"strings"
)

const (
	// DefaultShaderIntensity is the default effect strength for a newly added shader pass.
	DefaultShaderIntensity = 0.65
	// MaxShaderPasses caps how many shader passes a single surface may chain so a
	// hand-edited gui.json cannot exhaust GPU layer budgets.
	MaxShaderPasses = 8
)

// ShaderPass configures one shader stage in a surface's ordered post-processing chain.
type ShaderPass struct {
	// Shader names a built-in preset (e.g. "crt", "scanlines", "bloom",
	// "chromatic", "retro_green", "retro_amber", "vignette", "cursor_glow",
	// "cursor_trail") or a custom WGSL file in ~/.mako/shaders/ prefixed with
	// "file:" (for example "file:my_crt.wgsl").
	Shader    string  `json:"shader"`
	Enabled   bool    `json:"enabled"`
	Intensity float64 `json:"intensity"`
	Animate   bool    `json:"animate"`
}

// Normalized returns p with trimmed shader name and Intensity clamped to [0, 1].
func (p ShaderPass) Normalized() ShaderPass {
	p.Shader = strings.TrimSpace(p.Shader)
	if math.IsNaN(p.Intensity) || math.IsInf(p.Intensity, 0) {
		p.Intensity = DefaultShaderIntensity
	}
	p.Intensity = min(max(p.Intensity, 0), 1)
	return p
}

// SurfaceShaders configures the shader chain applied to one UI surface
// (terminal, chat, or the entire window).
type SurfaceShaders struct {
	Enabled bool         `json:"enabled"`
	Passes  []ShaderPass `json:"passes,omitempty"`
}

// Normalized returns s with invalid/empty passes removed and length capped at MaxShaderPasses.
func (s SurfaceShaders) Normalized() SurfaceShaders {
	if len(s.Passes) == 0 {
		s.Passes = nil
		return s
	}
	out := make([]ShaderPass, 0, min(len(s.Passes), MaxShaderPasses))
	for _, p := range s.Passes {
		p = p.Normalized()
		if p.Shader == "" {
			continue
		}
		out = append(out, p)
		if len(out) >= MaxShaderPasses {
			break
		}
	}
	if len(out) == 0 {
		out = nil
	}
	s.Passes = out
	return s
}

// Active reports whether s is enabled and contains at least one enabled pass.
func (s SurfaceShaders) Active() bool {
	if !s.Enabled {
		return false
	}
	for _, p := range s.Passes {
		if p.Enabled && p.Shader != "" && p.Intensity > 0 {
			return true
		}
	}
	return false
}

// ShadersConfig holds independent shader chains for terminals, chat views, and windows.
type ShadersConfig struct {
	Terminal SurfaceShaders `json:"terminal,omitzero"`
	Chat     SurfaceShaders `json:"chat,omitzero"`
	Window   SurfaceShaders `json:"window,omitzero"`
}

// Normalized returns c with every surface chain normalized.
func (c ShadersConfig) Normalized() ShadersConfig {
	c.Terminal = c.Terminal.Normalized()
	c.Chat = c.Chat.Normalized()
	c.Window = c.Window.Normalized()
	return c
}

// IsZero reports whether no surface has shaders enabled or passes configured.
func (c ShadersConfig) IsZero() bool {
	return !c.Terminal.Enabled && len(c.Terminal.Passes) == 0 &&
		!c.Chat.Enabled && len(c.Chat.Passes) == 0 &&
		!c.Window.Enabled && len(c.Window.Passes) == 0
}
