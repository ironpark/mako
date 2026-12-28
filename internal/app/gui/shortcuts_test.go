package gui

import (
	"encoding/json"
	"image"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggwd"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/keymap"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

// waitForFiles has the test's folder removed only once m, closed by then, writes
// no more files to it.
func waitForFiles(t *testing.T, m *model) {
	t.Helper()
	t.Cleanup(func() {
		for _, w := range m.fileWriters() {
			w.wait()
		}
	})
}

func newShortcutsTestModel(t *testing.T) *model {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "n1", Name: "test", Agents: agentspec.Defaults()}, "")
	waitForFiles(t, m)
	return m
}

func newShortcutsProbe(t *testing.T, m *model) *ggui.Probe {
	t.Helper()
	waitForFiles(t, m)
	p := ggui.ProbeBuilder(func() ggui.Widget { return window(m) }, ggui.Sz(1280, 800))
	p.Setup(func() { setup(m) })
	shortcuts(p, m)
	p.Frame()
	t.Cleanup(p.Close)
	return p
}

// tapInSettings scrolls the settings page down to the control labelled label,
// if it is below the fold, and taps it.
func tapInSettings(t *testing.T, p *ggui.Probe, label string) {
	t.Helper()
	p.ScrollPixels(ggui.Pt(640, 400), ggui.Pt(0, 1e5), ggui.Mods{}) // from the top
	p.Frame()
	for range 50 {
		if r, ok := p.Find(label); ok && r.Rect.Size.W > 0 && r.Rect.Size.H > 0 {
			p.Tap(label)
			return
		}
		p.ScrollPixels(ggui.Pt(640, 400), ggui.Pt(0, -60), ggui.Mods{})
		p.Frame()
	}
	t.Fatalf("%q does not scroll into view", label)
}

// Every shortcut is on the page once, whichever heading it is under.
func TestEveryShortcutIsListedOnce(t *testing.T) {
	listed := map[string]int{}
	for _, specs := range [][]shortcutSpec{
		specsOf(shortcutGroups.sessions), specsOf(shortcutGroups.waiting), specsOf(shortcutGroups.files), otherShortcuts(true), otherShortcuts(false),
	} {
		for _, spec := range specs {
			listed[spec.ID]++
		}
	}
	for _, spec := range shortcutList {
		if n := listed[spec.ID]; n != 1 {
			t.Errorf("%s is listed %d times", spec.ID, n)
		}
	}
	for _, id := range slices.Concat(shortcutGroups.sessions, shortcutGroups.waiting, shortcutGroups.files) {
		if _, ok := shortcutByID(id); !ok {
			t.Errorf("a group lists %s, which is no shortcut", id)
		}
	}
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
	wasOpen := signal.Peek(m.chrome.SidebarOpen)
	p.Key("cmd+b")
	if signal.Peek(m.chrome.SidebarOpen) == wasOpen {
		t.Fatal("default cmd+b did not toggle SidebarOpen")
	}

	// Rebind toggle_sidebar to cmd+shift+b; change takes effect immediately.
	if !m.setShortcut("toggle_sidebar", "cmd+shift+b") {
		t.Fatal("setShortcut failed")
	}
	p.Frame()

	before := signal.Peek(m.chrome.SidebarOpen)
	p.Key("cmd+b")
	if signal.Peek(m.chrome.SidebarOpen) != before {
		t.Fatal("old chord cmd+b still triggered toggle_sidebar after rebinding")
	}
	p.Key("cmd+shift+b")
	if signal.Peek(m.chrome.SidebarOpen) == before {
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
	if !signal.Peek(m.pickers.PaletteOpen) {
		t.Fatal("secondary cmd+shift+p did not open command palette")
	}
	signal.Set(m.pickers.PaletteOpen, false)
	p.Frame()

	m.setShortcut("toggle_sidebar", "cmd+shift+p")
	p.Frame()
	before = signal.Peek(m.chrome.SidebarOpen)
	p.Key("cmd+shift+p")
	if signal.Peek(m.pickers.PaletteOpen) {
		t.Fatal("cmd+shift+p still opened palette after another action claimed it")
	}
	if signal.Peek(m.chrome.SidebarOpen) == before {
		t.Fatal("cmd+shift+p did not trigger rebound toggle_sidebar")
	}

	// Resetting restores cmd+b immediately.
	m.resetShortcut("toggle_sidebar")
	p.Frame()
	before = signal.Peek(m.chrome.SidebarOpen)
	p.Key("cmd+b")
	if signal.Peek(m.chrome.SidebarOpen) == before {
		t.Fatal("resetShortcut did not restore default cmd+b")
	}
}

func TestShortcutsRecorderUI(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Set(m.settings.Page, "settings")
	signal.Set(m.settings.Section, "shortcuts")
	p := newShortcutsProbe(t, m)

	// Start recording Toggle sidebar shortcut.
	tapInSettings(t, p, Tf("Shortcut for %s", T("Toggle sidebar")))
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
	if signal.Peek(m.settings.Page) != "settings" {
		t.Fatalf("Escape while recording left settings: page = %q", signal.Peek(m.settings.Page))
	}

	// Record a new chord that collides with Save file (cmd+s): should capture
	// cmd+s without firing save, update the binding, and report conflict.
	tapInSettings(t, p, Tf("Shortcut for %s", T("Toggle sidebar")))
	p.Key("cmd+s")
	if m.isRecordingShortcut() {
		t.Fatal("valid chord cmd+s did not finish recording")
	}
	if !sameShortcutChord(m.shortcutChord("toggle_sidebar"), "cmd+s") {
		t.Fatalf("toggle_sidebar = %q, want cmd+s", m.shortcutChord("toggle_sidebar"))
	}
	conflicts := shortcutConflicts(signal.Peek(m.Prefs))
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
	tapInSettings(t, p, Tf("Reset %s", T("Toggle sidebar")))
	if !sameShortcutChord(m.shortcutChord("toggle_sidebar"), "cmd+b") {
		t.Fatalf("per-row Reset did not restore default cmd+b, got %q", m.shortcutChord("toggle_sidebar"))
	}
	if len(shortcutConflicts(signal.Peek(m.Prefs))) != 0 {
		t.Fatalf("expected no conflicts after per-row reset, got %#v", shortcutConflicts(signal.Peek(m.Prefs)))
	}

	// Recording again and pressing Backspace restores the default chord.
	m.setShortcut("toggle_sidebar", "cmd+shift+b")
	p.Frame()
	tapInSettings(t, p, Tf("Shortcut for %s", T("Toggle sidebar")))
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
	tapInSettings(t, p, T("Reset all to defaults"))
	if len(signal.Peek(m.Prefs).Shortcuts) != 0 {
		t.Fatalf("Reset all to defaults left overrides: %#v", signal.Peek(m.Prefs).Shortcuts)
	}
}

func TestSettingsEscapeReturnsToWorkspace(t *testing.T) {
	t.Run("returns to workspace on settings page", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		signal.Set(m.settings.Page, "settings")
		signal.Set(m.settings.Section, "general")
		p := newShortcutsProbe(t, m)

		p.Key("escape")
		if got := signal.Peek(m.settings.Page); got != "workspace" {
			t.Fatalf("page = %q, want workspace", got)
		}
	})

	t.Run("does nothing on workspace page", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		signal.Set(m.settings.Page, "workspace")
		p := newShortcutsProbe(t, m)

		p.Key("escape")
		if got := signal.Peek(m.settings.Page); got != "workspace" {
			t.Fatalf("page = %q, want workspace", got)
		}
	})

	t.Run("modal dialog captures Escape first", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		signal.Set(m.settings.Page, "settings")
		signal.Set(m.settings.Section, "general")
		p := newShortcutsProbe(t, m)

		m.openPalette()
		p.Frame()
		if !signal.Peek(m.pickers.PaletteOpen) {
			t.Fatal("palette did not open")
		}

		p.Key("escape")
		if signal.Peek(m.pickers.PaletteOpen) {
			t.Fatal("first Escape did not close palette dialog")
		}
		if got := signal.Peek(m.settings.Page); got != "settings" {
			t.Fatalf("first Escape left settings while dialog was open: page = %q", got)
		}

		p.Key("escape")
		if got := signal.Peek(m.settings.Page); got != "workspace" {
			t.Fatalf("second Escape did not return to workspace: page = %q", got)
		}
	})

	t.Run("focused text input keeps Escape from leaving settings", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		signal.Set(m.settings.Page, "settings")
		signal.Set(m.settings.Section, "general")
		p := newShortcutsProbe(t, m)

		field, ok := p.FindRole(ggui.RoleTextField, T("Default working directory"))
		if !ok {
			t.Fatal("could not find Default working directory text field")
		}
		p.Click(field.Center())

		p.Key("escape")
		if got := signal.Peek(m.settings.Page); got != "settings" {
			t.Fatalf("Escape while text field focused left settings: page = %q", got)
		}
	})

	t.Run("open dropdown captures first Escape then second returns to workspace", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		signal.Set(m.settings.Page, "settings")
		signal.Set(m.settings.Section, "general")
		p := newShortcutsProbe(t, m)

		sel, ok := p.FindRole(ggui.RoleSelect, T("Default agent"))
		if !ok {
			t.Fatal("could not find Default agent select")
		}
		p.Click(sel.Center())

		// Verify dropdown opened before testing Escape.
		if node, ok := p.Semantics().Find(ggui.RoleSelect, T("Default agent")); !ok || !node.Expanded.Open() {
			t.Fatalf("Default agent dropdown did not open: ok=%v expanded=%v", ok, node.Expanded)
		}

		p.Key("escape")
		if got := signal.Peek(m.settings.Page); got != "settings" {
			t.Fatalf("first Escape left settings while dropdown was open: page = %q", got)
		}
		if node, ok := p.Semantics().Find(ggui.RoleSelect, T("Default agent")); ok && node.Expanded.Open() {
			t.Fatal("first Escape did not close Default agent dropdown")
		}

		p.Key("escape")
		if got := signal.Peek(m.settings.Page); got != "workspace" {
			t.Fatalf("second Escape did not return to workspace: page = %q", got)
		}
	})

	t.Run("shortcut recorder captures first Escape then second returns to workspace", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		signal.Set(m.settings.Page, "settings")
		signal.Set(m.settings.Section, "shortcuts")
		p := newShortcutsProbe(t, m)

		tapInSettings(t, p, Tf("Shortcut for %s", T("Toggle sidebar")))
		if !m.isRecordingShortcut() {
			t.Fatal("recorder did not start")
		}

		p.Key("escape")
		if m.isRecordingShortcut() {
			t.Fatal("first Escape did not stop recording")
		}
		if got := signal.Peek(m.settings.Page); got != "settings" {
			t.Fatalf("first Escape left settings while recording: page = %q", got)
		}

		p.Key("escape")
		if got := signal.Peek(m.settings.Page); got != "workspace" {
			t.Fatalf("second Escape did not return to workspace: page = %q", got)
		}
	})
}

