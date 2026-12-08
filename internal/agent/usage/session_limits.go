package usage

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	// maxOverlayRefreshAge bounds how long live session limits can keep an
	// existing API snapshot fresh without re-querying upstream for Plan,
	// Credits, and scoped/grouped buckets that statusLine does not report.
	maxOverlayRefreshAge = 15 * time.Minute

	// sessionDiskSaveInterval throttles disk flushes triggered by frequent
	// live session statusLine updates.
	sessionDiskSaveInterval = 30 * time.Second
)

// accountEnvKeys lists the non-secret environment variables that identify
// which account and endpoint an agent session targets.
var accountEnvKeys = []string{
	"HOME", "USERPROFILE", "USER",
	"CLAUDE_CONFIG_DIR", "ANTHROPIC_BASE_URL", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX",
	"CODEX_HOME", "OPENAI_BASE_URL",
	"ANTIGRAVITY_HOME",
}

type sessionLimitObs struct {
	limits     []*protocol.RateLimit
	observedAt time.Time
}

func isSupportedUsageAgent(name string) bool {
	switch name {
	case "claude", "codex", "agy":
		return true
	default:
		return false
	}
}

func usesCustomEndpoint(agentName string, env map[string]string) bool {
	switch agentName {
	case "claude":
		if base := strings.TrimRight(envLookup(env, "ANTHROPIC_BASE_URL"), "/"); base != "" && base != "https://api.anthropic.com" {
			return true
		}
		return envEnabled(envLookup(env, "CLAUDE_CODE_USE_BEDROCK")) || envEnabled(envLookup(env, "CLAUDE_CODE_USE_VERTEX"))
	case "codex":
		return envLookup(env, "OPENAI_BASE_URL") != ""
	default:
		return false
	}
}

// apiKeyEnvKeys are, by agent, the variables of its environment that can
// have it bill an API key instead of the account it is signed in to. Claude
// Code uses one only once the user approves it, and remembers that answer
// where mako does not read it, so a key there means "may", never "does".
// Codex has none: its TUI and app-server load auth with
// enable_codex_api_key_env off and never read OPENAI_API_KEY (codex-rs
// login/src/auth/manager.rs, load_auth, rust-v0.174.0); Codex itself says
// how it signs in (codexAuthOf).
var apiKeyEnvKeys = map[string][]string{
	"claude": {"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"},
}

// apiKeyEnv returns which of agentName's API key variables the agent is
// launched with, or "": env, its configured or session overrides, read as
// the agent gets them (agent.LookupChildEnv), so an explicit empty override
// unsets an inherited key. Only the name is ever kept, never the value.
func apiKeyEnv(agentName string, env map[string]string) string {
	for _, k := range apiKeyEnvKeys[agentName] {
		if strings.TrimSpace(agent.LookupChildEnv(env, k)) != "" {
			return k
		}
	}
	return ""
}

// mayBillAPIKeyNote is the caveat on the usage of an account whose agent is
// launched with an API key it may bill instead.
func mayBillAPIKeyNote(key string) string {
	return "May be billed to " + key + " instead of this account"
}

// Account identifies whose quota an agent's sessions spend: the agent, the
// environment that picks its home and endpoint, the API key variable, if
// any, it may bill instead, and, for a Codex session, whether its process
// signs in without a ChatGPT account (WithCodexSignIn). Sessions of one
// account share their live rate-limit observations, and no other's. It
// holds nothing secret, a hash of the environment, never its values, and a
// key's name, never the key, so it is persisted with a session's core
// (Encode) to report to the same account after a daemon restart. How
// Codex signs in is not: it is asked again of the process then.
type Account struct {
	Agent     string `json:"agent"`
	Hash      string `json:"hash"`
	Custom    bool   `json:"custom,omitempty"`  // a custom endpoint: no account quota
	APIKey    string `json:"api_key,omitempty"` // apiKeyEnv's name, not the key
	NoAccount bool   `json:"-"`
}

// AccountOf is the account agentName, launched with env (its configured or
// session overrides), spends, as the environment says it now.
func AccountOf(agentName string, env map[string]string) Account {
	a := Account{Agent: agentName, Custom: usesCustomEndpoint(agentName, env), APIKey: apiKeyEnv(agentName, env)}
	var b strings.Builder
	b.WriteString(agentName)
	for _, k := range accountEnvKeys {
		b.WriteByte('\x00')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(envLookup(env, k))
	}
	// An account without an API key hashes as it did before keys were told
	// apart, so persisted caches stay valid.
	if a.APIKey != "" {
		b.WriteString("\x00api-key=")
		b.WriteString(a.APIKey)
	}
	a.Hash = sha256Hex(b.String())
	return a
}

