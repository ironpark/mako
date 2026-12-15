package claude

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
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
	_ agent.QueueSteer             = (*Agent)(nil)
	_ agent.QueueSteerSteps        = (*Agent)(nil)
	_ agent.TUIActions             = (*Agent)(nil)
)

type claudeBindingEntry struct {
	chord      string   // canonical chord key
	tokens     []string // normalized tokens for Session.EncodeNamedKeys
	action     string   // lowercased action name (e.g. "chat:cyclemode") or "command:/..."
	rawAction  string   // original casing
	userCustom bool
}

type claudeKeymap struct {
	contexts map[string][]claudeBindingEntry
	unbound  map[string]map[string]bool
}

var claudeDefaultBindings = []struct {
	context string
	chord   string
	action  string
}{
	{"chat", "shift+tab", "chat:cycleMode"},
	{"chat", "ctrl+x enter", "chat:queueSubmit"},
	{"chat", "ctrl+enter", "chat:sendNow"},
	{"chat", "ctrl+x ctrl+s", "chat:sendNow"},
	{"chat", "escape", "chat:cancel"},
	{"chat", "alt+p", "chat:modelPicker"},
	{"chat", "alt+o", "chat:fastMode"},
	{"chat", "alt+t", "chat:thinkingToggle"},
	{"chat", "escape escape", "chat:openMessageSelector"},
	{"chat", "ctrl+x ctrl+k", "chat:killAgents"},
	{"task", "ctrl+b", "task:background"},
	{"global", "ctrl+o", "app:toggleTranscript"},
	{"global", "ctrl+c", "app:interrupt"},
	{"transcript", "ctrl+o", "app:toggleTranscript"},
	{"transcript", "escape", "transcript:exit"},
	{"transcript", "q", "transcript:exit"},
	{"confirmation", "escape", "confirm:no"},
}

var (
	claudeKeymapCache        agent.KeymapFileCache[*claudeKeymap]
	defaultClaudeKeymapValue = sync.OnceValue(newDefaultClaudeKeymap)
)

func newDefaultClaudeKeymap() *claudeKeymap {
	km := &claudeKeymap{
		contexts: make(map[string][]claudeBindingEntry, 6),
		unbound:  make(map[string]map[string]bool),
	}
	for _, d := range claudeDefaultBindings {
		tokens, ok := agent.NormalizeChordTokens(d.chord)
		if !ok {
			continue
		}
		ctx := normalizeClaudeContext(d.context)
		km.contexts[ctx] = append(km.contexts[ctx], claudeBindingEntry{
			chord:     agent.CanonicalChord(d.chord),
			tokens:    tokens,
			action:    strings.ToLower(d.action),
			rawAction: d.action,
		})
	}
	return km
}

func normalizeClaudeContext(raw string) string {
	ctx := strings.ToLower(strings.TrimSpace(raw))
	switch ctx {
	case "":
		return "global"
	case "confirm":
		return "confirmation"
	default:
		return ctx
	}
}

func keybindingsPath(env map[string]string) string {
	if env == nil {
		return ""
	}
	if dir := agent.KeymapEnv(env, place.RootEnv); dir != "" {
		return filepath.Join(dir, "keybindings.json")
	}
	if home := agent.KeymapHome(env); home != "" {
		return filepath.Join(home, place.HomeDir, "keybindings.json")
	}
	return ""
}

func loadClaudeKeymap(kc agent.KeymapContext) *claudeKeymap {
	if kc.Remote {
		return defaultClaudeKeymapValue()
	}
	path := keybindingsPath(kc.Env)
	if path == "" {
		return defaultClaudeKeymapValue()
	}
	if km, ok := claudeKeymapCache.Load(path, parseClaudeKeymapBytes); ok && km != nil {
		return km
	}
	return defaultClaudeKeymapValue()
}