func TestSidebarPageEscapeReturnsToWorkspace(t *testing.T) {
	t.Run("escape clears active sidebar plugin page on workspace", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		m.setPlugins([]*protocol.PluginInfo{sidebarAndTabPlugin(protocol.PluginRunning)})
		signal.Set(m.settings.Page, "workspace")
		m.openSidebarPage("plugin:acme-tools/explorer")
		p := newShortcutsProbe(t, m)

		p.Key("escape")
		if got := signal.Peek(m.chrome.SidebarPage); got != "" {
			t.Fatalf("SidebarPage = %q, want empty after Escape", got)
		}
		if got := signal.Peek(m.settings.Page); got != "workspace" {
			t.Fatalf("Page = %q, want workspace", got)
		}
	})

	t.Run("modal dialog captures Escape before clearing sidebar plugin page", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		m.setPlugins([]*protocol.PluginInfo{sidebarAndTabPlugin(protocol.PluginRunning)})
		signal.Set(m.settings.Page, "workspace")
		m.openSidebarPage("plugin:acme-tools/explorer")
		p := newShortcutsProbe(t, m)

		m.openPalette()
		p.Frame()
		if !signal.Peek(m.pickers.PaletteOpen) {
			t.Fatal("palette did not open")
		}

		p.Key("escape")
		if signal.Peek(m.pickers.PaletteOpen) {
			t.Fatal("first Escape did not close palette")
		}
		if got := signal.Peek(m.chrome.SidebarPage); got != "plugin:acme-tools/explorer" {
			t.Fatalf("first Escape cleared SidebarPage while dialog was open: %q", got)
		}

		p.Key("escape")
		if got := signal.Peek(m.chrome.SidebarPage); got != "" {
			t.Fatalf("second Escape did not clear SidebarPage: %q", got)
		}
	})
}

func TestKeymapMultiStepSequencesCancelAndTimeout(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(pr prefs) prefs {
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
	sidebarBefore := signal.Peek(m.chrome.SidebarOpen)
	p.Key("ctrl+b")
	if m.pendingKeySequence() != "ctrl+b" {
		t.Fatal("expected pending ctrl+b")
	}
	p.Key("escape")
	if got := m.pendingKeySequence(); got != "" {
		t.Fatalf("Escape did not clear pending sequence: %q", got)
	}
	p.Type(ggui.Mods{}, ggui.KeyB)
	if signal.Peek(m.chrome.SidebarOpen) != sidebarBefore {
		t.Fatal("cancelled sequence still fired toggle_sidebar on subsequent 'b'")
	}

	// 3. Timeout expires a pending sequence deterministically via Probe.Advance.
	detailsBefore := signal.Peek(m.chrome.DetailsOpen)
	p.Key("ctrl+b")
	if m.pendingKeySequence() != "ctrl+b" {
		t.Fatal("expected pending ctrl+b before timeout")
	}
	p.Advance(500 * time.Millisecond)
	if got := m.pendingKeySequence(); got != "" {
		t.Fatalf("pending sequence did not expire after timeout: %q", got)
	}
	p.Type(ggui.Mods{}, ggui.KeyD)
	if signal.Peek(m.chrome.DetailsOpen) != detailsBefore {
		t.Fatal("expired sequence still fired toggle_details on subsequent 'd'")
	}

	// 4. Three-step sequence ctrl+b > w > s opens Settings.
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyW)
	if got := m.pendingKeySequence(); got != "ctrl+b>w" {
		t.Fatalf("pending after 2nd step = %q, want ctrl+b>w", got)
	}
	p.Type(ggui.Mods{}, ggui.KeyS)
	if got := signal.Peek(m.settings.Page); got != "settings" {
		t.Fatalf("3-step ctrl+b>w>s did not open settings: page = %q", got)
	}
}

func TestModalKeyModesStickyOneShotExclusiveAndEscape(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(pr prefs) prefs {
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
	if got := signal.Peek(m.overlays.FindText); got != "" {
		t.Fatalf("exclusive modal mode leaked 'z' into focused Find text field: got %q, want empty", got)
	}
	p.Key("escape")
	if m.activeKeyMode() != "" {
		t.Fatalf("first Escape did not exit modal mode: %q", m.activeKeyMode())
	}
	if !signal.Peek(m.overlays.FindOpen) {
		t.Fatal("first Escape exiting modal mode also closed Find bar prematurely")
	}
	p.Key("escape")
	if signal.Peek(m.overlays.FindOpen) {
		t.Fatal("second Escape did not close Find bar")
	}
	m.closeTab(docID)
	p.Frame()

	// 3. One-shot mode (`oneshot`): exits automatically after a single 1-step or
	// multi-step action executes.
	sidebarBefore := signal.Peek(m.chrome.SidebarOpen)
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyO)
	if m.activeKeyMode() != "oneshot" {
		t.Fatalf("activeKeyMode = %q, want oneshot", m.activeKeyMode())
	}
	p.Type(ggui.Mods{}, ggui.KeyB)
	if signal.Peek(m.chrome.SidebarOpen) == sidebarBefore {
		t.Fatal("oneshot 'b' did not toggle sidebar")
	}
	if got := m.activeKeyMode(); got != "" {
		t.Fatalf("oneshot mode did not auto-exit after action: %q", got)
	}

	// Multi-step sequence `g>d` inside one-shot mode shows combined badge then
	// auto-exits after step 2.
	detailsBefore := signal.Peek(m.chrome.DetailsOpen)
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyO)
	p.Type(ggui.Mods{}, ggui.KeyG)
	wantModeSeqBadge := Tf("Mode: %s · %s › …", "oneshot", chordLabel("g"))
	if _, ok := p.Semantics().Find(ggui.RoleButton, wantModeSeqBadge); !ok {
		t.Fatalf("combined mode+pending badge %q not rendered", wantModeSeqBadge)
	}
	p.Type(ggui.Mods{}, ggui.KeyD)
	if signal.Peek(m.chrome.DetailsOpen) == detailsBefore {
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
	signal.Update(m.Prefs, func(pr prefs) prefs {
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
	signal.Set(m.settings.Page, "settings")
	signal.Set(m.settings.Section, "sequences")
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
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.Language = "ko"
		return pr.normalized()
	})
	p.Frame()
}

func attachFakeShellSession(t *testing.T, m *model, id, project string) *fakeLink {
	t.Helper()
	link := newFakeLink()
	conn, err := newTermConn(id, link, 80, 24, func() {})
	if err != nil {
		t.Fatalf("newTermConn(%s): %v", id, err)
	}
	t.Cleanup(func() {
		close(link.in)
		conn.Close()
	})
	m.sessions.setConn(id, conn)
	list := append(slices.Clone(m.sessions.peekList()), &protocol.SessionInfo{
		Id:      id,
		NodeId:  "n1",
		Agent:   "shell",
		Project: project,
		State:   protocol.StateRunning,
	})
	signal.Set(m.sessions.Sessions, list)
	att := slices.Clone(signal.Peek(m.sessions.Attached))
	if !slices.Contains(att, id) {
		att = append(att, id)
	}
	signal.Set(m.sessions.Attached, att)
	return link
}

