package gui

import (
	"image/color"
	"maps"
	"reflect"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/ggwd"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/keymap"
)

// shortcutSpec defines one customizable window shortcut: its stable ID for
// prefs, its built-in default chord, and its English label for settings and
// i18n.
type shortcutSpec struct {
	ID     string
	Chord  string
	Action string
}

// shortcutList is what the settings page shows under Shortcuts and what
// bindShortcuts registers.
var shortcutList = []shortcutSpec{
	{ID: "new_session", Chord: "cmd+t", Action: "New session"},
	{ID: "close_tab", Chord: "cmd+w", Action: "Close tab and session"},
	{ID: "save_file", Chord: "cmd+s", Action: "Save file"},
	{ID: "command_palette", Chord: "cmd+k", Action: "Command palette"},
	{ID: "toggle_preview", Chord: "cmd+shift+v", Action: "Toggle Markdown preview"},
	{ID: "toggle_chat", Chord: "cmd+shift+j", Action: "Toggle chat and terminal"},
	{ID: "next_waiting", Chord: "cmd+shift+a", Action: "Next waiting session"},
	{ID: "allow_approval", Chord: "cmd+enter", Action: "Allow the approval asked for"},
	{ID: "deny_approval", Chord: "cmd+.", Action: "Deny the approval asked for"},
	{ID: "toggle_sidebar", Chord: "cmd+b", Action: "Toggle sidebar"},
	{ID: "toggle_details", Chord: "cmd+shift+d", Action: "Toggle details panel"},
	{ID: "open_settings", Chord: "cmd+,", Action: "Open settings"},
	{ID: "quick_open", Chord: "cmd+p", Action: "Go to file"},
	{ID: "search_project", Chord: "cmd+shift+f", Action: "Search the project"},
	{ID: "find_in_session", Chord: "cmd+f", Action: "Find in the session"},
	{ID: "find_next", Chord: "cmd+g", Action: "Next search match"},
	{ID: "find_prev", Chord: "cmd+shift+g", Action: "Previous search match"},
	{ID: "next_diff", Chord: "alt+cmd+down", Action: "Next changed file"},
	{ID: "prev_diff", Chord: "alt+cmd+up", Action: "Previous changed file"},
	{ID: "open_inbox", Chord: "cmd+shift+i", Action: "Open Needs You inbox"},
	{ID: "side_question", Chord: "cmd+/", Action: "Ask a side question"},
	{ID: "zoom_in", Chord: "cmd+=", Action: "Zoom in"},
	{ID: "zoom_out", Chord: "cmd+-", Action: "Zoom out"},
	{ID: "zoom_reset", Chord: "cmd+0", Action: "Reset zoom"},
}

// secondaryPaletteChord keeps Cmd+Shift+P opening the command palette unless
// the user customized the palette shortcut or bound Cmd+Shift+P elsewhere.
const secondaryPaletteChord = "cmd+shift+p"

type secondaryShortcut struct {
	key        string
	forID      string
	chord      string
	defaultRef string
}

// secondaryShortcuts are extra chords bound alongside an uncustomized primary
// shortcut unless another action claims the chord (e.g. Cmd+Shift+= and numpad
// +/-/0 for zoom, and Cmd+Shift+P for the command palette).
var secondaryShortcuts = []secondaryShortcut{
	{key: "command_palette_alt", forID: "command_palette", chord: secondaryPaletteChord, defaultRef: "cmd+k"},
	{key: "zoom_in_shift", forID: "zoom_in", chord: "cmd+shift+=", defaultRef: "cmd+="},
	{key: "zoom_in_numpad", forID: "zoom_in", chord: "cmd+numpadadd", defaultRef: "cmd+="},
	{key: "zoom_out_numpad", forID: "zoom_out", chord: "cmd+numpadsubtract", defaultRef: "cmd+-"},
	{key: "zoom_reset_numpad", forID: "zoom_reset", chord: "cmd+numpad0", defaultRef: "cmd+0"},
}

// keymapLiveStatus exposes the live pending-sequence prefix and active modal
// key mode to the GUI chrome badge and key capture overlay.
type keymapLiveStatus struct {
	Mode      string
	Exclusive bool
	OneShot   bool
	Pending   string
}

type shortcutState struct {
	host         ggui.Host
	boundHost    ggui.Host
	handles      []*ggui.ShortcutHandle
	registered   map[string]string
	escapeHandle *ggui.ShortcutHandle

	engine       *keymap.Engine
	appliedCfg   keymap.FileConfig
	appliedOnce  bool
	pendingTimer *time.Timer
	trapOwner    struct{}
	liveStatus   *ggui.StateValue[keymapLiveStatus]

	recording     *ggui.StateValue[string] // action ID being recorded, or ""
	recordingHint *ggui.StateValue[string] // validation note while recording
}

var (
	shortcutStatesMu sync.Mutex
	shortcutStates   = map[*model]*shortcutState{}
)

func shortcutStateOf(m *model) *shortcutState {
	shortcutStatesMu.Lock()
	defer shortcutStatesMu.Unlock()
	st := shortcutStates[m]
	if st == nil {
		km, _ := keymap.Resolve(keymap.FileConfig{}, goruntime.GOOS)
		st = &shortcutState{
			engine:        keymap.NewEngine(km),
			liveStatus:    ggui.State(keymapLiveStatus{}),
			recording:     ggui.State(""),
			recordingHint: ggui.State(""),
		}
		shortcutStates[m] = st
	}
	return st
}

func (st *shortcutState) now() time.Time {
	if t := ggui.ClockTime(); !t.IsZero() {
		return t
	}
	return time.Now()
}

func (st *shortcutState) stopPendingTimer() {
	if st.pendingTimer != nil {
		st.pendingTimer.Stop()
		st.pendingTimer = nil
	}
}

func (st *shortcutState) syncLiveStatus() {
	st.stopPendingTimer()
	var next keymapLiveStatus
	if mode, ok := st.engine.ActiveModeInfo(); ok {
		next.Mode = mode.Name
		next.Exclusive = mode.Exclusive
		next.OneShot = mode.OneShot
	}
	if st.engine.HasPending() {
		next.Pending = st.engine.Pending().String()
		if host := st.host; host != nil {
			timeout := st.engine.Timeout()
			st.pendingTimer = time.AfterFunc(timeout, func() {
				host.Post(func() {
					if st.host != host {
						return
					}
					if st.engine.ExpireIfTimedOut(st.now()) {
						st.syncLiveStatus()
					}
				})
			})
		}
	}
	st.liveStatus.Set(next)
}