// WithCodexSignIn is a, a Codex account, as signIn, what the Codex process
// a session's limits come from says it signs in with: one signed in without
// a ChatGPT account has no plan quota to record limits to. A session keeps
// what its process said, so a limit it reports late never lands on an
// account its home has switched sign-in for since.
func (a Account) WithCodexSignIn(signIn CodexSignIn) Account {
	if a.Agent == "codex" {
		a.NoAccount = signIn.NoAccount
	}
	return a
}

// Encode is a's persisted form.
func (a Account) Encode() string {
	b, _ := json.Marshal(a)
	return string(b)
}

// ParseAccount reads an Account Encode wrote; ok is false for none.
func ParseAccount(s string) (a Account, ok bool) {
	if s == "" || json.Unmarshal([]byte(s), &a) != nil || a.Agent == "" || a.Hash == "" {
		return Account{}, false
	}
	return a, true
}

// RecordSessionLimits ingests real-time rate-limit windows reported by a live
// local agent session (e.g. Claude/Agy statusLine hooks or Codex app-server).
// Observations are keyed by account so custom endpoints, alternate homes,
// isolated profiles, or sessions that may bill an API key never pollute
// another account; a session of no account quota records none.
func (c *Collector) RecordSessionLimits(acct Account, limits []*protocol.RateLimit) {
	if !isSupportedUsageAgent(acct.Agent) || len(limits) == 0 || acct.Custom || acct.NoAccount {
		return
	}
	valid := sanitizeSessionLimits(limits)
	if len(valid) == 0 {
		return
	}

	acctHash := acct.Hash
	now := c.now()
	ttl := c.cacheTTL()

	c.mu.Lock()
	c.ensureLoadedLocked()
	if c.sessionLimits == nil {
		c.sessionLimits = map[string]sessionLimitObs{}
	}
	merged := mergeRateLimits(c.sessionLimits[acctHash].limits, valid, now)
	obs := sessionLimitObs{limits: merged, observedAt: now}
	c.sessionLimits[acctHash] = obs

	// Propagate fresher windows into any matching cached snapshots so active
	// sessions keep AccountUsage real-time without extra upstream polling.
	updatedCache := false
	for keyHash, entry := range c.cache {
		if entry.accountKeyHash != acctHash || entry.lastGood == nil {
			continue
		}
		if overlaySessionLimits(entry.lastGood, obs) {
			entry.lastGoodAt = now
			if entry.usage != nil && entry.usage.GetStatus() == "available" {
				overlaySessionLimits(entry.usage, obs)
				if entry.apiFetchedAt.IsZero() || now.Sub(entry.apiFetchedAt) < maxOverlayRefreshAge {
					if ext := now.Add(ttl); ext.After(entry.expiresAt) {
						entry.expiresAt = ext
					}
				}
			}
			c.cache[keyHash] = entry
			updatedCache = true
		}
	}

	var diskBytes []byte
	var shouldSave bool
	if updatedCache && c.CachePath != "" && (c.lastDiskSave.IsZero() || now.Sub(c.lastDiskSave) >= sessionDiskSaveInterval) {
		diskBytes, shouldSave = c.snapshotDiskLocked(now)
	}
	c.mu.Unlock()

	if shouldSave {
		c.writeDisk(diskBytes)
	}
}

func sanitizeSessionLimits(limits []*protocol.RateLimit) []*protocol.RateLimit {
	var out []*protocol.RateLimit
	for _, rl := range limits {
		if rl == nil || rl.GetMinutes() <= 0 {
			continue
		}
		out = append(out, &protocol.RateLimit{
			Minutes: rl.GetMinutes(),
			Used:    clampPct(rl.GetUsed()),
			Resets:  rl.GetResets(),
		})
	}
	return out
}