func parseClaudeKeymapBytes(data []byte) (*claudeKeymap, bool) {
	if len(bytes.TrimSpace(data)) == 0 {
		return defaultClaudeKeymapValue(), true
	}
	km := newDefaultClaudeKeymap()
	km.applyJSON(data)
	return km, true
}

type claudeRawBlock struct {
	Context  string          `json:"context"`
	Bindings json.RawMessage `json:"bindings"`
}

type claudeRawDoc struct {
	Bindings []claudeRawBlock `json:"bindings"`
}

func (km *claudeKeymap) applyJSON(data []byte) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	var doc claudeRawDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return
	}
	for _, block := range doc.Bindings {
		ctx := normalizeClaudeContext(block.Context)
		pairs := parseOrderedBindingObject(block.Bindings)
		for _, p := range pairs {
			canon := agent.CanonicalChord(p.chord)
			tokens, ok := agent.NormalizeChordTokens(p.chord)
			if !ok || canon == "" {
				continue
			}
			km.unbindInContext(ctx, canon)
			if ctx == "global" {
				// Global unbind or rebind also supersedes non-customized defaults in sub-contexts.
				for subCtx := range km.contexts {
					if subCtx != "global" {
						km.unbindDefaultInContext(subCtx, canon)
					}
				}
			}
			if p.unbound {
				if km.unbound[ctx] == nil {
					km.unbound[ctx] = make(map[string]bool, 4)
				}
				km.unbound[ctx][canon] = true
				continue
			}
			act := strings.TrimSpace(p.action)
			if act == "" {
				continue
			}
			if km.unbound[ctx] != nil {
				delete(km.unbound[ctx], canon)
			}
			entry := claudeBindingEntry{
				chord:      canon,
				tokens:     tokens,
				action:     strings.ToLower(act),
				rawAction:  act,
				userCustom: true,
			}
			// Prepend user-defined bindings so explicit remaps win over remaining defaults in ctx.
			km.contexts[ctx] = append([]claudeBindingEntry{entry}, km.contexts[ctx]...)
		}
	}
}

type orderedBindingPair struct {
	chord   string
	action  string
	unbound bool
}

func parseOrderedBindingObject(raw json.RawMessage) []orderedBindingPair {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil
	}
	var out []orderedBindingPair
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			break
		}
		chord, ok := kTok.(string)
		if !ok {
			break
		}
		var rawVal json.RawMessage
		if err := dec.Decode(&rawVal); err != nil {
			break
		}
		trimmed := bytes.TrimSpace(rawVal)
		if bytes.Equal(trimmed, []byte("null")) {
			out = append(out, orderedBindingPair{chord: chord, unbound: true})
			continue
		}
		var val string
		if err := json.Unmarshal(trimmed, &val); err != nil {
			// Skip non-string/non-null values safely without aborting remaining pairs.
			continue
		}
		out = append(out, orderedBindingPair{chord: chord, action: val})
	}
	return out
}

func (km *claudeKeymap) unbindInContext(ctx, canon string) {
	entries := km.contexts[ctx]
	km.contexts[ctx] = slices.DeleteFunc(entries, func(e claudeBindingEntry) bool {
		return e.chord == canon
	})
}

func (km *claudeKeymap) unbindDefaultInContext(ctx, canon string) {
	entries := km.contexts[ctx]
	km.contexts[ctx] = slices.DeleteFunc(entries, func(e claudeBindingEntry) bool {
		return !e.userCustom && e.chord == canon
	})
}

