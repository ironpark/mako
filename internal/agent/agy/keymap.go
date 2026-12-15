package agy

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/sys/homefs"
)

var (
	_ agent.KeymapModes        = (*Agent)(nil)
	_ agent.KeymapRecaller     = (*Agent)(nil)
	_ agent.KeymapInterrupter  = (*Agent)(nil)
	_ agent.KeymapSideQuestion = (*Agent)(nil)
	_ agent.TUIActions         = (*Agent)(nil)
)

const (
	agyActCycleMode        = "cycle_mode"
	agyActCancel           = "cancel"
	agyActExpandToolOutput = "expand_tool_output"
	agyActArtifactReview   = "artifact_review"
	agyActApproveSubagent  = "approve_subagent"
)

type agyKeymap struct {
	bindings map[string][][]string
}

func defaultAgyKeymap() *agyKeymap {
	km := &agyKeymap{
		bindings: make(map[string][][]string, 6),
	}
	setDef := func(act, chord string) {
		if tokens, ok := agent.NormalizeChordTokens(chord); ok {
			km.bindings[act] = [][]string{tokens}
		}
	}
	setDef(agyActCycleMode, "Shift+Tab")
	setDef(agyActCancel, "Escape")
	setDef(agyActExpandToolOutput, "Ctrl+O")
	setDef(agyActArtifactReview, "Ctrl+R")
	setDef(agyActApproveSubagent, "Ctrl+K")
	return km
}

func canonicalAgyAction(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "-", "_")
	s = strings.ReplaceAll(s, ".", ":")
	if idx := strings.LastIndexByte(s, ':'); idx >= 0 {
		s = s[idx+1:]
	}
	switch s {
	case "cyclemode", "cycle_mode", "modecycle", "mode_cycle", "togglemode", "toggle_mode":
		return agyActCycleMode, true
	case "cancel", "dismiss", "interrupt", "close", "escape":
		return agyActCancel, true
	case "expandtooloutput", "expand_tool_output", "toggletooloutput", "toggle_tool_output", "toggletranscript", "toggle_transcript":
		return agyActExpandToolOutput, true
	case "artifactreview", "artifact_review", "reviewartifact", "review_artifact", "openartifact", "open_artifact", "artifact":
		return agyActArtifactReview, true
	case "approvesubagent", "approve_subagent", "subagentapprove", "subagent_approve":
		return agyActApproveSubagent, true
	default:
		return "", false
	}
}

func keybindingsPath(env map[string]string) (string, error) {
	home, err := agent.LaunchHome(env)
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gemini", "antigravity-cli", "keybindings.json"), nil
}

func loadAgyKeymap(env map[string]string) *agyKeymap {
	km := defaultAgyKeymap()
	path, err := keybindingsPath(env)
	if err != nil || path == "" {
		return km
	}
	data, err := homefs.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return km
		}
		return km
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if len(bytes.TrimSpace(data)) == 0 {
		return km
	}
	km.applyJSON(data)
	return km
}

func (km *agyKeymap) applyJSON(data []byte) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return
	}
	for k, val := range raw {
		act, ok := canonicalAgyAction(k)
		if !ok {
			continue
		}
		trimmed := bytes.TrimSpace(val)
		if bytes.Equal(trimmed, []byte("null")) {
			km.bindings[act] = nil
			continue
		}
		var arr []string
		if err := json.Unmarshal(trimmed, &arr); err == nil {
			if len(arr) == 0 {
				// Empty array [] explicitly unbinds the action.
				km.bindings[act] = nil
				continue
			}
			var list [][]string
			for _, chord := range arr {
				if tokens, ok := agent.NormalizeChordTokens(chord); ok {
					km.removeChordFromOthers(act, agent.CanonicalChord(chord))
					list = append(list, tokens)
				}
			}
			km.bindings[act] = list
			continue
		}
		var single string
		if err := json.Unmarshal(trimmed, &single); err == nil {
			if strings.TrimSpace(single) == "" {
				km.bindings[act] = nil
				continue
			}
			if tokens, ok := agent.NormalizeChordTokens(single); ok {
				km.removeChordFromOthers(act, agent.CanonicalChord(single))
				km.bindings[act] = [][]string{tokens}
			}
		}
	}
}

func (km *agyKeymap) removeChordFromOthers(keepAct, canonChord string) {
	for act, list := range km.bindings {
		if act == keepAct {
			continue
		}
		km.bindings[act] = slices.DeleteFunc(list, func(toks []string) bool {
			return agent.CanonicalChord(strings.Join(toks, " ")) == canonChord
		})
	}
}

func (km *agyKeymap) encodeAction(kc agent.KeymapContext, act string) ([]byte, []string, error) {
	cands := km.bindings[act]
	if len(cands) == 0 {
		return nil, nil, errors.New("shortcut is unbound in antigravity-cli keybindings.json")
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

// ModeKeyFor resolves agy's mode-cycling shortcut (default Shift+Tab), returning
// nil when explicitly unbound to [] in ~/.gemini/antigravity-cli/keybindings.json.
func (*Agent) ModeKeyFor(kc agent.KeymapContext) []byte {
	km := loadAgyKeymap(kc.Env)
	b, _, err := km.encodeAction(kc, agyActCycleMode)
	if err != nil {
		return nil
	}
	return b
}

// ModeFallbackCommand falls back to agy's /plan slash command when mode cycling
// is unbound and the requested target mode is "plan".
func (*Agent) ModeFallbackCommand(targetMode string, _ agent.KeymapContext) string {
	if targetMode == "plan" {
		return "/plan"
	}
	return ""
}

// InterruptFor resolves agy's active turn cancel/interrupt key (default Escape).
func (*Agent) InterruptFor(kc agent.KeymapContext) []byte {
	km := loadAgyKeymap(kc.Env)
	if b, _, err := km.encodeAction(kc, agyActCancel); err == nil {
		return b
	}
	return nil
}

// ApproveSubagentKeysFor resolves agy's approve-subagent shortcut (default Ctrl+K).
func (*Agent) ApproveSubagentKeysFor(kc agent.KeymapContext) []byte {
	km := loadAgyKeymap(kc.Env)
	if b, _, err := km.encodeAction(kc, agyActApproveSubagent); err == nil {
		return b
	}
	return nil
}

// TUIActions returns agy's resolved TUI actions for the active session
// keybindings: expand tool output / transcript (Ctrl+O) and artifact review
// (Ctrl+R or /artifact fallback).
func (*Agent) TUIActions(kc agent.KeymapContext) []agent.TUIAction {
	km := loadAgyKeymap(kc.Env)
	var actions []agent.TUIAction

	if _, tokens, err := km.encodeAction(kc, agyActExpandToolOutput); err == nil && len(tokens) > 0 {
		actions = append(actions, agent.TUIAction{
			ID:   agent.TUIActionToggleTranscript,
			Keys: tokens,
		})
	}

	if _, tokens, err := km.encodeAction(kc, agyActArtifactReview); err == nil && len(tokens) > 0 {
		actions = append(actions, agent.TUIAction{
			ID:      agent.TUIActionArtifactReview,
			Keys:    tokens,
			Command: "/artifact",
		})
	} else {
		actions = append(actions, agent.TUIAction{
			ID:      agent.TUIActionArtifactReview,
			Command: "/artifact",
		})
	}

	return actions
}