func (m *model) cleanupShortcuts() {
	shortcutStatesMu.Lock()
	st := shortcutStates[m]
	delete(shortcutStates, m)
	shortcutStatesMu.Unlock()
	if st == nil {
		return
	}
	st.stopPendingTimer()
	st.host = nil
	for _, h := range st.handles {
		h.Remove()
	}
	st.handles = nil
	if st.escapeHandle != nil {
		st.escapeHandle.Remove()
		st.escapeHandle = nil
	}
}

func shortcutByID(id string) (shortcutSpec, bool) {
	if spec, ok := keymap.LookupAction(id); ok && spec.WindowPrimary {
		for _, s := range shortcutList {
			if s.ID == spec.ID {
				return s, true
			}
		}
	}
	return shortcutSpec{}, false
}

// shortcutChordOf returns the effective chord or '>' sequence for action id under p.
func shortcutChordOf(p prefs, id string) string {
	spec, hasSpec := shortcutByID(id)
	lookupID := id
	if hasSpec {
		lookupID = spec.ID
	}
	if custom := p.Shortcuts[lookupID]; custom != "" {
		if canon, ok := canonicalShortcutChord(custom); ok {
			return canon
		}
	}
	if custom := p.Shortcuts[id]; custom != "" {
		if canon, ok := canonicalShortcutChord(custom); ok {
			return canon
		}
	}
	if hasSpec {
		return spec.Chord
	}
	return ""
}

// shortcutChord returns the model's current effective chord or sequence for action id.
func (m *model) shortcutChord(id string) string {
	return shortcutChordOf(ggui.Peek(m.Prefs), id)
}

// setShortcut persists a custom chord or '>' key sequence for action id and
// updates live bindings immediately. Setting an action back to its default
// clears the override.
func (m *model) setShortcut(id, chord string) bool {
	spec, ok := shortcutByID(id)
	if !ok {
		return false
	}
	canon, ok := canonicalShortcutChord(chord)
	if !ok {
		return false
	}
	m.Prefs.Update(func(p prefs) prefs {
		next := maps.Clone(p.Shortcuts)
		if sameShortcutChord(canon, spec.Chord) {
			delete(next, spec.ID)
		} else {
			if next == nil {
				next = map[string]string{}
			}
			next[spec.ID] = canon
		}
		if len(next) == 0 {
			next = nil
		}
		p.Shortcuts = next
		return p.normalized()
	})
	m.syncShortcuts()
	return true
}

// resetShortcut restores action id to its built-in default chord.
func (m *model) resetShortcut(id string) {
	spec, ok := shortcutByID(id)
	if !ok {
		return
	}
	m.Prefs.Update(func(p prefs) prefs {
		if len(p.Shortcuts) == 0 {
			return p
		}
		next := maps.Clone(p.Shortcuts)
		delete(next, spec.ID)
		if len(next) == 0 {
			next = nil
		}
		p.Shortcuts = next
		return p.normalized()
	})
	m.syncShortcuts()
}

// resetAllShortcuts restores every primary shortcut to its built-in default.
func (m *model) resetAllShortcuts() {
	m.stopRecordingShortcut()
	m.Prefs.Update(func(p prefs) prefs {
		p.Shortcuts = nil
		return p.normalized()
	})
	m.syncShortcuts()
}

// activeKeyMode returns the name of the currently active modal key mode, or ""
// in normal mode.
func (m *model) activeKeyMode() string {
	if m == nil {
		return ""
	}
	return ggui.Peek(shortcutStateOf(m).liveStatus).Mode
}

// pendingKeySequence returns the canonical pending key sequence prefix (such as
// "ctrl+b"), or "" when no sequence is in progress.
func (m *model) pendingKeySequence() string {
	if m == nil {
		return ""
	}
	return ggui.Peek(shortcutStateOf(m).liveStatus).Pending
}

// enterKeyMode enters a named modal key mode defined in Prefs.KeyModes.
func (m *model) enterKeyMode(name string) bool {
	if m == nil {
		return false
	}
	st := shortcutStateOf(m)
	ok := st.engine.EnterMode(name)
	st.syncLiveStatus()
	return ok
}

// exitKeyMode exits any active modal key mode and clears any pending sequence.
func (m *model) exitKeyMode() bool {
	if m == nil {
		return false
	}
	st := shortcutStateOf(m)
	ok := st.engine.ExitMode()
	st.syncLiveStatus()
	return ok
}

func (m *model) isKeymapActive() bool {
	if m == nil {
		return false
	}
	ls := ggui.Peek(shortcutStateOf(m).liveStatus)
	return ls.Mode != "" || ls.Pending != ""
}

func (m *model) isKeymapGrabbingKeys() bool {
	if m == nil || m.isRecordingShortcut() {
		return false
	}
	ls := ggui.Peek(shortcutStateOf(m).liveStatus)
	return ls.Pending != "" || (ls.Mode != "" && ls.Exclusive)
}

func (m *model) yieldKeyToKeymap(ev ggui.KeyEvent) bool {
	if m == nil || m.isRecordingShortcut() {
		return false
	}
	ch, ok := keymapChordFromKeyEvent(ev)
	if !ok {
		return false
	}
	st := shortcutStateOf(m)
	return st.engine.ShouldInterceptBeforeWidget(ch, st.now())
}

func (m *model) isRecordingShortcut() bool {
	shortcutStatesMu.Lock()
	st := shortcutStates[m]
	shortcutStatesMu.Unlock()
	return st != nil && ggui.Peek(st.recording) != ""
}

func (m *model) stopRecordingShortcut() {
	shortcutStatesMu.Lock()
	st := shortcutStates[m]
	shortcutStatesMu.Unlock()
	if st == nil {
		return
	}
	st.recording.Set("")
	st.recordingHint.Set("")
}

func (st *shortcutState) startRecording(id string) {
	st.engine.CancelPending()
	st.syncLiveStatus()
	st.recordingHint.Set("")
	st.recording.Set(id)
}

func (st *shortcutState) cancelRecording(id string) {
	if ggui.Peek(st.recording) == id {
		st.recording.Set("")
		st.recordingHint.Set("")
	}
}

