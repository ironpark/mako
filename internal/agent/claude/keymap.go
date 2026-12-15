package claude

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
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
	_ agent.QueueSteer         = (*Agent)(nil)
	_ agent.TUIActions         = (*Agent)(nil)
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
	{"chat", "escape escape", "chat:rewind"},
	{"global", "ctrl+o", "app:toggleTranscript"},
	{"global", "ctrl+c", "app:interrupt"},
	{"global", "ctrl+b", "app:background"},
	{"global", "ctrl+x ctrl+k", "app:killAgents"},
	{"transcript", "ctrl+o", "app:toggleTranscript"},
	{"transcript", "escape", "transcript:exit"},
	{"transcript", "q", "transcript:exit"},
	{"confirmation", "escape", "confirmation:cancel"},
}

func keybindingsPath(env map[string]string) (string, error) {
	if dir := strings.TrimSpace(agent.LookupEnv(env, place.RootEnv)); dir != "" {
		return filepath.Join(dir, "keybindings.json"), nil
	}
	home, err := agent.LaunchHome(env)
	if err != nil {
		return "", err
	}
	return filepath.Join(home, place.HomeDir, "keybindings.json"), nil
}

func loadClaudeKeymap(env map[string]string) *claudeKeymap {
	km := &claudeKeymap{
		contexts: make(map[string][]claudeBindingEntry, 4),
	}
	for _, d := range claudeDefaultBindings {
		tokens, ok := agent.NormalizeChordTokens(d.chord)
		if !ok {
			continue
		}
		km.contexts[d.context] = append(km.contexts[d.context], claudeBindingEntry{
			chord:     agent.CanonicalChord(d.chord),
			tokens:    tokens,
			action:    strings.ToLower(d.action),
			rawAction: d.action,
		})
	}

	path, err := keybindingsPath(env)
	if err != nil || path == "" {
		return km
	}
	data, err := homefs.ReadFile(path)
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		if err != nil && !os.IsNotExist(err) {
			return km
		}
		return km
	}
	km.applyJSON(data)
	return km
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
		ctx := strings.ToLower(strings.TrimSpace(block.Context))
		if ctx == "" {
			ctx = "global"
		}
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
				continue
			}
			act := strings.TrimSpace(p.action)
			if act == "" {
				continue
			}
			entry := claudeBindingEntry{
				chord:      canon,
				tokens:     tokens,
				action:     strings.ToLower(act),
				rawAction:  act,
				userCustom: true,
			}
			// Prepend user-defined bindings so explicit remaps win over remaining defaults.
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
		var val *string
		if err := dec.Decode(&val); err != nil {
			// Skip non-string/null values safely without aborting the remaining pairs.
			continue
		}
		if val == nil {
			out = append(out, orderedBindingPair{chord: chord, unbound: true})
		} else {
			out = append(out, orderedBindingPair{chord: chord, action: *val})
		}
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
// ordered with user customizations before built-in defaults within each context.
func (km *claudeKeymap) candidates(contexts []string, actions ...string) [][]string {
	want := make([]string, len(actions))
	for i, a := range actions {
		want[i] = strings.ToLower(a)
	}
	var userOut, defOut [][]string
	for _, ctx := range contexts {
		for _, e := range km.contexts[strings.ToLower(ctx)] {
			if !slices.Contains(want, e.action) {
				continue
			}
			if e.userCustom {
				userOut = append(userOut, slices.Clone(e.tokens))
			} else {
				defOut = append(defOut, slices.Clone(e.tokens))
			}
		}
	}
	return append(userOut, defOut...)
}

func encodeFirstDistinct(kc agent.KeymapContext, candidates [][]string, avoidPlainEnter bool) ([]byte, []string, error) {
	if len(candidates) == 0 {
		return nil, nil, errors.New("action is unbound in keybindings.json")
	}
	var plainEnter []byte
	if avoidPlainEnter {
		plainEnter, _ = kc.EncodeKeys([]string{"Enter"})
	}
	var lastErr error
	for _, tokens := range candidates {
		b, err := kc.EncodeKeys(tokens)
		if err != nil || len(b) == 0 {
			if err != nil {
				lastErr = err
			}
			continue
		}
		// In legacy terminal mode (neither Kitty keyboard protocol nor
		// modifyOtherKeys=2 active), gostty encodes modified single Enter
		// (e.g. Ctrl+Enter) as plain '\r'. Skip collapsed modified-Enter
		// bindings so legacy fallback chords such as Ctrl+X Ctrl+S win.
		if avoidPlainEnter && len(tokens) == 1 && !strings.EqualFold(tokens[0], "Enter") && bytes.Equal(b, plainEnter) {
			lastErr = fmt.Errorf("key %q has no distinct encoding in legacy terminal mode", tokens[0])
			continue
		}
		return b, tokens, nil
	}
	if lastErr != nil {
		return nil, nil, lastErr
	}
	return nil, nil, errors.New("bound shortcut has no encoding in current terminal mode")
}

