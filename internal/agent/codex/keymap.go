package codex

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"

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
	_ agent.QueueSteer             = (*Agent)(nil)
	_ agent.QueueSteerSteps        = (*Agent)(nil)
	_ agent.TUIActions             = (*Agent)(nil)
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
	// contexts maps normalized Codex keymap contexts ("global", "chat",
	// "composer", "pager", "agents", "approval", "list", etc.) to action ->
	// ordered candidate token sequences.
	contexts map[string]map[string][][]string
	// unbound tracks actions explicitly unbound (via "none", false, or []) in a
	// given context so overrides in one file/section suppress defaults cleanly.
	unbound map[string]map[string]bool
	// custom tracks actions explicitly customized by user/project config in a
	// context so user bindings precede untouched built-in defaults.
	custom map[string]map[string]bool
}

var (
	codexTOMLCache          agent.KeymapFileCache[map[string]any]
	defaultCodexKeymapValue = sync.OnceValue(newDefaultCodexKeymap)
)

func newDefaultCodexKeymap() *codexKeymap {
	km := &codexKeymap{
		contexts: make(map[string]map[string][][]string, 6),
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
	// Defaults aligned with Codex TUI's tui.keymap.{global,chat,composer,pager} tables.
	setDef("chat", codexActCycleMode, "Shift+Tab")
	setDef("chat", codexActInterrupt, "Escape")
	setDef("chat", codexActRewind, "Escape Escape")
	setDef("composer", codexActQueue, "Tab")
	setDef("composer", codexActSteer, "Enter")
	setDef("global", codexActSubagentPrev, "Alt+Left")
	setDef("global", codexActSubagentNext, "Alt+Right")
	setDef("global", codexActToggleTranscript, "Ctrl+T")
	setDef("pager", codexActTranscriptExit, "q")
	return km
}

func (km *codexKeymap) clone() *codexKeymap {
	out := &codexKeymap{
		contexts: make(map[string]map[string][][]string, len(km.contexts)),
		unbound:  make(map[string]map[string]bool, len(km.unbound)),
		custom:   make(map[string]map[string]bool, len(km.custom)),
	}
	for ctx, acts := range km.contexts {
		m := make(map[string][][]string, len(acts))
		for act, list := range acts {
			cloned := make([][]string, len(list))
			for i, toks := range list {
				cloned[i] = slices.Clone(toks)
			}
			m[act] = cloned
		}
		out.contexts[ctx] = m
	}
	for ctx, u := range km.unbound {
		out.unbound[ctx] = maps.Clone(u)
	}
	for ctx, c := range km.custom {
		out.custom[ctx] = maps.Clone(c)
	}
	return out
}

func normalizeCodexContext(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "-", "_")
	switch s {
	case "transcript":
		return "pager"
	default:
		return s
	}
}

func codexDefaultContextForAction(act string) string {
	switch act {
	case codexActCycleMode, codexActInterrupt, codexActRewind:
		return "chat"
	case codexActQueue, codexActSteer:
		return "composer"
	case codexActTranscriptExit:
		return "pager"
	default:
		return "global"
	}
}

