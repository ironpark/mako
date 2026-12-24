package session

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/detect"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// What of an agent a front-end may set, at its prompt, as the user would:
// its permission mode, the key that moves it on pressed until the agent
// tells of the mode or its screen names it; its model and effort, through its
// extension where that is connected (Setter), else by its own commands typed.

// controls are what of the agent called name a front-end may set, nil for
// nothing.
func controls(name string) *protocol.AgentControls {
	var c protocol.AgentControls
	if m, ok := registry.As[agent.Modes](name); ok {
		c.Modes = m.Modes()
	}
	if m, ok := registry.As[agent.Models](name); ok {
		c.Models, c.Efforts = m.Models(), m.Efforts()
	}
	if _, ok := registry.As[agent.FastMode](name); ok {
		c.FastMode = true
	}
	if len(c.Modes)+len(c.Models)+len(c.Efforts) == 0 && !c.FastMode {
		return nil
	}
	return &c
}

// controlsLocked returns the session's active AgentControls, including
// dynamic model catalogs, native bridge capabilities such as Codex Fast Mode,
// and keymap-resolved PTY TUI actions while running.
func (s *Session) controlsLocked() *protocol.AgentControls {
	c := controls(s.spec.Agent)
	if s.state == protocol.StateExited {
		return c
	}
	if len(s.dynamicModes) > 0 {
		if c == nil {
			c = &protocol.AgentControls{}
		}
		c.Modes = slices.Clone(s.dynamicModes)
	}
	if len(s.dynamicModels) > 0 {
		if c == nil {
			c = &protocol.AgentControls{}
		}
		c.Models = slices.Clone(s.dynamicModels)
	}
	if len(s.dynamicModelCatalog) > 0 {
		if c == nil {
			c = &protocol.AgentControls{}
		}
		c.ModelCatalog = make([]*protocol.AgentModel, len(s.dynamicModelCatalog))
		for i, model := range s.dynamicModelCatalog {
			c.ModelCatalog[i] = proto.CloneOf(model)
		}
	}
	if len(s.dynamicEfforts) > 0 {
		if c == nil {
			c = &protocol.AgentControls{}
		}
		c.Efforts = slices.Clone(s.dynamicEfforts)
	}
	if s.fastModeSupported {
		if c == nil {
			c = &protocol.AgentControls{}
		}
		c.FastMode = true
	}
	// Never perform filesystem I/O or JSON/TOML parsing while holding s.mu:
	// read only the cached s.tuiActions slice refreshed outside s.mu.
	if s.state == protocol.StateRunning && !s.headless && !s.spec.Remote && len(s.tuiActions) > 0 {
		if c == nil {
			c = &protocol.AgentControls{}
		}
		c.TuiActions = slices.Clone(s.tuiActions)
	}
	return c
}

const tuiActionsRefreshInterval = 2 * time.Second

func (s *Session) maybeRefreshTUIActions(now time.Time) {
	last := s.lastTUIActionsRefresh.Load()
	if last != 0 && now.UnixNano()-last < int64(tuiActionsRefreshInterval) {
		return
	}
	s.refreshTUIActions(true)
}

// refreshTUIActions resolves the session's keymap-backed TUIActions strictly
// outside s.mu and atomically updates s.tuiActions, optionally notifying
// listeners if the advertised action set changed.
func (s *Session) refreshTUIActions(notify bool) []agent.TUIAction {
	s.mu.Lock()
	running := s.state == protocol.StateRunning && s.term != nil
	headless := s.headless
	remote := s.spec.Remote
	agentName := s.spec.Agent
	s.mu.Unlock()

	s.lastTUIActionsRefresh.Store(time.Now().UnixNano())
	if !running || headless || remote {
		s.setTUIActionIDs(nil, notify)
		return nil
	}
	ta, ok := registry.As[agent.TUIActions](agentName)
	if !ok {
		s.setTUIActionIDs(nil, notify)
		return nil
	}
	resolved := ta.TUIActions(s.KeymapContext())
	var ids []string
	if len(resolved) > 0 {
		ids = make([]string, 0, len(resolved))
		for _, act := range resolved {
			if act.ID != "" && !slices.Contains(ids, act.ID) {
				ids = append(ids, act.ID)
			}
		}
	}
	s.setTUIActionIDs(ids, notify)
	return resolved
}

