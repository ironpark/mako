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
	"unicode/utf8"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/ggwd"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	actionspec "github.com/ironpark/mako/internal/customactions/spec"
	"github.com/ironpark/mako/internal/wire/keymap"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// shortcutSpec defines one customizable window shortcut: its stable ID for
// prefs, its built-in default chord, and its English label for settings and
// i18n.
type shortcutSpec struct {
	ID     string
	Chord  string
	Action string
}

// shortcutList is derived from keymap.PrimaryActions() as the single source of
// truth for customizable primary window shortcuts.
var shortcutList = func() []shortcutSpec {
	primaries := keymap.PrimaryActions()
	out := make([]shortcutSpec, len(primaries))
	for i, a := range primaries {
		out[i] = shortcutSpec{
			ID:     a.ID,
			Chord:  a.Default,
			Action: a.Label,
		}
	}
	return out
}()

var primaryShortcutIDs = func() []string {
	out := make([]string, len(shortcutList))
	for i, s := range shortcutList {
		out[i] = s.ID
	}
	return out
}()

type secondaryShortcut struct {
	key        string
	forID      string
	chord      string
	defaultRef string
}

// secondaryShortcuts are derived from keymap.SecondaryShortcuts() as the single
// source of truth for extra chords bound alongside uncustomized primaries.
var secondaryShortcuts = func() []secondaryShortcut {
	secs := keymap.SecondaryShortcuts()
	out := make([]secondaryShortcut, len(secs))
	for i, s := range secs {
		out[i] = secondaryShortcut{
			key:        s.Key,
			forID:      s.ForID,
			chord:      s.Chord,
			defaultRef: s.DefaultRef,
		}
	}
	return out
}()

// keymapLiveStatus exposes the live pending-sequence prefix and active modal
// key mode to the GUI chrome badge and key capture overlay.
type keymapLiveStatus struct {
	Mode      string
	Exclusive bool
	OneShot   bool
	Pending   string
}

type shortcutStateKey struct {
	m     *model
	owner string
}

type deferredKeymapText struct {
	text   string
	commit func(string)
}

type shortcutState struct {
	m            *model
	owner        string
	host         ggui.Host
	boundHost    ggui.Host
	primaryIDs   []string
	actionLookup func(string) func()
	handles      []*ggui.ShortcutHandle
	registered   map[string]string
	escapeHandle *ggui.ShortcutHandle

	engine       *keymap.Engine
	appliedCfg   keymap.FileConfig
	appliedOnce  bool
	pendingTimer *time.Timer
	trapOwner    struct{}
	liveStatus   *ggui.StateValue[keymapLiveStatus]

	suppressNextText     bool
	lastPressAllowedText bool
	deferredTexts        []deferredKeymapText
	frameCleanupPosted   bool
	expirePosted         bool
	imeSyncPosted        bool
	suppressingIME       bool

	paintedKeys    []ggui.KeyHandler
	focusedHandler ggui.KeyHandler
	trapPainted    bool
	releasingTrap  bool

	recording     *ggui.StateValue[string] // action ID being recorded, or ""
	recordingHint *ggui.StateValue[string] // validation note while recording
}

var (
	shortcutStatesMu   sync.Mutex
	shortcutStates     = map[shortcutStateKey]*shortcutState{}
	probeOwnerByModel  = map[*model]string{}
	activeOwnerByModel = map[*model]string{}
)

func shortcutStateFor(m *model, owner string) *shortcutState {
	shortcutStatesMu.Lock()
	defer shortcutStatesMu.Unlock()
	k := shortcutStateKey{m: m, owner: owner}
	st := shortcutStates[k]
	if st == nil {
		km, _ := keymap.Resolve(keymap.FileConfig{}, goruntime.GOOS)
		st = &shortcutState{
			m:             m,
			owner:         owner,
			engine:        keymap.NewEngine(km),
			liveStatus:    ggui.State(keymapLiveStatus{}),
			recording:     ggui.State(""),
			recordingHint: ggui.State(""),
		}
		shortcutStates[k] = st
	}
	return st
}

func shortcutStateOf(m *model) *shortcutState {
	return shortcutStateFor(m, "")
}

func noteProbeOwner(m *model, owner string) {
	shortcutStatesMu.Lock()
	probeOwnerByModel[m] = owner
	shortcutStatesMu.Unlock()
}

func withActiveKeymapOwner[T any](m *model, owner string, fn func() T) T {
	shortcutStatesMu.Lock()
	prev, hadPrev := activeOwnerByModel[m]
	activeOwnerByModel[m] = owner
	probeOwnerByModel[m] = owner
	shortcutStatesMu.Unlock()
	defer func() {
		shortcutStatesMu.Lock()
		if hadPrev {
			activeOwnerByModel[m] = prev
		} else {
			delete(activeOwnerByModel, m)
		}
		shortcutStatesMu.Unlock()
	}()
	return fn()
}

func currentKeymapOwner(m *model) string {
	shortcutStatesMu.Lock()
	active, hasActive := activeOwnerByModel[m]
	probeOwner := probeOwnerByModel[m]
	shortcutStatesMu.Unlock()
	if hasActive {
		return active
	}
	if m.window != nil {
		return m.focusedWindow()
	}
	return probeOwner
}

