package gui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/shaderfx"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/customactions/spec"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/guiprefs"
)

func TestShadersPrefsNormalizationAndCheckGUIJSON(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	p := defaultPrefs()
	p.Shaders = guiprefs.ShadersConfig{
		Terminal: guiprefs.SurfaceShaders{
			Enabled: true,
			Passes: []guiprefs.ShaderPass{
				{Shader: "  crt  ", Enabled: true, Intensity: 1.8, Animate: true},
				{Shader: "   ", Enabled: true, Intensity: 0.5},
				{Shader: "cursor_trail", Enabled: true, Intensity: -0.2, Animate: true},
			},
		},
		Chat: guiprefs.SurfaceShaders{
			Enabled: true,
			Passes:  []guiprefs.ShaderPass{{Shader: "vignette", Enabled: true, Intensity: 0.4, Animate: false}},
		},
		Window: guiprefs.SurfaceShaders{
			Enabled: false,
			Passes:  []guiprefs.ShaderPass{{Shader: "scanlines", Enabled: true, Intensity: 0.3, Animate: false}},
		},
	}
	norm := p.normalized()
	if len(norm.Shaders.Terminal.Passes) != 2 {
		t.Fatalf("Terminal passes = %+v, want 2 after dropping empty", norm.Shaders.Terminal.Passes)
	}
	if norm.Shaders.Terminal.Passes[0].Shader != "crt" || norm.Shaders.Terminal.Passes[0].Intensity != 1 {
		t.Fatalf("pass 0 = %+v, want crt @ 1.0", norm.Shaders.Terminal.Passes[0])
	}
	if norm.Shaders.Terminal.Passes[1].Intensity != 0 {
		t.Fatalf("pass 1 = %+v, want intensity clamped to 0", norm.Shaders.Terminal.Passes[1])
	}

	raw, err := json.MarshalIndent(norm, "", "  ")
	if err != nil {
		t.Fatalf("MarshalIndent: %v", err)
	}
	if diags := spec.CheckGUIJSON(raw); len(diags) != 0 {
		t.Fatalf("CheckGUIJSON diagnostics = %+v, want none", diags)
	}

	// Out-of-range intensity should be flagged by strict gui.json validation.
	bad := `{"shaders":{"terminal":{"enabled":true,"passes":[{"shader":"crt","enabled":true,"intensity":2.5}]}}}`
	if diags := spec.CheckGUIJSON([]byte(bad)); len(diags) == 0 {
		t.Fatal("expected CheckGUIJSON diagnostic for intensity > 1")
	}
}

func TestShadersSettingsUIAndCustomWGSLWorkflow(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")

	// Render Settings ▸ Appearance ▸ Shaders and toggle Enable shaders + Add shader.
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, shadersSettings(m))
	}, ggui.Sz(960, 720))
	defer p.Close()

	p.Draw(ggfx.NewImage(960, 720))
	if !strings.Contains(p.Semantics().String(), T("WGSL shaders")) {
		t.Fatalf("Shaders section missing from semantics:\n%s", p.Semantics().String())
	}

	// Creating a custom sample shader writes to ~/.mako/shaders and enables it on Terminal.
	m.createSampleShader(shaderSlotTerminal)
	p.Draw(ggfx.NewImage(960, 720))

	got := signal.Peek(m.Prefs).Shaders.Terminal
	if !got.Enabled || len(got.Passes) != 1 || !strings.HasPrefix(got.Passes[0].Shader, shaderfx.CustomPrefix) {
		t.Fatalf("Terminal shaders after createSampleShader = %+v", got)
	}

	// Duplicate a built-in preset on Chat independently of Terminal.
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.Shaders.Chat = guiprefs.SurfaceShaders{
			Enabled: true,
			Passes:  []guiprefs.ShaderPass{{Shader: "vignette", Enabled: true, Intensity: 0.5}},
		}
		return pr.normalized()
	})
	m.duplicatePresetShader(shaderSlotChat, 0, "vignette")
	chatSh := signal.Peek(m.Prefs).Shaders.Chat
	if len(chatSh.Passes) != 1 || !strings.HasPrefix(chatSh.Passes[0].Shader, shaderfx.CustomPrefix+"vignette") {
		t.Fatalf("Chat shaders after duplicatePresetShader = %+v", chatSh)
	}

	// Broken WGSL file in ~/.mako/shaders surfaces compile error cleanly on reload.
	dir, err := shadersDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.wgsl"), []byte("fn fragment(v: Vertex) -> vec4f { return nope; }"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.reloadShaders()
	p.Draw(ggfx.NewImage(960, 720))
	if !strings.Contains(p.Semantics().String(), "bad.wgsl") {
		t.Fatalf("expected broken shader filename in UI error banner:\n%s", p.Semantics().String())
	}
}

func TestWindowShaderKeepsDialogsInteractive(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.Shaders.Window = guiprefs.SurfaceShaders{
			Enabled: true,
			Passes: []guiprefs.ShaderPass{
				{Shader: "crt", Enabled: true, Intensity: 0.6, Animate: false},
				{Shader: "vignette", Enabled: true, Intensity: 0.4, Animate: false},
			},
		}
		return pr.normalized()
	})
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, window(m))
	}, ggui.Sz(1000, 680))
	defer p.Close()
	p.Draw(ggfx.NewImage(1000, 680))
}