func (s *Session) setTUIActionIDs(ids []string, notify bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited {
		s.tuiActions = nil
		return
	}
	if slices.Equal(s.tuiActions, ids) {
		return
	}
	s.tuiActions = slices.Clone(ids)
	if notify {
		s.changedLocked()
	}
}

func (s *Session) controls() *protocol.AgentControls {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.controlsLocked()
}

// SetDynamicModels records dynamically discovered model IDs (e.g. from
// agent.ModelCatalog or ACP config options) for agents whose static Models()
// list is empty, notifying listeners when the list changes.
func (s *Session) SetDynamicModels(models []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited || slices.Equal(s.dynamicModels, models) {
		return
	}
	s.dynamicModels = slices.Clone(models)
	s.changedLocked()
}

// SetDynamicModelCatalog takes ownership of the session's discovered model
// catalog, including names and supported efforts for display.
func (s *Session) SetDynamicModelCatalog(models []*protocol.AgentModel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited || slices.EqualFunc(s.dynamicModelCatalog, models, func(a, b *protocol.AgentModel) bool {
		return proto.Equal(a, b)
	}) {
		return
	}
	s.dynamicModelCatalog = models
	s.changedLocked()
}

// SetDynamicModes records dynamically discovered permission/operating modes
// (e.g. from ACP session modes/config options), notifying listeners on change.
func (s *Session) SetDynamicModes(modes []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited || slices.Equal(s.dynamicModes, modes) {
		return
	}
	s.dynamicModes = slices.Clone(modes)
	s.changedLocked()
}

// SetDynamicEfforts records dynamically discovered reasoning effort options
// (e.g. from ACP config options), notifying listeners on change.
func (s *Session) SetDynamicEfforts(efforts []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited || slices.Equal(s.dynamicEfforts, efforts) {
		return
	}
	s.dynamicEfforts = slices.Clone(efforts)
	s.changedLocked()
}

// SetDynamicControls atomically updates the session's dynamic modes, models,
// efforts, and model catalog under one lock, notifying listeners once when
// anything changes.
func (s *Session) SetDynamicControls(modes, models, efforts []string, catalog []*protocol.AgentModel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited {
		return
	}
	changed := false
	if !slices.Equal(s.dynamicModes, modes) {
		s.dynamicModes = slices.Clone(modes)
		changed = true
	}
	if !slices.Equal(s.dynamicModels, models) {
		s.dynamicModels = slices.Clone(models)
		changed = true
	}
	if !slices.Equal(s.dynamicEfforts, efforts) {
		s.dynamicEfforts = slices.Clone(efforts)
		changed = true
	}
	if !slices.EqualFunc(s.dynamicModelCatalog, catalog, func(a, b *protocol.AgentModel) bool {
		return proto.Equal(a, b)
	}) {
		if len(catalog) == 0 {
			s.dynamicModelCatalog = nil
		} else {
			cloned := make([]*protocol.AgentModel, len(catalog))
			for i, m := range catalog {
				cloned[i] = proto.CloneOf(m)
			}
			s.dynamicModelCatalog = cloned
		}
		changed = true
	}
	if changed {
		s.changedLocked()
	}
}

// SetDynamicModelVariants records additional valid variant IDs (such as
// "<base>-<tier>" slugs from a ModelCatalog) accepted by Configure without
// cluttering SessionInfo.Controls.Models.
func (s *Session) SetDynamicModelVariants(variants []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited {
		return
	}
	if len(variants) == 0 {
		s.dynamicModelVariants = nil
		return
	}
	m := make(map[string]bool, len(variants))
	for _, v := range variants {
		if v != "" {
			m[v] = true
		}
	}
	s.dynamicModelVariants = m
}

func (s *Session) hasDynamicModelVariant(model string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state != protocol.StateExited && s.dynamicModelVariants[model]
}

// SetFastModeSupported records whether this session supports toggling fast
// mode via ConfigureAgent and notifies listeners when capability changes.
func (s *Session) SetFastModeSupported(supported bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited || s.fastModeSupported == supported {
		return
	}
	s.fastModeSupported = supported
	s.changedLocked()
}