// candidates returns all bound token sequences for any of actions across contexts,
// evaluated strictly in queried context priority order. Within each context, user
// customizations precede built-in defaults, and any chord explicitly unbound
// ("chord": null) or rebound in a higher-priority context suppresses lower-priority
// (e.g. Global) bindings on that same chord.
func (km *claudeKeymap) candidates(contexts []string, actions ...string) [][]string {
	want := make([]string, len(actions))
	for i, a := range actions {
		want[i] = strings.ToLower(a)
	}
	suppressed := make(map[string]bool)
	seenContexts := make(map[string]bool, len(contexts))
	var out [][]string
	for _, rawCtx := range contexts {
		ctx := normalizeClaudeContext(rawCtx)
		if seenContexts[ctx] {
			continue
		}
		seenContexts[ctx] = true
		for _, e := range km.contexts[ctx] {
			if suppressed[e.chord] {
				continue
			}
			if slices.Contains(want, e.action) {
				out = append(out, slices.Clone(e.tokens))
			}
		}
		for chord := range km.unbound[ctx] {
			suppressed[chord] = true
		}
		for _, e := range km.contexts[ctx] {
			suppressed[e.chord] = true
		}
	}
	return out
}

func encodeStepsFirstDistinct(kc agent.KeymapContext, candidates [][]string, avoidPlainEnter bool) ([][]byte, []string, error) {
	if len(candidates) == 0 {
		return nil, nil, errors.New("action is unbound in keybindings.json")
	}
	var plainEnter []byte
	if avoidPlainEnter {
		plainEnter, _ = kc.EncodeKeys([]string{"Enter"})
	}
	var lastErr error
	for _, tokens := range candidates {
		steps, err := kc.EncodeSteps(tokens)
		if err != nil || len(steps) == 0 {
			if err != nil {
				lastErr = err
			}
			continue
		}
		// In legacy terminal mode (neither Kitty keyboard protocol nor
		// modifyOtherKeys=2 active), gostty encodes modified single Enter
		// (e.g. Ctrl+Enter) as plain '\r'. Skip collapsed modified-Enter
		// bindings so legacy fallback chords win and non-submit actions never
		// submit the user's draft.
		if avoidPlainEnter && len(tokens) == 1 && !strings.EqualFold(tokens[0], "Enter") && bytes.Equal(steps[0], plainEnter) {
			lastErr = fmt.Errorf("key %q has no distinct encoding in legacy terminal mode", tokens[0])
			continue
		}
		return steps, slices.Clone(tokens), nil
	}
	if lastErr != nil {
		return nil, nil, lastErr
	}
	return nil, nil, errors.New("bound shortcut has no encoding in current terminal mode")
}

// ModeStepsFor resolves Claude Code's chat:cycleMode shortcut as per-step chord
// slices (default Shift+Tab), returning nil when explicitly unbound to null.
func (*Agent) ModeStepsFor(kc agent.KeymapContext) [][]byte {
	km := loadClaudeKeymap(kc)
	cands := km.candidates([]string{"chat", "global"}, "chat:cycleMode")
	steps, _, err := encodeStepsFirstDistinct(kc, cands, true)
	if err != nil {
		return nil
	}
	return steps
}

// ModeKeyFor resolves Claude Code's chat:cycleMode shortcut (default Shift+Tab),
// returning nil when explicitly unbound to null so Mako never sends unwanted
// raw \x1b[Z bytes.
func (a *Agent) ModeKeyFor(kc agent.KeymapContext) []byte {
	return agent.JoinChordSteps(a.ModeStepsFor(kc))
}

// ModeFallbackCommand falls back to Claude Code's /plan slash command when
// chat:cycleMode is unbound and the requested target mode is "plan".
func (*Agent) ModeFallbackCommand(targetMode string, _ agent.KeymapContext) string {
	if targetMode == "plan" {
		return "/plan"
	}
	return ""
}

// InterruptStepsFor resolves Claude Code's active turn interrupt key steps:
// chat:cancel (default Escape), falling back to app:interrupt (default Ctrl+C)
// when chat:cancel is explicitly unbound.
func (*Agent) InterruptStepsFor(kc agent.KeymapContext) [][]byte {
	km := loadClaudeKeymap(kc)
	for _, act := range []string{"chat:cancel", "app:interrupt"} {
		cands := km.candidates([]string{"chat", "global"}, act)
		if steps, _, err := encodeStepsFirstDistinct(kc, cands, true); err == nil && len(steps) > 0 {
			return steps
		}
	}
	return nil
}

