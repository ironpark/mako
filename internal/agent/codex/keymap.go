package codex

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/sys/homefs"
)

var (
	_ agent.KeymapModes        = (*Agent)(nil)
	_ agent.KeymapRecaller     = (*Agent)(nil)
	_ agent.KeymapInterrupter  = (*Agent)(nil)
	_ agent.KeymapSideQuestion = (*Agent)(nil)
	_ agent.QueueSteer         = (*Agent)(nil)
	_ agent.TUIActions         = (*Agent)(nil)
)

const (
	codexActCycleMode        = "cycle_mode"
	codexActQueue            = "queue"
	codexActSteer            = "steer"
	codexActInterrupt        = "interrupt"
	codexActSubagentPrev     = "subagent_prev"
	codexActSubagentNext     = "subagent_next"
	codexActToggleTranscript = "toggle_transcript"
	codexActTranscriptExit   = "transcript_exit"
	codexActRewind           = "rewind"
	codexActBackgroundTasks  = "background_tasks"
)

type codexKeymap struct {
	// bindings maps canonical action IDs to ordered candidate token sequences.
	// An empty slice (present with len == 0) indicates an explicitly unbound action.
	bindings map[string][][]string
}

func defaultCodexKeymap() *codexKeymap {
	km := &codexKeymap{
		bindings: make(map[string][][]string, 12),
	}
	setDef := func(act, chord string) {
		if tokens, ok := agent.NormalizeChordTokens(chord); ok {
			km.bindings[act] = [][]string{tokens}
		}
	}
	setDef(codexActCycleMode, "Shift+Tab")
	setDef(codexActQueue, "Tab")
	setDef(codexActSteer, "Enter")
	setDef(codexActInterrupt, "Escape")
	setDef(codexActSubagentPrev, "Alt+Left")
	setDef(codexActSubagentNext, "Alt+Right")
	setDef(codexActToggleTranscript, "Ctrl+T")
	setDef(codexActTranscriptExit, "q")
	setDef(codexActRewind, "Escape Escape")
	return km
}

func canonicalCodexAction(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "-", "_")
	s = strings.ReplaceAll(s, ".", ":")
	if idx := strings.LastIndexByte(s, ':'); idx >= 0 {
		s = s[idx+1:]
	}
	switch s {
	case "cycle_mode", "cyclemode", "mode_cycle", "toggle_plan", "plan_mode", "toggle_mode":
		return codexActCycleMode, true
	case "queue", "queue_submit", "queuesubmit", "queue_message", "submit_queue", "follow_up", "followup":
		return codexActQueue, true
	case "steer", "steer_submit", "steersubmit", "send_now", "sendnow", "submit_steer", "submit", "send":
		return codexActSteer, true
	case "interrupt", "cancel", "dismiss", "close", "back":
		return codexActInterrupt, true
	case "subagent_prev", "prev_subagent", "previous_subagent", "subagent_back", "parent_thread", "prev_agent":
		return codexActSubagentPrev, true
	case "subagent_next", "next_subagent", "next_agent":
		return codexActSubagentNext, true
	case "toggle_transcript", "toggletranscript", "transcript", "view_transcript":
		return codexActToggleTranscript, true
	case "transcript_exit", "transcript_quit", "quit_transcript", "exit_transcript":
		return codexActTranscriptExit, true
	case "rewind", "edit_previous", "edit_prev", "undo_turn":
		return codexActRewind, true
	case "background_tasks", "command_center", "agents", "background":
		return codexActBackgroundTasks, true
	default:
		return "", false
	}
}

func isCodexUnbindKeyword(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "none", "null", "unbind", "unbound", "disabled", "off":
		return true
	default:
		return false
	}
}

func loadCodexKeymap(env map[string]string, project string) *codexKeymap {
	km := defaultCodexKeymap()
	if userPath, err := configFile(env); err == nil && userPath != "" {
		km.applyTOMLFile(userPath)
	}
	if proj := strings.TrimSpace(project); proj != "" {
		projPath := filepath.Join(proj, ".codex", "config.toml")
		km.applyTOMLFile(projPath)
	}
	return km
}

