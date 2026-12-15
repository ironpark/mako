package agy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/ironpark/mako/internal/agent"
)

var (
	_ agent.KeymapModes            = (*Agent)(nil)
	_ agent.KeymapStepModes        = (*Agent)(nil)
	_ agent.KeymapRecaller         = (*Agent)(nil)
	_ agent.KeymapStepRecaller     = (*Agent)(nil)
	_ agent.OverlayDetector        = (*Agent)(nil)
	_ agent.KeymapInterrupter      = (*Agent)(nil)
	_ agent.KeymapStepInterrupter  = (*Agent)(nil)
	_ agent.KeymapSideQuestion     = (*Agent)(nil)
	_ agent.KeymapStepSideQuestion = (*Agent)(nil)
	_ agent.TUIActions             = (*Agent)(nil)
)

const (
	agyActCycleMode        = "cycle_mode"
	agyActCancel           = "cancel"
	agyActExpandToolOutput = "expand_tool_output"
	agyActArtifactReview   = "artifact_review"
)

type agyKeymap struct {
	contexts map[string]map[string][][]string
	unbound  map[string]map[string]bool
	custom   map[string]map[string]bool
}

var (
	agyKeymapCache        agent.KeymapFileCache[*agyKeymap]
	defaultAgyKeymapValue = sync.OnceValue(newDefaultAgyKeymap)
)

func newDefaultAgyKeymap() *agyKeymap {
	km := &agyKeymap{
		contexts: make(map[string]map[string][][]string, 4),
		unbound:  make(map[string]map[string]bool),
		custom:   make(map[string]map[string]bool),
	}
	setDef := func(ctx, act, chord string) {
		if tokens, ok := agent.NormalizeChordTokens(chord); ok {
			if km.contexts[ctx] == nil {
				km.contexts[ctx] = make(map[string][][]string, 4)
			}
			km.contexts[ctx][act] = [][]string{tokens}
		}
	}
	setDef("cli", agyActCycleMode, "Shift+Tab")
	setDef("cli", agyActCancel, "Escape")
	setDef("cli", agyActExpandToolOutput, "Ctrl+O")
	setDef("view", agyActArtifactReview, "Ctrl+R")
	return km
}

func agyDefaultContextForAction(act string) string {
	switch act {
	case agyActArtifactReview:
		return "view"
	default:
		return "cli"
	}
}

// canonicalAgyAction returns the context and canonical action ID for a raw key
// in ~/.gemini/antigravity-cli/keybindings.json (e.g. "cli.cycle_mode",
// "cli.escape", "view.review_artifact", "expand_tool_output"), scoping non-CLI
// namespaces ("confirm.no", "swarm.cancel", etc.) into their own contexts so
// they never overwrite turn cancellation.
func canonicalAgyAction(raw string) (ctx, act string, ok bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "-", "_")
	s = strings.ReplaceAll(s, ".", ":")
	if prefix, after, hasPrefix := strings.Cut(s, ":"); hasPrefix {
		ctx = prefix
		s = after
		if idx := strings.LastIndexByte(s, ':'); idx >= 0 {
			s = s[idx+1:]
		}
	}

	switch s {
	case "cyclemode", "cycle_mode", "modecycle", "mode_cycle", "togglemode", "toggle_mode":
		if ctx == "" || ctx == "cli" || ctx == "chat" || ctx == "global" {
			return "cli", agyActCycleMode, true
		}
		return "", "", false
	case "cancel", "interrupt", "escape":
		if ctx == "" || ctx == "cli" || ctx == "chat" || ctx == "global" || ctx == "input" {
			return "cli", agyActCancel, true
		}
		return ctx, "ctx_cancel", true
	case "dismiss", "close", "no":
		if ctx == "" || ctx == "cli" {
			if s != "no" {
				return "cli", agyActCancel, true
			}
			return "", "", false
		}
		return ctx, "ctx_dismiss", true
	case "expandtooloutput", "expand_tool_output", "toggletooloutput", "toggle_tool_output", "toggletranscript", "toggle_transcript":
		if ctx == "" {
			ctx = "cli"
		}
		return ctx, agyActExpandToolOutput, true
	case "artifactreview", "artifact_review", "reviewartifact", "review_artifact", "openartifact", "open_artifact", "artifact":
		if ctx == "" {
			ctx = "view"
		}
		return ctx, agyActArtifactReview, true
	default:
		if ctx != "" && s != "" {
			return ctx, "other:" + s, true
		}
		return "", "", false
	}
}