// canonicalCodexAction maps real Codex 0.172+/0.174+ action names (such as
// chat.interrupt_turn, chat.next_permission_mode, global.open_transcript,
// global.open_agents, pager.close_transcript, composer.queue, composer.submit)
// and legacy aliases to canonical internal IDs, strictly scoped by context so
// overlay/pager/approval/list actions ("close", "cancel", "dismiss", "back")
// never overwrite chat turn interruption.
func canonicalCodexAction(ctx, raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "-", "_")
	s = strings.ReplaceAll(s, ".", ":")
	if prefix, after, hasPrefix := strings.Cut(s, ":"); hasPrefix {
		if ctx == "" {
			ctx = normalizeCodexContext(prefix)
		}
		s = after
		if idx := strings.LastIndexByte(s, ':'); idx >= 0 {
			s = s[idx+1:]
		}
	}

	switch s {
	case "next_permission_mode", "previous_permission_mode", "cycle_mode", "cyclemode", "mode_cycle", "toggle_plan", "plan_mode", "toggle_mode":
		if ctx == "" || ctx == "chat" || ctx == "composer" || ctx == "global" {
			return codexActCycleMode, true
		}
		return "", false
	case "queue", "queue_submit", "queuesubmit", "queue_message", "submit_queue", "follow_up", "followup":
		if ctx == "" || ctx == "composer" || ctx == "chat" || ctx == "global" {
			return codexActQueue, true
		}
		return "", false
	case "submit", "steer", "steer_submit", "steersubmit", "send_now", "sendnow", "submit_steer", "send":
		if ctx == "" || ctx == "composer" || ctx == "chat" || ctx == "global" {
			return codexActSteer, true
		}
		return "", false
	case "interrupt_turn", "interrupt":
		if ctx == "" || ctx == "chat" || ctx == "global" {
			return codexActInterrupt, true
		}
		return "", false
	case "subagent_prev", "prev_subagent", "previous_subagent", "subagent_back", "parent_thread", "prev_agent", "focus_pane_left":
		return codexActSubagentPrev, true
	case "subagent_next", "next_subagent", "next_agent", "focus_pane_right":
		return codexActSubagentNext, true
	case "open_transcript", "toggle_transcript", "toggletranscript", "transcript", "view_transcript":
		return codexActToggleTranscript, true
	case "close_transcript", "transcript_exit", "transcript_quit", "quit_transcript", "exit_transcript":
		return codexActTranscriptExit, true
	case "close":
		// In pager/transcript context only, "close" closes the transcript pager
		// and must NEVER touch chat.interrupt_turn.
		if ctx == "pager" {
			return codexActTranscriptExit, true
		}
		return "", false
	case "prompt_stack_back", "edit_queued_message", "rewind", "edit_previous", "edit_prev", "undo_turn":
		if ctx == "" || ctx == "chat" || ctx == "composer" || ctx == "global" {
			return codexActRewind, true
		}
		return "", false
	case "open_agents", "background_tasks", "command_center", "agents", "background":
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

func codexKeymapUserPath(env map[string]string) string {
	if env == nil {
		return ""
	}
	if dir := agent.KeymapEnv(env, place.RootEnv); dir != "" {
		return filepath.Join(dir, "config.toml")
	}
	if home := agent.KeymapHome(env); home != "" {
		return filepath.Join(home, place.HomeDir, "config.toml")
	}
	return ""
}

func parseCodexKeymapTOML(data []byte) (map[string]any, bool) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, false
	}
	var root map[string]any
	if _, err := toml.Decode(string(data), &root); err != nil {
		return nil, false
	}
	tuiMap, ok := root["tui"].(map[string]any)
	if !ok {
		return nil, false
	}
	rawKeymap, ok := tuiMap["keymap"].(map[string]any)
	if !ok {
		return nil, false
	}
	return rawKeymap, true
}

func loadCodexKeymap(kc agent.KeymapContext) *codexKeymap {
	if kc.Remote {
		return defaultCodexKeymapValue()
	}
	userPath := codexKeymapUserPath(kc.Env)
	var projPath string
	if kc.Env != nil {
		if proj := strings.TrimSpace(kc.Project); proj != "" {
			projPath = filepath.Join(proj, ".codex", "config.toml")
		}
	}
	if userPath == "" && projPath == "" {
		return defaultCodexKeymapValue()
	}

	userRaw, hasUser := codexTOMLCache.Load(userPath, parseCodexKeymapTOML)
	projRaw, hasProj := codexTOMLCache.Load(projPath, parseCodexKeymapTOML)
	if !hasUser && !hasProj {
		return defaultCodexKeymapValue()
	}

	km := defaultCodexKeymapValue().clone()
	if hasUser {
		km.applyKeymapTable(userRaw)
	}
	if hasProj {
		km.applyKeymapTable(projRaw)
	}
	return km
}