// bindShortcuts installs the customizable window shortcuts, multi-step sequence
// and modal key mode interceptor, and Escape-from-Settings handler on host.
func bindShortcuts(host ggui.Host, m *model) {
	st := shortcutStateOf(m)
	st.host = host
	st.registered = nil
	st.appliedOnce = false
	if st.escapeHandle != nil {
		st.escapeHandle.Remove()
	}
	st.escapeHandle = host.Shortcut("escape", func() {
		m.handleEscape(host)
	})
	if st.boundHost != host {
		st.boundHost = host
		host.OnFrame(func() {
			if st.host != host {
				return
			}
			if st.engine.ExpireIfTimedOut(st.now()) {
				st.syncLiveStatus()
			}
		})
		host.OnKey(func(ev ggui.KeyEvent) bool {
			if st.host != host {
				return false
			}
			return m.handleKeymapKeyEvent(host, ev)
		})
	}
	m.syncShortcuts()
}

func (m *model) handleKeymapKeyEvent(host ggui.Host, ev ggui.KeyEvent) bool {
	if m == nil || ev.Kind != ggui.KeyPress || m.isRecordingShortcut() {
		return false
	}
	st := shortcutStateOf(m)
	now := st.now()
	if st.engine.ExpireIfTimedOut(now) {
		st.syncLiveStatus()
	}
	if isModifierKey(ev.Key) {
		return st.engine.HasPending() || st.engine.InExclusiveMode()
	}
	ch, ok := keymapChordFromKeyEvent(ev)
	if !ok {
		return st.engine.HasPending() || st.engine.InExclusiveMode()
	}
	// If a modal popup/dialog (such as Command Palette) is open while no
	// sequence is mid-flight, let the open dialog own its keys and Escape.
	if !st.engine.HasPending() && host != nil {
		if sem := host.Semantics(); sem != nil && escapeCapturedByPopup(sem) {
			return false
		}
	}
	if !st.engine.ShouldInterceptBeforeWidget(ch, now) {
		return false
	}
	res := st.engine.Step(ch, now)
	st.syncLiveStatus()
	if res.Action != "" {
		m.executeKeymapAction(res.Action)
	}
	return res.Consumed
}

// syncShortcuts updates host.Shortcut registrations and the keymap engine to
// match the current prefs.
func (m *model) syncShortcuts() {
	st := shortcutStateOf(m)
	p := ggui.Peek(m.Prefs)
	kmCfg := p.keymapConfig()
	if !st.appliedOnce || !reflect.DeepEqual(st.appliedCfg, kmCfg) {
		if resolved, err := keymap.Resolve(kmCfg, goruntime.GOOS); err == nil {
			st.engine.ResetKeymap(resolved)
			st.syncLiveStatus()
			st.appliedCfg = kmCfg
			st.appliedOnce = true
		}
	}
	if st.host == nil {
		return
	}

	resolved := st.engine.Keymap()
	hasSequencePrefix := func(ch keymap.Chord) bool {
		single := keymap.Sequence{Steps: []keymap.Chord{ch}}
		for _, b := range resolved.Bindings {
			if b.ParsedSequence().HasPrefixOn(single, resolved.Platform) {
				return true
			}
		}
		return false
	}

	target := make(map[string]string, len(shortcutList)+len(secondaryShortcuts))
	for _, spec := range shortcutList {
		val := shortcutChordOf(p, spec.ID)
		seq, err := keymap.ParseSequence(val)
		if err != nil || len(seq.Steps) != 1 || hasSequencePrefix(seq.Steps[0]) {
			continue
		}
		target[spec.ID] = seq.Steps[0].String()
	}
	chordClaimed := func(chord string) bool {
		ch, err := keymap.ParseChord(chord)
		if err != nil {
			return false
		}
		single := keymap.Sequence{Steps: []keymap.Chord{ch}}
		for _, b := range resolved.Bindings {
			if b.Source == "secondary" {
				continue
			}
			ps := b.ParsedSequence()
			if ps.SameOn(single, resolved.Platform) || ps.HasPrefixOn(single, resolved.Platform) {
				return true
			}
		}
		return false
	}
	for _, sec := range secondaryShortcuts {
		if !chordClaimed(sec.chord) && sameShortcutChord(shortcutChordOf(p, sec.forID), sec.defaultRef) {
			target[sec.key] = sec.chord
		}
	}
	if maps.Equal(st.registered, target) {
		return
	}
	for _, h := range st.handles {
		h.Remove()
	}
	st.handles = nil
	for _, spec := range shortcutList {
		chord, ok := target[spec.ID]
		if !ok {
			continue
		}
		action := m.shortcutAction(spec.ID)
		if action == nil {
			continue
		}
		if _, err := ggui.ParseChord(chord); err != nil {
			continue
		}
		fn := action
		st.handles = append(st.handles, st.host.Shortcut(chord, func() {
			if m.isRecordingShortcut() || m.isKeymapActive() {
				return
			}
			fn()
		}))
	}
	for _, sec := range secondaryShortcuts {
		alt, ok := target[sec.key]
		if !ok {
			continue
		}
		action := m.shortcutAction(sec.forID)
		if action == nil {
			continue
		}
		if _, err := ggui.ParseChord(alt); err != nil {
			continue
		}
		fn := action
		st.handles = append(st.handles, st.host.Shortcut(alt, func() {
			if m.isRecordingShortcut() || m.isKeymapActive() {
				return
			}
			fn()
		}))
	}
	st.registered = target
}

func (m *model) executeKeymapAction(action string) bool {
	if ma, handled, err := keymap.ParseModeAction(action); handled && err == nil {
		switch ma.Kind {
		case keymap.ModeActionExit:
			return m.exitKeyMode()
		case keymap.ModeActionEnter:
			return m.enterKeyMode(ma.Target)
		}
	}
	id := action
	if spec, ok := keymap.LookupAction(action); ok {
		id = spec.ID
	}
	fn := m.shortcutAction(id)
	if fn == nil {
		return false
	}
	fn()
	return true
}