func keybindingsPath(env map[string]string) string {
	home := agent.KeymapHome(env)
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity-cli", "keybindings.json")
}

func loadAgyKeymap(kc agent.KeymapContext) *agyKeymap {
	if kc.Remote {
		return defaultAgyKeymapValue()
	}
	path := keybindingsPath(kc.Env)
	if path == "" {
		return defaultAgyKeymapValue()
	}
	if km, ok := agyKeymapCache.Load(path, parseAgyKeymapBytes); ok && km != nil {
		return km
	}
	return defaultAgyKeymapValue()
}

func parseAgyKeymapBytes(data []byte) (*agyKeymap, bool) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if len(bytes.TrimSpace(data)) == 0 {
		return defaultAgyKeymapValue(), true
	}
	km := newDefaultAgyKeymap()
	km.applyJSON(data)
	return km, true
}

func (km *agyKeymap) ensureContext(ctx string) {
	if km.contexts[ctx] == nil {
		km.contexts[ctx] = make(map[string][][]string, 4)
	}
	if km.unbound[ctx] == nil {
		km.unbound[ctx] = make(map[string]bool, 4)
	}
	if km.custom[ctx] == nil {
		km.custom[ctx] = make(map[string]bool, 4)
	}
}

func (km *agyKeymap) setActionUnbound(ctx, act string) {
	km.ensureContext(ctx)
	km.contexts[ctx][act] = nil
	km.unbound[ctx][act] = true
	delete(km.custom[ctx], act)
}

func (km *agyKeymap) setActionBindings(ctx, act string, list [][]string) {
	km.ensureContext(ctx)
	km.contexts[ctx][act] = list
	km.custom[ctx][act] = true
	delete(km.unbound[ctx], act)
}

func (km *agyKeymap) applyJSON(data []byte) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return
	}
	// Sort keys deterministically so multi-action conflict resolution never
	// depends on Go's randomized map iteration order.
	for _, k := range slices.Sorted(maps.Keys(raw)) {
		val := raw[k]
		ctx, act, ok := canonicalAgyAction(k)
		if !ok {
			continue
		}
		if ctx == "" {
			ctx = agyDefaultContextForAction(act)
		}
		trimmed := bytes.TrimSpace(val)
		if bytes.Equal(trimmed, []byte("null")) {
			km.setActionUnbound(ctx, act)
			continue
		}
		var arr []string
		if err := json.Unmarshal(trimmed, &arr); err == nil {
			if len(arr) == 0 {
				// Empty array [] explicitly unbinds the action.
				km.setActionUnbound(ctx, act)
				continue
			}
			var list [][]string
			sawExplicitEmpty := false
			for _, chord := range arr {
				if strings.TrimSpace(chord) == "" {
					sawExplicitEmpty = true
					continue
				}
				if tokens, ok := agent.NormalizeChordTokens(chord); ok {
					list = append(list, tokens)
				}
			}
			if len(list) == 0 {
				if sawExplicitEmpty {
					km.setActionUnbound(ctx, act)
				}
				// Non-empty array of invalid keys (e.g. ["bad_key"]): preserve default.
				continue
			}
			for _, toks := range list {
				km.removeChordFromOthersInContext(ctx, act, agent.CanonicalChord(strings.Join(toks, " ")))
			}
			km.setActionBindings(ctx, act, list)
			continue
		}
		var single string
		if err := json.Unmarshal(trimmed, &single); err == nil {
			if strings.TrimSpace(single) == "" {
				km.setActionUnbound(ctx, act)
				continue
			}
			if tokens, ok := agent.NormalizeChordTokens(single); ok {
				km.removeChordFromOthersInContext(ctx, act, agent.CanonicalChord(single))
				km.setActionBindings(ctx, act, [][]string{tokens})
			}
		}
	}
}

func (km *agyKeymap) removeChordFromOthersInContext(ctx, keepAct, canonChord string) {
	acts := km.contexts[ctx]
	for act, list := range acts {
		if act == keepAct {
			continue
		}
		had := len(list)
		updated := slices.DeleteFunc(list, func(toks []string) bool {
			return agent.CanonicalChord(strings.Join(toks, " ")) == canonChord
		})
		acts[act] = updated
		if had > 0 && len(updated) == 0 {
			km.ensureContext(ctx)
			km.unbound[ctx][act] = true
		}
	}
}