// SetDynamicCapsAndFastMode atomically replaces the session's dynamic
// capability bits (DynamicSessionCapMask) and optionally updates its
// fastModeSupported capability under one s.mu lock, emitting at most one
// change notification so observers never see a half-demoted snapshot.
// When fastSupported is nil, fastModeSupported is left untouched. For exited
// sessions, fastModeSupported is not modified; for remote (direct-SSH)
// sessions, dynamic capability bits are always masked to zero.
func (s *Session) SetDynamicCapsAndFastMode(next uint32, fastSupported *bool) {
	next &= DynamicSessionCapMask
	s.mu.Lock()
	if s.spec.Remote {
		next = 0
	}
	changed := false
	if s.dynCaps != next {
		s.dynCaps = next
		changed = true
	}
	if fastSupported != nil && s.state != protocol.StateExited {
		if s.fastModeSupported != *fastSupported {
			s.fastModeSupported = *fastSupported
			changed = true
		}
		if !*fastSupported && s.spec.Agent == "codex" {
			if len(s.dynamicModes) > 0 || len(s.dynamicModels) > 0 || len(s.dynamicEfforts) > 0 || len(s.dynamicModelCatalog) > 0 || len(s.dynamicModelVariants) > 0 {
				s.dynamicModes = nil
				s.dynamicModels = nil
				s.dynamicEfforts = nil
				s.dynamicModelCatalog = nil
				s.dynamicModelVariants = nil
				changed = true
			}
		}
	}
	if changed {
		s.changedLocked()
	}
	s.mu.Unlock()
}

// ReportFastMode records whether fast mode is currently enabled on this
// session and notifies listeners when the state changes.
func (s *Session) ReportFastMode(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited || s.fastMode == enabled {
		return
	}
	s.fastMode = enabled
	s.changedLocked()
}

// SetOMPQueue publishes a newer snapshot of the native steering and follow-up queue.
func (s *Session) SetOMPQueue(count uint32, revision uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited || revision <= s.ompQueueRevision {
		return
	}
	s.ompQueueCount, s.ompQueueRevision = count, revision
	s.changedLocked()
}

// Setting is one of an agent's controls that its slash commands set.
type Setting string

const (
	SettingModel  Setting = "model"
	SettingEffort Setting = "effort"
	SettingFast   Setting = "fast" // "on" or "off"
)

// Setter sets one of the agent's controls off its terminal, as its extension
// does while it is connected: now is what the agent says the control stands
// at after, "" when it does not say.
type Setter func(setting Setting, value string) (now string, err error)

// ErrTypeSetting is a Setter's answer that it left the control as it was and
// the agent's command is to be typed instead.
var ErrTypeSetting = errors.New("session: the setting is left to the terminal")

// set sets the control setting to value through via, or by typing command
// where via is nil or leaves it to that. It is what the control then stands
// at.
func (s *Session) set(via Setter, setting Setting, value, command string) (string, error) {
	m, _ := registry.As[agent.Models](s.spec.Agent)
	if via != nil {
		var now string
		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			now, err = via(setting, value)
		}()
		// What runs the command asks what the command typed would ask.
		confirmErr := s.confirm(m, done)
		<-done
		if !errors.Is(err, ErrTypeSetting) {
			return cmp.Or(now, value), cmp.Or(err, confirmErr)
		}
	}
	if err := s.Send(command, []byte{'\r'}); err != nil {
		return "", err
	}
	return value, s.confirm(m, nil)
}

// ConfigureFastMode toggles fast mode on a running session, through via or
// by the agent's slash command, when its driver implements agent.FastMode.
func (s *Session) ConfigureFastMode(via Setter, enabled bool) error {
	fm, ok := registry.As[agent.FastMode](s.spec.Agent)
	if !ok {
		return errors.New("the agent does not support fast mode")
	}
	cmd := fm.FastModeCommand(enabled)
	if cmd == "" {
		return errors.New("the agent does not support fast mode")
	}
	value := "off"
	if enabled {
		value = "on"
	}
	if _, err := s.set(via, SettingFast, value, cmd); err != nil {
		return err
	}
	s.ReportFastMode(enabled)
	s.Report(&protocol.Usage{FastMode: new(enabled)})
	return nil
}