func (km *codexKeymap) applyKeymapTable(rawKeymap map[string]any) {
	// Apply flat [tui.keymap] entries first (each routed to its canonical home
	// context), then apply sub-tables in deterministic order: canonical contexts
	// first, followed by any remaining custom sub-tables sorted by name.
	km.applySection("", rawKeymap)

	orderedSubs := []string{"global", "pager", "transcript", "agents", "approval", "list", "chat", "composer"}
	seen := make(map[string]bool, len(orderedSubs))
	for _, sub := range orderedSubs {
		seen[sub] = true
		if subMap, ok := rawKeymap[sub].(map[string]any); ok {
			km.applySection(normalizeCodexContext(sub), subMap)
		}
	}
	for _, sub := range slices.Sorted(maps.Keys(rawKeymap)) {
		if seen[sub] {
			continue
		}
		if subMap, ok := rawKeymap[sub].(map[string]any); ok {
			km.applySection(normalizeCodexContext(sub), subMap)
		}
	}
}

func (km *codexKeymap) applySection(secCtx string, sec map[string]any) {
	keys := slices.Sorted(maps.Keys(sec))

	// Pass 1 (sorted deterministically): action = chord / [chords...] / "none" / false / []
	for _, k := range keys {
		v := sec[k]
		if _, isSubTable := v.(map[string]any); isSubTable {
			continue
		}
		if act, ok := canonicalCodexAction(secCtx, k); ok {
			targetCtx := secCtx
			if targetCtx == "" {
				targetCtx = codexDefaultContextForAction(act)
			}
			km.applyActionValue(targetCtx, act, v)
		}
	}

	// Pass 2 (sorted deterministically): "chord" = "action" / "none" / false
	for _, k := range keys {
		v := sec[k]
		if _, isSubTable := v.(map[string]any); isSubTable {
			continue
		}
		if _, isAct := canonicalCodexAction(secCtx, k); isAct {
			continue
		}
		canonChord := agent.CanonicalChord(k)
		tokens, ok := agent.NormalizeChordTokens(k)
		if !ok || canonChord == "" {
			continue
		}
		switch val := v.(type) {
		case string:
			if isCodexUnbindKeyword(val) {
				targetCtx := secCtx
				if targetCtx == "" {
					km.removeChordAcrossContexts(canonChord)
				} else {
					km.removeChordInContext(targetCtx, canonChord)
				}
				continue
			}
			act, validAct := canonicalCodexAction(secCtx, val)
			if !validAct {
				// Unknown action string: do not unbind existing chords.
				continue
			}
			targetCtx := secCtx
			if targetCtx == "" {
				targetCtx = codexDefaultContextForAction(act)
			}
			km.removeChordInContext(targetCtx, canonChord)
			km.ensureContext(targetCtx)
			km.contexts[targetCtx][act] = append([][]string{tokens}, km.contexts[targetCtx][act]...)
			km.custom[targetCtx][act] = true
			delete(km.unbound[targetCtx], act)
		case bool:
			// Only explicit false unbinds; true is invalid and preserves defaults.
			if !val {
				if secCtx == "" {
					km.removeChordAcrossContexts(canonChord)
				} else {
					km.removeChordInContext(secCtx, canonChord)
				}
			}
		}
	}
}

