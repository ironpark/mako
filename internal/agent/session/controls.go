package session

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// What of an agent a front-end may set, at its prompt, as the user would:
// its permission mode, the key that moves it on pressed until the screen
// names the mode; its model and effort, by its own commands.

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
// dynamic model catalogs and native bridge capabilities such as Codex Fast
// Mode while running.
func (s *Session) controlsLocked() *protocol.AgentControls {
	c := controls(s.spec.Agent)
	if s.state == protocol.StateExited {
		return c
	}
	if len(c.GetModes()) == 0 && len(s.dynamicModes) > 0 {
		if c == nil {
			c = &protocol.AgentControls{}
		}
		c.Modes = slices.Clone(s.dynamicModes)
	}
	if len(c.GetModels()) == 0 && len(s.dynamicModels) > 0 {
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
	if len(c.GetEfforts()) == 0 && len(s.dynamicEfforts) > 0 {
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
	return c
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

// ConfigureFastMode toggles fast mode on a running session using the agent's
// slash command when its driver implements agent.FastMode.
func (s *Session) ConfigureFastMode(enabled bool) error {
	fm, ok := registry.As[agent.FastMode](s.spec.Agent)
	if !ok {
		return errors.New("the agent does not support fast mode")
	}
	cmd := fm.FastModeCommand(enabled)
	if cmd == "" {
		return errors.New("the agent does not support fast mode")
	}
	if err := s.Send(cmd, []byte{'\r'}); err != nil {
		return err
	}
	if m, ok := registry.As[agent.Models](s.spec.Agent); ok {
		if err := s.confirm(m); err != nil {
			return err
		}
	}
	s.ReportFastMode(enabled)
	s.Report(&protocol.Usage{FastMode: new(enabled)})
	return nil
}

// Configure sets what of mode, model and effort is given.
func (s *Session) Configure(mode, model, effort string) error {
	c := s.controls()
	if mode != "" {
		if !slices.Contains(c.GetModes(), mode) {
			return fmt.Errorf("the agent takes no mode %q", mode)
		}
		if err := s.setMode(mode); err != nil {
			return err
		}
	}
	m, _ := registry.As[agent.Models](s.spec.Agent)
	set := func(value string, allowed func(string) bool, command func(agent.Models, string) string) error {
		if value == "" {
			return nil
		}
		if m == nil || !allowed(value) {
			return fmt.Errorf("the agent takes no %q", value)
		}
		if err := s.Send(command(m, value), []byte{'\r'}); err != nil {
			return err
		}
		return s.confirm(m)
	}
	if model != "" {
		offered := c.GetModels()
		if err := set(model, func(v string) bool {
			return slices.Contains(offered, v) || s.hasDynamicModelVariant(v)
		}, agent.Models.ModelCommand); err != nil {
			return err
		}
	}
	if effort != "" {
		offered := c.GetEfforts()
		return set(effort, func(v string) bool {
			return slices.Contains(offered, v)
		}, agent.Models.EffortCommand)
	}
	return nil
}

// setMode presses the agent's mode key, back at its prompt, until its
// screen names mode, once round its modes at most.
func (s *Session) setMode(mode string) error {
	m, _ := registry.As[agent.Modes](s.spec.Agent)
	s.recall()
	for range len(m.Modes()) + 2 {
		screen, seen, ok := s.recallScreen()
		if !ok {
			return errors.New("session: exited")
		}
		switch m.ScreenMode(screen) {
		case mode:
			return nil
		case "":
			return errors.New("the agent shows no mode now")
		}
		if _, err := s.Write(m.ModeKey()); err != nil {
			return err
		}
		if !s.awaitFoot(screen, seen) {
			return errors.New("session: exited")
		}
	}
	return fmt.Errorf("the agent offers no %q mode now", mode)
}

// confirmWait is how long the agent is given to ask before it switches.
const confirmWait = 1500 * time.Millisecond

// confirm says yes to what the agent asks before it switches, if it asks
// within a while of the command.
func (s *Session) confirm(m agent.Models) error {
	for deadline := time.Now().Add(confirmWait); time.Now().Before(deadline); time.Sleep(4 * recallPoll) {
		screen, _, ok := s.recallScreen()
		if !ok {
			return errors.New("session: exited")
		}
		if keys := m.ConfirmKeys(screen); keys != nil {
			_, err := s.Write(keys)
			return err
		}
	}
	return nil
}