func agyQueryContexts(act string) []string {
	switch act {
	case agyActArtifactReview:
		return []string{"view", "cli"}
	default:
		return []string{"cli", "view"}
	}
}

func (km *agyKeymap) candidatesForAction(act string) [][]string {
	var customCands, defaultCands [][]string
	explicitlyUnbound := false
	for _, ctx := range agyQueryContexts(act) {
		if km.unbound[ctx][act] {
			explicitlyUnbound = true
		}
		list := km.contexts[ctx][act]
		if len(list) == 0 {
			continue
		}
		if km.custom[ctx][act] {
			for _, toks := range list {
				customCands = append(customCands, slices.Clone(toks))
			}
		} else {
			for _, toks := range list {
				defaultCands = append(defaultCands, slices.Clone(toks))
			}
		}
	}
	if len(customCands) > 0 {
		return customCands
	}
	if explicitlyUnbound {
		return nil
	}
	return defaultCands
}

func (km *agyKeymap) encodeActionSteps(kc agent.KeymapContext, act string) ([][]byte, []string, error) {
	cands := km.candidatesForAction(act)
	if len(cands) == 0 {
		return nil, nil, errors.New("shortcut is unbound in antigravity-cli keybindings.json")
	}
	plainEnter, _ := kc.EncodeKeys([]string{"Enter"})
	var lastErr error
	for _, tokens := range cands {
		steps, err := kc.EncodeSteps(tokens)
		if err != nil || len(steps) == 0 {
			if err != nil {
				lastErr = err
			}
			continue
		}
		if len(tokens) == 1 && !strings.EqualFold(tokens[0], "Enter") && bytes.Equal(steps[0], plainEnter) {
			lastErr = fmt.Errorf("key %q has no distinct encoding in legacy terminal mode", tokens[0])
			continue
		}
		return steps, slices.Clone(tokens), nil
	}
	if lastErr != nil {
		return nil, nil, lastErr
	}
	return nil, nil, errors.New("shortcut has no encoding in current terminal mode")
}

// ModeStepsFor resolves agy's mode-cycling shortcut (cli.cycle_mode, default
// Shift+Tab) as per-step chord slices, returning nil when explicitly unbound.
func (*Agent) ModeStepsFor(kc agent.KeymapContext) [][]byte {
	km := loadAgyKeymap(kc)
	steps, _, err := km.encodeActionSteps(kc, agyActCycleMode)
	if err != nil {
		return nil
	}
	return steps
}

// ModeKeyFor resolves agy's mode-cycling shortcut (default Shift+Tab), returning
// nil when explicitly unbound to [] in ~/.gemini/antigravity-cli/keybindings.json.
func (a *Agent) ModeKeyFor(kc agent.KeymapContext) []byte {
	return agent.JoinChordSteps(a.ModeStepsFor(kc))
}

// ModeFallbackCommand falls back to agy's /plan slash command when mode cycling
// is unbound and the requested target mode is "plan".
func (*Agent) ModeFallbackCommand(targetMode string, _ agent.KeymapContext) string {
	if targetMode == "plan" {
		return "/plan"
	}
	return ""
}

// InterruptStepsFor resolves agy's active turn cancel/interrupt key steps
// (cli.escape, default Escape).
func (*Agent) InterruptStepsFor(kc agent.KeymapContext) [][]byte {
	km := loadAgyKeymap(kc)
	if steps, _, err := km.encodeActionSteps(kc, agyActCancel); err == nil {
		return steps
	}
	return nil
}

// InterruptFor resolves agy's active turn cancel/interrupt key (default Escape).
func (a *Agent) InterruptFor(kc agent.KeymapContext) []byte {
	return agent.JoinChordSteps(a.InterruptStepsFor(kc))
}

// TUIActions returns agy's resolved TUI actions for the active session
// keybindings: expand tool output / transcript (Ctrl+O) and artifact review
// (view.review_artifact, default Ctrl+R or /artifact fallback).
func (*Agent) TUIActions(kc agent.KeymapContext) []agent.TUIAction {
	km := loadAgyKeymap(kc)
	var actions []agent.TUIAction

	if _, tokens, err := km.encodeActionSteps(kc, agyActExpandToolOutput); err == nil && len(tokens) > 0 {
		actions = append(actions, agent.TUIAction{
			ID:   agent.TUIActionToggleTranscript,
			Keys: tokens,
		})
	}

	if _, tokens, err := km.encodeActionSteps(kc, agyActArtifactReview); err == nil && len(tokens) > 0 {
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
