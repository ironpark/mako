package gui

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/keymap"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func newShortcutsTestModel(t *testing.T) *model {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "n1", Name: "test", Agents: agentspec.Defaults()}, "")
	t.Cleanup(func() { m.prefsWriter.wait() })
	return m
}

func newShortcutsProbe(t *testing.T, m *model) *ggui.Probe {
	t.Helper()
	p := ggui.ProbeBuilder(func() ggui.Widget { return window(m) }, ggui.Sz(1280, 800))
	p.Setup(func() { setup(m) })
	shortcuts(p, m)
	p.Frame()
	t.Cleanup(p.Close)
	return p
}

func TestShortcutsPrefsPersistenceAndNormalize(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	raw := prefs{
		Shortcuts: map[string]string{
			"toggle_sidebar": "cmd+shift+b", // valid custom
			"new_session":    "cmd+t",       // equals default -> dropped
			"open_settings":  "cmd+comma",   // alias of default "cmd+," -> dropped
			"save_file":      "a",           // bare non-function key -> dropped
			"quick_open":     "f5",          // function key -> valid
			"unknown_action": "cmd+y",       // unknown ID -> dropped
			"close_tab":      "not+a+key",   // invalid chord -> dropped
		},
	}.normalized()

	if len(raw.Shortcuts) != 2 {
		t.Fatalf("normalized shortcuts = %#v, want 2 entries", raw.Shortcuts)
	}
	if !sameShortcutChord(raw.Shortcuts["toggle_sidebar"], "cmd+shift+b") {
		t.Fatalf("toggle_sidebar = %q, want cmd+shift+b", raw.Shortcuts["toggle_sidebar"])
	}
	if !sameShortcutChord(raw.Shortcuts["quick_open"], "f5") {
		t.Fatalf("quick_open = %q, want f5", raw.Shortcuts["quick_open"])
	}

	if err := savePrefs(raw); err != nil {
		t.Fatalf("savePrefs: %v", err)
	}
	loaded := loadPrefs()
	if !sameShortcutChord(loaded.Shortcuts["toggle_sidebar"], "cmd+shift+b") || !sameShortcutChord(loaded.Shortcuts["quick_open"], "f5") {
		t.Fatalf("loaded shortcuts = %#v", loaded.Shortcuts)
	}

	// Clearing all custom bindings leaves Shortcuts nil (omitted in JSON).
	cleared := loaded
	cleared.Shortcuts = map[string]string{"toggle_sidebar": "cmd+b"}
	cleared = cleared.normalized()
	if cleared.Shortcuts != nil {
		t.Fatalf("expected nil Shortcuts when all default, got %#v", cleared.Shortcuts)
	}
	body, err := json.Marshal(cleared)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "gui.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestShortcutsRebindAndImmediateDispatch(t *testing.T) {
	m := newShortcutsTestModel(t)
	p := newShortcutsProbe(t, m)

	// Default binding cmd+b toggles the sidebar.
	wasOpen := ggui.Peek(m.chrome.SidebarOpen)
	p.Key("cmd+b")
	if ggui.Peek(m.chrome.SidebarOpen) == wasOpen {
		t.Fatal("default cmd+b did not toggle SidebarOpen")
	}

	// Rebind toggle_sidebar to cmd+shift+b; change takes effect immediately.
	if !m.setShortcut("toggle_sidebar", "cmd+shift+b") {
		t.Fatal("setShortcut failed")
	}
	p.Frame()

	before := ggui.Peek(m.chrome.SidebarOpen)
	p.Key("cmd+b")
	if ggui.Peek(m.chrome.SidebarOpen) != before {
		t.Fatal("old chord cmd+b still triggered toggle_sidebar after rebinding")
	}
	p.Key("cmd+shift+b")
	if ggui.Peek(m.chrome.SidebarOpen) == before {
		t.Fatal("rebound chord cmd+shift+b did not trigger toggle_sidebar")
	}

	// Command palette lists the customized shortcut.
	idx := slices.IndexFunc(m.commands(), func(c command) bool { return c.ID == "Toggle sidebar" })
	if idx < 0 || !sameShortcutChord(m.commands()[idx].Shortcut, "cmd+shift+b") {
		t.Fatalf("palette Toggle sidebar shortcut = %q, want cmd+shift+b", m.commands()[idx].Shortcut)
	}

	// Secondary palette chord cmd+shift+p works while palette is default, and
	// yields if another action binds cmd+shift+p.
	p.Key("cmd+shift+p")
	if !ggui.Peek(m.pickers.PaletteOpen) {
		t.Fatal("secondary cmd+shift+p did not open command palette")
	}
	m.pickers.PaletteOpen.Set(false)
	p.Frame()

	m.setShortcut("toggle_sidebar", "cmd+shift+p")
	p.Frame()
	before = ggui.Peek(m.chrome.SidebarOpen)
	p.Key("cmd+shift+p")
	if ggui.Peek(m.pickers.PaletteOpen) {
		t.Fatal("cmd+shift+p still opened palette after another action claimed it")
	}
	if ggui.Peek(m.chrome.SidebarOpen) == before {
		t.Fatal("cmd+shift+p did not trigger rebound toggle_sidebar")
	}

	// Resetting restores cmd+b immediately.
	m.resetShortcut("toggle_sidebar")
	p.Frame()
	before = ggui.Peek(m.chrome.SidebarOpen)
	p.Key("cmd+b")
	if ggui.Peek(m.chrome.SidebarOpen) == before {
		t.Fatal("resetShortcut did not restore default cmd+b")
	}
}