func TestNonExclusiveModePreservesBuiltinShortcutsNormalSequencesAndOneShot(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.Shortcuts = map[string]string{
			"toggle_sidebar": "cmd+shift+b",
		}
		pr.KeySequences = map[string]string{
			"ctrl+b>d": "toggle_details",
			"ctrl+b>p": "mode:passthrough",
			"ctrl+b>o": "mode:oneshot_pass",
		}
		pr.KeyModes = map[string]keymap.ModeConfig{
			"passthrough": {
				Exclusive: false,
				OneShot:   false,
				Bindings: map[string]string{
					"n":   "next_tab",
					"g>z": "zoom_in",
				},
			},
			"oneshot_pass": {
				Exclusive: false,
				OneShot:   true,
				Bindings: map[string]string{
					"n":   "next_tab",
					"g>z": "zoom_in",
				},
			},
		}
		return pr.normalized()
	})
	p := newShortcutsProbe(t, m)

	// Enter non-exclusive `passthrough` mode on the workspace launch surface so
	// uncustomized built-in `cmd+*` (`Ctrl+*` on Linux/Windows) window shortcuts
	// are not claimed by a focused terminal's shell control-key handler.
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyP)
	if m.activeKeyMode() != "passthrough" {
		t.Fatalf("activeKeyMode = %q, want passthrough", m.activeKeyMode())
	}

	// 1. Built-in 1-step primary shortcuts (cmd+t, cmd+k, cmd+shift+b) and
	// secondary shortcuts (cmd+shift+p) MUST all fire inside non-exclusive mode!
	tabsBefore := len(m.layout.peekTabs())
	p.Key("cmd+t")
	if len(m.layout.peekTabs()) != tabsBefore+1 {
		t.Fatalf("cmd+t inside non-exclusive mode failed: tabs = %d, want %d", len(m.layout.peekTabs()), tabsBefore+1)
	}
	if m.activeKeyMode() != "passthrough" {
		t.Fatalf("cmd+t exited sticky passthrough mode: %q", m.activeKeyMode())
	}

	p.Key("cmd+k")
	if !signal.Peek(m.pickers.PaletteOpen) {
		t.Fatal("cmd+k (command_palette) did not open inside non-exclusive mode")
	}
	// While Command Palette dialog is open, first Escape closes Command Palette
	// without exiting passthrough mode!
	p.Key("escape")
	p.Frame()
	if signal.Peek(m.pickers.PaletteOpen) {
		t.Fatal("Escape did not close Command Palette")
	}
	if m.activeKeyMode() != "passthrough" {
		t.Fatalf("closing Command Palette exited passthrough mode: %q", m.activeKeyMode())
	}

	// Secondary shortcut cmd+shift+p also opens Command Palette in non-exclusive mode.
	p.Key("cmd+shift+p")
	if !signal.Peek(m.pickers.PaletteOpen) {
		t.Fatal("secondary cmd+shift+p did not open Command Palette in non-exclusive mode")
	}
	signal.Set(m.pickers.PaletteOpen, false)
	p.Frame()

	// 2. Normal-mode multi-step sequence (`ctrl+b>d` -> `toggle_details`) completes
	// step 1 AND step 2 inside non-exclusive mode!
	detailsBefore := signal.Peek(m.chrome.DetailsOpen)
	p.Key("ctrl+b")
	if got := m.pendingKeySequence(); got != "ctrl+b" {
		t.Fatalf("pending sequence = %q, want ctrl+b", got)
	}
	p.Type(ggui.Mods{}, ggui.KeyD)
	if signal.Peek(m.chrome.DetailsOpen) == detailsBefore {
		t.Fatal("normal-mode sequence ctrl+b>d failed to fire inside non-exclusive mode")
	}
	if m.activeKeyMode() != "passthrough" {
		t.Fatalf("normal sequence exited sticky passthrough mode: %q", m.activeKeyMode())
	}

	// Focus terminal session s1 so bare-key non-exclusive modal bindings (`g`,
	// `n`) run against a terminal rather than a launch prompt TextInputWidget.
	_ = attachFakeShellSession(t, m, "s1", "")
	_ = attachFakeShellSession(t, m, "s2", "")
	m.showTab("s2")
	m.showTab("s1")
	m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
	p.Frame()

	// 3. Two-step Escape inside a mode: first Escape cancels pending `g` without
	// exiting `passthrough`, second Escape exits `passthrough`.
	p.Type(ggui.Mods{}, ggui.KeyG)
	if m.pendingKeySequence() != "g" {
		t.Fatalf("pending = %q, want g", m.pendingKeySequence())
	}
	p.Key("escape")
	if m.pendingKeySequence() != "" {
		t.Fatalf("first Escape did not cancel pending sequence: %q", m.pendingKeySequence())
	}
	if m.activeKeyMode() != "passthrough" {
		t.Fatalf("first Escape during pending sequence also exited mode: %q", m.activeKeyMode())
	}
	p.Key("escape")
	if m.activeKeyMode() != "" {
		t.Fatalf("second Escape did not exit mode: %q", m.activeKeyMode())
	}

	// 4. `one_shot: true` non-exclusive mode (`oneshot_pass`) stays active on
	// normal-mode 1-step (`cmd+shift+b`) and multi-step (`ctrl+b>d`) fallbacks,
	// and exits only when a mode binding (`n`) fires!
	m.showTab("s1")
	m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
	p.Frame()
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyO)
	if m.activeKeyMode() != "oneshot_pass" {
		t.Fatalf("activeKeyMode = %q, want oneshot_pass", m.activeKeyMode())
	}
	sidebarBefore := signal.Peek(m.chrome.SidebarOpen)
	p.Key("cmd+shift+b")
	if signal.Peek(m.chrome.SidebarOpen) == sidebarBefore {
		t.Fatal("cmd+shift+b did not fire inside oneshot_pass")
	}
	if m.activeKeyMode() != "oneshot_pass" {
		t.Fatal("oneshot_pass exited prematurely on 1-step normal fallback")
	}
	detailsBefore = signal.Peek(m.chrome.DetailsOpen)
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyD)
	if signal.Peek(m.chrome.DetailsOpen) == detailsBefore {
		t.Fatal("ctrl+b>d did not fire inside oneshot_pass")
	}
	if m.activeKeyMode() != "oneshot_pass" {
		t.Fatal("oneshot_pass exited prematurely on multi-step normal fallback")
	}
	activeBefore := m.layout.focusedPane().Active
	p.Type(ggui.Mods{}, ggui.KeyN)
	if m.layout.focusedPane().Active == activeBefore {
		t.Fatal("oneshot_pass 'n' did not switch tab")
	}
	if m.activeKeyMode() != "" {
		t.Fatalf("oneshot_pass did not exit after its own mode binding fired: %q", m.activeKeyMode())
	}
}

func TestNonExclusiveModeBareKeySuppressesTextLeakageInTerminalEditorAndTextInput(t *testing.T) {
	var (
		imeUpdates atomic.Int32
		lastOwner  atomic.Pointer[countingIMEProxy]
	)
	t.Cleanup(ggui.SetIME(func(h ggui.IMEHandler) ggui.IME {
		// desktopRunning: true makes Typed(s) a silent no-op, mirroring ggui's
		// nativeIME.Typed when appRunning == true in real desktop runs.
		px := &countingIMEProxy{h: h, updates: &imeUpdates, lastOwner: &lastOwner, desktopRunning: true}
		return px
	}))

	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.Shortcuts = map[string]string{
			"toggle_sidebar": "cmd+shift+b",
		}
		pr.KeySequences = map[string]string{
			"ctrl+b>p": "mode:passthrough",
			"ctrl+b>d": "toggle_details",
		}
		pr.KeyModes = map[string]keymap.ModeConfig{
			"passthrough": {
				Exclusive: false,
				OneShot:   false,
				Bindings: map[string]string{
					"d": "toggle_details",
				},
			},
		}
		return pr.normalized()
	})

	p := newShortcutsProbe(t, m)
	link1 := attachFakeShellSession(t, m, "s1", "")
	docID := seedDocTab(m, "/tmp/edit.go", "abc", false)
	m.showTab(docID)
	m.showTab("s1")
	m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
	p.Frame()
	link1.typed()

	// 1. Focused Terminal (`s1`): enter `passthrough` mode (`"d": "toggle_details"`).
	// IME updates stop while bare-key mode is active, `TypeText("d")` toggles
	// details and sends ZERO bytes to PTY, while unbound `TypeText("x")` commits
	// "x" directly even when IME.Typed is a no-op (appRunning == true)!
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyP)
	p.Frame()
	if m.activeKeyMode() != "passthrough" {
		t.Fatalf("activeKeyMode = %q, want passthrough", m.activeKeyMode())
	}
	imeUpdates.Store(0)
	p.Move(ggui.Pt(10, 10))
	if got := imeUpdates.Load(); got != 0 {
		t.Fatalf("expected SuppressIME to skip terminal IME.Update during bare-key mode, got %d updates", got)
	}

	detailsBefore := signal.Peek(m.chrome.DetailsOpen)
	p.TypeText(ggui.Mods{}, ggui.KeyD, "d")
	if signal.Peek(m.chrome.DetailsOpen) == detailsBefore {
		t.Fatal("bare key 'd' did not toggle details while terminal was focused")
	}
	if got := link1.typed(); got != "" {
		t.Fatalf("consumed bare key 'd' leaked %q into focused terminal PTY!", got)
	}

	p.TypeText(ggui.Mods{}, ggui.KeyX, "x")
	if got := link1.typed(); got != "x" {
		t.Fatalf("unbound key 'x' in passthrough mode (appRunning=true) typed %q, want \"x\"", got)
	}

	// 2. Focused Code Editor (`docID`): `TypeText("d")` fires `toggle_details`
	// without inserting "d" into the document, while `TypeText("y")` inserts "y"
	// directly even when IME.Typed is a no-op (appRunning == true)!
	m.showTab(docID)
	p.Frame()
	docModel := m.layout.docModel(docID)
	textBefore := signal.Peek(docModel.text)
	detailsBefore = signal.Peek(m.chrome.DetailsOpen)
	p.TypeText(ggui.Mods{}, ggui.KeyD, "d")
	p.Frame()
	if signal.Peek(m.chrome.DetailsOpen) == detailsBefore {
		t.Fatal("bare key 'd' did not toggle details while code editor was focused")
	}
	if got := signal.Peek(docModel.text); got != textBefore {
		t.Fatalf("consumed bare key 'd' leaked into code editor: got %q, want %q", got, textBefore)
	}
	p.TypeText(ggui.Mods{}, ggui.KeyY, "y")
	p.Frame()
	if !strings.Contains(signal.Peek(docModel.text), "y") {
		t.Fatalf("unbound key 'y' did not insert into code editor (appRunning=true): got %q", signal.Peek(docModel.text))
	}

	// 3. Focused TextInput (Find bar): TextInput stays focused (no KeyBlur or
	// focus-parking on a dummy sink), keeps native IME active (`IME.Update` runs),
	// lets bare keys pass through for uninterrupted typing, while modified
	// sequences (`ctrl+b>d`) and `Escape` still work!
	m.openFind()
	p.Frame()
	findField, ok := p.FindRole(ggui.RoleTextField, T("Find in file"))
	if !ok {
		t.Fatal("could not find Find in file text field")
	}
	p.Click(findField.Center())
	p.Frame()

	imeUpdates.Store(0)
	p.Move(findField.Center())
	if got := imeUpdates.Load(); got == 0 {
		t.Fatal("expected focused TextInput to keep native IME active without KeyBlur parking")
	}
	if foc, hasFoc := p.Semantics().Focused(); !hasFoc || foc.Role != ggui.RoleTextField {
		t.Fatalf("expected Find TextInput to retain focus without KeyBlur, got hasFocus=%v focused=%+v", hasFoc, foc)
	}

	detailsBefore = signal.Peek(m.chrome.DetailsOpen)
	p.Type(ggui.Mods{}, ggui.KeyD)
	if owner := lastOwner.Load(); owner != nil && owner.h.Commit != nil {
		owner.h.Commit("d")
	}
	p.Frame()
	if signal.Peek(m.chrome.DetailsOpen) != detailsBefore {
		t.Fatal("bare key 'd' in non-exclusive mode hijacked focused Find TextInput instead of typing")
	}
	if got := signal.Peek(m.overlays.FindText); got != "d" {
		t.Fatalf("bare key 'd' in Find TextInput gave FindText=%q, want \"d\"", got)
	}

	if owner := lastOwner.Load(); owner != nil && owner.h.Commit != nil {
		owner.h.Commit("z")
	}
	p.Frame()
	if got := signal.Peek(m.overlays.FindText); got != "dz" {
		t.Fatalf("unbound key 'z' in passthrough mode gave FindText=%q, want \"dz\"", got)
	}

	// Exit passthrough mode with Escape (Find bar stays focused; first Escape
	// exits passthrough mode!) and verify normal sequence second-step
	// TypeText("d") still suppresses paired text!
	p.Key("escape")
	if m.activeKeyMode() != "" {
		t.Fatalf("Escape did not exit passthrough mode: %q", m.activeKeyMode())
	}
	detailsBefore = signal.Peek(m.chrome.DetailsOpen)
	p.Key("ctrl+b")
	p.TypeText(ggui.Mods{}, ggui.KeyD, "d")
	p.Frame()
	if signal.Peek(m.chrome.DetailsOpen) == detailsBefore {
		t.Fatal("ctrl+b>d did not fire while Find TextInput was focused")
	}
	if got := signal.Peek(m.overlays.FindText); got != "dz" {
		t.Fatalf("sequence step 2 leaked 'd' into Find TextInput: got %q, want \"dz\"", got)
	}
}