func (km *codexKeymap) applyTOMLFile(path string) {
	data, err := homefs.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return
		}
		return
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if len(bytes.TrimSpace(data)) == 0 {
		return
	}
	var root map[string]any
	if _, err := toml.Decode(string(data), &root); err != nil {
		return
	}
	tuiMap, ok := root["tui"].(map[string]any)
	if !ok {
		return
	}
	rawKeymap, ok := tuiMap["keymap"].(map[string]any)
	if !ok {
		return
	}

	// Apply flat [tui.keymap] entries first, then sub-tables in increasing
	// specificity order: global -> transcript -> chat -> composer.
	km.applySection(rawKeymap)
	for _, sub := range []string{"global", "transcript", "chat", "composer"} {
		if subMap, ok := rawKeymap[sub].(map[string]any); ok {
			km.applySection(subMap)
		}
	}
}

func (km *codexKeymap) applySection(sec map[string]any) {
	// Two passes so deterministic unbinds/action assignments do not depend on Go map iteration order:
	// Pass 1: action = chord / [chords...] / "none" / []
	// Pass 2: "chord" = "action" / "none"
	for k, v := range sec {
		if _, isSubTable := v.(map[string]any); isSubTable {
			continue
		}
		if act, ok := canonicalCodexAction(k); ok {
			km.applyActionValue(act, v)
		}
	}
	for k, v := range sec {
		if _, isSubTable := v.(map[string]any); isSubTable {
			continue
		}
		if _, isAct := canonicalCodexAction(k); isAct {
			continue
		}
		canonChord := agent.CanonicalChord(k)
		tokens, ok := agent.NormalizeChordTokens(k)
		if !ok || canonChord == "" {
			continue
		}
		km.removeChordFromAll(canonChord)
		switch val := v.(type) {
		case string:
			if isCodexUnbindKeyword(val) {
				continue
			}
			if act, ok := canonicalCodexAction(val); ok {
				km.bindings[act] = append([][]string{tokens}, km.bindings[act]...)
			}
		case bool:
			// "shift+tab" = false leaves the chord unbound.
			_ = val
		}
	}
}

func (km *codexKeymap) applyActionValue(act string, v any) {
	switch val := v.(type) {
	case string:
		if isCodexUnbindKeyword(val) {
			km.bindings[act] = nil
			return
		}
		if tokens, ok := agent.NormalizeChordTokens(val); ok {
			km.removeChordFromOthers(act, agent.CanonicalChord(val))
			km.bindings[act] = [][]string{tokens}
		}
	case bool:
		if !val {
			km.bindings[act] = nil
		}
	case []any:
		if len(val) == 0 {
			km.bindings[act] = nil
			return
		}
		var list [][]string
		for _, elem := range val {
			s, ok := elem.(string)
			if !ok || isCodexUnbindKeyword(s) {
				continue
			}
			if tokens, ok := agent.NormalizeChordTokens(s); ok {
				km.removeChordFromOthers(act, agent.CanonicalChord(s))
				list = append(list, tokens)
			}
		}
		km.bindings[act] = list
	case []string:
		if len(val) == 0 {
			km.bindings[act] = nil
			return
		}
		var list [][]string
		for _, s := range val {
			if isCodexUnbindKeyword(s) {
				continue
			}
			if tokens, ok := agent.NormalizeChordTokens(s); ok {
				km.removeChordFromOthers(act, agent.CanonicalChord(s))
				list = append(list, tokens)
			}
		}
		km.bindings[act] = list
	}
}

func (km *codexKeymap) removeChordFromAll(canonChord string) {
	for act, list := range km.bindings {
		km.bindings[act] = slices.DeleteFunc(list, func(toks []string) bool {
			return agent.CanonicalChord(strings.Join(toks, " ")) == canonChord
		})
	}
}