func mergeRateLimits(prev, incoming []*protocol.RateLimit, now time.Time) []*protocol.RateLimit {
	byMin := make(map[int64]*protocol.RateLimit, len(prev)+len(incoming))
	nowUnix := now.Unix()
	for _, rl := range prev {
		if rl == nil || rl.GetMinutes() <= 0 {
			continue
		}
		if rl.GetResets() > 0 && rl.GetResets() <= nowUnix {
			continue
		}
		byMin[rl.GetMinutes()] = proto.CloneOf(rl)
	}
	for _, rl := range incoming {
		byMin[rl.GetMinutes()] = proto.CloneOf(rl)
	}
	mins := make([]int64, 0, len(byMin))
	for m := range byMin {
		mins = append(mins, m)
	}
	slices.Sort(mins)
	out := make([]*protocol.RateLimit, 0, len(mins))
	for _, m := range mins {
		out = append(out, byMin[m])
	}
	return out
}

// overlaySessionLimits updates matching top-level AccountLimit windows (same
// Minutes and empty Group) in target using obs when obs is at least as fresh
// as target.FetchedAt. Returns true if target was updated.
func overlaySessionLimits(target *protocol.AgentAccountUsage, obs sessionLimitObs) bool {
	if target == nil || len(obs.limits) == 0 || obs.observedAt.IsZero() {
		return false
	}
	obsUnix := obs.observedAt.Unix()
	if target.GetFetchedAt() > obsUnix {
		return false
	}

	byMin := make(map[int64]*protocol.RateLimit, len(obs.limits))
	for _, rl := range obs.limits {
		if rl != nil && rl.GetMinutes() > 0 {
			byMin[rl.GetMinutes()] = rl
		}
	}
	if len(byMin) == 0 {
		return false
	}

	matched := make(map[int64]bool, len(byMin))
	changed := false
	for _, lim := range target.GetLimits() {
		if lim.GetGroup() != "" || lim.GetDisabled() {
			continue
		}
		rl, ok := byMin[lim.GetMinutes()]
		if !ok {
			continue
		}
		lim.Used = clampPct(rl.GetUsed())
		if rl.GetResets() > 0 {
			lim.Resets = rl.GetResets()
		}
		matched[lim.GetMinutes()] = true
		changed = true
	}

	// Only append missing standard windows when target has top-level windows
	// (e.g. Claude/Codex) rather than purely grouped buckets (like Agy's
	// per-model groups where statusLine cannot attribute to a specific group).
	hasTopLevel := false
	for _, lim := range target.GetLimits() {
		if lim.GetGroup() == "" {
			hasTopLevel = true
			break
		}
	}
	if hasTopLevel {
		for _, rl := range obs.limits {
			if matched[rl.GetMinutes()] {
				continue
			}
			target.Limits = append(target.Limits, accountLimitFromRateLimit(rl))
			changed = true
		}
	}

	if changed {
		target.FetchedAt = obsUnix
	}
	return changed
}

func synthesizeFromSessionLimits(agentName string, obs sessionLimitObs, detail string) *protocol.AgentAccountUsage {
	if len(obs.limits) == 0 {
		return nil
	}
	limits := make([]*protocol.AccountLimit, 0, len(obs.limits))
	for _, rl := range obs.limits {
		limits = append(limits, accountLimitFromRateLimit(rl))
	}
	return &protocol.AgentAccountUsage{
		Agent:     agentName,
		Status:    "available",
		Detail:    detail,
		Limits:    limits,
		FetchedAt: obs.observedAt.Unix(),
	}
}

func accountLimitFromRateLimit(rl *protocol.RateLimit) *protocol.AccountLimit {
	id, label := rateLimitIDLabel(rl.GetMinutes())
	return &protocol.AccountLimit{
		Id:      id,
		Label:   label,
		Minutes: rl.GetMinutes(),
		Used:    clampPct(rl.GetUsed()),
		Resets:  rl.GetResets(),
	}
}

func rateLimitIDLabel(mins int64) (string, string) {
	switch {
	case mins == 5*60:
		return "five_hour", "5h"
	case mins >= 6*24*60 && mins <= 8*24*60:
		return "weekly", "Weekly"
	case mins > 0 && mins%60 == 0 && mins < 24*60:
		h := mins / 60
		return fmt.Sprintf("%dh", h), fmt.Sprintf("%dh", h)
	case mins > 0 && mins%(24*60) == 0:
		d := mins / (24 * 60)
		return fmt.Sprintf("%dd", d), fmt.Sprintf("%dd", d)
	case mins > 0:
		return fmt.Sprintf("%dm", mins), fmt.Sprintf("%dm", mins)
	default:
		return "limit", "Limit"
	}
}
