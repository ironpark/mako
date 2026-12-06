package policy

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// PreToolVerdict is the pure fail-closed verdict of evaluating Mako policy
// rules against a synchronous PreTool hook call.
type PreToolVerdict int

const (
	// VerdictPass delegates to the agent's own permission mode without
	// interference (no rule matched and no load error, or interactive tool).
	VerdictPass PreToolVerdict = iota
	// VerdictAllow explicitly auto-allows the tool call (matched an allow rule
	// with no rule-loading error).
	VerdictAllow
	// VerdictDeny explicitly blocks the tool call (matched a deny rule; takes
	// highest precedence even if another rule file failed to load).
	VerdictDeny
	// VerdictFallback fails closed because policy files could not be safely
	// loaded/validated and no explicit deny matched.
	VerdictFallback
)

func (v PreToolVerdict) String() string {
	switch v {
	case VerdictPass:
		return "pass"
	case VerdictAllow:
		return "allow"
	case VerdictDeny:
		return "deny"
	case VerdictFallback:
		return "fallback"
	default:
		return fmt.Sprintf("PreToolVerdict(%d)", int(v))
	}
}

// IsInteractive reports whether kind is an interactive user prompt tool
// (questions, plan exit, layouts, templates) that policy rules never decide.
func IsInteractive(kind string) bool {
	return interactive(kind)
}

// DecidePreTool maps a policy evaluation result to a fail-closed PreToolVerdict.
//
// Precedence:
//  1. Interactive tools always pass through to the agent's interactive UI.
//  2. Explicit ActionDeny always denies (even if another rule file errored).
//  3. Any rule load/validation error fails closed with VerdictFallback.
//  4. Explicit ActionAllow allows.
//  5. Unmatched normal calls pass through to the agent's default mode.
func DecidePreTool(dec Decision, evalErr error, isInteractive bool) PreToolVerdict {
	if isInteractive {
		return VerdictPass
	}
	if dec.Matched && dec.Action == ActionDeny {
		return VerdictDeny
	}
	if evalErr != nil {
		return VerdictFallback
	}
	if dec.Matched && dec.Action == ActionAllow {
		return VerdictAllow
	}
	return VerdictPass
}

// HasActiveDenyRules reports whether any enabled ActionDeny rule in configDir
// or projectDir applies to agentName, along with any load/validation error.
// Callers enforcing fail-closed hook installation should treat either true or
// a non-nil error as requiring hook enforcement.
func HasActiveDenyRules(configDir, projectDir, agentName string) (bool, error) {
	globalRules, gerr := LoadRules(configDir)
	projectRules, perr := LoadProjectDenyRules(projectDir)
	errs := []error{gerr, perr}
	for _, r := range globalRules {
		if err := r.Validate(); err != nil && r.Enabled {
			errs = append(errs, fmt.Errorf("policy: rule %q of %s: %w", r.ID, policiesFileName, err))
		}
	}
	call := Call{Agent: agentName}
	for _, r := range slices.Concat(globalRules, projectRules) {
		if !r.Enabled || r.Action != ActionDeny || r.Validate() != nil {
			continue
		}
		if agentMatches(r, call) {
			return true, errors.Join(errs...)
		}
	}
	return false, errors.Join(errs...)
}

const defaultAllowCoalesceWindow = 30 * time.Second

type allowCoalesceKey struct {
	sessionID string
	ruleID    string
}

type allowCoalesceState struct {
	lastLogged time.Time
	suppressed int
	ruleName   string
	agent      string
	lastTool   string
	lastDetail string
}

// SuppressedSummary reports coalesced ActionAllow hits pending flush when a
// session closes before the coalesce window elapses.
type SuppressedSummary struct {
	Session    string
	RuleID     string
	RuleName   string
	Agent      string
	Tool       string
	Detail     string
	Suppressed int
}

// AllowCoalescer coalesces high-frequency PreTool ActionAllow audit writes per
// (sessionID, ruleID) so broad read/search allow rules do not serialize hooks
// on disk rewrites or evict ActionDeny entries from the audit ring.
type AllowCoalescer struct {
	mu      sync.Mutex
	window  time.Duration
	entries map[allowCoalesceKey]*allowCoalesceState
}

// NewAllowCoalescer creates a coalescer with the given summary window.
// If window <= 0, defaultAllowCoalesceWindow (30s) is used.
func NewAllowCoalescer(window time.Duration) *AllowCoalescer {
	if window <= 0 {
		window = defaultAllowCoalesceWindow
	}
	return &AllowCoalescer{
		window:  window,
		entries: map[allowCoalesceKey]*allowCoalesceState{},
	}
}

// Record records an ActionAllow match for (sessionID, ruleID) at now.
// It returns logNow=true on the first hit and whenever the coalesce window has
// elapsed (with suppressed reporting how many matches were coalesced since the
// previous audit write).
func (c *AllowCoalescer) Record(sessionID, ruleID string, now time.Time) (logNow bool, suppressed int) {
	return c.RecordMeta(sessionID, ruleID, "", "", "", "", now)
}

// RecordMeta records an ActionAllow match along with rule/tool metadata so
// DropSession can flush any suppressed hit summary when the session ends.
func (c *AllowCoalescer) RecordMeta(sessionID, ruleID, ruleName, agentName, tool, detail string, now time.Time) (logNow bool, suppressed int) {
	if c == nil {
		return true, 0
	}
	if now.IsZero() {
		now = time.Now()
	}
	key := allowCoalesceKey{sessionID: sessionID, ruleID: ruleID}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[allowCoalesceKey]*allowCoalesceState{}
	}
	st, ok := c.entries[key]
	if !ok {
		c.entries[key] = &allowCoalesceState{
			lastLogged: now,
			ruleName:   ruleName,
			agent:      agentName,
			lastTool:   tool,
			lastDetail: detail,
		}
		return true, 0
	}
	if ruleName != "" {
		st.ruleName = ruleName
	}
	if agentName != "" {
		st.agent = agentName
	}
	if tool != "" {
		st.lastTool = tool
	}
	if detail != "" {
		st.lastDetail = detail
	}
	if now.Sub(st.lastLogged) < c.window {
		st.suppressed++
		return false, 0
	}
	sup := st.suppressed
	st.lastLogged = now
	st.suppressed = 0
	return true, sup
}

// Len reports the number of tracked (session, rule) entries currently held.
func (c *AllowCoalescer) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// DropSession removes coalescing state for a closed session and returns any
// pending suppressed summaries so callers can flush them to the audit log.
func (c *AllowCoalescer) DropSession(sessionID string) []SuppressedSummary {
	if c == nil || sessionID == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var flushed []SuppressedSummary
	for k, st := range c.entries {
		if k.sessionID != sessionID {
			continue
		}
		if st.suppressed > 0 {
			flushed = append(flushed, SuppressedSummary{
				Session:    k.sessionID,
				RuleID:     k.ruleID,
				RuleName:   st.ruleName,
				Agent:      st.agent,
				Tool:       st.lastTool,
				Detail:     st.lastDetail,
				Suppressed: st.suppressed,
			})
		}
		delete(c.entries, k)
	}
	slices.SortFunc(flushed, func(a, b SuppressedSummary) int {
		if a.RuleID < b.RuleID {
			return -1
		}
		if a.RuleID > b.RuleID {
			return 1
		}
		return 0
	})
	return flushed
}