func TestShortcutsRecorderUI(t *testing.T) {
	m := newShortcutsTestModel(t)
	m.settings.Page.Set("settings")
	m.settings.Section.Set("shortcuts")
	p := newShortcutsProbe(t, m)

	// Start recording Toggle sidebar shortcut.
	p.Tap(Tf("Shortcut for %s", T("Toggle sidebar")))
	if !m.isRecordingShortcut() {
		t.Fatal("clicking shortcut button did not enter recording mode")
	}

	// Pressing a bare non-function key keeps recording active with a hint.
	p.Type(ggui.Mods{}, ggui.KeyA)
	if !m.isRecordingShortcut() {
		t.Fatal("bare key a should not finish recording")
	}
	if !sameShortcutChord(m.shortcutChord("toggle_sidebar"), "cmd+b") {
		t.Fatalf("bare key changed shortcut to %q", m.shortcutChord("toggle_sidebar"))
	}

	// Escape cancels recording and does NOT leave Settings.
	p.Key("escape")
	if m.isRecordingShortcut() {
		t.Fatal("Escape did not cancel recording")
	}
	if ggui.Peek(m.settings.Page) != "settings" {
		t.Fatalf("Escape while recording left settings: page = %q", ggui.Peek(m.settings.Page))
	}

	// Record a new chord that collides with Save file (cmd+s): should capture
	// cmd+s without firing save, update the binding, and report conflict.
	p.Tap(Tf("Shortcut for %s", T("Toggle sidebar")))
	p.Key("cmd+s")
	if m.isRecordingShortcut() {
		t.Fatal("valid chord cmd+s did not finish recording")
	}
	if !sameShortcutChord(m.shortcutChord("toggle_sidebar"), "cmd+s") {
		t.Fatalf("toggle_sidebar = %q, want cmd+s", m.shortcutChord("toggle_sidebar"))
	}
	conflicts := shortcutConflicts(ggui.Peek(m.Prefs))
	if !slices.Contains(conflicts["toggle_sidebar"], "save_file") || !slices.Contains(conflicts["save_file"], "toggle_sidebar") {
		t.Fatalf("expected conflict between toggle_sidebar and save_file, got %#v", conflicts)
	}
	if _, ok := p.Semantics().Find(ggui.RoleText, T("Some shortcuts use the same key combination. Change one so both can be triggered separately.")); !ok {
		t.Fatal("conflict warning banner not rendered in UI")
	}
	if _, ok := p.Semantics().Find(ggui.RoleText, Tf("Conflicts with %s", T("Save file"))); !ok {
		t.Fatal("per-row conflict warning not rendered in UI")
	}

	// Per-row Reset button restores the default chord.
	p.Tap(Tf("Reset %s", T("Toggle sidebar")))
	if !sameShortcutChord(m.shortcutChord("toggle_sidebar"), "cmd+b") {
		t.Fatalf("per-row Reset did not restore default cmd+b, got %q", m.shortcutChord("toggle_sidebar"))
	}
	if len(shortcutConflicts(ggui.Peek(m.Prefs))) != 0 {
		t.Fatalf("expected no conflicts after per-row reset, got %#v", shortcutConflicts(ggui.Peek(m.Prefs)))
	}

	// Recording again and pressing Backspace restores the default chord.
	m.setShortcut("toggle_sidebar", "cmd+shift+b")
	p.Frame()
	p.Tap(Tf("Shortcut for %s", T("Toggle sidebar")))
	p.Type(ggui.Mods{}, ggui.KeyBackspace)
	if m.isRecordingShortcut() {
		t.Fatal("Backspace did not exit recording")
	}
	if !sameShortcutChord(m.shortcutChord("toggle_sidebar"), "cmd+b") {
		t.Fatalf("Backspace did not restore default cmd+b, got %q", m.shortcutChord("toggle_sidebar"))
	}

	// Customize two shortcuts and use "Reset all to defaults".
	m.setShortcut("toggle_sidebar", "cmd+shift+b")
	m.setShortcut("toggle_details", "cmd+shift+e")
	p.Frame()
	p.Tap(T("Reset all to defaults"))
	if len(ggui.Peek(m.Prefs).Shortcuts) != 0 {
		t.Fatalf("Reset all to defaults left overrides: %#v", ggui.Peek(m.Prefs).Shortcuts)
	}
}

