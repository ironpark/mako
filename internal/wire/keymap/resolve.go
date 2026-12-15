package keymap

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
)

const (
	// DefaultSequenceTimeoutMs is the default pending-sequence timeout (1.5s).
	DefaultSequenceTimeoutMs = 1500
	// MinSequenceTimeoutMs is the minimum supported pending-sequence timeout.
	MinSequenceTimeoutMs = 100
	// MaxSequenceTimeoutMs is the maximum supported pending-sequence timeout.
	MaxSequenceTimeoutMs = 10000
)

// ModeConfig configures one named modal key mode in gui.json (`key_modes`).
type ModeConfig struct {
	Description string            `json:"description,omitempty"`
	Exclusive   bool              `json:"exclusive,omitempty"`
	OneShot     bool              `json:"one_shot,omitempty"`
	Bindings    map[string]string `json:"bindings,omitempty"`
}

// FileConfig mirrors the shortcut, sequence, and modal mode fields of gui.json.
type FileConfig struct {
	Shortcuts         map[string]string     `json:"shortcuts,omitempty"`
	KeySequences      map[string]string     `json:"key_sequences,omitempty"`
	KeyModes          map[string]ModeConfig `json:"key_modes,omitempty"`
	SequenceTimeoutMs int                   `json:"sequence_timeout_ms,omitempty"`
}

// LoadFile loads the keymap section of a gui.json file. If path does not exist,
// it returns an empty FileConfig with loaded=false and err=nil.
func LoadFile(path string) (FileConfig, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return FileConfig{}, false, nil
		}
		return FileConfig{}, false, err
	}
	var cfg FileConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return FileConfig{}, false, fmt.Errorf("parse %s: %w", path, err)
	}
	return cfg, true, nil
}

// EffectiveTimeoutMs returns the effective sequence timeout in milliseconds.
func EffectiveTimeoutMs(ms int) int {
	if ms <= 0 {
		return DefaultSequenceTimeoutMs
	}
	return min(max(ms, MinSequenceTimeoutMs), MaxSequenceTimeoutMs)
}

// NormalizeConfig returns a cleaned copy of cfg suitable for persisting in
// gui.json: default-equivalent primary shortcuts and invalid entries are
// pruned, chord/sequence strings and action aliases are canonicalized, and
// empty maps are normalized to nil.
func NormalizeConfig(cfg FileConfig) FileConfig {
	var out FileConfig
	if cfg.SequenceTimeoutMs > 0 {
		t := EffectiveTimeoutMs(cfg.SequenceTimeoutMs)
		if t != DefaultSequenceTimeoutMs {
			out.SequenceTimeoutMs = t
		}
	}

	// Build normalized mode set first so mode transition actions can be normalized.
	if len(cfg.KeyModes) > 0 {
		for _, rawName := range sortedKeys(cfg.KeyModes) {
			mc := cfg.KeyModes[rawName]
			name := strings.TrimSpace(rawName)
			if ValidateModeName(name) != nil {
				continue
			}
			var cleanBindings map[string]string
			for _, rawSeq := range sortedKeys(mc.Bindings) {
				rawAct := mc.Bindings[rawSeq]
				seq, err := ParseModeSequence(rawSeq)
				if err != nil {
					continue
				}
				act, ok := canonicalizeActionSyntax(rawAct)
				if !ok {
					continue
				}
				if cleanBindings == nil {
					cleanBindings = map[string]string{}
				}
				cleanBindings[seq.String()] = act
			}
			if out.KeyModes == nil {
				out.KeyModes = map[string]ModeConfig{}
			}
			out.KeyModes[name] = ModeConfig{
				Description: strings.TrimSpace(mc.Description),
				Exclusive:   mc.Exclusive,
				OneShot:     mc.OneShot,
				Bindings:    cleanBindings,
			}
		}
	}

	// Normalize primary and secondary action overrides (`shortcuts`).
	if len(cfg.Shortcuts) > 0 {
		for _, rawID := range sortedKeys(cfg.Shortcuts) {
			rawSeq := cfg.Shortcuts[rawID]
			seq, err := ParseNormalSequence(rawSeq)
			if err != nil {
				continue
			}
			if _, canonicalAct, handled, err := ParseCustomAction(rawID); handled {
				if err != nil {
					continue
				}
				if out.Shortcuts == nil {
					out.Shortcuts = map[string]string{}
				}
				out.Shortcuts[canonicalAct] = seq.String()
				continue
			}
			spec, ok := LookupAction(rawID)
			if !ok {
				continue
			}
			if spec.WindowPrimary {
				defSeq, err := ParseSequence(spec.Default)
				if err == nil && seq.String() == defSeq.String() {
					continue
				}
			}
			if out.Shortcuts == nil {
				out.Shortcuts = map[string]string{}
			}
			out.Shortcuts[spec.ID] = seq.String()
		}
	}

	// Normalize custom normal-mode sequences (`key_sequences`).
	if len(cfg.KeySequences) > 0 {
		for _, rawSeq := range sortedKeys(cfg.KeySequences) {
			rawAct := cfg.KeySequences[rawSeq]
			seq, err := ParseNormalSequence(rawSeq)
			if err != nil {
				continue
			}
			act, ok := canonicalizeActionSyntax(rawAct)
			if !ok {
				continue
			}
			if out.KeySequences == nil {
				out.KeySequences = map[string]string{}
			}
			out.KeySequences[seq.String()] = act
		}
	}

	return out
}