// ConfigureOrchestrator updates an agent's Orchestrator planner/executor
// models (e.g. agy's settings.json) and records them on the session's live
// reported usage.
func (s *Session) ConfigureOrchestrator(planner, executor string) error {
	setter, ok := registry.As[agent.Orchestrator](s.spec.Agent)
	if !ok {
		return errors.New("the agent does not support orchestrator roles")
	}
	planner = strings.TrimSpace(planner)
	executor = strings.TrimSpace(executor)
	if err := setter.SetOrchestrator(s.spec.Env, planner, executor); err != nil {
		return err
	}
	s.Report(&protocol.Usage{
		OrchestratorPlanner:  planner,
		OrchestratorExecutor: executor,
	})
	return nil
}

// Configure sets what of mode, model and effort is given, the last two
// through via, or typed when it is nil.
func (s *Session) Configure(via Setter, mode, model, effort string) error {
	c := s.controls()
	var reported protocol.Usage
	if mode != "" {
		if !slices.Contains(c.GetModes(), mode) {
			return fmt.Errorf("the agent takes no mode %q", mode)
		}
		if err := s.setMode(mode); err != nil {
			return err
		}
		reported.PermissionMode = mode
	}
	m, _ := registry.As[agent.Models](s.spec.Agent)
	// What was set before one that fails stands, and is reported.
	defer func() {
		if !reported.IsZero() {
			s.Report(&reported)
		}
	}()
	if model != "" {
		if m == nil || !slices.Contains(c.GetModels(), model) && !s.hasDynamicModelVariant(model) {
			return fmt.Errorf("the agent takes no %q", model)
		}
		now, err := s.set(via, SettingModel, model, m.ModelCommand(model))
		if err != nil {
			return err
		}
		reported.Model = now
	}
	if effort != "" {
		if m == nil || !slices.Contains(c.GetEfforts(), effort) {
			return fmt.Errorf("the agent takes no %q", effort)
		}
		now, err := s.set(via, SettingEffort, effort, m.EffortCommand(effort))
		if err != nil {
			return err
		}
		reported.Effort = now
	}
	return nil
}

// setMode presses the agent's resolved mode key, back at its prompt, until the
// agent tells it is in mode (ReportMode) or, where it does not tell, its screen
// names mode, once round its modes at most. The key is pressed only at a prompt
// box: in a dialog it answers the dialog. When mode cycling is
// explicitly unbound in the user's keymap, it falls back to the driver's slash
// command for targetMode only when the prompt is idle and empty.
func (s *Session) setMode(mode string) error {
	m, _ := registry.As[agent.Modes](s.spec.Agent)
	if m == nil {
		return fmt.Errorf("the agent takes no mode %q", mode)
	}
	s.recall()
	km, hasKeymap := m.(agent.KeymapModes)
	kc := s.KeymapContext()
	var modeSteps [][]byte
	if hasKeymap {
		modeSteps = km.ModeStepsFor(kc)
	} else if b := m.ModeKey(); len(b) > 0 {
		modeSteps = [][]byte{b}
	}
	usedFallbackCmd := false
	for range len(m.Modes()) + 2 {
		screen, seen, ok := s.recallScreen()
		if !ok {
			return errors.New("session: exited")
		}
		shown, told := m.ScreenMode(screen), s.told()
		switch {
		case cmp.Or(told, shown) == mode:
			return nil
		case shown == "":
			return errors.New("the agent shows no mode now")
		}
		// moved waits for what was typed to move the mode on.
		moved := func() bool {
			if told != "" {
				return s.awaitTold(told)
			}
			return s.awaitFoot(screen, seen)
		}
		if len(modeSteps) == 0 {
			if !usedFallbackCmd && hasKeymap {
				if cmd := km.ModeFallbackCommand(mode, kc); cmd != "" {
					if err := s.verifySlashFallbackSafe(cmd); err != nil {
						return err
					}
					usedFallbackCmd = true
					if err := s.Send(cmd, s.EncodeEnter()); err != nil {
						return err
					}
					if !moved() {
						return errors.New("session: exited")
					}
					continue
				}
			}
			return fmt.Errorf("mode cycling shortcut is unbound and the agent offers no command for %q mode", mode)
		}
		if err := s.writeChordSteps(modeSteps, true); err != nil {
			return err
		}
		if !moved() {
			return errors.New("session: exited")
		}
	}
	return fmt.Errorf("the agent offers no %q mode now", mode)
}