func TestSettingsEscapeReturnsToWorkspace(t *testing.T) {
	t.Run("returns to workspace on settings page", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		m.settings.Page.Set("settings")
		m.settings.Section.Set("general")
		p := newShortcutsProbe(t, m)

		p.Key("escape")
		if got := ggui.Peek(m.settings.Page); got != "workspace" {
			t.Fatalf("page = %q, want workspace", got)
		}
	})

	t.Run("does nothing on workspace page", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		m.settings.Page.Set("workspace")
		p := newShortcutsProbe(t, m)

		p.Key("escape")
		if got := ggui.Peek(m.settings.Page); got != "workspace" {
			t.Fatalf("page = %q, want workspace", got)
		}
	})

	t.Run("modal dialog captures Escape first", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		m.settings.Page.Set("settings")
		m.settings.Section.Set("general")
		p := newShortcutsProbe(t, m)

		m.openPalette()
		p.Frame()
		if !ggui.Peek(m.pickers.PaletteOpen) {
			t.Fatal("palette did not open")
		}

		p.Key("escape")
		if ggui.Peek(m.pickers.PaletteOpen) {
			t.Fatal("first Escape did not close palette dialog")
		}
		if got := ggui.Peek(m.settings.Page); got != "settings" {
			t.Fatalf("first Escape left settings while dialog was open: page = %q", got)
		}

		p.Key("escape")
		if got := ggui.Peek(m.settings.Page); got != "workspace" {
			t.Fatalf("second Escape did not return to workspace: page = %q", got)
		}
	})

	t.Run("focused text input keeps Escape from leaving settings", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		m.settings.Page.Set("settings")
		m.settings.Section.Set("general")
		p := newShortcutsProbe(t, m)

		field, ok := p.FindRole(ggui.RoleTextField, T("Default working directory"))
		if !ok {
			t.Fatal("could not find Default working directory text field")
		}
		p.Click(field.Center())

		p.Key("escape")
		if got := ggui.Peek(m.settings.Page); got != "settings" {
			t.Fatalf("Escape while text field focused left settings: page = %q", got)
		}
	})

	t.Run("open dropdown captures first Escape then second returns to workspace", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		m.settings.Page.Set("settings")
		m.settings.Section.Set("general")
		p := newShortcutsProbe(t, m)

		sel, ok := p.FindRole(ggui.RoleSelect, T("Language"))
		if !ok {
			t.Fatal("could not find Language select")
		}
		p.Click(sel.Center())

		// Verify dropdown opened before testing Escape.
		if node, ok := p.Semantics().Find(ggui.RoleSelect, T("Language")); !ok || !node.Expanded.Open() {
			t.Fatalf("Language dropdown did not open: ok=%v expanded=%v", ok, node.Expanded)
		}

		p.Key("escape")
		if got := ggui.Peek(m.settings.Page); got != "settings" {
			t.Fatalf("first Escape left settings while dropdown was open: page = %q", got)
		}
		if node, ok := p.Semantics().Find(ggui.RoleSelect, T("Language")); ok && node.Expanded.Open() {
			t.Fatal("first Escape did not close Language dropdown")
		}

		p.Key("escape")
		if got := ggui.Peek(m.settings.Page); got != "workspace" {
			t.Fatalf("second Escape did not return to workspace: page = %q", got)
		}
	})

	t.Run("shortcut recorder captures first Escape then second returns to workspace", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		m.settings.Page.Set("settings")
		m.settings.Section.Set("shortcuts")
		p := newShortcutsProbe(t, m)

		p.Tap(Tf("Shortcut for %s", T("Toggle sidebar")))
		if !m.isRecordingShortcut() {
			t.Fatal("recorder did not start")
		}

		p.Key("escape")
		if m.isRecordingShortcut() {
			t.Fatal("first Escape did not stop recording")
		}
		if got := ggui.Peek(m.settings.Page); got != "settings" {
			t.Fatalf("first Escape left settings while recording: page = %q", got)
		}

		p.Key("escape")
		if got := ggui.Peek(m.settings.Page); got != "workspace" {
			t.Fatalf("second Escape did not return to workspace: page = %q", got)
		}
	})
}