func (km *codexKeymap) ensureContext(ctx string) {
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

func (km *codexKeymap) setActionUnbound(ctx, act string) {
	km.ensureContext(ctx)
	km.contexts[ctx][act] = nil
	km.unbound[ctx][act] = true
	delete(km.custom[ctx], act)
}

func (km *codexKeymap) setActionBindings(ctx, act string, list [][]string) {
	km.ensureContext(ctx)
	km.contexts[ctx][act] = list
	km.custom[ctx][act] = true
	delete(km.unbound[ctx], act)
}

func (km *codexKeymap) applyActionValue(ctx, act string, v any) {
	switch val := v.(type) {
	case string:
		if isCodexUnbindKeyword(val) {
			km.setActionUnbound(ctx, act)
			return
		}
		if tokens, ok := agent.NormalizeChordTokens(val); ok {
			km.removeChordFromOthersInContext(ctx, act, agent.CanonicalChord(val))
			km.setActionBindings(ctx, act, [][]string{tokens})
		}
	case bool:
		if !val {
			km.setActionUnbound(ctx, act)
		}
	case []any:
		if len(val) == 0 {
			km.setActionUnbound(ctx, act)
			return
		}
		var list [][]string
		sawExplicitUnbind := false
		for _, elem := range val {
			s, ok := elem.(string)
			if !ok {
				continue
			}
			if isCodexUnbindKeyword(s) {
				sawExplicitUnbind = true
				continue
			}
			if tokens, ok := agent.NormalizeChordTokens(s); ok {
				list = append(list, tokens)
			}
		}
		if len(list) == 0 {
			if sawExplicitUnbind {
				km.setActionUnbound(ctx, act)
			}
			// Non-empty array of invalid keys (e.g. ["bad_key"]): preserve default.
			return
		}
		for _, toks := range list {
			km.removeChordFromOthersInContext(ctx, act, agent.CanonicalChord(strings.Join(toks, " ")))
		}
		km.setActionBindings(ctx, act, list)
	case []string:
		if len(val) == 0 {
			km.setActionUnbound(ctx, act)
			return
		}
		var list [][]string
		sawExplicitUnbind := false
		for _, s := range val {
			if isCodexUnbindKeyword(s) {
				sawExplicitUnbind = true
				continue
			}
			if tokens, ok := agent.NormalizeChordTokens(s); ok {
				list = append(list, tokens)
			}
		}
		if len(list) == 0 {
			if sawExplicitUnbind {
				km.setActionUnbound(ctx, act)
			}
			return
		}
		for _, toks := range list {
			km.removeChordFromOthersInContext(ctx, act, agent.CanonicalChord(strings.Join(toks, " ")))
		}
		km.setActionBindings(ctx, act, list)
	}
}

func (km *codexKeymap) removeChordInContext(ctx, canonChord string) {
	acts := km.contexts[ctx]
	for act, list := range acts {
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

func (km *codexKeymap) removeChordAcrossContexts(canonChord string) {
	for ctx := range km.contexts {
		km.removeChordInContext(ctx, canonChord)
	}
}

func (km *codexKeymap) removeChordFromOthersInContext(ctx, keepAct, canonChord string) {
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

func codexQueryContexts(act string) []string {
	switch act {
	case codexActInterrupt:
		return []string{"chat", "global"}
	case codexActCycleMode:
		return []string{"chat", "composer", "global"}
	case codexActQueue, codexActSteer:
		return []string{"composer", "chat", "global"}
	case codexActRewind:
		return []string{"composer", "chat", "global"}
	case codexActToggleTranscript:
		return []string{"pager", "global", "chat"}
	case codexActTranscriptExit:
		return []string{"pager", "global"}
	case codexActBackgroundTasks:
		return []string{"global", "agents", "chat"}
	case codexActSubagentPrev, codexActSubagentNext:
		return []string{"agents", "chat", "global"}
	default:
		return []string{"chat", "composer", "global"}
	}
}

func (km *codexKeymap) candidatesForAction(act string) [][]string {
	ctxs := codexQueryContexts(act)
	var customCands, defaultCands [][]string
	explicitlyUnbound := false
	for _, ctx := range ctxs {
		list := km.contexts[ctx][act]
		if km.custom[ctx][act] && len(list) > 0 {
			for _, toks := range list {
				customCands = append(customCands, slices.Clone(toks))
			}
			continue
		}
		if km.unbound[ctx][act] {
			explicitlyUnbound = true
			if len(customCands) == 0 {
				break
			}
			continue
		}
		for _, toks := range list {
			defaultCands = append(defaultCands, slices.Clone(toks))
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

func (km *codexKeymap) encodeActionSteps(kc agent.KeymapContext, act string, avoidPlainEnter bool) ([][]byte, []string, error) {
	cands := km.candidatesForAction(act)
	if len(cands) == 0 {
		return nil, nil, errors.New("shortcut is unbound in Codex config.toml")
	}
	var plainEnter []byte
	if avoidPlainEnter {
		plainEnter, _ = kc.EncodeKeys([]string{"Enter"})
	}
	var lastErr error
	for _, tokens := range cands {
		steps, err := kc.EncodeSteps(tokens)
		if err != nil || len(steps) == 0 {
			if err != nil {
				lastErr = err
			}
			continue
		}
		if avoidPlainEnter && len(tokens) == 1 && !strings.EqualFold(tokens[0], "Enter") && bytes.Equal(steps[0], plainEnter) {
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

// InterruptStepsFor resolves Codex TUI's active turn interrupt shortcut steps
// (chat.interrupt_turn, default Escape).
func (*Agent) InterruptStepsFor(kc agent.KeymapContext) [][]byte {
	km := loadCodexKeymap(kc)
	if steps, _, err := km.encodeActionSteps(kc, codexActInterrupt, true); err == nil {
		return steps
	}
	return nil
}

// InterruptFor resolves Codex TUI's active turn interrupt shortcut (default Escape).
func (a *Agent) InterruptFor(kc agent.KeymapContext) []byte {
	return agent.JoinChordSteps(a.InterruptStepsFor(kc))
}

// SubmitSteps resolves Codex TUI's mid-turn Queue (composer.queue, default Tab)
// and Steer (composer.submit, default Enter) per-step key sequences.
func (*Agent) SubmitSteps(mode agent.SubmitMode, kc agent.KeymapContext) ([][]byte, error) {
	switch mode {
	case agent.SubmitDefault:
		return kc.EncodeSteps([]string{"Enter"})
	case agent.SubmitQueue:
		km := loadCodexKeymap(kc)
		steps, _, err := km.encodeActionSteps(kc, codexActQueue, true)
		if err != nil {
			return nil, fmt.Errorf("codex queue submit: %w", err)
		}
		return steps, nil
	case agent.SubmitSteer:
		km := loadCodexKeymap(kc)
		steps, _, err := km.encodeActionSteps(kc, codexActSteer, true)
		if err != nil {
			return nil, fmt.Errorf("codex steer submit: %w", err)
		}
		return steps, nil
	default:
		return nil, fmt.Errorf("unsupported submit mode %d", mode)
	}
}

// SubmitKeys resolves Codex TUI's mid-turn Queue and Steer key sequences,
// honoring user and project .codex/config.toml overrides.
func (a *Agent) SubmitKeys(mode agent.SubmitMode, kc agent.KeymapContext) ([]byte, error) {
	steps, err := a.SubmitSteps(mode, kc)
	if err != nil {
		return nil, err
	}
	return agent.JoinChordSteps(steps), nil
}

// TUIActions returns Codex TUI's resolved actions for the active session
// keybindings: rewind (Esc Esc), transcript toggle (global.open_transcript,
// default Ctrl+T), and background tasks / agent command center
// (global.open_agents or /agents).
func (*Agent) TUIActions(kc agent.KeymapContext) []agent.TUIAction {
	km := loadCodexKeymap(kc)
	var actions []agent.TUIAction

	if _, tokens, err := km.encodeActionSteps(kc, codexActRewind, true); err == nil && len(tokens) > 0 {
		actions = append(actions, agent.TUIAction{
			ID:   agent.TUIActionRewind,
			Keys: tokens,
		})
	}

	if _, tokens, err := km.encodeActionSteps(kc, codexActToggleTranscript, true); err == nil && len(tokens) > 0 {
		actions = append(actions, agent.TUIAction{
			ID:   agent.TUIActionToggleTranscript,
			Keys: tokens,
		})
	}

	if _, tokens, err := km.encodeActionSteps(kc, codexActBackgroundTasks, true); err == nil && len(tokens) > 0 {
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