func canonicalizeActionSyntax(raw string) (string, bool) {
	if ma, handled, err := ParseModeAction(raw); handled {
		if err != nil {
			return "", false
		}
		return ma.Canonical, true
	}
	if _, canonical, handled, err := ParseCustomAction(raw); handled {
		if err != nil {
			return "", false
		}
		return canonical, true
	}
	if spec, ok := LookupAction(raw); ok {
		return spec.ID, true
	}
	return "", false
}

// IssueKind identifies a keymap conflict or validation error class.
type IssueKind string

const (
	IssueDuplicateConflict IssueKind = "duplicate_conflict"
	IssuePrefixConflict    IssueKind = "prefix_conflict"
	IssueInvalidSequence   IssueKind = "invalid_sequence"
	IssueUnknownAction     IssueKind = "unknown_action"
	IssueUndefinedMode     IssueKind = "undefined_mode"
)

// Issue describes one detected conflict or validation problem in a keymap.
type Issue struct {
	Kind     IssueKind `json:"kind"`
	Mode     string    `json:"mode"`
	Sequence string    `json:"sequence,omitempty"`
	Display  string    `json:"display,omitempty"`
	OtherSeq string    `json:"other_sequence,omitempty"`
	Actions  []string  `json:"actions,omitempty"`
	Source   string    `json:"source,omitempty"`
	Message  string    `json:"message"`
}

// ConflictKind classifies a per-binding conflict entry for UI localization.
type ConflictKind string

const (
	ConflictDuplicate  ConflictKind = "duplicate"
	ConflictShadows    ConflictKind = "shadows"
	ConflictShadowedBy ConflictKind = "shadowed_by"
)

// ConflictDetail carries structured conflict metadata for one ResolvedBinding.
type ConflictDetail struct {
	Kind     ConflictKind `json:"-"`
	Sequence string       `json:"-"`
	Actions  []string     `json:"-"`
}

// ResolvedBinding is one effective key binding in normal mode or a modal mode.
type ResolvedBinding struct {
	Mode       string   `json:"mode"`
	Sequence   string   `json:"sequence"`
	Display    string   `json:"display"`
	Steps      int      `json:"steps"`
	Action     string   `json:"action"`
	Label      string   `json:"label"`
	Source     string   `json:"source"`
	Customized bool     `json:"customized,omitempty"`
	Conflicts  []string `json:"conflicts,omitempty"`

	ConflictDetails []ConflictDetail `json:"-"`
	parsed          Sequence
}

// ParsedSequence returns the parsed Sequence of b.
func (b ResolvedBinding) ParsedSequence() Sequence {
	return b.parsed
}

// ResolvedMode is one resolved named modal key mode.
type ResolvedMode struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Exclusive   bool              `json:"exclusive"`
	OneShot     bool              `json:"one_shot"`
	ExitKey     string            `json:"exit_key"`
	Bindings    []ResolvedBinding `json:"bindings"`
}

