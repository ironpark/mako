package gui

import (
	"fmt"
	"image/color"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/shaderfx"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/guiprefs"
)

var shaderSlotNames = []string{"terminal", "chat", "window"}

func shaderSlotFromName(name string) shaderSlot {
	switch name {
	case "chat":
		return shaderSlotChat
	case "window":
		return shaderSlotWindow
	default:
		return shaderSlotTerminal
	}
}

func shaderSlotLabel(name string) string {
	switch name {
	case "chat":
		return T("Chat")
	case "window":
		return T("Window")
	default:
		return T("Terminal")
	}
}

func shaderSlotHint(slot shaderSlot) string {
	switch slot {
	case shaderSlotChat:
		return T("Post-process conversation messages and chat panels.")
	case shaderSlotWindow:
		return T("Post-process the entire workspace window. Settings and dialogs stay crisp on top.")
	default:
		return T("Post-process terminals, including cursor-reactive effects such as Cursor Glow and Cursor Trail.")
	}
}

var builtinShaderLabels = map[string]string{
	"crt":          "CRT Monitor",
	"scanlines":    "Scanlines",
	"bloom":        "Phosphor Bloom",
	"chromatic":    "Chromatic Aberration",
	"retro_green":  "Retro Green Phosphor",
	"retro_amber":  "Retro Amber Phosphor",
	"vignette":     "Film Vignette & Grain",
	"cursor_glow":  "Cursor Glow",
	"cursor_trail": "Cursor Trail",
}

func shaderEntryLabel(m *model, id string) string {
	if m != nil && m.Shaders != nil {
		if e, ok := m.Shaders.EntryByID(id); ok {
			if e.Custom {
				return e.Name + " (.wgsl)"
			}
			name := e.Name
			if tr, ok := builtinShaderLabels[id]; ok {
				name = T(tr)
			}
			if e.Category != "" {
				return fmt.Sprintf("%s · %s", name, T(e.Category))
			}
			return name
		}
	}
	if lbl, ok := builtinShaderLabels[id]; ok {
		return T(lbl)
	}
	return strings.TrimPrefix(id, shaderfx.CustomPrefix)
}

// shadersSettings renders Settings ▸ Appearance ▸ Theme ▸ Shaders.
func shadersSettings(m *model) ggui.Widget {
	selectedName := ggui.State("terminal")
	actions := widget.Row(
		ui.Button(T("New custom shader"), func(ggui.UI) { m.createSampleShader(shaderSlotFromName(signal.Peek(selectedName))) }).Outline(),
		ui.Button(T("Open folder"), signal.Action(openFolder(shadersDir))).Ghost(),
		ui.Button(T("Reload"), signal.Action(m.reloadShaders)).Ghost(),
	).Gap(6)

	customErrors := ggui.Reactive(func() ggui.Widget {
		if m.Shaders == nil {
			return widget.EmptyBox()
		}
		if m.ShadersRead != nil {
			_ = signal.Get(m.ShadersRead)
		}
		var errs []ggui.Widget
		for _, e := range m.Shaders.Entries() {
			if e.CompileErr == "" {
				continue
			}
			errs = append(errs, widget.Column(
				widget.Text(strings.TrimPrefix(e.ID, shaderfx.CustomPrefix)).Size(12).Weight(ggui.WeightSemibold).Color(skin.DotDown),
				widget.Text(e.CompileErr).Size(11.5).Color(skin.Muted),
			).Gap(2).Stretch())
		}
		if len(errs) == 0 {
			return widget.EmptyBox()
		}
		return widget.Box(widget.Column(errs...).Gap(8).Stretch()).
			Pad(10, 12).Fill(skin.Surface0).Border(1, skin.DotDown).Radius(8)
	})

	surfacePicker := segmented(ui.ToggleGroup(selectedName).
		Options(shaderSlotNames).
		Format(func(name string) string {
			slot := shaderSlotFromName(name)
			p := signal.Peek(m.Prefs)
			s := slot.of(&p)
			n := activePassCount(*s)
			if n > 0 {
				return fmt.Sprintf("%s (%d)", shaderSlotLabel(name), n)
			}
			return shaderSlotLabel(name)
		}).Name(T("Shader target")))

	surfaceEditor := ggui.Reactive(func() ggui.Widget {
		slot := shaderSlotFromName(signal.Get(selectedName))
		if m.ShadersRead != nil {
			_ = signal.Get(m.ShadersRead)
		}
		return shaderSurfaceCard(m, slot)
	})

	return section(T("Shaders"),
		card(
			stackedRow(
				T("WGSL shaders"),
				T("Apply built-in post-processing presets or custom WGSL shaders from the shaders folder independently to terminals, chat, or the entire window. Chain multiple shaders in order."),
				actions,
			),
			row(T("Target surface"), T("Configure independent shader chains for Terminal, Chat, and Window."), surfacePicker),
		),
		customErrors,
		surfaceEditor,
	)
}