// verifySlashFallbackSafe ensures Mako never pastes a fallback slash command
// (such as /plan, /rewind, /artifact, or /agents) while a turn is working, a
// dialog/overlay is active, or the PTY composer holds unsent user draft text.
func (s *Session) verifySlashFallbackSafe(cmd string) error {
	info := s.Info()
	if info.GetState() != protocol.StateRunning {
		return errors.New("session: exited")
	}
	if protocol.AtWork(info.GetStatus()) || info.GetBusy() {
		return fmt.Errorf("cannot send fallback command %q while the agent is working", cmd)
	}
	if info.GetApproval() != nil || info.GetDialog() != nil || info.GetStatus() == protocol.AgentWaiting {
		return fmt.Errorf("cannot send fallback command %q while the agent is waiting for input", cmd)
	}
	atPrompt, _ := s.AtPrompt()
	if info.GetStatus() != "" && !atPrompt {
		return fmt.Errorf("cannot send fallback command %q while the agent is not at its prompt", cmd)
	}
	screen, title, ok := s.ScreenState()
	if !ok {
		return errors.New("session: exited")
	}
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if scr, hasScr := registry.As[agent.Screen](s.spec.Agent); hasScr {
		for _, in := range []detect.Input{
			{Screen: trimmed},
			{Screen: trimmed, Title: title},
		} {
			r := scr.ScreenRules().Detect(in)
			if r.State == detect.Working {
				return fmt.Errorf("cannot send fallback command %q while the agent is working", cmd)
			}
			if r.State == detect.Blocked || r.Hold {
				return fmt.Errorf("cannot send fallback command %q while a dialog or modal view is open", cmd)
			}
		}
	}
	if trimmed != "" {
		if sq, hasSQ := registry.As[agent.SideQuestion](s.spec.Agent); hasSQ {
			if canAsk, reason := sq.SideQuestionCanAsk(screen, title); !canAsk {
				if reason == "" {
					reason = "the agent prompt is not ready"
				}
				return fmt.Errorf("cannot send fallback command %q: %s", cmd, reason)
			}
		}
	}
	return nil
}

// verifyTUIActionPromptIdle refuses key-bound or slash-fallback TUI actions
// (such as rewind's Esc Esc, whose first Escape would otherwise abort an active
// turn) whenever the session is mid-turn or waiting on a dialog/approval.
func (s *Session) verifyTUIActionPromptIdle(actionID string) error {
	info := s.Info()
	if info.GetState() != protocol.StateRunning {
		return errors.New("session: exited")
	}
	if protocol.AtWork(info.GetStatus()) || info.GetBusy() {
		return fmt.Errorf("cannot run TUI action %q while the agent is working", actionID)
	}
	if info.GetApproval() != nil || info.GetDialog() != nil || info.GetStatus() == protocol.AgentWaiting {
		return fmt.Errorf("cannot run TUI action %q while the agent is waiting for input", actionID)
	}
	atPrompt, _ := s.AtPrompt()
	if info.GetStatus() != "" && !atPrompt {
		return fmt.Errorf("cannot run TUI action %q while the agent is not at its prompt", actionID)
	}
	screen, title, ok := s.ScreenState()
	if !ok {
		return errors.New("session: exited")
	}
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if scr, hasScr := registry.As[agent.Screen](s.spec.Agent); hasScr {
		for _, in := range []detect.Input{
			{Screen: trimmed},
			{Screen: trimmed, Title: title},
		} {
			r := scr.ScreenRules().Detect(in)
			if r.State == detect.Working {
				return fmt.Errorf("cannot run TUI action %q while the agent is working", actionID)
			}
			if r.State == detect.Blocked {
				return fmt.Errorf("cannot run TUI action %q while a dialog or approval is open", actionID)
			}
		}
	}
	return nil
}

// chordEscapeGap separates a bare legacy ESC byte from a subsequent chord step
// so TUI input parsers recognize two distinct presses (such as Esc Esc or Esc q)
// rather than Alt+<next>.
const chordEscapeGap = 60 * time.Millisecond