type countingIMEProxy struct {
	h              ggui.IMEHandler
	updates        *atomic.Int32
	lastOwner      *atomic.Pointer[countingIMEProxy]
	desktopRunning bool
}

func (c *countingIMEProxy) Update(image.Rectangle) (bool, error) {
	c.updates.Add(1)
	if c.lastOwner != nil {
		c.lastOwner.Store(c)
	}
	return false, nil
}
func (*countingIMEProxy) Confirm()              {}
func (*countingIMEProxy) Cancel()               {}
func (*countingIMEProxy) Rebase(string, string) {}
func (c *countingIMEProxy) Typed(s string) {
	if c.desktopRunning {
		return
	}
	if c.h.Commit != nil && s != "" {
		c.h.Commit(s)
	}
}

func TestPaneFocusAndSplitActionsTransferRealKeyboardFocusAcrossTerminals(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.Shortcuts = map[string]string{
			"toggle_sidebar": "cmd+shift+b",
		}
		pr.KeySequences = map[string]string{
			"ctrl+b>o": "focus_next_pane",
			"ctrl+b>r": "mode:resize",
		}
		pr.KeyModes = map[string]keymap.ModeConfig{
			"resize": {
				Exclusive: true,
				OneShot:   false,
				Bindings: map[string]string{
					"h": "focus_pane_left",
					"l": "focus_pane_right",
					"v": "split_pane_right",
				},
			},
		}
		return pr.normalized()
	})

	p := newShortcutsProbe(t, m)
	link1 := attachFakeShellSession(t, m, "s1", "")
	link2 := attachFakeShellSession(t, m, "s2", "")
	m.showTab("s1")
	m.showTab("s2")
	m.splitTab("s2", m.layout.peekFocusGroup(), dropRight)
	groups := m.layout.peekTree().groups()
	if len(groups) != 2 {
		t.Fatalf("expected 2 split panes, got %d", len(groups))
	}
	leftPaneID, rightPaneID := groups[0].ID, groups[1].ID
	m.focusGroup(leftPaneID)
	m.requestPaneKeyboardFocus("", m.ws.layoutKey, leftPaneID)
	p.Frame()
	link1.typed()
	link2.typed()

	// Enable mode-1004 focus reporting on s1 so we also verify focus-out (\x1b[O)
	// when ctrl+b>o transfers focus to s2!
	link1.output(t, "\x1b[?1004h")
	conn1 := m.sessions.connOf("s1")
	waitFor(t, func() bool {
		return conn1 != nil
	})
	time.Sleep(25 * time.Millisecond)
	p.Frame()
	link1.typed()

	// 1. Typing "a" initially goes to left pane terminal s1.
	p.TypeText(ggui.Mods{}, ggui.KeyA, "a")
	if got1, got2 := link1.typed(), link2.typed(); got1 != "a" || got2 != "" {
		t.Fatalf("initial typing: s1=%q s2=%q, want s1=\"a\" s2=\"\"", got1, got2)
	}

	// 2. Sequence `ctrl+b > o` (`focus_next_pane`): FocusTrap unmounts and MUST
	// transfer real ggui keyboard focus to right pane terminal s2 instead of
	// snapping focus (or FocusGroup) back to s1!
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyO)
	p.Frame()
	if got := m.layout.peekFocusGroup(); got != rightPaneID {
		t.Fatalf("FocusGroup after ctrl+b>o = %d, want right pane %d (FocusTrap snapped back!)", got, rightPaneID)
	}
	if s1Out := link1.typed(); !strings.Contains(s1Out, "\x1b[O") {
		t.Fatalf("expected mode-1004 focus-out \\x1b[O on s1 after ctrl+b>o switched panes, got %q", s1Out)
	}
	p.TypeText(ggui.Mods{}, ggui.KeyB, "b")
	if got1, got2 := link1.typed(), link2.typed(); got1 != "" || got2 != "b" {
		t.Fatalf("typing after ctrl+b>o: s1=%q s2=%q, want s1=\"\" s2=\"b\"", got1, got2)
	}

	// 3. Sticky exclusive `resize` mode: press `h` (`focus_pane_left`) while
	// FocusTrap stays mounted, then press `Escape` to exit mode, then type "c":
	// keyboard focus must land on left pane terminal s1!
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyR)
	p.Type(ggui.Mods{}, ggui.KeyH)
	if got := m.layout.peekFocusGroup(); got != leftPaneID {
		t.Fatalf("FocusGroup after resize 'h' = %d, want %d", got, leftPaneID)
	}
	p.Key("escape")
	p.Frame()
	if got := m.layout.peekFocusGroup(); got != leftPaneID {
		t.Fatalf("FocusGroup after Escape from resize mode snapped back to %d, want %d", got, leftPaneID)
	}
	link1.typed() // drain focus-in \x1b[I
	link2.typed()
	p.TypeText(ggui.Mods{}, ggui.KeyC, "c")
	if got1, got2 := link1.typed(), link2.typed(); got1 != "c" || got2 != "" {
		t.Fatalf("typing after sticky mode focus_pane_left + Escape: s1=%q s2=%q, want s1=\"c\" s2=\"\"", got1, got2)
	}

	// 4. `split_pane_right` inside sticky exclusive mode + `Escape` transfers
	// keyboard focus to the newly split pane's launch prompt!
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyR)
	p.Type(ggui.Mods{}, ggui.KeyV) // split_pane_right opens a new launch tab in 3rd pane
	splitFocusID := m.layout.peekFocusGroup()
	if splitFocusID == leftPaneID || splitFocusID == rightPaneID {
		t.Fatalf("split_pane_right did not focus new 3rd pane: got %d", splitFocusID)
	}
	p.Key("escape")
	p.Frame()
	if got := m.layout.peekFocusGroup(); got != splitFocusID {
		t.Fatalf("Escape after split_pane_right snapped FocusGroup to %d, want %d", got, splitFocusID)
	}
	p.TypeText(ggui.Mods{}, ggui.KeyH, "h")
	p.TypeText(ggui.Mods{}, ggui.KeyI, "i")
	p.Frame()
	launch := m.launchShown()
	if launch == nil || signal.Peek(launch.Form).Prompt != "hi" {
		var gotPrompt string
		if launch != nil {
			gotPrompt = signal.Peek(launch.Form).Prompt
		}
		t.Fatalf("typing after split_pane_right did not reach new pane launch prompt: launch=%v prompt=%q", launch, gotPrompt)
	}
}

func TestPrefsNormalizePreservesInvalidKeySequencesAndKeyModesVerbatim(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	path, err := prefsPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	handEdited := `{
  "theme": "light",
  "sequence_timeout_ms": -50,
  "key_sequences": {
    "ctrl+b>": "new_session",
    "ctrl+g": "bogus_unknown_action",
    "Ctrl+X>a": "next_tab",
    "ctrl+x>a": "prev_tab"
  },
  "key_modes": {
    "bad mode": {
      "exclusive": true,
      "bindings": {
        "h": "resize_pane_left"
      }
    },
    "resize": {
      "exclusive": true,
      "bindings": {
        "not+a+chord": "resize_pane_left",
        "l": "unknown_resize_action"
      }
    }
  }
}`
	if err := os.WriteFile(path, []byte(handEdited), 0o600); err != nil {
		t.Fatal(err)
	}

	loaded := loadPrefs()
	if loaded.SequenceTimeoutMs != -50 {
		t.Fatalf("SequenceTimeoutMs = %d, want -50 preserved", loaded.SequenceTimeoutMs)
	}
	if len(loaded.KeySequences) != 4 || loaded.KeySequences["ctrl+b>"] != "new_session" || loaded.KeySequences["Ctrl+X>a"] != "next_tab" || loaded.KeySequences["ctrl+x>a"] != "prev_tab" {
		t.Fatalf("loadPrefs mutated KeySequences: %#v", loaded.KeySequences)
	}
	if len(loaded.KeyModes) != 2 || loaded.KeyModes["resize"].Bindings["not+a+chord"] != "resize_pane_left" {
		t.Fatalf("loadPrefs mutated KeyModes: %#v", loaded.KeyModes)
	}

	// Saving an unrelated setting (Theme = "dark") MUST NOT erase hand-edited entries!
	loaded.Theme = "dark"
	if err := savePrefs(loaded.normalized()); err != nil {
		t.Fatal(err)
	}
	rawBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var savedMap struct {
		Theme             string                       `json:"theme"`
		SequenceTimeoutMs int                          `json:"sequence_timeout_ms"`
		KeySequences      map[string]string            `json:"key_sequences"`
		KeyModes          map[string]keymap.ModeConfig `json:"key_modes"`
	}
	if err := json.Unmarshal(rawBytes, &savedMap); err != nil {
		t.Fatal(err)
	}
	if savedMap.Theme != "dark" || savedMap.SequenceTimeoutMs != -50 || len(savedMap.KeySequences) != 4 || len(savedMap.KeyModes) != 2 {
		t.Fatalf("savePrefs erased hand-edited keymap entries:\n%s", string(rawBytes))
	}

	// Settings ▸ Shortcuts sees all validation issues and renders the warning banner!
	m := newModel(&config.Config{NodeID: "n1", Name: "test", Agents: agentspec.Defaults()}, "")
	t.Cleanup(func() { m.prefsWriter.wait() })
	signal.Set(m.settings.Page, "settings")
	signal.Set(m.settings.Section, "shortcuts")
	p := newShortcutsProbe(t, m)
	if _, ok := p.Semantics().Find(ggui.RoleText, T("Keymap conflicts or invalid bindings were detected. Run `mako keymap conflicts` for details.")); !ok {
		t.Fatal("Settings -> Shortcuts failed to render warning banner for hand-edited invalid entries")
	}
}