// ResolvedKeymap contains the effective platform-resolved normal and modal
// bindings together with all detected conflicts and validation issues.
type ResolvedKeymap struct {
	Platform          string            `json:"platform"`
	ConfigPath        string            `json:"config_path,omitempty"`
	ConfigLoaded      bool              `json:"config_loaded"`
	SequenceTimeoutMs int               `json:"sequence_timeout_ms"`
	Bindings          []ResolvedBinding `json:"bindings"`
	Modes             []ResolvedMode    `json:"modes"`
	Issues            []Issue           `json:"issues"`
}

// HasIssues reports whether any conflicts or validation issues were detected.
func (km ResolvedKeymap) HasIssues() bool {
	return len(km.Issues) > 0
}

// Mode returns the named modal mode if defined.
func (km ResolvedKeymap) Mode(name string) (ResolvedMode, bool) {
	for _, m := range km.Modes {
		if m.Name == name {
			return m, true
		}
	}
	return ResolvedMode{}, false
}

// Resolve merges built-in platform defaults with cfg and validates all normal
// and modal bindings, reporting exact-duplicate conflicts, prefix-shadowing
// conflicts, malformed chords/sequences, unknown actions, and undefined target
// modes.
func Resolve(cfg FileConfig, platform string) (ResolvedKeymap, error) {
	plat, err := NormalizePlatform(platform)
	if err != nil {
		return ResolvedKeymap{}, err
	}
	out := ResolvedKeymap{
		Platform:          plat,
		SequenceTimeoutMs: EffectiveTimeoutMs(cfg.SequenceTimeoutMs),
		Bindings:          []ResolvedBinding{},
		Modes:             []ResolvedMode{},
		Issues:            []Issue{},
	}
	if cfg.SequenceTimeoutMs < 0 {
		out.Issues = append(out.Issues, Issue{
			Kind:    IssueInvalidSequence,
			Mode:    "normal",
			Source:  "sequence_timeout_ms",
			Message: fmt.Sprintf("sequence_timeout_ms (%d) must be positive", cfg.SequenceTimeoutMs),
		})
	}

	// 1. Collect defined mode names.
	definedModes := make(map[string]ModeConfig, len(cfg.KeyModes))
	for _, rawName := range sortedKeys(cfg.KeyModes) {
		mc := cfg.KeyModes[rawName]
		name := strings.TrimSpace(rawName)
		if err := ValidateModeName(name); err != nil {
			out.Issues = append(out.Issues, Issue{
				Kind:    IssueUndefinedMode,
				Mode:    rawName,
				Source:  "key_modes",
				Message: fmt.Sprintf("invalid modal mode name %q: %v", rawName, err),
			})
			continue
		}
		if _, dup := definedModes[name]; dup {
			out.Issues = append(out.Issues, Issue{
				Kind:    IssueDuplicateConflict,
				Mode:    name,
				Source:  "key_modes",
				Message: fmt.Sprintf("duplicate modal mode definition %q", name),
			})
			continue
		}
		definedModes[name] = mc
	}

	validateAction := func(modeName, source, seqStr, rawAct string) (string, bool) {
		if ma, handled, err := ParseModeAction(rawAct); handled {
			if err != nil {
				out.Issues = append(out.Issues, Issue{
					Kind:     IssueUndefinedMode,
					Mode:     modeName,
					Sequence: seqStr,
					Display:  FormatLabel(seqStr, plat),
					Actions:  []string{rawAct},
					Source:   source,
					Message:  err.Error(),
				})
				return "", false
			}
			if ma.Kind == ModeActionEnter {
				if _, exists := definedModes[ma.Target]; !exists {
					out.Issues = append(out.Issues, Issue{
						Kind:     IssueUndefinedMode,
						Mode:     modeName,
						Sequence: seqStr,
						Display:  FormatLabel(seqStr, plat),
						Actions:  []string{ma.Canonical},
						Source:   source,
						Message:  fmt.Sprintf("binding %q targets undefined modal mode %q", seqStr, ma.Target),
					})
					return "", false
				}
			}
			return ma.Canonical, true
		}
		if _, canonical, handled, err := ParseCustomAction(rawAct); handled {
			if err != nil {
				out.Issues = append(out.Issues, Issue{
					Kind:     IssueUnknownAction,
					Mode:     modeName,
					Sequence: seqStr,
					Display:  FormatLabel(seqStr, plat),
					Actions:  []string{rawAct},
					Source:   source,
					Message:  err.Error(),
				})
				return "", false
			}
			return canonical, true
		}
		spec, ok := LookupAction(rawAct)
		if !ok {
			out.Issues = append(out.Issues, Issue{
				Kind:     IssueUnknownAction,
				Mode:     modeName,
				Sequence: seqStr,
				Display:  FormatLabel(seqStr, plat),
				Actions:  []string{rawAct},
				Source:   source,
				Message:  fmt.Sprintf("unknown action %q bound to %q", rawAct, seqStr),
			})
			return "", false
		}
		return spec.ID, true
	}

	// 2. Validate user overrides in `shortcuts`.
	primaryOverrides := map[string]Sequence{}
	primaryOverrideRaw := map[string]bool{}
	var extraShortcutBindings []ResolvedBinding
	for _, rawID := range sortedKeys(cfg.Shortcuts) {
		rawSeq := cfg.Shortcuts[rawID]
		seq, seqErr := ParseNormalSequence(rawSeq)
		actID, actOK := validateAction("normal", "shortcuts", strings.TrimSpace(rawSeq), rawID)
		if seqErr != nil {
			var acts []string
			if actOK {
				acts = []string{actID}
			} else if strings.TrimSpace(rawID) != "" {
				acts = []string{rawID}
			}
			out.Issues = append(out.Issues, Issue{
				Kind:     IssueInvalidSequence,
				Mode:     "normal",
				Sequence: rawSeq,
				Actions:  acts,
				Source:   "shortcuts",
				Message:  fmt.Sprintf("invalid shortcut %q for %q: %v", rawSeq, rawID, seqErr),
			})
			continue
		}
		if !actOK {
			continue
		}
		spec, isBuiltin := LookupAction(actID)
		if isBuiltin && spec.WindowPrimary {
			if primaryOverrideRaw[spec.ID] {
				// Alias + canonical ID both supplied in `shortcuts` (e.g. "new_tab" and "new_session").
				extraShortcutBindings = append(extraShortcutBindings, ResolvedBinding{
					Mode:       "normal",
					Sequence:   seq.String(),
					Display:    seq.Label(plat),
					Steps:      len(seq.Steps),
					Action:     spec.ID,
					Label:      ActionLabel(spec.ID),
					Source:     "shortcuts",
					Customized: true,
					parsed:     seq,
				})
				continue
			}
			primaryOverrideRaw[spec.ID] = true
			primaryOverrides[spec.ID] = seq
			continue
		}
		extraShortcutBindings = append(extraShortcutBindings, ResolvedBinding{
			Mode:       "normal",
			Sequence:   seq.String(),
			Display:    seq.Label(plat),
			Steps:      len(seq.Steps),
			Action:     actID,
			Label:      ActionLabel(actID),
			Source:     "shortcuts",
			Customized: true,
			parsed:     seq,
		})
	}

	// 3. Emit primary window shortcuts (default or overridden).
	for _, spec := range PrimaryActions() {
		defSeq, _ := ParseSequence(spec.Default)
		seq := defSeq
		source := "default"
		customized := false
		if custom, ok := primaryOverrides[spec.ID]; ok {
			seq = custom
			if !custom.SameOn(defSeq, plat) {
				source = "shortcuts"
				customized = true
			}
		}
		out.Bindings = append(out.Bindings, ResolvedBinding{
			Mode:       "normal",
			Sequence:   seq.String(),
			Display:    seq.Label(plat),
			Steps:      len(seq.Steps),
			Action:     spec.ID,
			Label:      spec.Label,
			Source:     source,
			Customized: customized,
			parsed:     seq,
		})
	}
	out.Bindings = append(out.Bindings, extraShortcutBindings...)

	// 4. Validate and append `key_sequences` bindings in normal mode.
	for _, rawSeq := range sortedKeys(cfg.KeySequences) {
		rawAct := cfg.KeySequences[rawSeq]
		seq, seqErr := ParseNormalSequence(rawSeq)
		canonicalSeq := rawSeq
		if seqErr == nil {
			canonicalSeq = seq.String()
		}
		actID, actOK := validateAction("normal", "key_sequences", canonicalSeq, rawAct)
		if seqErr != nil {
			var acts []string
			if actOK {
				acts = []string{actID}
			} else if strings.TrimSpace(rawAct) != "" {
				acts = []string{rawAct}
			}
			out.Issues = append(out.Issues, Issue{
				Kind:     IssueInvalidSequence,
				Mode:     "normal",
				Sequence: rawSeq,
				Actions:  acts,
				Source:   "key_sequences",
				Message:  fmt.Sprintf("invalid key sequence %q: %v", rawSeq, seqErr),
			})
			continue
		}
		if !actOK {
			continue
		}
		out.Bindings = append(out.Bindings, ResolvedBinding{
			Mode:       "normal",
			Sequence:   seq.String(),
			Display:    seq.Label(plat),
			Steps:      len(seq.Steps),
			Action:     actID,
			Label:      ActionLabel(actID),
			Source:     "key_sequences",
			Customized: true,
			parsed:     seq,
		})
	}

	// 5. Append unclaimed built-in secondary shortcuts.
	primarySeqByID := make(map[string]Sequence, len(out.Bindings))
	for _, b := range out.Bindings {
		if b.Source == "default" || b.Source == "shortcuts" {
			if _, exists := primarySeqByID[b.Action]; !exists {
				primarySeqByID[b.Action] = b.parsed
			}
		}
	}
	chordClaimedInNormal := func(ch Chord) bool {
		single := Sequence{Steps: []Chord{ch}}
		for _, b := range out.Bindings {
			if b.parsed.SameOn(single, plat) || b.parsed.HasPrefixOn(single, plat) {
				return true
			}
		}
		return false
	}
	for _, sec := range SecondaryShortcuts() {
		secSeq, err1 := ParseSequence(sec.Chord)
		refSeq, err2 := ParseSequence(sec.DefaultRef)
		if err1 != nil || err2 != nil || len(secSeq.Steps) != 1 {
			continue
		}
		curPrimary, ok := primarySeqByID[sec.ForID]
		if !ok || !curPrimary.SameOn(refSeq, plat) {
			continue
		}
		if chordClaimedInNormal(secSeq.Steps[0]) {
			continue
		}
		out.Bindings = append(out.Bindings, ResolvedBinding{
			Mode:     "normal",
			Sequence: secSeq.String(),
			Display:  secSeq.Label(plat),
			Steps:    1,
			Action:   sec.ForID,
			Label:    ActionLabel(sec.ForID),
			Source:   "secondary",
			parsed:   secSeq,
		})
	}

	// 6. Resolve named modal key modes.
	for _, modeName := range sortedKeys(definedModes) {
		mc := definedModes[modeName]
		rm := ResolvedMode{
			Name:        modeName,
			Description: strings.TrimSpace(mc.Description),
			Exclusive:   mc.Exclusive,
			OneShot:     mc.OneShot,
			ExitKey:     "escape",
			Bindings:    []ResolvedBinding{},
		}
		src := "key_modes." + modeName
		for _, rawSeq := range sortedKeys(mc.Bindings) {
			rawAct := mc.Bindings[rawSeq]
			seq, seqErr := ParseModeSequence(rawSeq)
			canonicalSeq := rawSeq
			if seqErr == nil {
				canonicalSeq = seq.String()
			}
			actID, actOK := validateAction(modeName, src, canonicalSeq, rawAct)
			if seqErr != nil {
				var acts []string
				if actOK {
					acts = []string{actID}
				} else if strings.TrimSpace(rawAct) != "" {
					acts = []string{rawAct}
				}
				out.Issues = append(out.Issues, Issue{
					Kind:     IssueInvalidSequence,
					Mode:     modeName,
					Sequence: rawSeq,
					Actions:  acts,
					Source:   src,
					Message:  fmt.Sprintf("mode %q: invalid binding %q: %v", modeName, rawSeq, seqErr),
				})
				continue
			}
			if !actOK {
				continue
			}
			rm.Bindings = append(rm.Bindings, ResolvedBinding{
				Mode:       modeName,
				Sequence:   seq.String(),
				Display:    seq.Label(plat),
				Steps:      len(seq.Steps),
				Action:     actID,
				Label:      ActionLabel(actID),
				Source:     src,
				Customized: true,
				parsed:     seq,
			})
		}
		detectModeConflicts(modeName, plat, rm.Bindings, &out.Issues)
		out.Modes = append(out.Modes, rm)
	}

	// 7. Detect conflicts in normal mode.
	detectModeConflicts("normal", plat, out.Bindings, &out.Issues)
	return out, nil
}

