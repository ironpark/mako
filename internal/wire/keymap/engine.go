package keymap

import (
	"slices"
	"time"
)

// StepResult reports the outcome of feeding one key press into Engine.Step.
type StepResult struct {
	// Consumed is true when the engine handled or swallowed the key press so it
	// must NOT be forwarded to the focused terminal, text input, or outer UI.
	Consumed bool
	// Action is the canonical action ID to execute (for example "new_session"
	// or "resize_pane_left"), or "" when the press only updated pending/mode
	// state or was ignored.
	Action string
	// Pending is true when a multi-step key sequence is waiting for its next
	// chord.
	Pending bool
	// PendingSequence is the in-progress prefix when Pending is true.
	PendingSequence Sequence
	// ActiveMode is the modal key mode active after this press ("" for normal).
	ActiveMode string
	// EnteredMode names the modal key mode entered by this press, if any.
	EnteredMode string
	// ExitedMode names the modal key mode exited by this press, if any.
	ExitedMode string
	// CancelledSequence is true when an in-progress pending sequence was
	// cancelled (by Escape or an unmatched chord).
	CancelledSequence bool
}

type pendingScope uint8

const (
	scopeNone   pendingScope = 0
	scopeMode   pendingScope = 1 << iota // matches active modal mode's bindings
	scopeNormal                          // matches normal-mode bindings
)

// Engine is a deterministic, stateful multi-step key sequence and modal key
// mode matcher. Prefix chords that enter a pending sequence are claimed by the
// engine and dropped (not replayed to underlying widgets) if cancelled by
// Escape, an unmatched follow-up chord, or sequence timeout.
type Engine struct {
	km           ResolvedKeymap
	modes        map[string]ResolvedMode
	activeMode   string
	pending      []Chord
	pendingScope pendingScope
	pendingAt    time.Time
}

// NewEngine constructs a stateful keymap matcher for km.
func NewEngine(km ResolvedKeymap) *Engine {
	e := &Engine{}
	e.ResetKeymap(km)
	return e
}

// ResetKeymap updates the active keymap while keeping compatible modal state.
// Any pending sequence is cleared, and if the active mode is no longer defined
// it exits back to normal mode.
func (e *Engine) ResetKeymap(km ResolvedKeymap) {
	e.km = km
	e.modes = make(map[string]ResolvedMode, len(km.Modes))
	for _, m := range km.Modes {
		e.modes[m.Name] = m
	}
	e.clearPending()
	if e.activeMode != "" {
		if _, ok := e.modes[e.activeMode]; !ok {
			e.activeMode = ""
		}
	}
}

func (e *Engine) clearPending() {
	e.pending = nil
	e.pendingScope = scopeNone
	e.pendingAt = time.Time{}
}

// Keymap returns the engine's current ResolvedKeymap.
func (e *Engine) Keymap() ResolvedKeymap {
	return e.km
}

// Timeout returns the pending-sequence timeout duration.
func (e *Engine) Timeout() time.Duration {
	ms := EffectiveTimeoutMs(e.km.SequenceTimeoutMs)
	return time.Duration(ms) * time.Millisecond
}

// ActiveMode returns the currently active modal key mode name, or "" for
// normal mode.
func (e *Engine) ActiveMode() string {
	return e.activeMode
}

// ActiveModeInfo returns the ResolvedMode for the currently active modal mode.
func (e *Engine) ActiveModeInfo() (ResolvedMode, bool) {
	if e.activeMode == "" {
		return ResolvedMode{}, false
	}
	m, ok := e.modes[e.activeMode]
	return m, ok
}

// InExclusiveMode reports whether a modal key mode with Exclusive=true is
// currently active.
func (e *Engine) InExclusiveMode() bool {
	m, ok := e.ActiveModeInfo()
	return ok && m.Exclusive
}

// EnterMode activates a defined modal key mode and clears any pending sequence.
func (e *Engine) EnterMode(name string) bool {
	if _, ok := e.modes[name]; !ok {
		return false
	}
	e.activeMode = name
	e.clearPending()
	return true
}

// ExitMode exits any active modal key mode and clears any pending sequence.
func (e *Engine) ExitMode() bool {
	had := e.activeMode != "" || len(e.pending) > 0
	e.activeMode = ""
	e.clearPending()
	return had
}