func (km *codexKeymap) removeChordFromOthers(keepAct, canonChord string) {
	for act, list := range km.bindings {
		if act == keepAct {
			continue
		}
		km.bindings[act] = slices.DeleteFunc(list, func(toks []string) bool {
			return agent.CanonicalChord(strings.Join(toks, " ")) == canonChord
		})
	}
}

func (km *codexKeymap) encodeAction(kc agent.KeymapContext, act string) ([]byte, []string, error) {
	cands := km.bindings[act]
	if len(cands) == 0 {
		return nil, nil, errors.New("shortcut is unbound in Codex config.toml")
	}
	var lastErr error
	for _, tokens := range cands {
		b, err := kc.EncodeKeys(tokens)
		if err != nil || len(b) == 0 {
			if err != nil {
				lastErr = err
			}
			continue
		}
		return b, slices.Clone(tokens), nil
	}
	if lastErr != nil {
		return nil, nil, lastErr
	}
	return nil, nil, errors.New("shortcut has no encoding in current terminal mode")
}

// InterruptFor resolves Codex TUI's active turn interrupt shortcut (default Escape).
func (*Agent) InterruptFor(kc agent.KeymapContext) []byte {
	km := loadCodexKeymap(kc.Env, kc.Project)
	if b, _, err := km.encodeAction(kc, codexActInterrupt); err == nil {
		return b
	}
	return nil
}

// SubmitKeys resolves Codex TUI's mid-turn Queue (default Tab) and Steer
// (default Enter) key sequences, honoring user and project .codex/config.toml
// overrides.
func (*Agent) SubmitKeys(mode agent.SubmitMode, kc agent.KeymapContext) ([]byte, error) {
	switch mode {
	case agent.SubmitDefault:
		return kc.EncodeKeys([]string{"Enter"})
	case agent.SubmitQueue:
		km := loadCodexKeymap(kc.Env, kc.Project)
		b, _, err := km.encodeAction(kc, codexActQueue)
		if err != nil {
			return nil, fmt.Errorf("codex queue submit: %w", err)
		}
		return b, nil
	case agent.SubmitSteer:
		km := loadCodexKeymap(kc.Env, kc.Project)
		b, _, err := km.encodeAction(kc, codexActSteer)
		if err != nil {
			return nil, fmt.Errorf("codex steer submit: %w", err)
		}
		return b, nil
	default:
		return nil, fmt.Errorf("unsupported submit mode %d", mode)
	}
}

// TUIActions returns Codex TUI's resolved actions for the active session
// keybindings: rewind (Esc Esc), transcript toggle (Ctrl+T), and background
// tasks / agent command center (bound key or /agents).
func (*Agent) TUIActions(kc agent.KeymapContext) []agent.TUIAction {
	km := loadCodexKeymap(kc.Env, kc.Project)
	var actions []agent.TUIAction

	if _, tokens, err := km.encodeAction(kc, codexActRewind); err == nil && len(tokens) > 0 {
		actions = append(actions, agent.TUIAction{
			ID:   agent.TUIActionRewind,
			Keys: tokens,
		})
	}

	if _, tokens, err := km.encodeAction(kc, codexActToggleTranscript); err == nil && len(tokens) > 0 {
		actions = append(actions, agent.TUIAction{
			ID:   agent.TUIActionToggleTranscript,
			Keys: tokens,
		})
	}

	if _, tokens, err := km.encodeAction(kc, codexActBackgroundTasks); err == nil && len(tokens) > 0 {
		actions = append(actions, agent.TUIAction{
			ID:      agent.TUIActionBackgroundTasks,
			Keys:    tokens,
			Command: "/agents",
		})
	} else {
		actions = append(actions, agent.TUIAction{
			ID:      agent.TUIActionBackgroundTasks,
			Command: "/agents",
		})
	}

	return actions
}
