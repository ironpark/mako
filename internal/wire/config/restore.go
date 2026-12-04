package config

import (
	"maps"
	"slices"
	"strings"
)

// RestoreFlagAction determines how a matched command-line flag is handled when
// automatically resuming a program across daemon restarts.
type RestoreFlagAction string

const (
	// RestoreFlagKeep preserves the flag on resume.
	RestoreFlagKeep RestoreFlagAction = "keep"
	// RestoreFlagDrop strips the flag (and its value, when configured in
	// FlagValues) before resuming the program.
	RestoreFlagDrop RestoreFlagAction = "drop"
	// RestoreFlagRefuse refuses to auto-resume the program if the flag is
	// present, falling back cleanly instead of executing it.
	RestoreFlagRefuse RestoreFlagAction = "refuse"
)

// Restore configures automatic session and trusted program restoration across
// daemon restarts. Restoration is fail-closed by default: Enabled must be true
// and only programs matching a declarative trust rule are resumed.
type Restore struct {
	// Enabled turns on automatic session restoration on daemon startup.
	// When false (the default), persisted sessions remain stopped until
	// attached.
	Enabled bool `json:"enabled,omitempty"`
	// Rules declare which programs may be automatically resumed, scoped by
	// directory and flag policy. Evaluated in order; fail-closed if no rule
	// matches.
	Rules []RestoreRule `json:"rules,omitempty"`
}

// RestoreRule declares a trust policy for resuming a specific program.
type RestoreRule struct {
	// Program matches the executable basename (e.g. "nvim", "claude", "ssh",
	// "htop") or an explicit path / glob pattern. Required.
	Program string `json:"program"`
	// Directories restricts this rule to sessions whose effective working
	// directory matches at least one entry (supports ~ expansion, directory
	// prefix, and glob patterns including **). Empty matches any directory.
	Directories []string `json:"directories,omitempty"`
	// DetectForeground opts this program into foreground-process detection so
	// non-OSC-7577 tools (such as ssh or htop) can be captured on shutdown and
	// resumed on restart. False by default (opt-in only).
	DetectForeground bool `json:"detect_foreground,omitempty"`
	// Flags maps flag names (e.g. "--dangerously-skip-permissions", "-A") or
	// exact flag=value pairs to a keep, drop, or refuse action.
	Flags map[string]RestoreFlagAction `json:"flags,omitempty"`
	// FlagValues marks flags that consume the following argv token as their
	// value (e.g. "--permission-mode": true or "-o": true) so dropping the
	// flag also drops its separate value argument and keeping it does not
	// misclassify the value as another flag.
	FlagValues map[string]bool `json:"flag_values,omitempty"`
	// DefaultFlagPolicy sets the action for flags not listed in Flags.
	// Empty defaults to RestoreFlagKeep. Set to RestoreFlagDrop or
	// RestoreFlagRefuse for strict allowlist mode.
	DefaultFlagPolicy RestoreFlagAction `json:"default_flag_policy,omitempty"`
	// MaxPositionals, when non-nil, limits the number of positional arguments
	// permitted on resume (for example, 1 for ssh host-only without a remote
	// command, or 0 for no positional arguments).
	MaxPositionals *int `json:"max_positionals,omitempty"`
}

// IsZero reports whether r has no configured fields.
func (r Restore) IsZero() bool {
	return !r.Enabled && len(r.Rules) == 0
}

// Clone returns a deep copy of r.
func (r Restore) Clone() Restore {
	out := Restore{Enabled: r.Enabled}
	if len(r.Rules) > 0 {
		out.Rules = make([]RestoreRule, len(r.Rules))
		for i, rule := range r.Rules {
			out.Rules[i] = rule.Clone()
		}
	}
	return out
}

// Clone returns a deep copy of rule.
func (rule RestoreRule) Clone() RestoreRule {
	var maxPos *int
	if rule.MaxPositionals != nil {
		v := *rule.MaxPositionals
		maxPos = &v
	}
	return RestoreRule{
		Program:           rule.Program,
		Directories:       slices.Clone(rule.Directories),
		DetectForeground:  rule.DetectForeground,
		Flags:             maps.Clone(rule.Flags),
		FlagValues:        maps.Clone(rule.FlagValues),
		DefaultFlagPolicy: rule.DefaultFlagPolicy,
		MaxPositionals:    maxPos,
	}
}

// NormalizeFlagAction normalizes an action string; empty defaults to keep.
func NormalizeFlagAction(action RestoreFlagAction) (RestoreFlagAction, bool) {
	switch RestoreFlagAction(strings.ToLower(strings.TrimSpace(string(action)))) {
	case "", RestoreFlagKeep:
		return RestoreFlagKeep, true
	case RestoreFlagDrop:
		return RestoreFlagDrop, true
	case RestoreFlagRefuse:
		return RestoreFlagRefuse, true
	default:
		return "", false
	}
}