// CancelPending clears any in-progress pending sequence without exiting an
// active modal key mode.
func (e *Engine) CancelPending() bool {
	if len(e.pending) == 0 {
		return false
	}
	e.clearPending()
	return true
}

// HasPending reports whether a multi-step sequence is currently pending.
func (e *Engine) HasPending() bool {
	return len(e.pending) > 0
}

// Pending returns a copy of the currently pending prefix sequence.
func (e *Engine) Pending() Sequence {
	if len(e.pending) == 0 {
		return Sequence{}
	}
	return Sequence{Steps: slices.Clone(e.pending)}
}

// PendingDeadline returns the expiration timestamp for the currently pending
// sequence, or (zero, false) when no sequence is pending.
func (e *Engine) PendingDeadline() (time.Time, bool) {
	if len(e.pending) == 0 || e.pendingAt.IsZero() {
		return time.Time{}, false
	}
	return e.pendingAt.Add(e.Timeout()), true
}

// ExpireIfTimedOut clears any pending sequence whose timeout has elapsed at now
// and reports whether a pending sequence was expired.
func (e *Engine) ExpireIfTimedOut(now time.Time) bool {
	if len(e.pending) == 0 {
		return false
	}
	if d := e.Timeout(); d > 0 && !e.pendingAt.IsZero() && !now.IsZero() && now.Sub(e.pendingAt) >= d {
		e.clearPending()
		return true
	}
	return false
}

// SuppressesTextInput reports whether native platform IME composition should be
// disabled at timestamp now so bare/printable keys are delivered as raw key
// presses rather than swallowed by IME preedit/commit:
//   - while a multi-step sequence is pending;
//   - while an exclusive modal key mode is active;
//   - while a non-exclusive modal key mode that binds any bare/printable
//     leading key (unmodified non-function key) is active.
func (e *Engine) SuppressesTextInput(now time.Time) bool {
	e.ExpireIfTimedOut(now)
	if len(e.pending) > 0 {
		return true
	}
	if e.activeMode == "" {
		return false
	}
	mode, ok := e.modes[e.activeMode]
	if !ok {
		return false
	}
	if mode.Exclusive {
		return true
	}
	for _, b := range mode.Bindings {
		if len(b.parsed.Steps) > 0 {
			first := b.parsed.Steps[0]
			if !first.Modified() && !first.Key.IsFunction() {
				return true
			}
		}
	}
	return false
}

// ShouldInterceptBeforeWidget reports whether press at timestamp now must be
// intercepted ahead of focused terminal/editor ChordClaimers and single-chord
// host.Shortcut registrations:
//   - while a multi-step sequence is pending (not timed out), every key press
//     is intercepted;
//   - while a modal key mode is active, Escape, any exclusive-mode key press,
//     any mode binding/prefix match, and (for non-exclusive modes) any normal
//     multi-step prefix or key_sequences binding is intercepted;
//   - in normal mode, any chord that begins a multi-step sequence (2+ steps)
//     or matches a custom `key_sequences` binding is intercepted.
func (e *Engine) ShouldInterceptBeforeWidget(press Chord, now time.Time) bool {
	if press.Key == KeyNone {
		return false
	}
	e.ExpireIfTimedOut(now)
	if len(e.pending) > 0 {
		return true
	}
	if e.activeMode != "" {
		if press.IsPlainEscape() {
			return true
		}
		mode, ok := e.modes[e.activeMode]
		if !ok {
			return false
		}
		if mode.Exclusive {
			return true
		}
		cand := Sequence{Steps: []Chord{press}}
		hasPrefix, _, hasExact := matchBindings(mode.Bindings, cand, e.km.Platform)
		if hasPrefix || hasExact {
			return true
		}
		return e.matchesNormalSequenceOrCustom(press)
	}
	return e.matchesNormalSequenceOrCustom(press)
}

func (e *Engine) matchesNormalSequenceOrCustom(press Chord) bool {
	if press.IsPlainEscape() {
		return false
	}
	cand := Sequence{Steps: []Chord{press}}
	for _, b := range e.km.Bindings {
		if b.parsed.HasPrefixOn(cand, e.km.Platform) {
			return true
		}
		if b.parsed.SameOn(cand, e.km.Platform) {
			if b.Source == "key_sequences" || b.Source == "shortcuts" {
				return true
			}
		}
	}
	return false
}