func TestTabChordsWorkInFocusedTerminalEditorAndLaunchView(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.KeySequences = map[string]string{
			"ctrl+tab":       "next_tab",
			"ctrl+shift+tab": "prev_tab",
			"ctrl+b>d":       "toggle_details",
		}
		return pr.normalized()
	})

	p := newShortcutsProbe(t, m)
	link1 := attachFakeShellSession(t, m, "s1", "")
	docID := seedDocTab(m, "/tmp/tabtest.go", "line1", false)
	m.showTab("s1")
	m.showTab(docID)
	m.openNew("", "") // 3rd tab is a LaunchView (which paints inline RoleOption nodes!)
	launchID := m.layout.peekActiveTab()
	m.showTab("s1")
	m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
	p.Frame()
	link1.typed()

	// 1. Focused Terminal (`s1`): `ctrl+tab` switches to `docID` instead of moving
	// UI focus or sending '\t' to PTY, while plain `tab` still sends '\t' to PTY!
	p.Type(ggui.Mods{}, ggui.KeyTab)
	if got := link1.typed(); got != "\t" {
		t.Fatalf("plain Tab on terminal sent %q, want \"\\t\"", got)
	}
	p.Key("ctrl+tab")
	p.Frame()
	if got := m.layout.peekActiveTab(); got != docID {
		t.Fatalf("ctrl+tab from focused terminal gave active tab %q, want %q", got, docID)
	}
	if got := link1.typed(); got != "" {
		t.Fatalf("ctrl+tab leaked %q to terminal PTY", got)
	}

	// 2. Focused Code Editor (`docID`): `ctrl+tab` switches to `launchID` without
	// indenting the document!
	p.Key("ctrl+tab")
	p.Frame()
	if got := m.layout.peekActiveTab(); got != launchID {
		t.Fatalf("ctrl+tab from focused code editor gave active tab %q, want %q", got, launchID)
	}
	if got := signal.Peek(m.layout.docModel(docID).text); got != "line1" {
		t.Fatalf("ctrl+tab modified code editor text: %q", got)
	}

	// 3. Active LaunchView (`launchID`, which paints inline RoleOption items):
	// sequences (`ctrl+b>d`) AND `ctrl+shift+tab` work without being blocked by RoleOption!
	detailsBefore := signal.Peek(m.chrome.DetailsOpen)
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyD)
	if signal.Peek(m.chrome.DetailsOpen) == detailsBefore {
		t.Fatal("ctrl+b>d blocked while LaunchView (RoleOption) was visible")
	}
	p.Key("ctrl+shift+tab")
	p.Frame()
	if got := m.layout.peekActiveTab(); got != docID {
		t.Fatalf("ctrl+shift+tab from LaunchView gave active tab %q, want %q", got, docID)
	}
}

func TestWindowBlurExitsModalModeAndPendingTimerExpiresViaDeadline(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.SequenceTimeoutMs = 100
		pr.Shortcuts = map[string]string{
			"toggle_sidebar": "cmd+shift+b",
		}
		pr.KeySequences = map[string]string{
			"ctrl+b>r": "mode:resize",
		}
		pr.KeyModes = map[string]keymap.ModeConfig{
			"resize": {
				Exclusive: true,
				OneShot:   false,
				Bindings: map[string]string{
					"h":   "resize_pane_left",
					"g>l": "resize_pane_right",
				},
			},
		}
		return pr.normalized()
	})
	winFocused := ggui.State(true)
	p := ggui.ProbeBuilder(func() ggui.Widget { return window(m) }, ggui.Sz(1280, 800))
	p.Setup(func() {
		setup(m)
		m.watchWindowKeymapFocus("", winFocused)
	})
	shortcuts(p, m)
	p.Frame()
	t.Cleanup(p.Close)

	// 1. Enter sticky exclusive mode and begin a pending sequence `g`, then blur
	// the window: both active mode and pending sequence must exit immediately so
	// keymapCaptureTrap is never stuck when returning!
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyR)
	p.Type(ggui.Mods{}, ggui.KeyG)
	if m.activeKeyMode() != "resize" || m.pendingKeySequence() != "g" || !m.isKeymapGrabbingKeys() {
		t.Fatalf("pre-blur state: mode=%q pending=%q grabbing=%v", m.activeKeyMode(), m.pendingKeySequence(), m.isKeymapGrabbingKeys())
	}
	signal.Set(winFocused, false)
	p.Frame()
	if m.activeKeyMode() != "" || m.pendingKeySequence() != "" || m.isKeymapGrabbingKeys() {
		t.Fatalf("after window blur: mode=%q pending=%q grabbing=%v, want all cleared", m.activeKeyMode(), m.pendingKeySequence(), m.isKeymapGrabbingKeys())
	}

	// 2. Real wall-clock pending timer uses PendingDeadline() and re-arms on an
	// early timer wakeup instead of stalling in pending state!
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.SequenceTimeoutMs = 150
		return pr.normalized()
	})
	signal.Set(winFocused, true)
	p.Frame()
	p.Key("ctrl+b")
	if m.pendingKeySequence() != "ctrl+b" {
		t.Fatalf("expected pending ctrl+b, got %q", m.pendingKeySequence())
	}
	st := shortcutStateOf(m)
	if st.pendingTimer == nil {
		t.Fatal("expected pendingTimer to be armed")
	}
	// Force an early wakeup at 1ms (well before the 150ms PendingDeadline).
	st.pendingTimer.Reset(time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	p.Frame()
	if got := m.pendingKeySequence(); got != "ctrl+b" {
		t.Fatalf("early timer wakeup expired sequence prematurely: got %q, want ctrl+b", got)
	}
	if st.pendingTimer == nil {
		t.Fatal("early timer wakeup failed to re-arm pendingTimer for remaining deadline")
	}
	waitFor(t, func() bool {
		p.Frame()
		return m.pendingKeySequence() == ""
	})
}

func TestSecondaryWindowsSupportSequencesAndModalModes(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.Shortcuts = map[string]string{
			"toggle_sidebar": "cmd+shift+b",
			"save_file":      "ctrl+b>s",
		}
		pr.KeySequences = map[string]string{
			"ctrl+b>n": "next_tab",
			"ctrl+b>r": "mode:resize",
		}
		pr.KeyModes = map[string]keymap.ModeConfig{
			"resize": {
				Exclusive: true,
				OneShot:   false,
				Bindings: map[string]string{
					"l": "resize_pane_right",
				},
			},
		}
		return pr.normalized()
	})

	// 1. Detached split-pane window executes multi-step `next_tab` (`ctrl+b>n`)!
	doc1 := seedDocTab(m, "/tmp/sec1.md", "# One\n", false)
	doc2 := seedDocTab(m, "/tmp/sec2.md", "# Two\n", false)
	m.showTab(doc1)
	m.showTab(doc2)
	groupID := m.layout.peekFocusGroup()
	ref := paneRef{Key: m.ws.layoutKey, GroupID: groupID}
	owner := paneWindowOwner(ref)
	m.popoutPane(ref)

	pPane := ggui.ProbeBuilder(func() ggui.Widget {
		m.bindWindowShortcuts(ggui.CurrentHost(), owner, nil, func() (string, string) {
			if g := m.peekLayoutForKey(ref.Key).group(ref.GroupID); g != nil {
				return ref.Key, g.Active
			}
			return ref.Key, ""
		})
		return detachedPaneRoot(m, ref, func() { m.dockPane(ref) })
	}, ggui.Sz(800, 500))
	t.Cleanup(pPane.Close)
	pPane.Frame()

	activeBefore := m.peekLayoutForKey(ref.Key).group(ref.GroupID).Active
	pPane.Key("ctrl+b")
	pPane.Type(ggui.Mods{}, ggui.KeyN)
	pPane.Frame()
	if got := m.peekLayoutForKey(ref.Key).group(ref.GroupID).Active; got == activeBefore {
		t.Fatalf("detached pane window ctrl+b>n did not switch tabs (still %q)", got)
	}
	m.dockPane(ref)

	// 2. Space window executes modal `resize` mode (`ctrl+b>r`, `l`, `Escape`)
	// on its own split layout without mutating the main window!
	signal.Set(m.Spaces, spaceList{
		Spaces: []space{{ID: "sp-sec", Name: "Secondary"}},
	})
	sw := m.openSpaceWindow("sp-sec")
	if sw == nil {
		t.Fatal("openSpaceWindow returned nil")
	}
	spKey := sw.peekLayoutKey()
	m.openNewInKey(spKey, 1, "", "")
	m.openNewInKey(spKey, 1, "", "")
	spGroup := m.peekLayoutForKey(spKey).group(1)
	m.splitTabInKey(spKey, spGroup.Active, 1, dropRight)

	pSpace := ggui.ProbeBuilder(func() ggui.Widget {
		m.bindWindowShortcuts(ggui.CurrentHost(), sw.spaceID, sw, func() (string, string) {
			return sw.peekLayoutKey(), m.peekSpaceWindowActiveTab(sw)
		})
		return spaceWindowRoot(m, sw)
	}, ggui.Sz(960, 640))
	t.Cleanup(pSpace.Close)
	pSpace.Frame()

	pSpace.Key("ctrl+b")
	pSpace.Type(ggui.Mods{}, ggui.KeyR)
	if got := m.activeKeyModeFor(sw.spaceID); got != "resize" {
		t.Fatalf("space window activeKeyMode = %q, want resize", got)
	}
	pSpace.Type(ggui.Mods{}, ggui.KeyL)
	if got := m.peekLayoutForKey(spKey).Ratio; math.Abs(got-0.55) > 1e-6 {
		t.Fatalf("space window resize ratio = %.3f, want 0.550", got)
	}
	pSpace.Key("escape")
	if got := m.activeKeyModeFor(sw.spaceID); got != "" {
		t.Fatalf("Escape did not exit space window modal mode: %q", got)
	}
}