func currentShortcutState(m *model) *shortcutState {
	return shortcutStateFor(m, currentKeymapOwner(m))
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

func (st *shortcutState) armPendingTimer() {
	st.stopPendingTimer()
	deadline, ok := st.engine.PendingDeadline()
	if !ok {
		return
	}
	host := st.host
	if host == nil {
		return
	}
	wait := max(deadline.Sub(st.now()), time.Millisecond)
	st.pendingTimer = time.AfterFunc(wait, func() {
		host.Post(func() {
			if st.host != host {
				return
			}
			if st.engine.ExpireIfTimedOut(st.now()) {
				st.syncLiveStatus()
				return
			}
			if st.engine.HasPending() {
				st.armPendingTimer()
			}
		})
	})
}

func (st *shortcutState) isGrabbingKeys(recording bool) bool {
	if recording {
		return false
	}
	ls := signal.Peek(st.liveStatus)
	return ls.Pending != "" || (ls.Mode != "" && ls.Exclusive)
}

func (st *shortcutState) syncLiveStatus() {
	prev := signal.Peek(st.liveStatus)
	wasGrabbing := prev.Pending != "" || (prev.Mode != "" && prev.Exclusive)
	wasSuppressing := st.suppressingIME
	st.stopPendingTimer()
	var next keymapLiveStatus
	if mode, ok := st.engine.ActiveModeInfo(); ok {
		next.Mode = mode.Name
		next.Exclusive = mode.Exclusive
		next.OneShot = mode.OneShot
	}
	if st.engine.HasPending() {
		next.Pending = st.engine.Pending().String()
		st.armPendingTimer()
	}
	recording := st.m != nil && st.m.isRecordingShortcut()
	nowSuppressing := !recording && st.engine.SuppressesTextInput(st.now())
	st.suppressingIME = nowSuppressing
	signal.Set(st.liveStatus, next)
	nowGrabbing := next.Pending != "" || (next.Mode != "" && next.Exclusive)
	if wasGrabbing && !nowGrabbing && st.m != nil && st.m.layout.pendingPaneFocus != (paneRef{}) {
		ggui.RepaintAll()
	}
	if wasSuppressing != nowSuppressing {
		st.scheduleIMESyncPost()
	}
}

func (st *shortcutState) flushDeferredTexts() {
	if len(st.deferredTexts) == 0 {
		return
	}
	batch := slices.Clone(st.deferredTexts)
	st.deferredTexts = st.deferredTexts[:0]
	for _, d := range batch {
		if d.commit != nil {
			d.commit(d.text)
		}
	}
}

func (st *shortcutState) resetFrameInputState() {
	st.suppressNextText = false
	st.lastPressAllowedText = false
	st.flushDeferredTexts()
}

func (st *shortcutState) scheduleFrameCleanup() {
	if st.frameCleanupPosted || st.host == nil {
		return
	}
	st.frameCleanupPosted = true
	host := st.host
	host.Post(func() {
		st.frameCleanupPosted = false
		if st.host != host {
			return
		}
		st.resetFrameInputState()
	})
}

func (st *shortcutState) scheduleExpirePost() {
	if st.expirePosted || st.host == nil {
		return
	}
	st.expirePosted = true
	host := st.host
	host.Post(func() {
		st.expirePosted = false
		if st.host != host {
			return
		}
		if st.engine.ExpireIfTimedOut(st.now()) {
			st.syncLiveStatus()
		}
	})
}

// scheduleIMESyncPost requests a single follow-up window frame whenever
// SuppressesTextInput toggles so Window.syncTextInput immediately enables or
// disables native OS IME without keeping an OnFrame callback active.
func (st *shortcutState) scheduleIMESyncPost() {
	if st.imeSyncPosted || st.host == nil {
		return
	}
	st.imeSyncPosted = true
	host := st.host
	host.Post(func() {
		st.imeSyncPosted = false
	})
}

func (st *shortcutState) scheduleFocusingPaneClear(ref paneRef) {
	if st.host == nil || st.m == nil {
		return
	}
	host := st.host
	m := st.m
	host.Post(func() {
		if st.host != host {
			return
		}
		if m.layout.pendingPaneFocus == (paneRef{}) && m.layout.focusingPane == ref {
			m.layout.focusingPane = paneRef{}
		}
	})
}

func (st *shortcutState) focusedTextInput() *widget.TextInputWidget {
	for _, h := range st.paintedKeys {
		if ti, ok := h.(*widget.TextInputWidget); ok && ti.Focused() {
			return ti
		}
	}
	if ti, ok := st.focusedHandler.(*widget.TextInputWidget); ok && ti.Focused() {
		return ti
	}
	return nil
}

// suppressBareModeKeyForTextInput keeps bare (unmodified non-function) bindings
// in non-exclusive modal modes from intercepting normal typing and editing
// keys while a workspace TextInputWidget has focus, and preserves Escape for
// cancelling active IME preedit before exiting a modal mode.
func (st *shortcutState) suppressBareModeKeyForTextInput(ch keymap.Chord) bool {
	ti := st.focusedTextInput()
	if ti == nil {
		return false
	}
	if ch.IsPlainEscape() && ti.EditingState().Composing {
		return true
	}
	if st.engine.HasPending() {
		return false
	}
	if mode, ok := st.engine.ActiveModeInfo(); ok && !mode.Exclusive {
		if !ch.Modified() && !ch.Key.IsFunction() && !ch.IsPlainEscape() {
			return true
		}
	}
	return false
}

func (st *shortcutState) detachHost() {
	st.stopPendingTimer()
	st.host = nil
	st.suppressNextText = false
	st.lastPressAllowedText = false
	st.deferredTexts = nil
	st.frameCleanupPosted = false
	st.expirePosted = false
	st.imeSyncPosted = false
	st.suppressingIME = false
	st.paintedKeys = nil
	st.focusedHandler = nil
	st.trapPainted = false
	st.releasingTrap = false
	for _, h := range st.handles {
		h.Remove()
	}
	st.handles = nil
	st.registered = nil
	if st.escapeHandle != nil {
		st.escapeHandle.Remove()
		st.escapeHandle = nil
	}
}

func (m *model) cleanupShortcutsFor(owner string) {
	shortcutStatesMu.Lock()
	k := shortcutStateKey{m: m, owner: owner}
	st := shortcutStates[k]
	delete(shortcutStates, k)
	if probeOwnerByModel[m] == owner {
		delete(probeOwnerByModel, m)
	}
	shortcutStatesMu.Unlock()
	if st != nil {
		st.detachHost()
	}
}

func (m *model) cleanupShortcuts() {
	var states []*shortcutState
	shortcutStatesMu.Lock()
	for k, st := range shortcutStates {
		if k.m == m {
			states = append(states, st)
			delete(shortcutStates, k)
		}
	}
	delete(probeOwnerByModel, m)
	delete(activeOwnerByModel, m)
	shortcutStatesMu.Unlock()
	for _, st := range states {
		st.detachHost()
	}
}

func isCustomActionShortcutID(id string) (string, bool) {
	customID, ok := strings.CutPrefix(id, actionspec.ActionShortcutPrefix)
	if !ok || actionspec.ValidateActionID(customID) != nil {
		return "", false
	}
	return customID, true
}

func (m *model) customActionDefaultChord(actionID string) string {
	if m == nil || m.customActions == nil {
		return ""
	}
	for _, info := range signal.Peek(m.customActions.List) {
		if info.GetId() == actionID && info.GetShortcut() != "" {
			if canon, ok := canonicalShortcutChord(info.GetShortcut()); ok {
				return canon
			}
		}
	}
	return ""
}

func (m *model) customActionShortcut(actionID string) string {
	key := actionspec.ActionShortcutPrefix + actionID
	if custom := signal.Peek(m.Prefs).Shortcuts[key]; custom != "" {
		if canon, ok := canonicalShortcutChord(custom); ok {
			return canon
		}
	}
	return m.customActionDefaultChord(actionID)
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
	return shortcutChordOf(signal.Peek(m.Prefs), id)
}

// setShortcut persists a custom chord or '>' key sequence for action id and
// updates live bindings immediately. Setting an action back to its default
// clears the override.
func (m *model) setShortcut(id, chord string) bool {
	spec, isBuiltin := shortcutByID(id)
	actionID, isCustom := isCustomActionShortcutID(id)
	if !isBuiltin && !isCustom {
		return false
	}
	canon, ok := canonicalShortcutChord(chord)
	if !ok {
		return false
	}
	defaultChord := spec.Chord
	if isCustom {
		defaultChord = m.customActionDefaultChord(actionID)
	}
	signal.Update(m.Prefs, func(p prefs) prefs {
		next := maps.Clone(p.Shortcuts)
		targetID := id
		if isBuiltin {
			targetID = spec.ID
			for k := range next {
				if s, ok := keymap.LookupAction(k); ok && s.ID == spec.ID {
					delete(next, k)
				}
			}
		} else if isCustom {
			targetID = actionspec.ActionShortcutPrefix + actionID
			delete(next, id)
			delete(next, targetID)
		}
		if !(defaultChord != "" && sameShortcutChord(canon, defaultChord)) {
			if next == nil {
				next = map[string]string{}
			}
			next[targetID] = canon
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
	spec, isBuiltin := shortcutByID(id)
	actionID, isCustom := isCustomActionShortcutID(id)
	if !isBuiltin && !isCustom {
		return
	}
	signal.Update(m.Prefs, func(p prefs) prefs {
		if len(p.Shortcuts) == 0 {
			return p
		}
		next := maps.Clone(p.Shortcuts)
		if isBuiltin {
			for k := range next {
				if s, ok := keymap.LookupAction(k); ok && s.ID == spec.ID {
					delete(next, k)
				}
			}
		}
		if isCustom {
			delete(next, id)
			delete(next, actionspec.ActionShortcutPrefix+actionID)
		}
		if len(next) == 0 {
			next = nil
		}
		p.Shortcuts = next
		return p.normalized()
	})
	m.syncShortcuts()
}

// resetAllShortcuts restores every primary shortcut to its built-in default
// while preserving any non-primary or custom action entries in Prefs.Shortcuts.
func (m *model) resetAllShortcuts() {
	m.stopRecordingShortcut()
	signal.Update(m.Prefs, func(p prefs) prefs {
		if len(p.Shortcuts) == 0 {
			return p
		}
		next := maps.Clone(p.Shortcuts)
		for k := range next {
			if spec, ok := keymap.LookupAction(k); ok && spec.WindowPrimary {
				delete(next, k)
			}
		}
		if len(next) == 0 {
			next = nil
		}
		p.Shortcuts = next
		return p.normalized()
	})
	m.syncShortcuts()
}

// activeKeyMode returns the name of the currently active modal key mode on the
// main window (or active window), or "" in normal mode.
func (m *model) activeKeyMode() string {
	return m.activeKeyModeFor(currentKeymapOwner(m))
}

func (m *model) activeKeyModeFor(owner string) string {
	return signal.Peek(shortcutStateFor(m, owner).liveStatus).Mode
}

// pendingKeySequence returns the canonical pending key sequence prefix (such as
// "ctrl+b"), or "" when no sequence is in progress.
func (m *model) pendingKeySequence() string {
	return m.pendingKeySequenceFor(currentKeymapOwner(m))
}

func (m *model) pendingKeySequenceFor(owner string) string {
	st := shortcutStateFor(m, owner)
	if st.engine.ExpireIfTimedOut(st.now()) {
		st.syncLiveStatus()
	}
	return signal.Peek(st.liveStatus).Pending
}

func (m *model) enterKeyModeFor(owner, name string) bool {
	st := shortcutStateFor(m, owner)
	ok := st.engine.EnterMode(name)
	st.syncLiveStatus()
	return ok
}

func (m *model) exitKeyModeFor(owner string) bool {
	st := shortcutStateFor(m, owner)
	ok := st.engine.ExitMode()
	st.syncLiveStatus()
	return ok
}

func (m *model) cancelPendingKeySequenceFor(owner string) bool {
	st := shortcutStateFor(m, owner)
	ok := st.engine.CancelPending()
	st.syncLiveStatus()
	return ok
}

func (m *model) watchWindowKeymapFocus(owner string, focused ggui.Readable[bool]) {
	if focused == nil {
		return
	}
	signal.Watch(focused, func(on bool) {
		if !on {
			m.exitKeyModeFor(owner)
		}
	})
}

func (m *model) isKeymapActiveFor(owner string) bool {
	st := shortcutStateFor(m, owner)
	if st.engine.ExpireIfTimedOut(st.now()) {
		st.syncLiveStatus()
	}
	ls := signal.Peek(st.liveStatus)
	return ls.Mode != "" || ls.Pending != ""
}

func (m *model) isKeymapGrabbingKeys() bool {
	return m.isKeymapGrabbingKeysFor(currentKeymapOwner(m))
}

func (m *model) isKeymapGrabbingKeysFor(owner string) bool {
	return shortcutStateFor(m, owner).isGrabbingKeys(m.isRecordingShortcut())
}

func (m *model) shouldSuppressKeymapIME() bool {
	if m.isRecordingShortcut() {
		return false
	}
	st := currentShortcutState(m)
	return st.engine.SuppressesTextInput(st.now())
}

// routeKeymapText coordinates KeyText / IME commits on terminal and code
// editor views with keymap bare-key consumption in both [KeyPress, KeyText]
// and SetTextInputOrdered(true) [KeyText, KeyPress] event streams.
func (m *model) routeKeymapText(text string, commit func(string)) bool {
	if text == "" {
		return false
	}
	st := currentShortcutState(m)
	if st.suppressNextText {
		st.suppressNextText = false
		return true
	}
	if m.isRecordingShortcut() {
		return false
	}
	if !st.engine.SuppressesTextInput(st.now()) && len(st.deferredTexts) == 0 {
		return false
	}
	if st.lastPressAllowedText || utf8.RuneCountInString(text) > 1 {
		st.lastPressAllowedText = false
		st.flushDeferredTexts()
		if commit != nil {
			commit(text)
		}
		return true
	}
	st.deferredTexts = append(st.deferredTexts, deferredKeymapText{
		text:   text,
		commit: commit,
	})
	st.scheduleFrameCleanup()
	return true
}

func (m *model) yieldKeyToKeymap(ev ggui.KeyEvent) bool {
	return m.yieldKeyToKeymapFor(currentKeymapOwner(m), ev)
}

func (m *model) yieldKeyToKeymapFor(owner string, ev ggui.KeyEvent) bool {
	if m.isRecordingShortcut() {
		return false
	}
	if owner == "" && m.continuesUndoClose(ev) {
		return true
	}
	ch, ok := keymapChordFromKeyEvent(ev)
	if !ok {
		return false
	}
	st := shortcutStateFor(m, owner)
	if st.suppressBareModeKeyForTextInput(ch) {
		return false
	}
	return st.engine.ShouldInterceptBeforeWidget(ch, st.now())
}

func (m *model) interceptKeymapTabFromWidget(ev ggui.KeyEvent) bool {
	if ev.Kind != ggui.KeyPress || ev.Key != ggui.KeyTab {
		return false
	}
	return m.interceptKeymapFromWidget(ev)
}

func (m *model) interceptKeymapFromWidget(ev ggui.KeyEvent) bool {
	if ev.Kind != ggui.KeyPress {
		return false
	}
	owner := currentKeymapOwner(m)
	st := shortcutStateFor(m, owner)
	return m.handleKeymapKeyEventFor(st.host, owner, st.actionLookup, ev)
}

// bindKeymapTextField wires a workspace TextFieldWidget so custom shortcuts,
// multi-step key sequence prefixes, modified Tab bindings, and modal key modes
// take precedence ahead of TextInputWidget's built-in editing chords while
// preserving all default text-editing keys when unbound.
func (m *model) bindKeymapTextField(field *ui.TextFieldWidget, claim, onKey func(ggui.KeyEvent) bool) *ui.TextFieldWidget {
	if field == nil {
		return nil
	}
	m.bindKeymapTextInput(field.Input(), claim, onKey)
	return field
}

func (m *model) bindKeymapTextInput(input *widget.TextInputWidget, claim, onKey func(ggui.KeyEvent) bool) *widget.TextInputWidget {
	if input == nil {
		return nil
	}
	return input.
		ClaimKeys(func(ev ggui.KeyEvent) bool {
			if ev.Key == ggui.KeyTab && m != nil && m.yieldKeyToKeymap(ev) {
				return true
			}
			return claim != nil && claim(ev)
		}).
		OnKey(func(ev ggui.KeyEvent) bool {
			if m != nil && input.ClaimsChord(ev) && m.interceptKeymapFromWidget(ev) {
				return true
			}
			if m != nil && m.undoCloseFromTextInput(input, ev) {
				return true
			}
			return onKey != nil && onKey(ev)
		})
}

func (m *model) isRecordingShortcut() bool {
	shortcutStatesMu.Lock()
	st := shortcutStates[shortcutStateKey{m: m, owner: ""}]
	shortcutStatesMu.Unlock()
	return st != nil && signal.Peek(st.recording) != ""
}

func (m *model) stopRecordingShortcut() {
	shortcutStatesMu.Lock()
	st := shortcutStates[shortcutStateKey{m: m, owner: ""}]
	shortcutStatesMu.Unlock()
	if st == nil {
		return
	}
	signal.Set(st.recording, "")
	signal.Set(st.recordingHint, "")
}

func (st *shortcutState) startRecording(id string) {
	st.engine.CancelPending()
	st.syncLiveStatus()
	signal.Set(st.recordingHint, "")
	signal.Set(st.recording, id)
}

func (st *shortcutState) cancelRecording(id string) {
	if signal.Peek(st.recording) == id {
		signal.Set(st.recording, "")
		signal.Set(st.recordingHint, "")
	}
}

// bindShortcuts installs the customizable window shortcuts, multi-step sequence
// and modal key mode interceptor, and Escape-from-Settings handler on host.
func bindShortcuts(host ggui.Host, m *model) {
	st := m.bindHostKeymap(host, "", primaryShortcutIDs, m.shortcutAction)
	if st.escapeHandle != nil {
		st.escapeHandle.Remove()
	}
	st.escapeHandle = host.Shortcut("escape", func() {
		m.handleEscape(host)
	})
}

func (m *model) bindHostKeymap(host ggui.Host, owner string, primaryIDs []string, actionLookup func(string) func()) *shortcutState {
	st := shortcutStateFor(m, owner)
	st.host = host
	st.primaryIDs = primaryIDs
	st.actionLookup = actionLookup
	st.registered = nil
	st.appliedOnce = false
	noteProbeOwner(m, owner)
	if st.boundHost != host {
		st.boundHost = host
		host.OnKey(func(ev ggui.KeyEvent) bool {
			if st.host != host {
				return false
			}
			return m.handleKeymapKeyEventFor(host, owner, st.actionLookup, ev)
		})
	}
	m.syncShortcutState(st, signal.Peek(m.Prefs))
	return st
}

func (m *model) handleKeymapKeyEventFor(host ggui.Host, owner string, actionLookup func(string) func(), ev ggui.KeyEvent) bool {
	if ev.Kind != ggui.KeyPress || m.isRecordingShortcut() {
		return false
	}
	if owner == "" && m.continuesUndoClose(ev) {
		m.pressReopenSession()
		return true
	}
	if actionLookup == nil {
		actionLookup = m.shortcutAction
	}
	return withActiveKeymapOwner(m, owner, func() bool {
		st := shortcutStateFor(m, owner)
		now := st.now()
		if st.engine.ExpireIfTimedOut(now) {
			st.syncLiveStatus()
		}
		if isModifierKey(ev.Key) {
			return st.engine.HasPending() || st.engine.InExclusiveMode()
		}
		if owner == "" {
			// Typing on where the keyboard is, the user no longer waits for
			// the right panel to take it.
			m.layout.panelFocus = nil
		}
		// Any earlier single-press text marker in this frame had no trailing
		// KeyText once the next physical KeyPress arrives.
		st.suppressNextText = false
		st.lastPressAllowedText = false

		consumePress := func() bool {
			if mayEmitPrintableText(ev) {
				if len(st.deferredTexts) > 0 {
					st.deferredTexts = st.deferredTexts[1:]
				} else {
					st.suppressNextText = true
					st.scheduleFrameCleanup()
				}
			} else {
				st.flushDeferredTexts()
			}
			return true
		}
		allowPress := func() bool {
			if mayEmitPrintableText(ev) {
				if len(st.deferredTexts) > 0 {
					d := st.deferredTexts[0]
					st.deferredTexts = st.deferredTexts[1:]
					if d.commit != nil {
						d.commit(d.text)
					}
				} else if st.engine.SuppressesTextInput(now) {
					st.lastPressAllowedText = true
					st.scheduleFrameCleanup()
				}
			} else {
				st.flushDeferredTexts()
			}
			return false
		}

		ch, ok := keymapChordFromKeyEvent(ev)
		if !ok {
			if st.engine.HasPending() || st.engine.InExclusiveMode() {
				return consumePress()
			}
			return allowPress()
		}
		if st.suppressBareModeKeyForTextInput(ch) {
			return allowPress()
		}
		if !st.engine.ShouldInterceptBeforeWidget(ch, now) {
			return allowPress()
		}
		// Only walk the painted semantics tree when ShouldInterceptBeforeWidget
		// matched and no sequence is mid-flight, so normal typing never scans
		// semantics while open dialogs and menus still own their keys.
		if !st.engine.HasPending() && host != nil {
			if sem := host.Semantics(); sem != nil && escapeCapturedByPopup(sem) {
				return allowPress()
			}
		}
		res := st.engine.Step(ch, now)
		st.syncLiveStatus()
		if !res.Consumed {
			return allowPress()
		}
		consumePress()
		if res.Action != "" {
			m.executeKeymapActionFor(owner, actionLookup, res.Action)
		}
		return true
	})
}

func mayEmitPrintableText(ev ggui.KeyEvent) bool {
	if ev.Mods.Ctrl || ev.Mods.Meta || isModifierKey(ev.Key) || isFunctionKey(ev.Key) {
		return false
	}
	if ev.Mods.Alt && goruntime.GOOS != "darwin" {
		return false
	}
	switch ev.Key {
	case ggui.KeyEscape, ggui.KeyTab, ggui.KeyEnter, ggui.KeyNumpadEnter,
		ggui.KeyBackspace, ggui.KeyDelete, ggui.KeyInsert,
		ggui.KeyArrowLeft, ggui.KeyArrowRight, ggui.KeyArrowUp, ggui.KeyArrowDown,
		ggui.KeyHome, ggui.KeyEnd, ggui.KeyPageUp, ggui.KeyPageDown:
		return false
	}
	return true
}

// syncShortcuts updates host.Shortcut registrations and keymap engines across
// the main window and any open secondary windows to match the current prefs.
func (m *model) syncShortcuts() {
	p := signal.Peek(m.Prefs)
	_ = shortcutStateOf(m) // ensure main window state exists
	var states []*shortcutState
	shortcutStatesMu.Lock()
	for k, st := range shortcutStates {
		if k.m == m {
			states = append(states, st)
		}
	}
	shortcutStatesMu.Unlock()
	for _, st := range states {
		m.syncShortcutState(st, p)
	}
}

// actionChords are the single chords custom actions take, by shortcut ID.
type actionChords map[string]keymap.Sequence

func (c actionChords) has(seq keymap.Sequence) bool {
	for _, s := range c {
		if s.SameOn(seq, goruntime.GOOS) {
			return true
		}
	}
	return false
}

// actionFileChords are the chords the actions of actions.js ask for and get.
// They are the user's, so they come before the built-in defaults, but after
// what the settings bind; of two actions asking for one, the first has it.
func actionFileChords(p prefs, resolved keymap.ResolvedKeymap, actions []*protocol.CustomActionInfo) actionChords {
	out := actionChords{}
	for _, info := range actions {
		key := actionspec.ActionShortcutPrefix + info.GetId()
		if _, bound := p.Shortcuts[key]; bound || info.GetId() == "" {
			continue
		}
		canon, ok := canonicalShortcutChord(info.GetShortcut())
		if !ok {
			continue
		}
		seq, err := keymap.ParseSequence(canon)
		if err != nil || len(seq.Steps) != 1 || out.has(seq) || resolved.UserBinds(seq) {
			continue
		}
		if _, dup := out[key]; !dup {
			out[key] = seq
		}
	}
	return out
}

// shortcutHint is the chord or sequence that runs the built-in action id, ""
// when its keys do something else: what the user has bound, in the settings
// or in actions, comes before the defaults.
func shortcutHint(p prefs, actions []*protocol.CustomActionInfo, id string) string {
	resolved, err := keymap.Resolve(p.keymapConfig(), goruntime.GOOS)
	if err != nil {
		return ""
	}
	b, ok := resolved.BindingOf(id)
	if !ok || actionFileChords(p, resolved, actions).has(b.ParsedSequence()) {
		return ""
	}
	return b.Sequence
}

func (m *model) syncShortcutState(st *shortcutState, p prefs) {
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
	primaryIDs := st.primaryIDs
	if len(primaryIDs) == 0 {
		primaryIDs = primaryShortcutIDs
	}
	actionLookup := st.actionLookup
	if actionLookup == nil {
		actionLookup = m.shortcutAction
	}

	resolved := st.engine.Keymap()
	skipPrimaryRegistration := func(id string, ch keymap.Chord) bool {
		single := keymap.Sequence{Steps: []keymap.Chord{ch}}
		spec, hasSpec := shortcutByID(id)
		isDefault := hasSpec && sameShortcutChord(shortcutChordOf(p, id), spec.Chord)
		for _, b := range resolved.Bindings {
			if b.ParsedSequence().HasPrefixOn(single, resolved.Platform) {
				if !isDefault && (b.Source == "default" || b.Source == "secondary") {
					continue
				}
				return true
			}
			if isDefault && b.Source != "default" && b.Source != "secondary" && b.ParsedSequence().SameOn(single, resolved.Platform) {
				return true
			}
		}
		return false
	}

	var fileChords actionChords
	if m.customActions != nil {
		fileChords = actionFileChords(p, resolved, signal.Peek(m.customActions.List))
	}
	target := make(map[string]string, len(primaryIDs)+len(secondaryShortcuts)+len(p.Shortcuts)+len(fileChords))
	for _, id := range primaryIDs {
		if id == reopenSessionAction && !m.takesUndoClose() {
			continue
		}
		val := shortcutChordOf(p, id)
		seq, err := keymap.ParseSequence(val)
		if err != nil || len(seq.Steps) != 1 || seq.Steps[0].Key == keymap.KeyTab || skipPrimaryRegistration(id, seq.Steps[0]) || fileChords.has(seq) {
			continue
		}
		target[id] = seq.Steps[0].String()
	}
	var customKeys []string
	for id, raw := range p.Shortcuts {
		if _, ok := isCustomActionShortcutID(id); !ok {
			continue
		}
		seq, err := keymap.ParseSequence(raw)
		if err != nil || len(seq.Steps) != 1 || seq.Steps[0].Key == keymap.KeyTab || skipPrimaryRegistration(id, seq.Steps[0]) {
			continue
		}
		if canon, ok := canonicalShortcutChord(raw); ok {
			target[id] = canon
			customKeys = append(customKeys, id)
		}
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
		for _, key := range customKeys {
			if sameShortcutChord(target[key], chord) {
				return true
			}
		}
		return false
	}
	for key, seq := range fileChords {
		target[key] = seq.String()
		customKeys = append(customKeys, key)
	}
	slices.Sort(customKeys)
	for _, sec := range secondaryShortcuts {
		if !slices.Contains(primaryIDs, sec.forID) {
			continue
		}
		if !chordClaimed(sec.chord) && sameShortcutChord(shortcutChordOf(p, sec.forID), sec.defaultRef) {
			target[sec.key] = sec.chord
		}
	}
	maps.DeleteFunc(target, func(_, chord string) bool { return m.viewerTakes(chord) })
	if maps.Equal(st.registered, target) {
		return
	}
	for _, h := range st.handles {
		h.Remove()
	}
	st.handles = nil
	owner := st.owner
	for _, id := range primaryIDs {
		chord, ok := target[id]
		if !ok {
			continue
		}
		action := actionLookup(id)
		if action == nil {
			continue
		}
		if _, err := ggui.ParseChord(chord); err != nil {
			continue
		}
		fn := action
		st.handles = append(st.handles, st.host.Shortcut(chord, func() {
			if m.isRecordingShortcut() || st.isGrabbingKeys(false) {
				return
			}
			withActiveKeymapOwner(m, owner, func() struct{} {
				fn()
				return struct{}{}
			})
		}))
	}
	for _, key := range customKeys {
		action := m.shortcutAction(key)
		if action == nil {
			continue
		}
		chord := target[key]
		if _, err := ggui.ParseChord(chord); err != nil {
			continue
		}
		fn := action
		st.handles = append(st.handles, st.host.Shortcut(chord, func() {
			if m.isRecordingShortcut() || st.isGrabbingKeys(false) {
				return
			}
			withActiveKeymapOwner(m, owner, func() struct{} {
				fn()
				return struct{}{}
			})
		}))
	}
	for _, sec := range secondaryShortcuts {
		alt, ok := target[sec.key]
		if !ok {
			continue
		}
		action := actionLookup(sec.forID)
		if action == nil {
			continue
		}
		if _, err := ggui.ParseChord(alt); err != nil {
			continue
		}
		fn := action
		st.handles = append(st.handles, st.host.Shortcut(alt, func() {
			if m.isRecordingShortcut() || st.isGrabbingKeys(false) {
				return
			}
			withActiveKeymapOwner(m, owner, func() struct{} {
				fn()
				return struct{}{}
			})
		}))
	}
	st.registered = target
}

func (m *model) executeKeymapActionFor(owner string, actionLookup func(string) func(), action string) bool {
	if ma, handled, err := keymap.ParseModeAction(action); handled && err == nil {
		switch ma.Kind {
		case keymap.ModeActionExit:
			return m.exitKeyModeFor(owner)
		case keymap.ModeActionEnter:
			return m.enterKeyModeFor(owner, ma.Target)
		}
	}
	id := action
	if spec, ok := keymap.LookupAction(action); ok {
		id = spec.ID
	}
	if actionLookup == nil {
		actionLookup = m.shortcutAction
	}
	fn := actionLookup(id)
	if fn == nil {
		return false
	}
	fn()
	return true
}

func (m *model) shortcutAction(id string) func() {
	switch id {
	case "new_session":
		return func() {
			m.openNew("", "")
			m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
		}
	case "close_tab":
		return func() {
			if m.closeViewer() {
				return // the image was over the tab
			}
			if id := m.layout.peekActiveTab(); id != "" {
				m.askKill(id)
			}
		}
	case reopenSessionAction:
		return m.pressReopenSession
	case "rename_session":
		return func() { m.askRenameIn("", m.layout.peekActiveTab()) }
	case "save_file":
		return m.saveSelected
	case "command_palette":
		return m.openPalette
	case "toggle_preview":
		return m.toggleSelectedPreview
	case "toggle_chat":
		return func() {
			m.toggleChat()
			m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
		}
	case "open_inbox":
		return m.toggleInbox
	case "next_waiting":
		return m.nextWaiting
	case "allow_approval":
		return func() { m.answerSelected("allow") }
	case "deny_approval":
		return func() { m.answerSelected("deny") }
	case "toggle_sidebar":
		return func() { signal.Toggle(m.chrome.SidebarOpen) }
	case "toggle_details":
		return m.toggleDetailsByKey
	case "toggle_pane_zoom":
		return m.toggleCurrentPaneZoom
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
			if id := m.layout.peekActiveTab(); isSessionTab(id) {
				m.closeTab(id)
				m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
			}
		}
	default:
		if slot, ok := agentSlotOf(id); ok {
			return func() { m.goToAgent(slot) }
		}
		if actionID, ok := isCustomActionShortcutID(id); ok {
			return func() { m.runCustomAction(actionID) }
		}
		return nil
	}
}

func (m *model) closeOpenGraphCtxPopup() bool {
	return m.closeOpenGraphCtxPopupIn(nil)
}

func (m *model) closeOpenGraphCtxPopupIn(sw *spaceWindowState) bool {
	if m.plugins == nil {
		return false
	}
	var windowKey any
	if sw != nil {
		windowKey = sw
	}
	closed := false
	for _, cached := range m.plugins.blockCache {
		if cached != nil && cached.form.CloseGraphCtxPopups(windowKey) {
			closed = true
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
	if m.pendingKeySequenceFor("") != "" {
		m.cancelPendingKeySequenceFor("")
		return
	}
	if m.isKeymapActiveFor("") {
		m.exitKeyModeFor("")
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
	if signal.Peek(m.settings.Page) == "settings" {
		signal.Set(m.settings.Page, "workspace")
		return
	}
	if m.settings.onWorkspace() && m.handleSideQuestionEscape(m.chatTarget()) {
		return
	}
	if m.settings.onWorkspace() && m.chrome.SidebarPage != nil && signal.Peek(m.chrome.SidebarPage) != "" {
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

// Key focus tracker, capture overlay & status badge --------------------------

type windowKeyFocusTracker struct {
	m     *model
	owner string
	child ggui.Widget
	keys  []ggui.KeyHandler
}

func trackWindowKeyFocus(m *model, owner string, child ggui.Widget) ggui.Widget {
	return surface.Widget(&windowKeyFocusTracker{
		m:     m,
		owner: owner,
		child: child,
	})
}

func (w *windowKeyFocusTracker) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	return ggui.MeasureWidget(w.child, c, env)
}

func (w *windowKeyFocusTracker) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if dst == nil {
		return
	}
	if !dst.TakesInput() {
		// A frame painted in part, as for an agent's dot, registers no
		// input: the keyboard stays where the last whole frame had it.
		dst.Paint(w.child, r)
		return
	}
	noteProbeOwner(w.m, w.owner)
	st := shortcutStateFor(w.m, w.owner)
	if w.m.layout.pendingPaneFocus == (paneRef{}) {
		w.m.layout.focusingPane = paneRef{}
	}
	wasTrap := st.trapPainted
	st.trapPainted = false
	st.releasingTrap = wasTrap && !st.isGrabbingKeys(w.m.isRecordingShortcut())

	mark := dst.HitMark()
	dst.Paint(w.child, r)
	w.keys = dst.KeysSince(mark, w.keys[:0])
	st.paintedKeys = append(st.paintedKeys[:0], w.keys...)
	st.releasingTrap = false

	var focused ggui.KeyHandler
	for _, h := range w.keys {
		if dst.HasFocus(h) {
			focused = h
		}
	}
	st.focusedHandler = focused
}

// keyCaptureOverlay installs an invisible keyboard focus scope while a
// multi-step key sequence is pending or an exclusive modal key mode is active,
// keeping native IME and focused terminals/editors from swallowing bare keys.
func keyCaptureOverlay(m *model) ggui.Widget {
	return keyCaptureOverlayFor(m, "")
}

func keyCaptureOverlayFor(m *model, owner string) ggui.Widget {
	st := shortcutStateFor(m, owner)
	rec := shortcutStateOf(m).recording
	grab := ggui.Derived(func(read ggui.Read) bool {
		if read.Get(rec) != "" {
			return false
		}
		ls := read.Get(st.liveStatus)
		return ls.Pending != "" || (ls.Mode != "" && ls.Exclusive)
	})
	return ggui.If(grab, func() ggui.Widget {
		return surface.Widget(&keymapCaptureTrap{m: m, owner: owner, st: st})
	})
}

type keymapCaptureTrap struct {
	m     *model
	owner string
	st    *shortcutState
}

func (t *keymapCaptureTrap) Layout(c ggui.Constraints, _ ggui.Env) ggui.Size {
	return c.Constrain(ggui.Size{})
}

func (t *keymapCaptureTrap) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if dst != nil {
		t.st.trapPainted = true
		if deadline, ok := t.st.engine.PendingDeadline(); ok {
			if !t.st.now().Before(deadline) {
				t.st.scheduleExpirePost()
			} else {
				ggui.WakeAt(deadline)
			}
		}
	}
	dst.FocusTrap(&t.st.trapOwner, nil, func(dst *ggui.Canvas) {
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
	t.m.handleKeymapKeyEventFor(t.st.host, t.owner, t.st.actionLookup, ev)
}

// keymapStatusBadge renders a compact chrome pill in the workspace header
// whenever a multi-step key sequence is pending or a modal key mode is active.
func keymapStatusBadge(m *model) ggui.Widget {
	return keymapStatusBadgeFor(m, "")
}

func keymapStatusBadgeFor(m *model, owner string) ggui.Widget {
	st := shortcutStateFor(m, owner)
	return ggui.View(st.liveStatus, func(ls keymapLiveStatus) ggui.Widget {
		if ls.Mode == "" && ls.Pending == "" {
			return widget.EmptyBox()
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
		btn := ui.ButtonWith(pill, func(ggui.UI) { m.exitKeyModeFor(owner) }).Ghost().Pad(0).Radius(6).Name(label)
		return ui.Tooltip(btn, tip)
	})
}

// Chord & sequence normalization & validation --------------------------------

// normalizePrefsKeymap normalizes customizable primary shortcut overrides in
// cfg.Shortcuts while preserving hand-edited cfg.KeySequences, cfg.KeyModes,
// and non-default cfg.SequenceTimeoutMs verbatim so user typos and duplicate
// entries are never silently deleted on load/save and remain visible to
// Settings UI warning banners and `mako keymap`.
func normalizePrefsKeymap(cfg keymap.FileConfig) keymap.FileConfig {
	var out keymap.FileConfig
	if cfg.SequenceTimeoutMs != 0 && cfg.SequenceTimeoutMs != keymap.DefaultSequenceTimeoutMs {
		out.SequenceTimeoutMs = cfg.SequenceTimeoutMs
	}
	if len(cfg.Shortcuts) > 0 {
		keys := slices.Collect(maps.Keys(cfg.Shortcuts))
		slices.Sort(keys)
		for _, rawID := range keys {
			rawSeq := cfg.Shortcuts[rawID]
			seq, err := keymap.ParseNormalSequence(rawSeq)
			if err != nil {
				continue
			}
			canonSeq := seq.String()
			if len(seq.Steps) == 1 {
				if c, ok := canonicalShortcutChord(canonSeq); ok {
					canonSeq = c
				}
			}
			if _, canonicalAct, handled, err := keymap.ParseCustomAction(rawID); handled {
				if err != nil {
					continue
				}
				if out.Shortcuts == nil {
					out.Shortcuts = map[string]string{}
				}
				out.Shortcuts[canonicalAct] = canonSeq
				continue
			}
			spec, ok := keymap.LookupAction(rawID)
			if !ok {
				continue
			}
			if spec.WindowPrimary && sameShortcutChord(canonSeq, spec.Default) {
				continue
			}
			if out.Shortcuts == nil {
				out.Shortcuts = map[string]string{}
			}
			out.Shortcuts[spec.ID] = canonSeq
		}
	}
	if len(cfg.KeySequences) > 0 {
		out.KeySequences = maps.Clone(cfg.KeySequences)
	}
	if len(cfg.KeyModes) > 0 {
		out.KeyModes = make(map[string]keymap.ModeConfig, len(cfg.KeyModes))
		for k, mc := range cfg.KeyModes {
			var bindings map[string]string
			if len(mc.Bindings) > 0 {
				bindings = maps.Clone(mc.Bindings)
			}
			out.KeyModes[k] = keymap.ModeConfig{
				Description: mc.Description,
				Exclusive:   mc.Exclusive,
				OneShot:     mc.OneShot,
				Bindings:    bindings,
			}
		}
	}
	return out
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

func coveredByPrimaryConflictBanner(iss keymap.Issue) bool {
	if iss.Mode != "normal" || iss.Kind != keymap.IssueDuplicateConflict || len(iss.Actions) < 2 {
		return false
	}
	seen := make(map[string]bool, len(iss.Actions))
	for _, act := range iss.Actions {
		spec, ok := shortcutByID(act)
		if !ok || seen[spec.ID] {
			return false
		}
		seen[spec.ID] = true
	}
	return true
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
	if id, _, handled, err := keymap.ParseCustomAction(action); handled && err == nil {
		return Tf("Run action %s", id)
	}
	if spec, ok := keymap.LookupAction(action); ok {
		return T(spec.Label)
	}
	return action
}

func localizedBindingConflicts(b keymap.ResolvedBinding) []string {
	if len(b.ConflictDetails) == 0 {
		return b.Conflicts
	}
	out := make([]string, 0, len(b.ConflictDetails))
	for _, cd := range b.ConflictDetails {
		names := make([]string, 0, len(cd.Actions))
		for _, act := range cd.Actions {
			names = append(names, translatedActionLabel(act))
		}
		joined := strings.Join(names, ", ")
		switch cd.Kind {
		case keymap.ConflictDuplicate:
			out = append(out, Tf("Conflicts with %s", joined))
		case keymap.ConflictShadows:
			out = append(out, Tf("Shadows %s (%s)", chordLabel(cd.Sequence), joined))
		case keymap.ConflictShadowedBy:
			out = append(out, Tf("Shadowed by %s (%s)", chordLabel(cd.Sequence), joined))
		}
	}
	return out
}

// Settings UI ----------------------------------------------------------------

func shortcutsSettings(m *model) ggui.Widget {
	st := shortcutStateOf(m)
	type viewState struct {
		prefs     prefs
		recording string
		hint      string
	}
	state := ggui.Derived(func(read ggui.Read) viewState {
		return viewState{
			prefs:     read.Get(m.Prefs),
			recording: read.Get(st.recording),
			hint:      read.Get(st.recordingHint),
		}
	})

	// rowsOf are the rows of the shortcuts that go to an agent by number, or
	// of the others.
	rowsOf := func(vs viewState, conflicts map[string][]string, agents bool) []ggui.Widget {
		var rows []ggui.Widget
		for _, spec := range shortcutList {
			if _, ok := agentSlotOf(spec.ID); ok != agents {
				continue
			}
			effective := shortcutChordOf(vs.prefs, spec.ID)
			customized := !sameShortcutChord(effective, spec.Chord)
			rows = append(rows, shortcutRow(m, st, spec, effective, vs.recording == spec.ID, customized, conflicts[spec.ID], vs.hint))
		}
		return rows
	}

	windowSection := ggui.View(state, func(vs viewState) ggui.Widget {
		conflicts := shortcutConflicts(vs.prefs)
		resolved, _ := keymap.Resolve(vs.prefs.keymapConfig(), goruntime.GOOS)
		anyCustomized := slices.ContainsFunc(shortcutList, func(spec shortcutSpec) bool {
			return !sameShortcutChord(shortcutChordOf(vs.prefs, spec.ID), spec.Chord)
		})

		var children []ggui.Widget
		resetAll := ui.Button(T("Reset all to defaults"), signal.Action(m.resetAllShortcuts)).Outline().Disabled(!anyCustomized)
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
			if !coveredByPrimaryConflictBanner(iss) {
				hasExtraIssue = true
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
		children = append(children, card(rowsOf(vs, conflicts, false)...))
		return section(T("Window"), children...)
	})
	agentsSection := ggui.View(state, func(vs viewState) ggui.Widget {
		return section(T("Agents"), card(rowsOf(vs, shortcutConflicts(vs.prefs), true)...))
	})

	seqTimeoutBinding := ggui.Bind(
		func(read ggui.Read) float64 {
			return float64(keymap.EffectiveTimeoutMs(read.Get(m.Prefs).SequenceTimeoutMs))
		},
		func(turn ggui.UI, v float64) {
			turn.Update(m.Prefs, func(p prefs) prefs {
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
		twoColumns([]ggui.Widget{windowSection, agentsSection, sequencesSection, modesSection, termSection}, []int{0}, []int{1, 2, 3, 4}),
	)
}

func keymapBindingRow(b keymap.ResolvedBinding) ggui.Widget {
	lines := []ggui.Widget{widget.Text(translatedActionLabel(b.Action)).Size(13.5)}
	conflicts := localizedBindingConflicts(b)
	if len(conflicts) > 0 {
		lines = append(lines, widget.Text(strings.Join(conflicts, " · ")).Size(12).Color(skin.DotWaiting))
	}
	badgeBorder := skin.Border
	if len(conflicts) > 0 {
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
			ui.Button(T("Reset"), func(ggui.UI) { m.resetShortcut(id) }).Ghost().Pad(4, 8).Radius(6).Name(Tf("Reset %s", T(spec.Action))),
		)
	}
	controls = append(controls, surface.Widget(newShortcutRecorder(m, st, spec, chord, recording, len(conflictIDs) > 0)))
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

	hoverFill, ring color.Color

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
	return signal.Peek(r.st.recording) == r.spec.ID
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

func (r *shortcutRecorder) Act(a ggui.SemanticsAction) bool {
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
	r.hoverFill = skin.Surface2.Resolve(env)
	r.ring = skin.AccentBright.Resolve(env)
	return r.box.Layout(c, env)
}

func (r *shortcutRecorder) Paint(dst *ggui.Canvas, rect ggui.Rect) {
	if !r.isRecording() {
		if r.Hovered {
			r.box.Fill(r.hoverFill)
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
		r.FocusRing(dst, rect, 6, r.ring)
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
			signal.Set(r.st.recordingHint, T("Use a modifier key (Cmd, Ctrl, Alt) or a function key."))
			return
		}
		r.m.setShortcut(r.spec.ID, chord)
		r.st.cancelRecording(r.spec.ID)
	}
}