func isBareEscapeStep(step []byte) bool {
	return len(step) == 1 && step[0] == 0x1b
}

// WriteChordSteps writes per-step encoded chord slices to the PTY, inserting
// chordEscapeGap after any bare ESC step followed by another chord step.
func (s *Session) WriteChordSteps(steps [][]byte) error {
	return s.writeChordSteps(steps, true)
}

func (s *Session) writeChordSteps(steps [][]byte, bumpUser bool) error {
	if len(steps) == 0 {
		return nil
	}
	if len(steps) == 1 {
		if len(steps[0]) == 0 {
			return nil
		}
		_, err := s.write(steps[0], bumpUser)
		return err
	}
	var chunk []byte
	prevWasBareEsc := false
	for _, step := range steps {
		if len(step) == 0 {
			continue
		}
		if prevWasBareEsc {
			if len(chunk) > 0 {
				if _, err := s.write(chunk, bumpUser); err != nil {
					return err
				}
				chunk = chunk[:0]
			}
			time.Sleep(chordEscapeGap)
		}
		chunk = append(chunk, step...)
		prevWasBareEsc = isBareEscapeStep(step)
	}
	if len(chunk) > 0 {
		if _, err := s.write(chunk, bumpUser); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) writeChordTokens(kc agent.KeymapContext, tokens []string) error {
	if len(tokens) == 0 {
		return nil
	}
	steps, err := kc.EncodeSteps(tokens)
	if err != nil {
		return err
	}
	return s.writeChordSteps(steps, true)
}

// RunTUIAction triggers a canonical agent-agnostic TUI action ("rewind",
// "toggle_transcript", "background_tasks", "artifact_review") resolved against
// the session's active user keybindings and live terminal keyboard protocol.
func (s *Session) RunTUIAction(actionID string) error {
	s.mu.Lock()
	running := s.state == protocol.StateRunning && s.term != nil
	headless := s.headless
	remote := s.spec.Remote
	agentName := s.spec.Agent
	s.mu.Unlock()

	if headless {
		return errors.New("session: headless session does not support TUI actions")
	}
	if remote {
		return errors.New("session: direct-SSH session does not support TUI actions")
	}
	if !running {
		return errors.New("session: exited")
	}
	if _, ok := registry.As[agent.TUIActions](agentName); !ok {
		return fmt.Errorf("agent %q does not support TUI actions", agentName)
	}
	resolved := s.refreshTUIActions(true)
	var matched *agent.TUIAction
	for _, act := range resolved {
		if act.ID == actionID {
			matched = &act
			break
		}
	}
	if matched == nil {
		return fmt.Errorf("TUI action %q is unavailable or unbound", actionID)
	}
	if err := s.verifyTUIActionPromptIdle(actionID); err != nil {
		return err
	}
	if actionID != agent.TUIActionToggleTranscript {
		s.recall()
		if err := s.verifyTUIActionPromptIdle(actionID); err != nil {
			return err
		}
	}
	if len(matched.Keys) > 0 {
		return s.writeChordTokens(s.KeymapContext(), matched.Keys)
	}
	if matched.Command != "" {
		if err := s.verifySlashFallbackSafe(matched.Command); err != nil {
			return err
		}
		return s.Send(matched.Command, s.EncodeEnter())
	}
	return fmt.Errorf("TUI action %q has no bound key or fallback command", actionID)
}

// confirmWait is how long the agent is given to ask before it switches.
const confirmWait = 1500 * time.Millisecond

// confirm says yes to what the agent asks before it switches, if it asks
// before done, or for a nil done within a while of the command.
func (s *Session) confirm(m agent.Models, done <-chan struct{}) error {
	if m == nil {
		return nil
	}
	var over <-chan time.Time
	if done == nil {
		over = time.After(confirmWait)
	}
	for {
		screen, _, ok := s.recallScreen()
		if !ok {
			return errors.New("session: exited")
		}
		if keys := m.ConfirmKeys(screen); keys != nil {
			_, err := s.Write(keys)
			return err
		}
		select {
		case <-done:
			return nil
		case <-over:
			return nil
		case <-time.After(4 * recallPoll):
		}
	}
}