// ModeKeyFor resolves Claude Code's chat:cycleMode shortcut (default Shift+Tab),
// returning nil when explicitly unbound to null so Mako never sends unwanted
// raw \x1b[Z bytes.
func (*Agent) ModeKeyFor(kc agent.KeymapContext) []byte {
	km := loadClaudeKeymap(kc.Env)
	cands := km.candidates([]string{"chat", "global"}, "chat:cycleMode")
	b, _, err := encodeFirstDistinct(kc, cands, false)
	if err != nil {
		return nil
	}
	return b
}

// ModeFallbackCommand falls back to Claude Code's /plan slash command when
// chat:cycleMode is unbound and the requested target mode is "plan".
func (*Agent) ModeFallbackCommand(targetMode string, _ agent.KeymapContext) string {
	if targetMode == "plan" {
		return "/plan"
	}
	return ""
}

// InterruptFor resolves Claude Code's active turn interrupt key: chat:cancel
// (default Escape), falling back to app:interrupt (default Ctrl+C) when
// chat:cancel is explicitly unbound.
func (*Agent) InterruptFor(kc agent.KeymapContext) []byte {
	km := loadClaudeKeymap(kc.Env)
	for _, act := range []string{"chat:cancel", "app:interrupt"} {
		cands := km.candidates([]string{"chat", "global"}, act)
		if b, _, err := encodeFirstDistinct(kc, cands, false); err == nil && len(b) > 0 {
			return b
		}
	}
	return nil
}

// SubmitKeys resolves Claude Code's mid-turn Queue (chat:queueSubmit, default
// Ctrl+X Enter) and Steer (chat:sendNow, default Ctrl+Enter with legacy
// Ctrl+X Ctrl+S fallback) key sequences.
func (*Agent) SubmitKeys(mode agent.SubmitMode, kc agent.KeymapContext) ([]byte, error) {
	switch mode {
	case agent.SubmitDefault:
		return kc.EncodeKeys([]string{"Enter"})
	case agent.SubmitQueue:
		km := loadClaudeKeymap(kc.Env)
		cands := km.candidates([]string{"chat", "global"}, "chat:queueSubmit")
		b, _, err := encodeFirstDistinct(kc, cands, true)
		if err != nil {
			return nil, fmt.Errorf("claude queue submit: %w", err)
		}
		return b, nil
	case agent.SubmitSteer:
		km := loadClaudeKeymap(kc.Env)
		cands := km.candidates([]string{"chat", "global"}, "chat:sendNow", "chat:steer")
		b, _, err := encodeFirstDistinct(kc, cands, true)
		if err != nil {
			return nil, fmt.Errorf("claude steer submit: %w", err)
		}
		return b, nil
	default:
		return nil, fmt.Errorf("unsupported submit mode %d", mode)
	}
}

// TUIActions returns Claude Code's resolved TUI actions for the active session
// keybindings: rewind (Esc Esc or /rewind), transcript toggle (Ctrl+O), and
// background tasks (Ctrl+B).
func (*Agent) TUIActions(kc agent.KeymapContext) []agent.TUIAction {
	km := loadClaudeKeymap(kc.Env)
	var actions []agent.TUIAction

	rewindCands := km.candidates([]string{"chat", "global"}, "chat:rewind", "app:rewind", "command:/rewind", "command:rewind")
	if _, tokens, err := encodeFirstDistinct(kc, rewindCands, false); err == nil && len(tokens) > 0 {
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
	if _, tokens, err := encodeFirstDistinct(kc, transcriptCands, false); err == nil && len(tokens) > 0 {
		actions = append(actions, agent.TUIAction{
			ID:   agent.TUIActionToggleTranscript,
			Keys: tokens,
		})
	}

	bgCands := km.candidates([]string{"chat", "global"}, "app:background", "chat:background", "task:background")
	if _, tokens, err := encodeFirstDistinct(kc, bgCands, false); err == nil && len(tokens) > 0 {
		actions = append(actions, agent.TUIAction{
			ID:   agent.TUIActionBackgroundTasks,
			Keys: tokens,
		})
	}

	return actions
}