func TestSidebarPageEscapeReturnsToWorkspace(t *testing.T) {
	t.Run("escape clears active sidebar plugin page on workspace", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		m.setPlugins([]*protocol.PluginInfo{sidebarAndTabPlugin(protocol.PluginRunning)})
		m.settings.Page.Set("workspace")
		m.openSidebarPage("plugin:acme-tools/explorer")
		p := newShortcutsProbe(t, m)

		p.Key("escape")
		if got := ggui.Peek(m.chrome.SidebarPage); got != "" {
			t.Fatalf("SidebarPage = %q, want empty after Escape", got)
		}
		if got := ggui.Peek(m.settings.Page); got != "workspace" {
			t.Fatalf("Page = %q, want workspace", got)
		}
	})

	t.Run("modal dialog captures Escape before clearing sidebar plugin page", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		m.setPlugins([]*protocol.PluginInfo{sidebarAndTabPlugin(protocol.PluginRunning)})
		m.settings.Page.Set("workspace")
		m.openSidebarPage("plugin:acme-tools/explorer")
		p := newShortcutsProbe(t, m)

		m.openPalette()
		p.Frame()
		if !ggui.Peek(m.pickers.PaletteOpen) {
			t.Fatal("palette did not open")
		}

		p.Key("escape")
		if ggui.Peek(m.pickers.PaletteOpen) {
			t.Fatal("first Escape did not close palette")
		}
		if got := ggui.Peek(m.chrome.SidebarPage); got != "plugin:acme-tools/explorer" {
			t.Fatalf("first Escape cleared SidebarPage while dialog was open: %q", got)
		}

		p.Key("escape")
		if got := ggui.Peek(m.chrome.SidebarPage); got != "" {
			t.Fatalf("second Escape did not clear SidebarPage: %q", got)
		}
	})
}