func activePassCount(s guiprefs.SurfaceShaders) int {
	if !s.Enabled {
		return 0
	}
	n := 0
	for _, p := range s.Passes {
		if p.Enabled && p.Shader != "" && p.Intensity > 0 {
			n++
		}
	}
	return n
}

func shaderSurfaceCard(m *model, slot shaderSlot) ggui.Widget {
	enabled := ggui.Bind(
		func(read ggui.Read) bool { return slot.of(ptrCopy(read.Get(m.Prefs))).Enabled },
		func(turn ggui.UI, on bool) {
			turn.Update(m.Prefs, func(p prefs) prefs {
				s := slot.of(&p)
				s.Enabled = on
				if on && len(s.Passes) == 0 {
					defID := defaultShaderForSlot(slot)
					defAnim := false
					if preset, ok := shaderfx.PresetByID(defID); ok {
						defAnim = preset.DefaultAnim
					}
					s.Passes = []guiprefs.ShaderPass{{
						Shader:    defID,
						Enabled:   true,
						Intensity: guiprefs.DefaultShaderIntensity,
						Animate:   defAnim,
					}}
				}
				return p.normalized()
			})
		},
	)

	passesKey := ggui.Map(m.Prefs, func(p prefs) int {
		return len(slot.of(&p).Passes)
	})

	canAdd := ggui.Map(m.Prefs, func(p prefs) bool {
		return len(slot.of(&p).Passes) < guiprefs.MaxShaderPasses
	})

	addBtn := ui.Button(T("Add shader"), func(turn ggui.UI) {
		turn.Update(m.Prefs, func(p prefs) prefs {
			s := slot.of(&p)
			if len(s.Passes) >= guiprefs.MaxShaderPasses {
				return p
			}
			nextID := nextUnusedPreset(slot, s.Passes)
			defAnim := false
			if m.Shaders != nil {
				if e, ok := m.Shaders.EntryByID(nextID); ok {
					defAnim = e.DefaultAnim
				}
			}
			s.Enabled = true
			s.Passes = append(slices.Clone(s.Passes), guiprefs.ShaderPass{
				Shader:    nextID,
				Enabled:   true,
				Intensity: guiprefs.DefaultShaderIntensity,
				Animate:   defAnim,
			})
			return p.normalized()
		})
	}).Outline().BindDisabled(ggui.Map(canAdd, func(ok bool) bool { return !ok }))

	clearBtn := ui.Button(T("Clear all"), func(turn ggui.UI) {
		turn.Update(m.Prefs, func(p prefs) prefs {
			s := slot.of(&p)
			s.Enabled = false
			s.Passes = nil
			return p.normalized()
		})
	}).Ghost().BindDisabled(ggui.Map(passesKey, func(n int) bool { return n == 0 }))

	passList := ggui.Reactive(func() ggui.Widget {
		n := signal.Get(passesKey)
		if m.ShadersRead != nil {
			_ = signal.Get(m.ShadersRead)
		}
		if n == 0 {
			return widget.Box(
				muted(widget.Text(T("No shaders in this chain yet. Click Add shader or enable the switch above to start with a preset.")).Size(12.5)),
			).Pad(10, 14)
		}
		rows := make([]ggui.Widget, 0, n)
		for i := range n {
			rows = append(rows, shaderPassRow(m, slot, i, n))
		}
		return widget.Column(rows...).Gap(8).Stretch()
	})

	return card(
		row(T("Enable shaders"), shaderSlotHint(slot),
			widget.Row(
				ui.Switch(enabled, "").Name(T("Enable shaders")),
				addBtn,
				clearBtn,
			).Gap(8).Align(widget.AlignCenter)),
		shaderLivePreview(m, slot),
		widget.Box(passList).Pad(8, 12),
	)
}