func detectModeConflicts(modeName, plat string, bindings []ResolvedBinding, issues *[]Issue) {
	// 1. Exact duplicate conflicts.
	visitedDup := make([]bool, len(bindings))
	for i := range bindings {
		if visitedDup[i] {
			continue
		}
		group := []int{i}
		for j := i + 1; j < len(bindings); j++ {
			if bindings[i].parsed.SameOn(bindings[j].parsed, plat) {
				visitedDup[j] = true
				group = append(group, j)
			}
		}
		if len(group) < 2 {
			continue
		}
		actions := make([]string, 0, len(group))
		for _, idx := range group {
			actions = append(actions, bindings[idx].Action)
		}
		msg := fmt.Sprintf("mode %q: %s (%s) is bound multiple times (%s)",
			modeName, bindings[i].Sequence, bindings[i].Display, strings.Join(actions, ", "))
		*issues = append(*issues, Issue{
			Kind:     IssueDuplicateConflict,
			Mode:     modeName,
			Sequence: bindings[i].Sequence,
			Display:  bindings[i].Display,
			Actions:  actions,
			Source:   bindings[i].Source,
			Message:  msg,
		})
		for _, idx := range group {
			var others []string
			for _, oIdx := range group {
				if oIdx != idx {
					others = append(others, bindings[oIdx].Action)
				}
			}
			bindings[idx].Conflicts = append(bindings[idx].Conflicts,
				fmt.Sprintf("duplicate of %s", strings.Join(others, ", ")))
			bindings[idx].ConflictDetails = append(bindings[idx].ConflictDetails, ConflictDetail{
				Kind:     ConflictDuplicate,
				Sequence: bindings[idx].Sequence,
				Actions:  others,
			})
		}
	}

	// 2. Prefix-shadowing conflicts (a is a strict prefix of b).
	for i := range bindings {
		for j := range bindings {
			if i == j {
				continue
			}
			if !bindings[j].parsed.HasPrefixOn(bindings[i].parsed, plat) {
				continue
			}
			winner, loser := i, j
			var msg string
			if isBuiltinBindingSource(bindings[i].Source) && !isBuiltinBindingSource(bindings[j].Source) {
				// User-defined multi-step sequences take precedence over built-in
				// 1-step defaults sharing the prefix chord.
				winner, loser = j, i
				msg = fmt.Sprintf("mode %q: sequence %s (%s -> %s) shadows %s (%s -> %s)",
					modeName,
					bindings[winner].Sequence, bindings[winner].Display, bindings[winner].Action,
					bindings[loser].Sequence, bindings[loser].Display, bindings[loser].Action,
				)
			} else {
				msg = fmt.Sprintf("mode %q: %s (%s -> %s) shadows sequence %s (%s -> %s)",
					modeName,
					bindings[winner].Sequence, bindings[winner].Display, bindings[winner].Action,
					bindings[loser].Sequence, bindings[loser].Display, bindings[loser].Action,
				)
			}
			*issues = append(*issues, Issue{
				Kind:     IssuePrefixConflict,
				Mode:     modeName,
				Sequence: bindings[winner].Sequence,
				Display:  bindings[winner].Display,
				OtherSeq: bindings[loser].Sequence,
				Actions:  []string{bindings[winner].Action, bindings[loser].Action},
				Source:   bindings[winner].Source,
				Message:  msg,
			})
			bindings[winner].Conflicts = append(bindings[winner].Conflicts,
				fmt.Sprintf("shadows %s (%s)", bindings[loser].Sequence, bindings[loser].Action))
			bindings[winner].ConflictDetails = append(bindings[winner].ConflictDetails, ConflictDetail{
				Kind:     ConflictShadows,
				Sequence: bindings[loser].Sequence,
				Actions:  []string{bindings[loser].Action},
			})
			bindings[loser].Conflicts = append(bindings[loser].Conflicts,
				fmt.Sprintf("shadowed by %s (%s)", bindings[winner].Sequence, bindings[winner].Action))
			bindings[loser].ConflictDetails = append(bindings[loser].ConflictDetails, ConflictDetail{
				Kind:     ConflictShadowedBy,
				Sequence: bindings[winner].Sequence,
				Actions:  []string{bindings[winner].Action},
			})
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	if len(m) == 0 {
		return nil
	}
	keys := slices.Collect(maps.Keys(m))
	slices.SortFunc(keys, cmp.Compare)
	return keys
}