// Step advances the engine by one physical key press at timestamp now.
func (e *Engine) Step(press Chord, now time.Time) StepResult {
	e.ExpireIfTimedOut(now)
	if press.Key == KeyNone {
		return StepResult{
			Pending:         e.HasPending(),
			PendingSequence: e.Pending(),
			ActiveMode:      e.activeMode,
		}
	}

	// 1. Active pending sequence.
	if len(e.pending) > 0 {
		if press.IsPlainEscape() {
			e.clearPending()
			return StepResult{
				Consumed:          true,
				ActiveMode:        e.activeMode,
				CancelledSequence: true,
			}
		}
		cand := Sequence{Steps: append(slices.Clone(e.pending), press)}
		scope := e.pendingScope
		if scope == scopeNone {
			if e.activeMode != "" {
				scope = scopeMode
			} else {
				scope = scopeNormal
			}
		}

		var (
			mPrefix, mHasExact bool
			mExact             ResolvedBinding
			nPrefix, nHasExact bool
			nExact             ResolvedBinding
		)
		if scope&scopeMode != 0 && e.activeMode != "" {
			if mode, ok := e.modes[e.activeMode]; ok {
				mPrefix, mExact, mHasExact = matchBindings(mode.Bindings, cand, e.km.Platform)
			}
		}
		if scope&scopeNormal != 0 {
			nPrefix, nExact, nHasExact = matchBindings(e.km.Bindings, cand, e.km.Platform)
		}

		if mHasExact {
			e.clearPending()
			return e.applyAction(mExact.Action, true)
		}
		if mPrefix {
			nextScope := scopeMode
			if nPrefix && !nHasExact {
				nextScope |= scopeNormal
			}
			e.pending = cand.Steps
			e.pendingScope = nextScope
			e.pendingAt = now
			return StepResult{
				Consumed:        true,
				Pending:         true,
				PendingSequence: e.Pending(),
				ActiveMode:      e.activeMode,
			}
		}
		if nPrefix && !nHasExact {
			e.pending = cand.Steps
			e.pendingScope = scopeNormal
			e.pendingAt = now
			return StepResult{
				Consumed:        true,
				Pending:         true,
				PendingSequence: e.Pending(),
				ActiveMode:      e.activeMode,
			}
		}
		e.clearPending()
		if nHasExact {
			return e.applyAction(nExact.Action, false)
		}
		return StepResult{
			Consumed:          true,
			ActiveMode:        e.activeMode,
			CancelledSequence: true,
		}
	}

	// 2. Active modal key mode (no sequence pending).
	if e.activeMode != "" {
		if press.IsPlainEscape() {
			prev := e.activeMode
			e.activeMode = ""
			return StepResult{
				Consumed:   true,
				ActiveMode: "",
				ExitedMode: prev,
			}
		}
		mode := e.modes[e.activeMode]
		cand := Sequence{Steps: []Chord{press}}
		hasPrefix, exact, hasExact := matchBindings(mode.Bindings, cand, e.km.Platform)
		if hasPrefix && !hasExact {
			nextScope := scopeMode
			if !mode.Exclusive {
				if nPrefix, _, nHasExact := matchBindings(e.km.Bindings, cand, e.km.Platform); nPrefix && !nHasExact {
					nextScope |= scopeNormal
				}
			}
			e.pending = cand.Steps
			e.pendingScope = nextScope
			e.pendingAt = now
			return StepResult{
				Consumed:        true,
				Pending:         true,
				PendingSequence: e.Pending(),
				ActiveMode:      e.activeMode,
			}
		}
		if hasExact {
			return e.applyAction(exact.Action, true)
		}
		if mode.Exclusive {
			return StepResult{
				Consumed:   true,
				ActiveMode: e.activeMode,
			}
		}
		// Non-exclusive modal mode: allow normal-mode shortcuts/sequences or
		// pass unmatched keys straight through to the focused widget.
		nPrefix, nExact, nHasExact := matchBindings(e.km.Bindings, cand, e.km.Platform)
		if nPrefix && !nHasExact {
			e.pending = cand.Steps
			e.pendingScope = scopeNormal
			e.pendingAt = now
			return StepResult{
				Consumed:        true,
				Pending:         true,
				PendingSequence: e.Pending(),
				ActiveMode:      e.activeMode,
			}
		}
		if nHasExact {
			return e.applyAction(nExact.Action, false)
		}
		return StepResult{
			Consumed:   false,
			ActiveMode: e.activeMode,
		}
	}

	// 3. Normal mode (no sequence pending).
	if press.IsPlainEscape() {
		return StepResult{Consumed: false}
	}
	cand := Sequence{Steps: []Chord{press}}
	hasPrefix, exact, hasExact := matchBindings(e.km.Bindings, cand, e.km.Platform)
	if hasPrefix && !hasExact {
		e.pending = cand.Steps
		e.pendingScope = scopeNormal
		e.pendingAt = now
		return StepResult{
			Consumed:        true,
			Pending:         true,
			PendingSequence: e.Pending(),
		}
	}
	if hasExact {
		return e.applyAction(exact.Action, false)
	}
	return StepResult{Consumed: false}
}