func TestKeymapCatalogParityGGWDChordParityDuplicateSelfBannerResetAllAndKoreanConflicts(t *testing.T) {
	// 1. Single-source-of-truth action catalog parity: every built-in action in
	// keymap.Actions() has a non-nil GUI handler in m.shortcutAction and label.
	m := newShortcutsTestModel(t)
	for _, a := range keymap.Actions() {
		if m.shortcutAction(a.ID) == nil {
			t.Errorf("keymap action %q has nil m.shortcutAction handler", a.ID)
		}
		if translatedActionLabel(a.ID) == "" {
			t.Errorf("keymap action %q has empty translatedActionLabel", a.ID)
		}
	}

	// 2. ggwd <-> keymap key table & chord parser parity (`abiriadev` Inline #7):
	// every non-modifier ggwd.Key in 0..ggwd.KeyMax must resolve in keymap with
	// identical String() and canonical ParseChord output, and vice versa.
	for wk := ggwd.Key(0); wk <= ggwd.KeyMax; wk++ {
		if isModifierKey(wk) {
			continue
		}
		name := wk.String()
		if strings.HasPrefix(name, "Key(") {
			continue
		}
		kk, ok := keymap.KeyFromName(name)
		if !ok {
			t.Errorf("ggwd.Key(%d) %q missing from keymap.KeyFromName", wk, name)
			continue
		}
		if kk.String() != name {
			t.Errorf("key String() drift for %q: keymap=%q vs ggwd=%q", name, kk.String(), name)
		}
		wChord, wErr := ggwd.ParseChord("ctrl+" + name)
		kChord, kErr := keymap.ParseChord("ctrl+" + name)
		if (wErr == nil) != (kErr == nil) {
			t.Errorf("ParseChord(\"ctrl+%s\") error drift: ggwd=%v vs keymap=%v", name, wErr, kErr)
			continue
		}
		if wErr == nil && kChord.String() != wChord.String() {
			t.Errorf("ParseChord(\"ctrl+%s\") canonical drift: keymap=%q vs ggwd=%q", name, kChord.String(), wChord.String())
		}
	}
	for kk := keymap.Key(1); kk.String() != ""; kk++ {
		name := kk.String()
		wChord, wErr := ggwd.ParseChord("ctrl+" + name)
		kChord, kErr := keymap.ParseChord("ctrl+" + name)
		if wErr != nil || kErr != nil || wChord.String() != kChord.String() {
			t.Errorf("keymap.Key %q reverse parity with ggwd failed: ggwd=(%q,%v) keymap=(%q,%v)",
				name, wChord.String(), wErr, kChord.String(), kErr)
		}
	}

	// 3. Settings UI duplicate-self conflict banner (`shortcuts`/default + `key_sequences`
	// binding the same primary action `new_session` to `cmd+t`) renders the warning banner!
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.KeySequences = map[string]string{
			"cmd+t": "new_session",
		}
		return pr.normalized()
	})
	signal.Set(m.settings.Page, "settings")
	signal.Set(m.settings.Section, "shortcuts")
	p := newShortcutsProbe(t, m)
	if _, ok := p.Semantics().Find(ggui.RoleText, T("Keymap conflicts or invalid bindings were detected. Run `mako keymap conflicts` for details.")); !ok {
		t.Fatal("duplicate-self primary binding (cmd+t -> new_session in default + key_sequences) did not render conflict warning banner")
	}

	// 4. `resetAllShortcuts()` resets primary overrides while preserving
	// non-primary and `action:<id>` entries in `Prefs.Shortcuts`.
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.Shortcuts = map[string]string{
			"toggle_sidebar": "cmd+shift+b",
			"next_tab":       "ctrl+tab",
			"action:deploy":  "cmd+shift+y",
		}
		pr.KeySequences = nil
		return pr.normalized()
	})
	m.syncShortcuts()
	m.resetAllShortcuts()
	gotShortcuts := signal.Peek(m.Prefs).Shortcuts
	if _, hasPrimary := gotShortcuts["toggle_sidebar"]; hasPrimary {
		t.Fatalf("resetAllShortcuts left primary override toggle_sidebar: %#v", gotShortcuts)
	}
	if gotShortcuts["next_tab"] != "ctrl+tab" || gotShortcuts["action:deploy"] != "cmd+shift+y" {
		t.Fatalf("resetAllShortcuts wiped non-primary Shortcuts entries: %#v", gotShortcuts)
	}

	// 5. Korean localization of conflict descriptions in `keymapBindingRow`:
	// verify Korean strings render instead of raw English "shadows ..." / "duplicate of ...".
	signal.Set(m.settings.Section, "sequences")
	i18n.Set("ko")
	t.Cleanup(func() { i18n.Set("en") })
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.Language = "ko"
		pr.KeySequences = map[string]string{
			"ctrl+g":   "focus_pane_right",
			"ctrl+g>h": "focus_pane_left",
		}
		return pr.normalized()
	})
	p.Frame()
	semStr := p.Semantics().String()
	if strings.Contains(semStr, "shadows ") || strings.Contains(semStr, "shadowed by ") || strings.Contains(semStr, "duplicate of ") {
		t.Fatalf("untranslated English conflict string rendered in Korean UI:\n%s", semStr)
	}
	if !strings.Contains(semStr, "바인딩을 가림") || !strings.Contains(semStr, "바인딩에 가려짐") {
		t.Fatalf("expected Korean conflict labels in semantics tree:\n%s", semStr)
	}
}

func TestDetachTabRestrictedToSessionTabs(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.KeySequences = map[string]string{
			"ctrl+b>d": "detach_tab",
		}
		return pr.normalized()
	})
	p := newShortcutsProbe(t, m)

	// 1. Dirty file editor tab must NOT be closed or orphaned by detach_tab.
	docID := seedDocTab(m, "/tmp/dirty.go", "package main\n", false)
	m.showTab(docID)
	signal.Set(m.layout.docs[docID].text, "package main\n// unsaved edit\n")
	m.docEdited(docID, "package main\n// unsaved edit\n")
	p.Frame()
	if d, ok := m.doc(docID); !ok || !d.Dirty {
		t.Fatalf("expected doc tab to be dirty: ok=%v doc=%+v", ok, d)
	}

	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyD)
	p.Frame()
	if got := m.layout.peekActiveTab(); got != docID {
		t.Fatalf("detach_tab closed or switched away from dirty doc tab: active=%q, want %q", got, docID)
	}
	if !slices.Contains(m.allTabs(), docID) {
		t.Fatalf("dirty doc tab %q removed from open tabs: %v", docID, m.allTabs())
	}
	if d, ok := m.doc(docID); !ok || !d.Dirty || m.layout.docs[docID] == nil {
		t.Fatalf("dirty doc state altered after detach_tab: ok=%v doc=%+v", ok, d)
	}

	// 2. Launch tab must NOT be closed without launch cleanup by detach_tab.
	m.openNew("", "")
	p.Frame()
	launchID := m.layout.peekActiveTab()
	if !isLaunchTab(launchID) {
		t.Fatalf("expected active launch tab, got %q", launchID)
	}
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyD)
	p.Frame()
	if got := m.layout.peekActiveTab(); got != launchID || m.launchShown() == nil {
		t.Fatalf("detach_tab closed launch tab: active=%q launchShown=%v", got, m.launchShown())
	}

	// 3. Plugin tab must NOT be closed without plugin tab cleanup by detach_tab.
	m.openPluginTab(pluginTab{
		Block:    "plugin:demo/graph",
		PluginID: "demo",
		Key:      "det-test",
		Title:    "Demo Graph",
	})
	p.Frame()
	plugID := m.layout.peekActiveTab()
	if !isPluginTab(plugID) {
		t.Fatalf("expected active plugin tab, got %q", plugID)
	}
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyD)
	p.Frame()
	if got := m.layout.peekActiveTab(); got != plugID {
		t.Fatalf("detach_tab closed plugin tab: active=%q, want %q", got, plugID)
	}
	if _, ok := signal.Get(m.layout.PluginTabs)[plugID]; !ok {
		t.Fatalf("plugin tab entry %q missing from layout.PluginTabs", plugID)
	}

	// 4. Session tab IS detached from the tab bar while leaving the session alive.
	_ = attachFakeShellSession(t, m, "s-det", "")
	m.showTab("s-det")
	p.Frame()
	if got := m.layout.peekActiveTab(); got != "s-det" {
		t.Fatalf("expected active session tab s-det, got %q", got)
	}
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyD)
	p.Frame()
	if slices.Contains(m.allTabs(), "s-det") {
		t.Fatalf("detach_tab did not detach session tab s-det: tabs=%v", m.allTabs())
	}
	if _, ok := m.session("s-det"); !ok {
		t.Fatal("detach_tab killed session s-det instead of detaching its tab")
	}
}