func (m *model) shortcutAction(id string) func() {
	switch id {
	case "new_session":
		return func() { m.openNew("", "") }
	case "close_tab":
		return func() {
			if id := m.layout.peekActiveTab(); id != "" {
				m.askKill(id)
			}
		}
	case "save_file":
		return m.saveSelected
	case "command_palette":
		return m.openPalette
	case "toggle_preview":
		return m.toggleSelectedPreview
	case "toggle_chat":
		return m.toggleChat
	case "open_inbox":
		return m.toggleInbox
	case "next_waiting":
		return m.nextWaiting
	case "allow_approval":
		return func() { m.answerSelected("allow") }
	case "deny_approval":
		return func() { m.answerSelected("deny") }
	case "toggle_sidebar":
		return func() { ggui.Toggle(m.chrome.SidebarOpen) }
	case "toggle_details":
		return func() { ggui.Toggle(m.chrome.DetailsOpen) }
	case "open_settings":
		return func() { m.openSettings("") }
	case "quick_open":
		return m.openQuickOpen
	case "search_project":
		return m.openSearch
	case "find_in_session":
		return m.openFind
	case "find_next":
		return func() { m.stepSearch(1) }
	case "find_prev":
		return func() { m.stepSearch(-1) }
	case "next_diff":
		return func() { m.stepDiff(1) }
	case "prev_diff":
		return func() { m.stepDiff(-1) }
	case "side_question":
		return func() {
			if id := m.chatTarget(); id != "" {
				m.openSideQuestion(id)
			}
		}
	case "zoom_in":
		return m.zoomIn
	case "zoom_out":
		return m.zoomOut
	case "zoom_reset":
		return m.zoomReset
	case "resize_pane_left":
		return func() { m.resizeActivePane(false, -paneResizeStep) }
	case "resize_pane_right":
		return func() { m.resizeActivePane(false, paneResizeStep) }
	case "resize_pane_up":
		return func() { m.resizeActivePane(true, -paneResizeStep) }
	case "resize_pane_down":
		return func() { m.resizeActivePane(true, paneResizeStep) }
	case "reset_pane_sizes":
		return m.equalizePanes
	case "focus_pane_left":
		return func() { m.focusNeighborPane(paneDirLeft) }
	case "focus_pane_right":
		return func() { m.focusNeighborPane(paneDirRight) }
	case "focus_pane_up":
		return func() { m.focusNeighborPane(paneDirUp) }
	case "focus_pane_down":
		return func() { m.focusNeighborPane(paneDirDown) }
	case "focus_next_pane":
		return func() { m.cyclePaneFocus(1) }
	case "focus_prev_pane":
		return func() { m.cyclePaneFocus(-1) }
	case "split_pane_right":
		return func() { m.splitActivePane(dropRight) }
	case "split_pane_down":
		return func() { m.splitActivePane(dropBottom) }
	case "next_tab":
		return func() { m.stepPaneTab(1) }
	case "prev_tab":
		return func() { m.stepPaneTab(-1) }
	case "detach_tab":
		return func() {
			if id := m.layout.peekActiveTab(); id != "" {
				m.closeTab(id)
			}
		}
	default:
		return nil
	}
}

func (m *model) closeOpenGraphCtxPopup() bool {
	return m.closeOpenGraphCtxPopupIn(nil)
}

func (m *model) closeOpenGraphCtxPopupIn(sw *spaceWindowState) bool {
	if m == nil || m.plugins == nil {
		return false
	}
	closed := false
	for _, cached := range m.plugins.blockCache {
		if cached == nil || cached.form == nil {
			continue
		}
		for _, st := range cached.form.graphs {
			cs := st.peekCtxState(sw)
			if cs == nil {
				continue
			}
			if cs.popup != nil && cs.popup.IsOpen() {
				cs.popup.Hide()
				closed = true
			} else if cs.open != nil && ggui.Peek(cs.open) {
				cs.open.Set(false)
				closed = true
			}
		}
	}
	return closed
}

// handleEscape returns from Settings or an active sidebar plugin page to the
// workspace when Escape is pressed and no dialog, text input, dropdown/menu, or
// shortcut recorder owns Escape.
func (m *model) handleEscape(host ggui.Host) {
	if m.isRecordingShortcut() {
		return
	}
	if m.isKeymapActive() {
		m.exitKeyMode()
		return
	}
	if m.closeOpenGraphCtxPopup() {
		return
	}
	if host != nil {
		if sem := host.Semantics(); sem != nil {
			if escapeCapturedByPopup(sem) {
				return
			}
			if m.settings.onWorkspace() && m.closeFindIn("") {
				return
			}
			if escapeCapturedInSemantics(sem) {
				return
			}
		}
	} else if m.settings.onWorkspace() && m.closeFindIn("") {
		return
	}
	if ggui.Peek(m.settings.Page) == "settings" {
		m.settings.Page.Set("workspace")
		return
	}
	if m.settings.onWorkspace() && m.handleSideQuestionEscape(m.chatTarget()) {
		return
	}
	if m.settings.onWorkspace() && m.chrome.SidebarPage != nil && ggui.Peek(m.chrome.SidebarPage) != "" {
		m.clearSidebarPage()
	}
}

func escapeCapturedByPopup(sem *ggui.SemTree) bool {
	if _, ok := sem.Find(ggui.RoleDialog, ""); ok {
		return true
	}
	for _, n := range sem.All() {
		switch n.Role {
		case ggui.RoleSelect, ggui.RoleMenu, ggui.RoleCombobox, ggui.RoleMenuItem:
			if n.Expanded.Open() {
				return true
			}
		case ggui.RoleOption:
			return true
		}
	}
	return false
}

// escapeCapturedInSemantics reports whether the last painted accessibility tree
// has an open dialog/popover, an open dropdown/menu, or a focused text/number
// input that should keep Escape from leaving Settings.
func escapeCapturedInSemantics(sem *ggui.SemTree) bool {
	if escapeCapturedByPopup(sem) {
		return true
	}
	if focused, ok := sem.Focused(); ok {
		switch focused.Role {
		case ggui.RoleTextField, ggui.RoleSpinButton, ggui.RoleCombobox:
			return true
		}
	}
	return false
}

// Key capture overlay & status badge -----------------------------------------

// keyCaptureOverlay installs an invisible keyboard focus scope while a
// multi-step key sequence is pending or an exclusive modal key mode is active,
// keeping native IME and focused terminals/editors from swallowing bare keys.
func keyCaptureOverlay(m *model) ggui.Widget {
	st := shortcutStateOf(m)
	grab := ggui.Derived(func() bool {
		if st.recording.Get() != "" {
			return false
		}
		ls := st.liveStatus.Get()
		return ls.Pending != "" || (ls.Mode != "" && ls.Exclusive)
	})
	return ggui.If(grab, func() ggui.Widget {
		return &keymapCaptureTrap{m: m, st: st}
	})
}

type keymapCaptureTrap struct {
	m  *model
	st *shortcutState
}

func (t *keymapCaptureTrap) Layout(c ggui.Constraints, _ ggui.Env) ggui.Size {
	return c.Constrain(ggui.Size{})
}