func shaderPassRow(m *model, slot shaderSlot, index, total int) ggui.Widget {
	passOf := func(p prefs) guiprefs.ShaderPass {
		s := slot.of(&p)
		if index >= 0 && index < len(s.Passes) {
			return s.Passes[index]
		}
		return guiprefs.ShaderPass{}
	}
	updatePass := func(turn ggui.UI, fn func(*guiprefs.ShaderPass)) {
		turn.Update(m.Prefs, func(p prefs) prefs {
			s := slot.of(&p)
			if index < 0 || index >= len(s.Passes) {
				return p
			}
			passes := slices.Clone(s.Passes)
			fn(&passes[index])
			s.Passes = passes
			return p.normalized()
		})
	}

	shaderIDs := func() []string {
		if m.Shaders == nil {
			return nil
		}
		entries := m.Shaders.Entries()
		ids := make([]string, 0, len(entries)+1)
		for _, e := range entries {
			ids = append(ids, e.ID)
		}
		cur := passOf(signal.Peek(m.Prefs)).Shader
		if cur != "" && !slices.Contains(ids, cur) {
			ids = append(ids, cur)
		}
		return ids
	}

	idBind := ggui.Bind(
		func(read ggui.Read) string { return passOf(read.Get(m.Prefs)).Shader },
		func(turn ggui.UI, id string) {
			updatePass(turn, func(pass *guiprefs.ShaderPass) {
				pass.Shader = id
				if m.Shaders != nil {
					if e, ok := m.Shaders.EntryByID(id); ok {
						pass.Animate = e.DefaultAnim
					}
				}
			})
		},
	)
	enabledBind := ggui.Bind(
		func(read ggui.Read) bool { return passOf(read.Get(m.Prefs)).Enabled },
		func(turn ggui.UI, v bool) { updatePass(turn, func(pass *guiprefs.ShaderPass) { pass.Enabled = v }) },
	)
	intensityBind := ggui.Bind(
		func(read ggui.Read) float64 { return passOf(read.Get(m.Prefs)).Intensity },
		func(turn ggui.UI, v float64) {
			updatePass(turn, func(pass *guiprefs.ShaderPass) { pass.Intensity = v })
		},
	)
	animateBind := ggui.Bind(
		func(read ggui.Read) bool { return passOf(read.Get(m.Prefs)).Animate },
		func(turn ggui.UI, v bool) { updatePass(turn, func(pass *guiprefs.ShaderPass) { pass.Animate = v }) },
	)

	movePass := func(delta int) func(ggui.UI) {
		return func(turn ggui.UI) {
			turn.Update(m.Prefs, func(p prefs) prefs {
				s := slot.of(&p)
				target := index + delta
				if index < 0 || index >= len(s.Passes) || target < 0 || target >= len(s.Passes) {
					return p
				}
				passes := slices.Clone(s.Passes)
				passes[index], passes[target] = passes[target], passes[index]
				s.Passes = passes
				return p.normalized()
			})
		}
	}
	removePass := func(turn ggui.UI) {
		turn.Update(m.Prefs, func(p prefs) prefs {
			s := slot.of(&p)
			if index < 0 || index >= len(s.Passes) {
				return p
			}
			passes := slices.Clone(s.Passes)
			passes = slices.Delete(passes, index, index+1)
			s.Passes = passes
			if len(s.Passes) == 0 {
				s.Enabled = false
			}
			return p.normalized()
		})
	}

	picker := ui.Combobox(idBind).
		Options(shaderIDs()).
		Format(func(id string) string { return shaderEntryLabel(m, id) }).
		Placeholder(T("Search shaders…")).
		Name(T("Shader"))

	isBuiltin := ggui.Map(idBind, func(id string) bool {
		_, ok := shaderfx.PresetByID(id)
		return ok
	})
	copyBtn := ui.Button(T("Duplicate to folder"), func(turn ggui.UI) {
		cur := turn.Peek(idBind)
		m.duplicatePresetShader(slot, index, cur)
	}).Ghost().BindDisabled(ggui.Map(isBuiltin, func(ok bool) bool { return !ok }))

	topRow := widget.Row(
		ui.Switch(enabledBind, "").Name(T("Enable pass")),
		widget.Box(picker).Width(250),
		widget.Box(ui.Slider(intensityBind, 0, 1).Step(0.05).Name(T("Intensity"))).Width(120),
		widget.Box(ggui.View(intensityBind, func(v float64) ggui.Widget {
			return muted(widget.Text(Tf("%d%%", int(math.Round(v*100)))).Size(12))
		})).Width(38),
		ui.Switch(animateBind, T("Animate")).Name(T("Animate")),
		widget.Spacer(),
		copyBtn,
		ui.ButtonWith(icon("chevron-up").Size(14).Color(skin.Muted), movePass(-1)).Ghost().Pad(4).Name(T("Move up")).Disabled(index == 0),
		ui.ButtonWith(icon("chevron-down").Size(14).Color(skin.Muted), movePass(1)).Ghost().Pad(4).Name(T("Move down")).Disabled(index >= total-1),
		ui.ButtonWith(icon("trash-2").Size(14).Color(skin.Muted), removePass).Ghost().Pad(4).Name(T("Remove")),
	).Gap(8).Align(widget.AlignCenter)

	detail := ggui.Reactive(func() ggui.Widget {
		id := signal.Get(idBind)
		if m.ShadersRead != nil {
			_ = signal.Get(m.ShadersRead)
		}
		if m.Shaders == nil {
			return widget.EmptyBox()
		}
		e, ok := m.Shaders.EntryByID(id)
		if !ok {
			return widget.Text(Tf("Shader file not found: %s", strings.TrimPrefix(id, shaderfx.CustomPrefix))).
				Size(11.5).Color(skin.DotWaiting)
		}
		if e.CompileErr != "" {
			return widget.Text(Tf("WGSL compile error: %s", e.CompileErr)).
				Size(11.5).Color(skin.DotDown)
		}
		if e.Description != "" {
			return muted(widget.Text(T(e.Description)).Size(11.5))
		}
		return widget.EmptyBox()
	})

	return widget.Box(widget.Column(topRow, detail).Gap(6).Stretch()).
		Pad(10, 12).Fill(skin.Surface0).Border(1, skin.Border).Radius(8)
}