func TestKeymapMultiStepSequencesCancelAndTimeout(t *testing.T) {
	m := newShortcutsTestModel(t)
	m.Prefs.Update(func(pr prefs) prefs {
		pr.SequenceTimeoutMs = 400
		pr.Shortcuts = map[string]string{
			"new_session":    "ctrl+b>c",
			"toggle_sidebar": "ctrl+b>b",
		}
		pr.KeySequences = map[string]string{
			"ctrl+b>d":   "toggle_details",
			"ctrl+b>w>s": "open_settings",
		}
		return pr.normalized()
	})
	p := newShortcutsProbe(t, m)

	// 1. Multi-step sequence ctrl+b > c opens a new launch session tab, and
	// live status badge shows pending prefix mid-sequence.
	tabsBefore := len(m.layout.peekTabs())
	p.Key("ctrl+b")
	if got := m.pendingKeySequence(); got != "ctrl+b" {
		t.Fatalf("pendingKeySequence = %q, want ctrl+b", got)
	}
	wantPendingBadge := Tf("Keys: %s › …", chordLabel("ctrl+b"))
	if _, ok := p.Semantics().Find(ggui.RoleButton, wantPendingBadge); !ok {
		t.Fatalf("pending sequence badge %q not rendered in workspace header", wantPendingBadge)
	}
	if len(m.layout.peekTabs()) != tabsBefore {
		t.Fatal("prefix key alone should not trigger new_session")
	}

	p.Type(ggui.Mods{}, ggui.KeyC)
	if got := m.pendingKeySequence(); got != "" {
		t.Fatalf("pendingKeySequence after completion = %q, want empty", got)
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, wantPendingBadge); ok {
		t.Fatal("pending sequence badge remained visible after sequence completed")
	}
	if len(m.layout.peekTabs()) != tabsBefore+1 {
		t.Fatalf("tabs after ctrl+b>c = %d, want %d", len(m.layout.peekTabs()), tabsBefore+1)
	}

	// 2. Escape cancels an in-progress sequence cleanly without triggering the
	// action.
	sidebarBefore := ggui.Peek(m.chrome.SidebarOpen)
	p.Key("ctrl+b")
	if m.pendingKeySequence() != "ctrl+b" {
		t.Fatal("expected pending ctrl+b")
	}
	p.Key("escape")
	if got := m.pendingKeySequence(); got != "" {
		t.Fatalf("Escape did not clear pending sequence: %q", got)
	}
	p.Type(ggui.Mods{}, ggui.KeyB)
	if ggui.Peek(m.chrome.SidebarOpen) != sidebarBefore {
		t.Fatal("cancelled sequence still fired toggle_sidebar on subsequent 'b'")
	}

	// 3. Timeout expires a pending sequence deterministically via Probe.Advance.
	detailsBefore := ggui.Peek(m.chrome.DetailsOpen)
	p.Key("ctrl+b")
	if m.pendingKeySequence() != "ctrl+b" {
		t.Fatal("expected pending ctrl+b before timeout")
	}
	p.Advance(500 * time.Millisecond)
	if got := m.pendingKeySequence(); got != "" {
		t.Fatalf("pending sequence did not expire after timeout: %q", got)
	}
	p.Type(ggui.Mods{}, ggui.KeyD)
	if ggui.Peek(m.chrome.DetailsOpen) != detailsBefore {
		t.Fatal("expired sequence still fired toggle_details on subsequent 'd'")
	}

	// 4. Three-step sequence ctrl+b > w > s opens Settings.
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyW)
	if got := m.pendingKeySequence(); got != "ctrl+b>w" {
		t.Fatalf("pending after 2nd step = %q, want ctrl+b>w", got)
	}
	p.Type(ggui.Mods{}, ggui.KeyS)
	if got := ggui.Peek(m.settings.Page); got != "settings" {
		t.Fatalf("3-step ctrl+b>w>s did not open settings: page = %q", got)
	}
}