func (t *keymapCaptureTrap) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.FocusTrap(&t.st.trapOwner, func() {
		t.m.exitKeyMode()
	}, func(dst *ggui.Canvas) {
		dst.HitKey(ggui.Rct(r.Origin, ggui.Sz(1, 1)), t)
	})
}

func (t *keymapCaptureTrap) ClaimsChord(ev ggui.KeyEvent) bool {
	return ev.Kind == ggui.KeyPress && !t.m.isRecordingShortcut()
}

func (t *keymapCaptureTrap) ConsumesKey(ev ggui.KeyEvent) bool {
	return ev.Kind == ggui.KeyPress
}

func (t *keymapCaptureTrap) HandleKey(ev ggui.KeyEvent) {
	if ev.Kind != ggui.KeyPress {
		return
	}
	t.m.handleKeymapKeyEvent(t.st.host, ev)
}

// keymapStatusBadge renders a compact chrome pill in the workspace header
// whenever a multi-step key sequence is pending or a modal key mode is active.
func keymapStatusBadge(m *model) ggui.Widget {
	st := shortcutStateOf(m)
	return ggui.View(st.liveStatus, func(ls keymapLiveStatus) ggui.Widget {
		if ls.Mode == "" && ls.Pending == "" {
			return widget.Box()
		}
		var label, tip string
		switch {
		case ls.Mode != "" && ls.Pending != "":
			label = Tf("Mode: %s · %s › …", ls.Mode, chordLabel(ls.Pending))
			tip = T("Press Esc to exit modal mode")
		case ls.Mode != "":
			label = Tf("Mode: %s", ls.Mode)
			tip = T("Press Esc to exit modal mode")
		default:
			label = Tf("Keys: %s › …", chordLabel(ls.Pending))
			tip = T("Waiting for next key in sequence · Esc to cancel")
		}
		pill := widget.Box(widget.Row(
			iconColored("keyboard", skin.AccentBright).Size(13),
			widget.Text(label).Size(11.5).Weight(ggui.WeightSemibold).Color(skin.AccentBright).NoWrap(),
		).Gap(5).Align(widget.AlignCenter)).Pad(2, 8).Radius(6).Fill(skin.Surface2).Border(1, skin.BorderAccent)
		btn := ui.ButtonWith(pill, func() { m.exitKeyMode() }).Ghost().Pad(0).Radius(6).Name(label)
		return ui.Tooltip(btn, tip)
	})
}

// Chord & sequence normalization & validation --------------------------------

func normalizePrefsKeymap(cfg keymap.FileConfig) keymap.FileConfig {
	norm := keymap.NormalizeConfig(cfg)
	// Ensure platform-aware default equivalence (such as cmd+comma vs cmd+,)
	// drops redundant overrides identically to legacy normalizeShortcuts.
	if len(norm.Shortcuts) > 0 {
		var clean map[string]string
		for id, seq := range norm.Shortcuts {
			spec, ok := keymap.LookupAction(id)
			if !ok {
				continue
			}
			if spec.WindowPrimary && sameShortcutChord(seq, spec.Default) {
				continue
			}
			if clean == nil {
				clean = map[string]string{}
			}
			clean[spec.ID] = seq
		}
		norm.Shortcuts = clean
	}
	return norm
}

func canonicalShortcutChord(raw string) (string, bool) {
	seq, err := keymap.ParseNormalSequence(raw)
	if err != nil {
		return "", false
	}
	if len(seq.Steps) == 1 {
		ch, err := ggui.ParseChord(seq.Steps[0].String())
		if err != nil {
			return "", false
		}
		return ch.String(), true
	}
	return seq.String(), true
}

func sameShortcutChord(a, b string) bool {
	sa, errA := keymap.ParseSequence(a)
	sb, errB := keymap.ParseSequence(b)
	if errA == nil && errB == nil {
		return sa.SameOn(sb, goruntime.GOOS)
	}
	ca, errA := ggui.ParseChord(a)
	cb, errB := ggui.ParseChord(b)
	if errA != nil || errB != nil {
		return false
	}
	wa, wb := ggwd.Chord(ca), ggwd.Chord(cb)
	return wa.Key == wb.Key && wa.Held() == wb.Held()
}

func isModifierKey(k ggui.KeyboardKey) bool {
	switch k {
	case ggui.KeyShift, ggui.KeyShiftLeft, ggui.KeyShiftRight,
		ggui.KeyControl, ggui.KeyControlLeft, ggui.KeyControlRight,
		ggui.KeyAlt, ggui.KeyAltLeft, ggui.KeyAltRight,
		ggui.KeyMeta, ggui.KeyMetaLeft, ggui.KeyMetaRight,
		ggui.KeyCapsLock, ggui.KeyNumLock, ggui.KeyScrollLock:
		return true
	}
	return false
}

func isFunctionKey(k ggui.KeyboardKey) bool {
	return k >= ggui.KeyF1 && k <= ggui.KeyF24
}

func keymapChordFromKeyEvent(ev ggui.KeyEvent) (keymap.Chord, bool) {
	if ev.Kind != ggui.KeyPress || isModifierKey(ev.Key) {
		return keymap.Chord{}, false
	}
	k, ok := keymap.KeyFromName(ev.Key.String())
	if !ok {
		return keymap.Chord{}, false
	}
	return keymap.Chord{
		Key: k,
		Mods: keymap.Mods{
			Ctrl:  ev.Mods.Ctrl,
			Alt:   ev.Mods.Alt,
			Shift: ev.Mods.Shift,
			Meta:  ev.Mods.Meta,
		},
	}, true
}

// chordFromKeyEvent turns a captured KeyPress into a canonical chord string.
// It rejects modifier-only presses and bare non-function keys.
func chordFromKeyEvent(ev ggui.KeyEvent) (string, bool) {
	if ev.Kind != ggui.KeyPress || isModifierKey(ev.Key) {
		return "", false
	}
	if !ev.Mods.Ctrl && !ev.Mods.Alt && !ev.Mods.Meta && !isFunctionKey(ev.Key) {
		return "", false
	}
	mods := ev.Mods
	cmd := false
	if goruntime.GOOS == "darwin" {
		if mods.Meta {
			cmd = true
			mods.Meta = false
		}
	} else {
		if mods.Ctrl {
			cmd = true
			mods.Ctrl = false
		}
	}
	c := ggwd.Chord{Key: ev.Key, Mods: mods, Cmd: cmd}
	return canonicalShortcutChord(c.String())
}