// InterruptFor resolves Claude Code's active turn interrupt key bytes.
func (a *Agent) InterruptFor(kc agent.KeymapContext) []byte {
	return agent.JoinChordSteps(a.InterruptStepsFor(kc))
}

// SubmitSteps resolves Claude Code's mid-turn Queue (chat:queueSubmit, default
// Ctrl+X Enter) and Steer (chat:sendNow, default Ctrl+Enter with legacy
// Ctrl+X Ctrl+S fallback) per-step key sequences.
func (*Agent) SubmitSteps(mode agent.SubmitMode, kc agent.KeymapContext) ([][]byte, error) {
	switch mode {
	case agent.SubmitDefault:
		return kc.EncodeSteps([]string{"Enter"})
	case agent.SubmitQueue:
		km := loadClaudeKeymap(kc)
		cands := km.candidates([]string{"chat", "global"}, "chat:queueSubmit")
		steps, _, err := encodeStepsFirstDistinct(kc, cands, true)
		if err != nil {
			return nil, fmt.Errorf("claude queue submit: %w", err)
		}
		return steps, nil
	case agent.SubmitSteer:
		km := loadClaudeKeymap(kc)
		cands := km.candidates([]string{"chat", "global"}, "chat:sendNow", "chat:steer")
		steps, _, err := encodeStepsFirstDistinct(kc, cands, true)
		if err != nil {
			return nil, fmt.Errorf("claude steer submit: %w", err)
		}
		return steps, nil
	default:
		return nil, fmt.Errorf("unsupported submit mode %d", mode)
	}
}

// SubmitKeys resolves Claude Code's mid-turn Queue and Steer key sequences.
func (a *Agent) SubmitKeys(mode agent.SubmitMode, kc agent.KeymapContext) ([]byte, error) {
	steps, err := a.SubmitSteps(mode, kc)
	if err != nil {
		return nil, err
	}
	return agent.JoinChordSteps(steps), nil
}

// TUIActions returns Claude Code's resolved TUI actions for the active session
// keybindings: rewind (Esc Esc or /rewind), transcript toggle (Ctrl+O), and
// background tasks (task:background in Task/Chat/Global, default Ctrl+B).
func (*Agent) TUIActions(kc agent.KeymapContext) []agent.TUIAction {
	km := loadClaudeKeymap(kc)
	var actions []agent.TUIAction

	rewindCands := km.candidates(
		[]string{"chat", "global"},
		"chat:openMessageSelector",
		"openMessageSelector",
		"chat:rewind",
		"app:rewind",
		"command:/rewind",
		"command:rewind",
	)
	if _, tokens, err := encodeStepsFirstDistinct(kc, rewindCands, true); err == nil && len(tokens) > 0 {
		actions = append(actions, agent.TUIAction{
			ID:      agent.TUIActionRewind,
			Keys:    tokens,
			Command: "/rewind",
		})
	} else {
		actions = append(actions, agent.TUIAction{
			ID:      agent.TUIActionRewind,
			Command: "/rewind",
		})
	}

	transcriptCands := km.candidates([]string{"chat", "global"}, "app:toggleTranscript")
	if _, tokens, err := encodeStepsFirstDistinct(kc, transcriptCands, true); err == nil && len(tokens) > 0 {
		actions = append(actions, agent.TUIAction{
			ID:   agent.TUIActionToggleTranscript,
			Keys: tokens,
		})
	}

	bgCands := km.candidates([]string{"task", "chat", "global"}, "task:background", "chat:background", "app:background")
	if _, tokens, err := encodeStepsFirstDistinct(kc, bgCands, true); err == nil && len(tokens) > 0 {
		actions = append(actions, agent.TUIAction{
			ID:   agent.TUIActionBackgroundTasks,
			Keys: tokens,
		})
	}

	return actions
}