func TestModalKeyModesStickyOneShotExclusiveAndEscape(t *testing.T) {
	m := newShortcutsTestModel(t)
	m.Prefs.Update(func(pr prefs) prefs {
		// Rebind toggle_sidebar off cmd+b so ctrl+b sequences have zero conflict
		// on Linux/Windows as well as macOS.
		pr.Shortcuts = map[string]string{
			"toggle_sidebar": "cmd+shift+b",
		}
		pr.KeySequences = map[string]string{
			"ctrl+b>%": "split_pane_right",
			"ctrl+b>r": "mode:resize",
			"ctrl+b>o": "mode:enter:oneshot",
			"ctrl+b>p": "mode:passthrough",
		}
		pr.KeyModes = map[string]keymap.ModeConfig{
			"resize": {
				Description: "Resize and focus panes",
				Exclusive:   true,
				OneShot:     false,
				Bindings: map[string]string{
					"h": "resize_pane_left",
					"l": "resize_pane_right",
					"=": "reset_pane_sizes",
					"o": "focus_next_pane",
					"q": "mode:exit",
				},
			},
			"oneshot": {
				Exclusive: true,
				OneShot:   true,
				Bindings: map[string]string{
					"b":   "toggle_sidebar",
					"g>d": "toggle_details",
				},
			},
			"passthrough": {
				Exclusive: false,
				OneShot:   false,
				Bindings: map[string]string{
					"n": "next_tab",
				},
			},
		}
		return pr.normalized()
	})
	p := newShortcutsProbe(t, m)

	// Open two tabs and split into left/right panes via ctrl+b > % (`Shift+5`).
	m.openNew("", "")
	p.Frame()
	p.Key("ctrl+b")
	p.Type(ggui.Mods{Shift: true}, ggui.KeyDigit5)
	p.Frame()

	root := m.layout.peekTree()
	if root == nil || root.Group != nil || root.Vertical {
		t.Fatalf("ctrl+b>%% did not split horizontally: root=%#v", root)
	}

	// 1. Sticky exclusive mode (`resize`): enter via ctrl+b > r, resize twice,
	// equalize with '=', swallow unmatched keys, and exit cleanly on Escape.
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyR)
	if got := m.activeKeyMode(); got != "resize" {
		t.Fatalf("activeKeyMode = %q, want resize", got)
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, Tf("Mode: %s", "resize")); !ok {
		t.Fatal("active modal mode badge not rendered in workspace header")
	}

	p.Type(ggui.Mods{}, ggui.KeyL)
	p.Type(ggui.Mods{}, ggui.KeyL)
	if got := m.layout.peekTree().Ratio; math.Abs(got-0.60) > 1e-6 {
		t.Fatalf("split ratio after two 'l' presses = %.3f, want 0.600", got)
	}
	if got := m.activeKeyMode(); got != "resize" {
		t.Fatalf("sticky mode exited unexpectedly: %q", got)
	}

	// '=' resets split ratios back to 0.5 while keeping sticky mode active.
	p.Type(ggui.Mods{}, ggui.KeyEqual)
	if got := m.layout.peekTree().Ratio; math.Abs(got-0.50) > 1e-6 {
		t.Fatalf("split ratio after '=' = %.3f, want 0.500", got)
	}

	// 'o' cycles focus between split panes.
	prevFocus := m.layout.peekFocusGroup()
	p.Type(ggui.Mods{}, ggui.KeyO)
	if m.layout.peekFocusGroup() == prevFocus {
		t.Fatal("focus_next_pane in resize mode did not move pane focus")
	}

	// Unmatched bare key 'z' in exclusive mode does nothing and stays in resize.
	p.Type(ggui.Mods{}, ggui.KeyZ)
	if got := m.activeKeyMode(); got != "resize" {
		t.Fatalf("activeKeyMode after unmatched key = %q, want resize", got)
	}

	// Escape exits sticky exclusive mode cleanly.
	p.Key("escape")
	if got := m.activeKeyMode(); got != "" {
		t.Fatalf("Escape did not exit resize mode: activeKeyMode = %q", got)
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, Tf("Mode: %s", "resize")); ok {
		t.Fatal("modal mode badge remained visible after Escape")
	}

	// 2. Exclusive mode prevents bare keys from leaking into a focused workspace
	// text input (such as the Find bar), and first Escape exits the modal mode
	// cleanly without closing the Find bar underneath; second Escape closes Find.
	docID := seedDocTab(m, "/tmp/demo.go", "package main\n", false)
	m.showTab(docID)
	m.openFind()
	p.Frame()
	findField, ok := p.FindRole(ggui.RoleTextField, T("Find in file"))
	if !ok {
		t.Fatal("could not find Find in file text field")
	}
	p.Click(findField.Center())

	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyR)
	if m.activeKeyMode() != "resize" {
		t.Fatal("failed to enter resize mode while Find field focused")
	}
	p.TypeText(ggui.Mods{}, ggui.KeyZ, "z")
	p.Frame()
	if got := ggui.Peek(m.overlays.FindText); got != "" {
		t.Fatalf("exclusive modal mode leaked 'z' into focused Find text field: got %q, want empty", got)
	}
	p.Key("escape")
	if m.activeKeyMode() != "" {
		t.Fatalf("first Escape did not exit modal mode: %q", m.activeKeyMode())
	}
	if !ggui.Peek(m.overlays.FindOpen) {
		t.Fatal("first Escape exiting modal mode also closed Find bar prematurely")
	}
	p.Key("escape")
	if ggui.Peek(m.overlays.FindOpen) {
		t.Fatal("second Escape did not close Find bar")
	}
	m.closeTab(docID)
	p.Frame()

	// 3. One-shot mode (`oneshot`): exits automatically after a single 1-step or
	// multi-step action executes.
	sidebarBefore := ggui.Peek(m.chrome.SidebarOpen)
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyO)
	if m.activeKeyMode() != "oneshot" {
		t.Fatalf("activeKeyMode = %q, want oneshot", m.activeKeyMode())
	}
	p.Type(ggui.Mods{}, ggui.KeyB)
	if ggui.Peek(m.chrome.SidebarOpen) == sidebarBefore {
		t.Fatal("oneshot 'b' did not toggle sidebar")
	}
	if got := m.activeKeyMode(); got != "" {
		t.Fatalf("oneshot mode did not auto-exit after action: %q", got)
	}

	// Multi-step sequence `g>d` inside one-shot mode shows combined badge then
	// auto-exits after step 2.
	detailsBefore := ggui.Peek(m.chrome.DetailsOpen)
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyO)
	p.Type(ggui.Mods{}, ggui.KeyG)
	wantModeSeqBadge := Tf("Mode: %s · %s › …", "oneshot", chordLabel("g"))
	if _, ok := p.Semantics().Find(ggui.RoleButton, wantModeSeqBadge); !ok {
		t.Fatalf("combined mode+pending badge %q not rendered", wantModeSeqBadge)
	}
	p.Type(ggui.Mods{}, ggui.KeyD)
	if ggui.Peek(m.chrome.DetailsOpen) == detailsBefore {
		t.Fatal("oneshot g>d did not toggle details")
	}
	if got := m.activeKeyMode(); got != "" {
		t.Fatalf("oneshot mode did not auto-exit after g>d: %q", got)
	}

	// 4. Non-exclusive mode (`passthrough`): mode binding 'n' steps tabs in the
	// focused pane while staying active, and Escape exits cleanly.
	m.openNew("", "") // add a 2nd tab in the focused pane
	p.Frame()
	activeTabBefore := m.layout.focusedPane().Active
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyP)
	if m.activeKeyMode() != "passthrough" {
		t.Fatalf("activeKeyMode = %q, want passthrough", m.activeKeyMode())
	}
	p.Type(ggui.Mods{}, ggui.KeyN)
	if m.layout.focusedPane().Active == activeTabBefore {
		t.Fatal("passthrough 'n' (next_tab) did not switch active tab in pane")
	}
	if m.activeKeyMode() != "passthrough" {
		t.Fatal("sticky passthrough mode exited unexpectedly")
	}
	p.Key("escape")
	if m.activeKeyMode() != "" {
		t.Fatalf("Escape did not exit passthrough mode: %q", m.activeKeyMode())
	}
}

