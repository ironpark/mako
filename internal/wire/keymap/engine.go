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

// Engine is a deterministic, stateful multi-step key sequence and modal key
// mode matcher.
type Engine struct {
	km         ResolvedKeymap
	modes      map[string]ResolvedMode
	activeMode string
	pending    []Chord
	pendingAt  time.Time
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
	e.pending = nil
	e.pendingAt = time.Time{}
	if e.activeMode != "" {
		if _, ok := e.modes[e.activeMode]; !ok {
			e.activeMode = ""
		}
	}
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
	e.pending = nil
	e.pendingAt = time.Time{}
	return true
}

// ExitMode exits any active modal key mode and clears any pending sequence.
func (e *Engine) ExitMode() bool {
	had := e.activeMode != "" || len(e.pending) > 0
	e.activeMode = ""
	e.pending = nil
	e.pendingAt = time.Time{}
	return had
}

// CancelPending clears any in-progress pending sequence without exiting an
// active modal key mode.
func (e *Engine) CancelPending() bool {
	if len(e.pending) == 0 {
		return false
	}
	e.pending = nil
	e.pendingAt = time.Time{}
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
		e.pending = nil
		e.pendingAt = time.Time{}
		return true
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
			if b.Source == "key_sequences" {
				return true
			}
			if b.Source == "shortcuts" {
				if spec, ok := LookupAction(b.Action); !ok || !spec.WindowPrimary {
					return true
				}
			}
		}
	}
	return false
}

// Step advances the engine by one physical key press at timestamp now.
func (e *Engine) Step(press Chord, now time.Time) StepResult {
	if press.Key == KeyNone {
		return StepResult{ActiveMode: e.activeMode}
	}
	e.ExpireIfTimedOut(now)

	// 1. Active pending sequence.
	if len(e.pending) > 0 {
		if press.IsPlainEscape() {
			e.pending = nil
			e.pendingAt = time.Time{}
			prevMode := e.activeMode
			if e.activeMode != "" {
				e.activeMode = ""
			}
			return StepResult{
				Consumed:          true,
				ActiveMode:        e.activeMode,
				ExitedMode:        prevMode,
				CancelledSequence: true,
			}
		}
		cand := Sequence{Steps: append(slices.Clone(e.pending), press)}
		bindings := e.activeBindings()
		hasPrefix, exact, hasExact := matchBindings(bindings, cand, e.km.Platform)
		if hasPrefix && !hasExact {
			e.pending = cand.Steps
			e.pendingAt = now
			return StepResult{
				Consumed:        true,
				Pending:         true,
				PendingSequence: e.Pending(),
				ActiveMode:      e.activeMode,
			}
		}
		e.pending = nil
		e.pendingAt = time.Time{}
		if hasExact {
			return e.applyAction(exact.Action, e.activeMode != "")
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
			e.pending = cand.Steps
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

func (e *Engine) activeBindings() []ResolvedBinding {
	if e.activeMode != "" {
		if m, ok := e.modes[e.activeMode]; ok {
			return m.Bindings
		}
	}
	return e.km.Bindings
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

func matchBindings(bindings []ResolvedBinding, cand Sequence, platform string) (hasPrefix bool, exact ResolvedBinding, hasExact bool) {
	for _, b := range bindings {
		if b.parsed.HasPrefixOn(cand, platform) {
			hasPrefix = true
		}
		// Where the user has bound a chord a default also has, theirs is meant.
		if b.parsed.SameOn(cand, platform) && (!hasExact || exact.Source == "default" && b.Source != "default") {
			exact = b
			hasExact = true
		}
	}
	return hasPrefix, exact, hasExact
}