// shortcutConflicts returns, for every primary action ID whose effective chord
// or sequence conflicts (by exact duplicate or prefix shadowing) with another
// normal-mode binding, the conflicting action IDs.
func shortcutConflicts(p prefs) map[string][]string {
	resolved, err := keymap.Resolve(p.keymapConfig(), goruntime.GOOS)
	if err != nil {
		return nil
	}
	var out map[string][]string
	addConflict := func(a, b string) {
		if a == "" || b == "" || a == b {
			return
		}
		if _, ok := shortcutByID(a); !ok {
			return
		}
		if out == nil {
			out = map[string][]string{}
		}
		if !slices.Contains(out[a], b) {
			out[a] = append(out[a], b)
		}
	}
	for _, iss := range resolved.Issues {
		if iss.Mode != "normal" {
			continue
		}
		switch iss.Kind {
		case keymap.IssueDuplicateConflict, keymap.IssuePrefixConflict:
			for i := range iss.Actions {
				for j := range iss.Actions {
					if i != j {
						addConflict(iss.Actions[i], iss.Actions[j])
					}
				}
			}
		}
	}
	return out
}

func translatedActionLabel(action string) string {
	if ma, handled, err := keymap.ParseModeAction(action); handled && err == nil {
		switch ma.Kind {
		case keymap.ModeActionExit:
			return T("Exit modal mode")
		case keymap.ModeActionEnter:
			return Tf("Enter %s mode", ma.Target)
		}
	}
	if spec, ok := keymap.LookupAction(action); ok {
		switch spec.ID {
		case "resize_pane_left":
			return T("Resize pane left")
		case "resize_pane_right":
			return T("Resize pane right")
		case "resize_pane_up":
			return T("Resize pane up")
		case "resize_pane_down":
			return T("Resize pane down")
		case "reset_pane_sizes":
			return T("Equalize pane sizes")
		case "focus_pane_left":
			return T("Focus pane left")
		case "focus_pane_right":
			return T("Focus pane right")
		case "focus_pane_up":
			return T("Focus pane up")
		case "focus_pane_down":
			return T("Focus pane down")
		case "focus_next_pane":
			return T("Focus next pane")
		case "focus_prev_pane":
			return T("Focus previous pane")
		case "split_pane_right":
			return T("Split pane right")
		case "split_pane_down":
			return T("Split pane down")
		case "next_tab":
			return T("Next tab")
		case "prev_tab":
			return T("Previous tab")
		case "detach_tab":
			return T("Detach tab")
		default:
			return T(spec.Label)
		}
	}
	return action
}

// Settings UI ----------------------------------------------------------------

func shortcutsSettings(m *model) ggui.Widget {
	st := shortcutStateOf(m)
	type viewState struct {
		prefs     prefs
		recording string
		hint      string
	}
	state := ggui.Derived(func() viewState {
		return viewState{
			prefs:     m.Prefs.Get(),
			recording: st.recording.Get(),
			hint:      st.recordingHint.Get(),
		}
	})

	windowSection := ggui.View(state, func(vs viewState) ggui.Widget {
		conflicts := shortcutConflicts(vs.prefs)
		resolved, _ := keymap.Resolve(vs.prefs.keymapConfig(), goruntime.GOOS)
		rows := make([]ggui.Widget, 0, len(shortcutList))
		for _, spec := range shortcutList {
			effective := shortcutChordOf(vs.prefs, spec.ID)
			recording := vs.recording == spec.ID
			customized := !sameShortcutChord(effective, spec.Chord)
			otherIDs := conflicts[spec.ID]
			rows = append(rows, shortcutRow(m, st, spec, effective, recording, customized, otherIDs, vs.hint))
		}

		var children []ggui.Widget
		resetAll := ui.Button(T("Reset all to defaults"), m.resetAllShortcuts).Outline().Disabled(len(vs.prefs.Shortcuts) == 0)
		children = append(children, widget.Row(widget.Spacer(), resetAll))
		if len(conflicts) > 0 {
			banner := widget.Box(widget.Row(
				iconColored("shield-alert", skin.DotWaiting).Size(15),
				widget.Expanded(widget.Text(T("Some shortcuts use the same key combination. Change one so both can be triggered separately.")).Size(12.5).Color(skin.DotWaiting)),
			).Gap(10).Align(widget.AlignCenter)).Pad(10, 14).Fill(skin.Surface1).Border(1, skin.DotWaiting).Radius(8)
			children = append(children, banner)
		}
		hasExtraIssue := false
		for _, iss := range resolved.Issues {
			if iss.Mode != "normal" || iss.Kind != keymap.IssueDuplicateConflict {
				hasExtraIssue = true
				break
			}
			for _, act := range iss.Actions {
				if _, ok := shortcutByID(act); !ok {
					hasExtraIssue = true
					break
				}
			}
			if hasExtraIssue {
				break
			}
		}
		if hasExtraIssue {
			banner := widget.Box(widget.Row(
				iconColored("shield-alert", skin.DotWaiting).Size(15),
				widget.Expanded(widget.Text(T("Keymap conflicts or invalid bindings were detected. Run `mako keymap conflicts` for details.")).Size(12.5).Color(skin.DotWaiting)),
			).Gap(10).Align(widget.AlignCenter)).Pad(10, 14).Fill(skin.Surface1).Border(1, skin.DotWaiting).Radius(8)
			children = append(children, banner)
		}
		children = append(children, card(rows...))
		return section(T("Window"), children...)
	})

	seqTimeoutBinding := ggui.Bind(
		func() float64 {
			return float64(keymap.EffectiveTimeoutMs(m.Prefs.Get().SequenceTimeoutMs))
		},
		func(v float64) {
			m.Prefs.Update(func(p prefs) prefs {
				p.SequenceTimeoutMs = int(v)
				return p.normalized()
			})
		},
	)

	sequencesBody := ggui.View(m.Prefs, func(p prefs) ggui.Widget {
		resolved, _ := keymap.Resolve(p.keymapConfig(), goruntime.GOOS)
		var seqRows []ggui.Widget
		for _, b := range resolved.Bindings {
			_, isPrimary := shortcutByID(b.Action)
			if b.Steps < 2 && b.Source != "key_sequences" && (b.Source != "shortcuts" || isPrimary) {
				continue
			}
			seqRows = append(seqRows, keymapBindingRow(b))
		}
		if len(seqRows) == 0 {
			seqRows = append(seqRows, widget.Box(muted(widget.Text(T("No multi-step key sequences configured in gui.json.")).Size(12))).Pad(14, 16))
		}
		allRows := append([]ggui.Widget{
			row(T("Sequence timeout"), T("Milliseconds to wait for the next key in a multi-step sequence."),
				widget.Box(ui.NumberInput(seqTimeoutBinding).Range(keymap.MinSequenceTimeoutMs, keymap.MaxSequenceTimeoutMs).Step(100).Name(T("Sequence timeout"))).Width(120)),
		}, seqRows...)
		return card(allRows...)
	})
	sequencesSection := section(T("Key sequences"), sequencesBody)

	modesBody := ggui.View(m.Prefs, func(p prefs) ggui.Widget {
		resolved, _ := keymap.Resolve(p.keymapConfig(), goruntime.GOOS)
		if len(resolved.Modes) == 0 {
			return card(
				row(T("Modal key modes"), T("Named temporary key modes configured under key_modes in gui.json. Press Esc to exit any active mode."),
					muted(widget.Text(T("No modal key modes configured in gui.json.")).Size(12))),
			)
		}
		modeCards := make([]ggui.Widget, 0, len(resolved.Modes)+1)
		modeCards = append(modeCards, card(
			row(T("Modal key modes"), T("Named temporary key modes configured under key_modes in gui.json. Press Esc to exit any active mode."),
				ui.Kbd("Esc")),
		))
		for _, mode := range resolved.Modes {
			modeCards = append(modeCards, keymapModeCard(mode))
		}
		return widget.Column(modeCards...).Gap(10).Stretch()
	})
	modesSection := section(T("Modal key modes"), modesBody)

	chord := func(c string) ggui.Widget { return ui.Kbd(chordLabel(c)) }
	term := []ggui.Widget{
		row(T("Copy selection"), "", chord(termChord("c"))),
		row(T("Paste"), T("Bracketed when the program asks for it."), chord(termChord("v"))),
		row(T("Select all"), T("The whole scrollback."), chord(termChord("a"))),
		row(T("Select a word, a line"), T("Double-click, triple-click. Alt+drag selects a block."), ui.Kbd("2× / 3×")),
		row(T("Select in a mouse program"), T("Hold Shift to select where the program has the mouse."), ui.Kbd("⇧ drag")),
	}
	termSection := section(T("Terminal"), card(term...))
	return widePage(
		T("Shortcuts"),
		T("Keys the window keeps. Click a shortcut to change it. Every other key, Tab and the Ctrl chords included, goes to the terminal."),
		twoColumns([]ggui.Widget{windowSection, sequencesSection, modesSection, termSection}, []int{0}, []int{1, 2, 3}),
	)
}