func (e *Engine) applyAction(action string, fromActiveMode bool) StepResult {
	if ma, handled, err := ParseModeAction(action); handled && err == nil {
		switch ma.Kind {
		case ModeActionExit:
			prev := e.activeMode
			e.activeMode = ""
			return StepResult{
				Consumed:   true,
				ActiveMode: "",
				ExitedMode: prev,
			}
		case ModeActionEnter:
			if _, ok := e.modes[ma.Target]; ok {
				prev := e.activeMode
				e.activeMode = ma.Target
				var exited string
				if prev != "" && prev != ma.Target {
					exited = prev
				}
				return StepResult{
					Consumed:    true,
					ActiveMode:  e.activeMode,
					EnteredMode: ma.Target,
					ExitedMode:  exited,
				}
			}
		}
	}

	var exited string
	if fromActiveMode && e.activeMode != "" {
		if m, ok := e.modes[e.activeMode]; ok && m.OneShot {
			exited = e.activeMode
			e.activeMode = ""
		}
	}
	return StepResult{
		Consumed:   true,
		Action:     action,
		ActiveMode: e.activeMode,
		ExitedMode: exited,
	}
}

func isBuiltinBindingSource(source string) bool {
	return source == "default" || source == "secondary"
}

// BindingOf is the first normal-mode binding whose keys run action: one whose
// keys another binding takes, as a user's does a default's, is passed over.
func (km ResolvedKeymap) BindingOf(action string) (ResolvedBinding, bool) {
	for _, b := range km.Bindings {
		if b.Action == action && km.reaches(b) {
			return b, true
		}
	}
	return ResolvedBinding{}, false
}

// UserBinds reports whether the user, rather than a built-in default, has
// bound seq in normal mode, or a longer sequence starting with it.
func (km ResolvedKeymap) UserBinds(seq Sequence) bool {
	return slices.ContainsFunc(km.Bindings, func(b ResolvedBinding) bool {
		return !isBuiltinBindingSource(b.Source) &&
			(b.parsed.SameOn(seq, km.Platform) || b.parsed.HasPrefixOn(seq, km.Platform))
	})
}

// reaches reports whether pressing b's keys in normal mode runs its action.
func (km ResolvedKeymap) reaches(b ResolvedBinding) bool {
	steps := b.parsed.Steps
	for n := 1; n < len(steps); n++ {
		if _, _, taken := matchBindings(km.Bindings, Sequence{Steps: steps[:n]}, km.Platform); taken {
			return false
		}
	}
	_, exact, ok := matchBindings(km.Bindings, b.parsed, km.Platform)
	return ok && exact.Action == b.Action
}

func matchBindings(bindings []ResolvedBinding, cand Sequence, platform string) (hasPrefix bool, exact ResolvedBinding, hasExact bool) {
	hasUserPrefix := false
	for _, b := range bindings {
		if b.parsed.HasPrefixOn(cand, platform) {
			hasPrefix = true
			if !isBuiltinBindingSource(b.Source) {
				hasUserPrefix = true
			}
		}
		// Where the user has bound a chord a default also has, theirs is meant.
		if b.parsed.SameOn(cand, platform) && (!hasExact || isBuiltinBindingSource(exact.Source) && !isBuiltinBindingSource(b.Source)) {
			exact = b
			hasExact = true
		}
	}
	// Where the user has bound a multi-step sequence starting on a chord a
	// built-in default also has (e.g. ctrl+b>c vs default cmd+b -> Ctrl+B on
	// Linux/Windows), let the user's sequence start instead of firing the
	// default 1-step binding.
	if hasExact && isBuiltinBindingSource(exact.Source) && hasUserPrefix {
		exact = ResolvedBinding{}
		hasExact = false
	}
	return hasPrefix, exact, hasExact
}