func shaderLivePreview(m *model, slot shaderSlot) ggui.Widget {
	cfg := ggui.Map(m.Prefs, func(p prefs) guiprefs.SurfaceShaders {
		return *slot.of(&p)
	})
	cursor := shaderfx.NewCursorTracker()
	var sample ggui.Widget
	switch slot {
	case shaderSlotChat:
		sample = widget.Box(widget.Column(
			widget.Row(
				widget.Text(T("You")).Size(11.5).Weight(ggui.WeightSemibold).Color(skin.AccentBright),
				widget.Text("Explain the shader pipeline").Size(12).Color(skin.Fg),
			).Gap(8),
			widget.Row(
				widget.Text("Mako").Size(11.5).Weight(ggui.WeightSemibold).Color(skin.DotRunning),
				widget.Text("WGSL passes chain cleanly over offscreen ggui layers.").Size(12).Color(skin.Muted),
			).Gap(8),
		).Gap(6).Stretch()).Pad(12, 16).Fill(skin.Surface0)
	case shaderSlotWindow:
		sample = widget.Box(widget.Row(
			widget.Box(widget.Column(
				widget.Text("mako").Size(11.5).Weight(ggui.WeightSemibold).Color(skin.AccentBright),
				muted(widget.Text("sessions · files").Size(11)),
			).Gap(4)).Width(110).Pad(10, 12).Fill(skin.Surface1),
			widget.Expanded(widget.Box(widget.Column(
				widget.Text("Workspace preview").Size(12).Weight(ggui.WeightSemibold).Color(skin.Fg),
				muted(widget.Text("Global window shader applies across sidebar and panes.").Size(11.5)),
			).Gap(4)).Pad(10, 14).Fill(skin.Surface0)),
		).Stretch()).Fill(skin.SolidBg)
	default:
		sample = widget.Box(widget.Stack(
			widget.Column(
				widget.Text("$ mako status --mesh").Size(12.5).Font(ggui.DefaultMonoFont()).Color(skin.DotRunning),
				widget.Text("  node-1  online   3 sessions   0.4ms").Size(12).Font(ggui.DefaultMonoFont()).Color(skin.Fg),
				widget.Text("$ _").Size(12.5).Font(ggui.DefaultMonoFont()).Color(skin.AccentBright),
			).Gap(3).Stretch(),
			ggui.Leaf(
				func(lc *ggui.Layout, c ggui.Constraints) ggui.Size { return c.Max() },
				func(pc *ggui.Paint) {
					r := pc.Rect()
					// Place a synthetic cursor block at the preview prompt so
					// cursor_glow / cursor_trail preview visibly inside Settings.
					cur := ggui.Rct(ggui.Pt(r.Origin.X+20, r.Origin.Y+r.Size.H-18), ggui.Sz(8, 15))
					pc.Canvas().FillRect(cur, color.RGBA{R: 230, G: 235, B: 245, A: 220})
					cursor.Update(shaderfx.CursorInfo{
						Visible:  true,
						Focused:  true,
						Rect:     cur,
						CellSize: ggui.Sz(8, 15),
						Color:    color.RGBA{R: 230, G: 235, B: 245, A: 255},
					}, time.Time{})
				},
			),
		).Expand()).Pad(12, 16).Fill(skin.Surface0)
	}

	preview := m.withSurfaceShaders(cfg, cursor, sample)
	return widget.Box(
		widget.Box(preview).Height(88).Border(1, skin.Border).Radius(8).Clip(),
	).Pad(4, 14)
}