func keymapBindingRow(b keymap.ResolvedBinding) ggui.Widget {
	lines := []ggui.Widget{widget.Text(translatedActionLabel(b.Action)).Size(13.5)}
	if len(b.Conflicts) > 0 {
		lines = append(lines, widget.Text(strings.Join(b.Conflicts, " · ")).Size(12).Color(skin.DotWaiting))
	}
	badgeBorder := skin.Border
	if len(b.Conflicts) > 0 {
		badgeBorder = skin.DotWaiting
	}
	badge := widget.Box(ui.Kbd(chordLabel(b.Sequence))).Pad(4, 8).Radius(6).Border(1, badgeBorder)
	return widget.Box(widget.Row(
		widget.Expanded(widget.Column(lines...).Gap(3).Stretch()),
		badge,
	).Gap(16).Align(widget.AlignCenter)).Pad(12, 16)
}

func keymapModeCard(mode keymap.ResolvedMode) ggui.Widget {
	exclLabel := pick(mode.Exclusive, T("Exclusive"), T("Passthrough"))
	shotLabel := pick(mode.OneShot, T("One-shot"), T("Sticky"))
	tag := func(s string, accent bool) ggui.Widget {
		fg := pick[color.Color](accent, skin.AccentBright, skin.Muted)
		bd := pick[color.Color](accent, skin.BorderAccent, skin.Border)
		return widget.Box(widget.Text(s).Size(10.5).Color(fg).NoWrap()).Pad(1, 6).Radius(4).Border(1, bd)
	}
	headLeft := []ggui.Widget{
		widget.Text(mode.Name).Size(13.5).Weight(ggui.WeightSemibold),
	}
	if mode.Description != "" {
		headLeft = append(headLeft, muted(widget.Text(mode.Description).Size(12)))
	}
	header := widget.Box(widget.Row(
		widget.Expanded(widget.Column(headLeft...).Gap(2).Stretch()),
		widget.Row(tag(exclLabel, mode.Exclusive), tag(shotLabel, mode.OneShot), tag(T("Esc exits"), false)).Gap(6).Align(widget.AlignCenter),
	).Gap(12).Align(widget.AlignCenter)).Pad(12, 16)

	rows := []ggui.Widget{header}
	if len(mode.Bindings) == 0 {
		rows = append(rows, widget.Box(muted(widget.Text(T("No bindings configured in this mode.")).Size(12))).Pad(12, 16))
	} else {
		for _, b := range mode.Bindings {
			rows = append(rows, keymapBindingRow(b))
		}
	}
	return card(rows...)
}

func shortcutRow(m *model, st *shortcutState, spec shortcutSpec, chord string, recording, customized bool, conflictIDs []string, hint string) ggui.Widget {
	text := []ggui.Widget{widget.Text(T(spec.Action)).Size(13.5)}
	switch {
	case recording && hint != "":
		text = append(text, widget.Text(hint).Size(12).Color(skin.DotWaiting))
	case recording:
		text = append(text, widget.Text(T("Press a key combination · Esc to cancel · Backspace to reset")).Size(12).Color(skin.AccentBright))
	case len(conflictIDs) > 0:
		names := make([]string, 0, len(conflictIDs))
		for _, id := range conflictIDs {
			names = append(names, translatedActionLabel(id))
		}
		text = append(text, widget.Text(Tf("Conflicts with %s", strings.Join(names, ", "))).Size(12).Color(skin.DotWaiting))
	case customized:
		text = append(text, muted(widget.Text(Tf("Default: %s", chordLabel(spec.Chord))).Size(12)))
	}

	var controls []ggui.Widget
	if customized {
		id := spec.ID
		controls = append(controls,
			ui.Button(T("Reset"), func() { m.resetShortcut(id) }).Ghost().Pad(4, 8).Radius(6).Name(Tf("Reset %s", T(spec.Action))),
		)
	}
	controls = append(controls, newShortcutRecorder(m, st, spec, chord, recording, len(conflictIDs) > 0))
	return widget.Box(widget.Row(
		widget.Expanded(widget.Column(text...).Gap(3).Stretch()),
		widget.Row(controls...).Gap(8).Align(widget.AlignCenter),
	).Gap(24).Align(widget.AlignCenter)).Pad(14, 16)
}