func TestTextInputYieldsKeymapChordsAndSequencePrefixes(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.KeySequences = map[string]string{
			"alt+left": "focus_pane_left",
			"cmd+a>d":  "toggle_details",
			"ctrl+a>c": "new_session",
		}
		return pr.normalized()
	})
	p := newShortcutsProbe(t, m)

	// Left pane: shell terminal session s1. Right pane: Claude session s2 in Chat view.
	link1 := attachFakeShellSession(t, m, "s1", "")
	link2 := newFakeLink()
	conn2, err := newTermConn("s2", link2, 80, 24, func() { p.Post(func() {}) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		close(link2.in)
		conn2.Close()
	})
	m.sessions.conns["s2"] = conn2
	signal.Update(m.sessions.Attached, func(prev []string) []string {
		return append(slices.Clone(prev), "s2")
	})
	signal.Update(m.sessions.Sessions, func(prev []*protocol.SessionInfo) []*protocol.SessionInfo {
		return append(slices.Clone(prev), &protocol.SessionInfo{
			Id:      "s2",
			Agent:   "claude",
			Project: "/tmp",
			State:   protocol.StateRunning,
		})
	})

	m.showTab("s1")
	m.showTab("s2")
	m.toggleChatOf("s2")
	m.splitTab("s2", m.layout.peekFocusGroup(), dropRight)
	groups := m.layout.peekTree().groups()
	if len(groups) != 2 {
		t.Fatalf("expected 2 split panes, got %d", len(groups))
	}
	leftPaneID, rightPaneID := groups[0].ID, groups[1].ID
	m.focusGroup(rightPaneID)
	p.Frame()

	composerNode, ok := p.FindRole(ggui.RoleTextField, T("Message"))
	if !ok {
		t.Fatalf("could not find chat composer TextField:\n%s", p.Semantics().String())
	}
	p.Click(composerNode.Center())
	p.Text("hello world")
	p.Frame()
	draft := m.chatState("s2").draft
	if got := signal.Peek(draft); got != "hello world" {
		t.Fatalf("composer draft = %q, want \"hello world\"", got)
	}
	link1.typed()

	// 1. Pressing Alt+Left while the Chat composer has focus yields to
	// `focus_pane_left` instead of being swallowed by TextInput word-left,
	// transferring real keyboard focus to the left pane terminal!
	p.Type(ggui.Mods{Alt: true}, ggui.KeyArrowLeft)
	p.Frame()
	if got := m.layout.peekFocusGroup(); got != leftPaneID {
		t.Fatalf("FocusGroup after Alt+Left in composer = %d, want left pane %d", got, leftPaneID)
	}
	p.TypeText(ggui.Mods{}, ggui.KeyX, "x")
	p.Frame()
	if got := link1.typed(); !strings.Contains(got, "x") {
		t.Fatalf("typing after Alt+Left from composer did not reach left terminal: s1=%q", got)
	}
	if got := signal.Peek(draft); got != "hello world" {
		t.Fatalf("typing after Alt+Left stayed in right pane composer: draft=%q", got)
	}

	// 2. Click back into the Chat composer and trigger `cmd+a > d` (where `cmd+a`
	// is normally claimed by TextInputWidget.ClaimsChord for Select All): `cmd+a`
	// enters pending sequence state and `d` toggles details without replacing or
	// leaking into the composer text!
	composerNode, ok = p.FindRole(ggui.RoleTextField, T("Message"))
	if !ok {
		t.Fatal("chat composer TextField missing")
	}
	p.Click(composerNode.Center())
	p.Frame()
	detailsBefore := signal.Peek(m.chrome.DetailsOpen)
	p.Key("cmd+a")
	if got := m.pendingKeySequence(); !sameShortcutChord(got, "cmd+a") {
		t.Fatalf("pending sequence after cmd+a in composer = %q, want cmd+a", got)
	}
	p.TypeText(ggui.Mods{}, ggui.KeyD, "d")
	p.Frame()
	if signal.Peek(m.chrome.DetailsOpen) == detailsBefore {
		t.Fatal("cmd+a>d did not toggle details while composer was focused")
	}
	if got := signal.Peek(draft); got != "hello world" {
		t.Fatalf("cmd+a>d selected/replaced composer draft: got %q, want \"hello world\"", got)
	}

	// 3. Focus the Find TextInput and trigger `ctrl+a > c` (`new_session`): opens
	// a new launch tab without leaking 'c' into FindText.
	signal.Set(m.chrome.DetailsOpen, false)
	m.showTab("s1")
	m.openFind()
	p.Frame()
	if _, ok := p.FindRole(ggui.RoleTextField, T("Find in session")); !ok {
		t.Fatalf("could not find Find in session TextField:\n%s", p.Semantics().String())
	}
	p.Text("abc")
	p.Frame()
	if got := signal.Peek(m.overlays.FindText); got != "abc" {
		foc, hasFoc := p.Semantics().Focused()
		t.Fatalf("initial FindText = %q, want \"abc\" (hasFocus=%v focused=%+v)", got, hasFoc, foc)
	}
	p.Key("ctrl+a")
	p.TypeText(ggui.Mods{}, ggui.KeyC, "c")
	p.Frame()
	if !isLaunchTab(m.layout.peekActiveTab()) {
		t.Fatalf("ctrl+a>c while Find TextInput focused did not open launch tab: active=%q", m.layout.peekActiveTab())
	}
	if got := signal.Peek(m.overlays.FindText); got != "abc" {
		t.Fatalf("ctrl+a>c mutated FindText: got %q, want \"abc\"", got)
	}
}

func newShortcutsWindowProbe(t *testing.T, m *model) *ggui.WindowProbe {
	t.Helper()
	waitForFiles(t, m)
	wp := ggui.NewWindowProbe(func() ggui.Widget { return window(m) }, ggui.Sz(1280, 800))
	wp.Window().Setup(func() { setup(m) })
	shortcuts(wp.Window(), m)
	wp.SetFocused(true)
	wp.Run(16*time.Millisecond, 15)
	t.Cleanup(wp.Close)
	return wp
}

func TestKeymapWindowsComeToRestWithoutInfiniteOnFrameLoop(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.CursorBlink = false
		pr.SequenceTimeoutMs = 300
		pr.KeySequences = map[string]string{
			"ctrl+m":   "mode:passthrough",
			"ctrl+b>d": "toggle_details",
		}
		pr.KeyModes = map[string]keymap.ModeConfig{
			"passthrough": {
				Exclusive: false,
				Bindings: map[string]string{
					"d": "toggle_details",
				},
			},
		}
		return pr.normalized()
	})

	wp := newShortcutsWindowProbe(t, m)
	doc1 := seedDocTab(m, "/tmp/idle1.go", "package main\n", false)
	doc2 := seedDocTab(m, "/tmp/idle2.go", "package sub\n", false)
	m.showTab(doc1)

	// 1. Main window comes to rest (`Next == false`) instead of running an
	// infinite 60-120 FPS OnFrame redraw loop.
	frames := wp.Run(16*time.Millisecond, 30)
	if len(frames) == 0 || frames[len(frames)-1].Next {
		t.Fatalf("main window never came to rest while idle (ran %d frames, last.Next=%v)", len(frames), frames[len(frames)-1].Next)
	}

	// 2. Entering a bare-key non-exclusive mode via a 1-step chord (`ctrl+m`)
	// runs a single IME sync frame and immediately comes back to rest.
	wp.Key("ctrl+m")
	frames = wp.Run(16*time.Millisecond, 10)
	if m.activeKeyMode() != "passthrough" {
		t.Fatalf("activeKeyMode = %q, want passthrough", m.activeKeyMode())
	}
	if frames[len(frames)-1].Next {
		t.Fatalf("main window failed to come to rest in passthrough mode (ran %d frames)", len(frames))
	}
	wp.Key("escape")
	frames = wp.Run(16*time.Millisecond, 10)
	if m.activeKeyMode() != "" || frames[len(frames)-1].Next {
		t.Fatalf("main window failed to come to rest after exiting mode (mode=%q, next=%v)", m.activeKeyMode(), frames[len(frames)-1].Next)
	}

	// 3. Pending sequence runs its one-shot IME sync frame, then sleeps until
	// its timeout deadline rather than spinning every frame, expires, and rests.
	wp.Key("ctrl+b")
	first := wp.Step(16 * time.Millisecond)
	if m.pendingKeySequence() != "ctrl+b" {
		t.Fatalf("pendingKeySequence = %q, want ctrl+b", m.pendingKeySequence())
	}
	if first.Next {
		first = wp.Step(16 * time.Millisecond)
	}
	if first.Next {
		t.Fatal("pending sequence kept requesting immediate vsync frames instead of sleeping until deadline")
	}
	idleFrames := wp.Idle(16*time.Millisecond, time.Second)
	if len(idleFrames) > 4 {
		t.Fatalf("expected at most a couple of wake frames to expire pending sequence, got %d frames", len(idleFrames))
	}
	if m.pendingKeySequence() != "" {
		t.Fatalf("pendingKeySequence after idle timeout = %q, want empty", m.pendingKeySequence())
	}

	// 4. Secondary detached-pane window (`bindWindowShortcuts`) also comes to rest.
	m.window = nil // headless WindowProbe has no *ggui.App for OpenWindow
	m.showTab(doc2)
	m.splitTab(doc2, m.layout.peekFocusGroup(), dropRight)
	groups := m.layout.peekTree().groups()
	ref := paneRef{Key: m.ws.layoutKey, GroupID: groups[1].ID}
	owner := paneWindowOwner(ref)
	m.popoutPane(ref)

	wpPane := ggui.NewWindowProbe(func() ggui.Widget {
		m.bindWindowShortcuts(ggui.CurrentHost(), owner, nil, func() (string, string) {
			if g := m.peekLayoutForKey(ref.Key).group(ref.GroupID); g != nil {
				return ref.Key, g.Active
			}
			return ref.Key, ""
		})
		return detachedPaneRoot(m, ref, func() { m.dockPane(ref) })
	}, ggui.Sz(800, 500))
	t.Cleanup(wpPane.Close)
	wpPane.SetFocused(true)
	paneFrames := wpPane.Run(16*time.Millisecond, 30)
	if len(paneFrames) == 0 || paneFrames[len(paneFrames)-1].Next {
		t.Fatalf("detached pane window never came to rest while idle (ran %d frames, last.Next=%v)", len(paneFrames), paneFrames[len(paneFrames)-1].Next)
	}
}