func TestShortcutsSettingsRendersSequencesModesAndKorean(t *testing.T) {
	m := newShortcutsTestModel(t)
	m.Prefs.Update(func(pr prefs) prefs {
		pr.SequenceTimeoutMs = 1200
		pr.KeySequences = map[string]string{
			"ctrl+g":   "focus_pane_right",
			"ctrl+g>h": "focus_pane_left", // intentional prefix conflict
		}
		pr.KeyModes = map[string]keymap.ModeConfig{
			"resize": {
				Description: "Resize split panes",
				Exclusive:   true,
				OneShot:     false,
				Bindings: map[string]string{
					"h": "resize_pane_left",
				},
			},
		}
		return pr.normalized()
	})
	m.settings.Page.Set("settings")
	m.settings.Section.Set("shortcuts")
	p := newShortcutsProbe(t, m)

	for _, wantText := range []string{
		T("Key sequences"),
		T("Sequence timeout"),
		T("Modal key modes"),
		"resize",
		T("Exclusive"),
		T("Sticky"),
		T("Keymap conflicts or invalid bindings were detected. Run `mako keymap conflicts` for details."),
	} {
		if _, ok := p.Semantics().Find(ggui.RoleText, wantText); !ok {
			t.Errorf("Settings -> Shortcuts missing text %q", wantText)
		}
	}

	// Switching UI language to Korean rebuilds cleanly with translated headings.
	m.Prefs.Update(func(pr prefs) prefs {
		pr.Language = "ko"
		return pr.normalized()
	})
	p.Frame()
}