// termChord is the terminal's clipboard chord for a letter, as isCopy and
// the others match it.
func termChord(letter string) string {
	if goruntime.GOOS == "darwin" {
		return "cmd+" + letter
	}
	return "ctrl+shift+" + letter
}

// shortcutRecorder widget ----------------------------------------------------

type shortcutRecorderID string

// shortcutRecorder is a clickable key badge that enters key-capture mode when
// activated, claiming all chords until a valid shortcut, Escape, or Backspace
// is pressed.
type shortcutRecorder struct {
	ggui.Interactive

	m        *model
	st       *shortcutState
	spec     shortcutSpec
	chord    string
	conflict bool
	consumed bool
	box      *widget.BoxWidget
}

func newShortcutRecorder(m *model, st *shortcutState, spec shortcutSpec, chord string, recording, conflict bool) *shortcutRecorder {
	r := &shortcutRecorder{
		m:        m,
		st:       st,
		spec:     spec,
		chord:    chord,
		conflict: conflict,
	}
	r.Role = ggui.RoleButton
	r.SetKey(shortcutRecorderID(spec.ID))
	r.SetName(Tf("Shortcut for %s", T(spec.Action)))

	var inner ggui.Widget
	var fill, border color.Color
	if recording {
		inner = widget.Text(T("Press keys…")).Size(12).Weight(ggui.WeightMedium).Color(skin.AccentBright).NoWrap()
		fill = skin.Surface2
		border = skin.AccentBright
	} else {
		inner = ui.Kbd(chordLabel(chord))
		fill = color.Transparent
		border = skin.Border
		if conflict {
			border = skin.DotWaiting
		}
	}
	r.box = widget.Box(inner).Pad(4, 8).Radius(6).Fill(fill).Border(1, border)
	return r
}

func (r *shortcutRecorder) isRecording() bool {
	return ggui.Peek(r.st.recording) == r.spec.ID
}

func (r *shortcutRecorder) Adopt(prev any) {
	r.Interactive.Adopt(prev)
	if q, ok := prev.(*shortcutRecorder); ok {
		r.consumed = q.consumed
	}
}

func (r *shortcutRecorder) Describe() ggui.SemanticsNode {
	val := chordLabel(r.chord)
	if r.isRecording() {
		val = T("Press keys…")
	}
	return ggui.SemanticsNode{
		Role:     ggui.RoleButton,
		Name:     r.SemanticName(),
		Value:    val,
		Selected: r.isRecording(),
		Actions:  ggui.ActionPress | ggui.ActionFocus,
	}
}

func (r *shortcutRecorder) Act(a ggui.Action) bool {
	if a.Kind == ggui.ActionPress {
		r.toggleRecording()
		return true
	}
	return false
}

func (r *shortcutRecorder) toggleRecording() {
	if r.isRecording() {
		r.st.cancelRecording(r.spec.ID)
	} else {
		r.st.startRecording(r.spec.ID)
	}
}

func (r *shortcutRecorder) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	return r.box.Layout(c, env)
}

func (r *shortcutRecorder) Paint(dst *ggui.Canvas, rect ggui.Rect) {
	if !r.isRecording() {
		if r.Hovered {
			r.box.Fill(skin.Surface2)
		} else {
			r.box.Fill(color.Transparent)
		}
	}
	r.Hit(dst, rect, r, ggui.CursorShapePointer)
	if r.isRecording() && !r.Focused {
		dst.RequestFocus(r)
	}
	dst.Paint(r.box, rect)
	if r.FocusVisible && !r.isRecording() {
		r.FocusRing(dst, rect, 6, skin.AccentBright)
	}
}

func (r *shortcutRecorder) HandlePointer(ev ggui.PointerEvent) bool {
	return r.Pointer(ev, r.toggleRecording)
}

// ClaimsChord implements ggui.ChordClaimer: while recording, every key press
// (including Tab and existing global shortcuts) is delivered here instead of
// running shortcuts or moving focus.
func (r *shortcutRecorder) ClaimsChord(ev ggui.KeyEvent) bool {
	return ev.Kind == ggui.KeyPress && r.isRecording()
}

// ConsumesKey implements ggui.KeyConsumer: while recording (or on the Escape
// press that just cancelled recording), keep the key from bubbling up to
// Settings' Escape handler.
func (r *shortcutRecorder) ConsumesKey(ev ggui.KeyEvent) bool {
	if ev.Kind != ggui.KeyPress {
		return false
	}
	return r.consumed || r.isRecording() || ggui.Activates(ev)
}

func (r *shortcutRecorder) HandleKey(ev ggui.KeyEvent) {
	switch ev.Kind {
	case ggui.KeyFocus:
		r.Focused = true
		return
	case ggui.KeyBlur:
		r.Focused = false
		r.FocusVisible = false
		r.consumed = false
		r.st.cancelRecording(r.spec.ID)
		return
	case ggui.KeyPress:
		r.consumed = false
		if !r.isRecording() {
			if ggui.Activates(ev) {
				r.consumed = true
				r.st.startRecording(r.spec.ID)
			}
			return
		}
		r.consumed = true
		if isModifierKey(ev.Key) {
			return
		}
		if ev.Key == ggui.KeyEscape && ev.Mods == (ggui.Mods{}) {
			r.st.cancelRecording(r.spec.ID)
			return
		}
		if (ev.Key == ggui.KeyBackspace || ev.Key == ggui.KeyDelete) && ev.Mods == (ggui.Mods{}) {
			r.m.resetShortcut(r.spec.ID)
			r.st.cancelRecording(r.spec.ID)
			return
		}
		chord, ok := chordFromKeyEvent(ev)
		if !ok {
			r.st.recordingHint.Set(T("Use a modifier key (Cmd, Ctrl, Alt) or a function key."))
			return
		}
		r.m.setShortcut(r.spec.ID, chord)
		r.st.cancelRecording(r.spec.ID)
	}
}