func TestOrderedIMETextBeforeKeyPressInNonExclusiveBareKeyMode(t *testing.T) {
	var imeUpdates atomic.Int32
	t.Cleanup(ggui.SetIME(func(h ggui.IMEHandler) ggui.IME {
		return &countingIMEProxy{h: h, updates: &imeUpdates, desktopRunning: true}
	}))

	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.CursorBlink = false
		pr.KeySequences = map[string]string{
			"ctrl+m": "mode:passthrough",
		}
		pr.KeyModes = map[string]keymap.ModeConfig{
			"passthrough": {
				Exclusive: false,
				OneShot:   false,
				Bindings: map[string]string{
					"d": "toggle_details",
				},
			},
		}
		return pr.normalized()
	})

	wp := newShortcutsWindowProbe(t, m)
	link1 := attachFakeShellSession(t, m, "s1", "")
	docID := seedDocTab(m, "/tmp/ordered.go", "abc", false)
	m.showTab(docID)
	m.showTab("s1")
	m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
	wp.Run(16*time.Millisecond, 15)
	link1.typed()

	// Enter bare-key non-exclusive mode via a 1-step chord (`ctrl+m`): the
	// one-shot IME sync post disables IME updates on the follow-up frame without
	// leaving native IME enabled, then comes back to rest.
	wp.Key("ctrl+m")
	wp.Step(16 * time.Millisecond)
	if m.activeKeyMode() != "passthrough" {
		t.Fatalf("activeKeyMode = %q, want passthrough", m.activeKeyMode())
	}
	imeUpdates.Store(0)
	syncFrames := wp.Run(16*time.Millisecond, 10)
	if got := imeUpdates.Load(); got != 0 {
		t.Fatalf("expected 1-step mode entry follow-up frame to disable terminal IME.Update, got %d updates", got)
	}
	if syncFrames[len(syncFrames)-1].Next {
		t.Fatal("expected window to come to rest after 1-step mode entry IME sync")
	}

	// 1. Focused Terminal (`s1`) with SetTextInputOrdered(true) event order
	// ([frameEventText, frameEventKeyPress]):
	// - Bound bare key 'd' (`Text("d")` BEFORE `Key("d")`) fires `toggle_details`
	//   and leaks ZERO bytes to PTY!
	// - Unbound burst `["a", "d", "b"]` in ordered `[Text, Key]` sequence sends
	//   "ab" directly to PTY (even though IME.Typed is a no-op!) and toggles details!
	detailsBefore := signal.Peek(m.chrome.DetailsOpen)
	wp.Text("d")
	wp.Key("d")
	wp.Step(16 * time.Millisecond)
	if signal.Peek(m.chrome.DetailsOpen) == detailsBefore {
		t.Fatal("ordered [Text, Key] bare 'd' did not toggle details on terminal")
	}
	if got := link1.typed(); got != "" {
		t.Fatalf("ordered [Text, Key] consumed bare 'd' leaked %q into terminal PTY!", got)
	}

	detailsBefore = signal.Peek(m.chrome.DetailsOpen)
	wp.Text("a")
	wp.Key("a")
	wp.Text("d")
	wp.Key("d")
	wp.Text("b")
	wp.Key("b")
	wp.Step(16 * time.Millisecond)
	if signal.Peek(m.chrome.DetailsOpen) == detailsBefore {
		t.Fatal("ordered burst 'd' did not toggle details on terminal")
	}
	if got := link1.typed(); got != "ab" {
		t.Fatalf("ordered burst [a, d, b] on terminal (appRunning=true) typed %q, want \"ab\"", got)
	}

	// 2. Focused Code Editor (`docID`) with SetTextInputOrdered(true) event order
	// ([frameEventText, frameEventKeyPress]):
	// - Bound bare key 'd' (`Text("d")` BEFORE `Key("d")`) toggles details
	//   without mutating the buffer or marking the document dirty!
	// - Unbound 'y' (`Text("y")` BEFORE `Key("y")`) inserts "y" directly!
	m.showTab(docID)
	m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
	wp.Run(16*time.Millisecond, 10)
	docModel := m.layout.docModel(docID)
	textBefore := signal.Peek(docModel.text)

	detailsBefore = signal.Peek(m.chrome.DetailsOpen)
	wp.Text("d")
	wp.Key("d")
	wp.Step(16 * time.Millisecond)
	if signal.Peek(m.chrome.DetailsOpen) == detailsBefore {
		t.Fatal("ordered [Text, Key] bare 'd' did not toggle details on code editor")
	}
	if got := signal.Peek(docModel.text); got != textBefore {
		t.Fatalf("ordered [Text, Key] consumed bare 'd' leaked into code editor: got %q, want %q", got, textBefore)
	}
	if info, ok := m.doc(docID); !ok || info.Dirty {
		t.Fatalf("ordered [Text, Key] consumed bare 'd' marked clean doc dirty: ok=%v dirty=%v", ok, info.Dirty)
	}

	wp.Text("y")
	wp.Key("y")
	wp.Step(16 * time.Millisecond)
	if got := signal.Peek(docModel.text); !strings.Contains(got, "y") {
		t.Fatalf("ordered [Text, Key] unbound 'y' (appRunning=true) did not insert into code editor: got %q", got)
	}
}

func TestSamePaneFocusActionsDoNotLeakFocusingPane(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.Shortcuts = map[string]string{
			"toggle_sidebar": "cmd+shift+b",
		}
		pr.KeySequences = map[string]string{
			"ctrl+j":   "toggle_chat",
			"ctrl+t":   "next_tab",
			"ctrl+b>n": "next_tab",
			"ctrl+b>x": "detach_tab",
		}
		return pr.normalized()
	})

	p := newShortcutsProbe(t, m)
	_ = attachFakeShellSession(t, m, "s1", "")
	_ = attachFakeShellSession(t, m, "s2", "")
	_ = attachFakeShellSession(t, m, "s3", "")
	m.showTab("s1")
	m.showTab("s2")
	m.showTab("s3")
	// Split s3 into the right pane so left pane has [s1, s2] and right pane has [s3].
	m.splitTab("s3", m.layout.peekFocusGroup(), dropRight)
	groups := m.layout.peekTree().groups()
	if len(groups) != 2 {
		t.Fatalf("expected 2 split panes, got %d", len(groups))
	}
	leftPaneID, rightPaneID := groups[0].ID, groups[1].ID
	// Switch right pane to chat view so its composer TextInput is a standard Tab
	// stop we can focus without mouse-clicking.
	m.toggleChatOf("s3")
	m.focusGroup(leftPaneID)
	m.requestPaneKeyboardFocus("", m.ws.layoutKey, leftPaneID)
	p.Frame()

	assertNoFocusingPaneLeak := func(step string) {
		t.Helper()
		if got := m.layout.focusingPane; got != (paneRef{}) {
			t.Fatalf("%s leaked m.layout.focusingPane = %+v, want zero", step, got)
		}
	}

	// 1. 1-step same-pane actions: toggle_chat, next_tab, new_session, detach_tab.
	p.Key("ctrl+j") // toggle_chat on left pane
	p.Frame()
	assertNoFocusingPaneLeak("toggle_chat (1)")

	p.Key("ctrl+j") // toggle_chat back on left pane
	p.Frame()
	assertNoFocusingPaneLeak("toggle_chat (2)")

	p.Key("ctrl+t") // next_tab on left pane
	p.Frame()
	assertNoFocusingPaneLeak("1-step next_tab")

	// 2. 2-step sequence same-pane action (`ctrl+b > n` -> `next_tab`, where
	// keymapCaptureTrap unmounts onto the SAME already-focused pane!).
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyN)
	p.Frame()
	p.Frame() // allow one-shot post cleanup after trap release
	assertNoFocusingPaneLeak("2-step sequence next_tab")

	// 3. Same-pane detach_tab on session tab s2 (leaving s1 in left pane).
	m.editLayout(func(root *layoutNode) int {
		if g := root.group(leftPaneID); g != nil && slices.Contains(g.Tabs, "s2") {
			g.Active = "s2"
		}
		return leftPaneID
	})
	p.Frame()
	p.Key("ctrl+b")
	p.Type(ggui.Mods{}, ggui.KeyX)
	p.Frame()
	p.Frame()
	assertNoFocusingPaneLeak("detach_tab")

	// 4. Collapse side panels, open a launch tab in each pane (whose prompt
	// TextInput does not claim bare Tab), and press Tab until focus reaches the
	// right pane: paneWatchFor(rightPaneID).OnFocus MUST update FocusGroup to
	// rightPaneID (which would be blocked if m.layout.focusingPane leaked!).
	signal.Set(m.chrome.SidebarOpen, false)
	signal.Set(m.chrome.DetailsOpen, false)
	m.focusGroup(rightPaneID)
	m.openNew("", "")
	m.focusGroup(leftPaneID)
	m.openNew("", "")
	m.requestPaneKeyboardFocus("", m.ws.layoutKey, leftPaneID)
	p.Frame()
	assertNoFocusingPaneLeak("before Tab traversal")

	reachedRight := false
	for range 40 {
		p.Key("tab")
		if m.layout.peekFocusGroup() == rightPaneID {
			reachedRight = true
			break
		}
	}
	if !reachedRight {
		t.Fatalf("Tab focus traversal never updated FocusGroup from %d to right pane %d (focusingPane=%+v)", leftPaneID, rightPaneID, m.layout.focusingPane)
	}
}

func init() {
	fsutil.DisableSync()
	// A window sets the language for all, and would leave the tests after it
	// in that of whose machine this is.
	i18n.System = func() string { return "en" }
}