func defaultShaderForSlot(slot shaderSlot) string {
	switch slot {
	case shaderSlotChat:
		return "vignette"
	case shaderSlotWindow:
		return "vignette"
	default:
		return "crt"
	}
}

func nextUnusedPreset(slot shaderSlot, existing []guiprefs.ShaderPass) string {
	used := map[string]bool{}
	for _, p := range existing {
		used[p.Shader] = true
	}
	order := []string{"crt", "bloom", "scanlines", "cursor_glow", "cursor_trail", "chromatic", "vignette", "retro_green", "retro_amber"}
	if slot != shaderSlotTerminal {
		order = []string{"vignette", "bloom", "scanlines", "chromatic", "crt", "retro_green", "retro_amber"}
	}
	for _, id := range order {
		if !used[id] {
			return id
		}
	}
	return defaultShaderForSlot(slot)
}

func ptrCopy[T any](v T) *T { return &v }

func (m *model) createSampleShader(slot shaderSlot) {
	if m == nil || m.Shaders == nil {
		return
	}
	filename := m.Shaders.NextAvailableFilename("custom")
	id, path, err := m.Shaders.SaveCustom(filename, shaderfx.SampleCustomShader)
	if err != nil {
		m.toaster.Push(ui.Toast(T("Shaders"), err.Error()).Destructive())
		return
	}
	if m.ShadersRead != nil {
		signal.Update(m.ShadersRead, func(n int) int { return n + 1 })
	}
	signal.Update(m.Prefs, func(p prefs) prefs {
		s := slot.of(&p)
		if len(s.Passes) < guiprefs.MaxShaderPasses {
			s.Enabled = true
			s.Passes = append(slices.Clone(s.Passes), guiprefs.ShaderPass{
				Shader:    id,
				Enabled:   true,
				Intensity: guiprefs.DefaultShaderIntensity,
				Animate:   true,
			})
		}
		return p.normalized()
	})
	m.toaster.Push(ui.Toast(T("Shaders"), Tf("Created custom shader: %s", path)))
}

func (m *model) duplicatePresetShader(slot shaderSlot, index int, presetID string) {
	if m == nil || m.Shaders == nil {
		return
	}
	preset, ok := shaderfx.PresetByID(presetID)
	if !ok {
		return
	}
	filename := m.Shaders.NextAvailableFilename(preset.ID)
	id, path, err := m.Shaders.SaveCustom(filename, preset.Source)
	if err != nil {
		m.toaster.Push(ui.Toast(T("Shaders"), err.Error()).Destructive())
		return
	}
	if m.ShadersRead != nil {
		signal.Update(m.ShadersRead, func(n int) int { return n + 1 })
	}
	signal.Update(m.Prefs, func(p prefs) prefs {
		s := slot.of(&p)
		if index >= 0 && index < len(s.Passes) {
			passes := slices.Clone(s.Passes)
			passes[index].Shader = id
			s.Passes = passes
		}
		return p.normalized()
	})
	m.toaster.Push(ui.Toast(T("Shaders"), Tf("Copied preset to %s", path)))
}
