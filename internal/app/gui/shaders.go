package gui

import (
	"path/filepath"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/shaderfx"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/guiprefs"
)

// shadersDir is where user custom WGSL shaders (*.wgsl) are stored beside gui.json.
func shadersDir() (string, error) {
	dir, err := config.Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "shaders"), nil
}

// shaderSlot selects one of the three independent post-processing shader surfaces.
type shaderSlot int

const (
	shaderSlotTerminal shaderSlot = iota
	shaderSlotChat
	shaderSlotWindow
)

func (s shaderSlot) of(p *prefs) *guiprefs.SurfaceShaders {
	switch s {
	case shaderSlotChat:
		return &p.Shaders.Chat
	case shaderSlotWindow:
		return &p.Shaders.Window
	default:
		return &p.Shaders.Terminal
	}
}

// reloadShaders rescans ~/.mako/shaders/*.wgsl, recompiles custom shaders, and
// notifies shader views and the Appearance settings UI.
func (m *model) reloadShaders() {
	if m == nil || m.Shaders == nil {
		return
	}
	m.Shaders.Reload()
	if m.ShadersRead != nil {
		signal.Update(m.ShadersRead, func(n int) int { return n + 1 })
	}
}

func (m *model) withSurfaceShaders(cfg ggui.Readable[guiprefs.SurfaceShaders], cursor *shaderfx.CursorTracker, child ggui.Widget) ggui.Widget {
	if m == nil || m.Shaders == nil {
		return child
	}
	return shaderfx.Apply(m.Shaders, cfg, m.ShadersRead, cursor, child)
}

func (m *model) withWindowShaders(child ggui.Widget) ggui.Widget {
	if m == nil || m.Shaders == nil {
		return child
	}
	cfg := ggui.Map(m.Prefs, func(p prefs) guiprefs.SurfaceShaders { return p.Shaders.Window })
	return m.withSurfaceShaders(cfg, nil, child)
}
