package usage

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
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
	limits            []*protocol.RateLimit
	observedAt        time.Time
	providerAccountID string
}

// providerAccountMismatch reports whether two non-empty provider account IDs
// disagree, preventing cross-account rate-limit overlays on a shared home dir.
func providerAccountMismatch(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	return a != "" && b != "" && a != b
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
// Codex has none: its TUI and app-server do not sign in with OPENAI_API_KEY
// or CODEX_API_KEY.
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
// environment that picks its home and endpoint, and the API key variable,
// if any, it may bill instead. Sessions of one account share their live
// rate-limit observations, and no other's. It holds nothing secret: a hash
// (or daemon-keyed HMAC for CODEX_ACCESS_TOKEN), a key's name (never its
// value), and an optional non-secret provider account ID.
type Account struct {
	Agent             string `json:"agent"`
	Hash              string `json:"hash"`
	Custom            bool   `json:"custom,omitempty"`              // a custom endpoint: no account quota
	APIKey            string `json:"api_key,omitempty"`             // apiKeyEnv's name, not the key
	ProviderAccountID string `json:"provider_account_id,omitempty"` // non-secret e.g. Codex chatgptAccountId
	NoAccount         bool   `json:"no_account,omitempty"`          // confirmed non-attributable (e.g. API key / external provider / signed out)
	Pending           bool   `json:"pending,omitempty"`             // awaiting initial session auth verification
}

// Attributable reports whether live session rate limits for a may be recorded.
func (a Account) Attributable() bool {
	return isSupportedUsageAgent(a.Agent) && a.Hash != "" && !a.Custom && !a.NoAccount && !a.Pending
}

// WithCodexAuth returns a copy of a updated with Codex's resolved EffectiveAuth.
func (a Account) WithCodexAuth(auth appserver.EffectiveAuth) Account {
	if auth.IsChatGPT() && !a.Custom {
		a.NoAccount = false
		a.Pending = false
		a.ProviderAccountID = strings.TrimSpace(auth.ChatGPTAccountID)
		return a
	}
	return a.WithNoAccount()
}

// WithNoAccount marks a as confirmed non-attributable (e.g. API key, external provider, signed out).
func (a Account) WithNoAccount() Account {
	a.NoAccount = true
	a.Pending = false
	a.ProviderAccountID = ""
	return a
}

// WithPending marks a as awaiting initial session-scoped auth resolution.
func (a Account) WithPending() Account {
	a.Pending = true
	a.NoAccount = false
	a.ProviderAccountID = ""
	return a
}

// AccountOf is the account agentName, launched with env (its configured or
// session overrides), spends, as the environment says it now.
// Prefer (*Collector).AccountOf / AccountOfCommand / AccountOfSpec when a
// Collector is available so CODEX_ACCESS_TOKEN uses the daemon's persisted HMAC key.
func AccountOf(agentName string, env map[string]string) Account {
	return accountOfWithKey(agentName, env, nil, nil, processEphemeralHMACKey())
}

// AccountOf returns the Account for agentName and env using c's daemon-local HMAC key.
func (c *Collector) AccountOf(agentName string, env map[string]string) Account {
	return accountOfWithKey(agentName, env, nil, nil, c.getHMACKey())
}

// AccountOfCommand returns the Account for agentName, env, and resolved CLI command/args
// using c's daemon-local HMAC key.
func (c *Collector) AccountOfCommand(agentName string, env map[string]string, command, args []string) Account {
	return accountOfWithKey(agentName, env, command, args, c.getHMACKey())
}

// AccountOfSpec returns the Account for spec using c's daemon-local HMAC key.
func (c *Collector) AccountOfSpec(spec AgentSpec) Account {
	return accountOfWithKey(spec.Name, spec.Env, specCommand(spec), spec.Args, c.getHMACKey())
}

func accountOfWithKey(agentName string, env map[string]string, command, args []string, hmacKey []byte) Account {
	a := Account{Agent: agentName, Custom: usesCustomEndpoint(agentName, env), APIKey: apiKeyEnv(agentName, env)}
	var b strings.Builder
	b.WriteString(agentName)
	for _, k := range accountEnvKeys {
		b.WriteByte('\x00')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(envLookup(env, k))
	}
	// An account without an API key, CODEX_ACCESS_TOKEN, or auth-affecting CLI
	// flags hashes identically to c4598df3, so persisted caches stay valid.
	if a.APIKey != "" {
		b.WriteString("\x00api-key=")
		b.WriteString(a.APIKey)
	}
	if agentName == "codex" {
		if tok := envLookup(env, "CODEX_ACCESS_TOKEN"); tok != "" {
			b.WriteString("\x00codex-access-token=")
			b.WriteString(codexAccessTokenHMAC(hmacKey, tok))
		}
		if flagsKey := appserver.EffectiveAuthFlagsKey(command, args, env); flagsKey != "" {
			b.WriteString("\x00codex-flags=")
			b.WriteString(flagsKey)
		}
	}
	a.Hash = sha256Hex(b.String())
	return a
}

// UsesSelfReportedAuth reports whether agentName's usage attribution must come
// from the agent process's own effective auth rather than mako's file heuristics.
func UsesSelfReportedAuth(agentName string) bool {
	return agentName == "codex"
}

// KeepsLaunchAccount reports whether a session of agentName keeps its launch
// account with its core (Encode) so a restarted daemon attributes to the
// session's launch account rather than rebuilding from the daemon's own env,
// and fails closed when an older core kept none.
func KeepsLaunchAccount(agentName string) bool {
	return len(apiKeyEnvKeys[agentName]) > 0 || UsesSelfReportedAuth(agentName)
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
// another account.
func (c *Collector) RecordSessionLimits(acct Account, limits []*protocol.RateLimit) {
	if !acct.Attributable() || len(limits) == 0 {
		return
	}
	valid := sanitizeSessionLimits(limits)
	if len(valid) == 0 {
		return
	}

	acctHash := acct.Hash
	provID := strings.TrimSpace(acct.ProviderAccountID)
	now := c.now()
	ttl := c.cacheTTL()

	c.mu.Lock()
	c.ensureLoadedLocked()
	if c.sessionLimits == nil {
		c.sessionLimits = map[string]sessionLimitObs{}
	}
	prev := c.sessionLimits[acctHash]
	if provID != "" {
		if byProv := c.sessionLimitsByProv[acctHash]; byProv != nil {
			if pObs, ok := byProv[provID]; ok {
				prev = pObs
			}
		}
	}
	var prevLimits []*protocol.RateLimit
	effectiveProvID := provID
	if !providerAccountMismatch(prev.providerAccountID, provID) {
		prevLimits = prev.limits
		if effectiveProvID == "" {
			effectiveProvID = prev.providerAccountID
		}
	}
	merged := mergeRateLimits(prevLimits, valid, now)
	obs := sessionLimitObs{
		limits:            merged,
		observedAt:        now,
		providerAccountID: effectiveProvID,
	}
	c.sessionLimits[acctHash] = obs
	if provID != "" {
		if c.sessionLimitsByProv == nil {
			c.sessionLimitsByProv = map[string]map[string]sessionLimitObs{}
		}
		byProv := c.sessionLimitsByProv[acctHash]
		if byProv == nil {
			byProv = map[string]sessionLimitObs{}
			c.sessionLimitsByProv[acctHash] = byProv
		}
		if len(byProv) >= 8 {
			if _, exists := byProv[provID]; !exists {
				var oldestKey string
				var oldestTime time.Time
				for k, v := range byProv {
					if oldestKey == "" || v.observedAt.Before(oldestTime) {
						oldestKey, oldestTime = k, v.observedAt
					}
				}
				if oldestKey != "" {
					delete(byProv, oldestKey)
				}
			}
		}
		byProv[provID] = obs
	}

	// Propagate fresher windows into any matching cached snapshots so active
	// sessions keep AccountUsage real-time without extra upstream polling,
	// unless the cached entry belongs to a different ProviderAccountID.
	updatedCache := false
	for keyHash, entry := range c.cache {
		if entry.accountKeyHash != acctHash || entry.lastGood == nil {
			continue
		}
		if providerAccountMismatch(entry.providerAccountID, obs.providerAccountID) {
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

// sessionLimitObsLocked returns the latest live-session observation matching
// acctHash and wantProviderID, consulting per-provider buckets first so a
// stale session from a different ChatGPT account on the same CODEX_HOME can
// neither pollute nor evict the active account's live observations.
// Caller must hold c.mu.
func (c *Collector) sessionLimitObsLocked(acctHash, wantProviderID string) (sessionLimitObs, bool) {
	wantProviderID = strings.TrimSpace(wantProviderID)
	if wantProviderID != "" {
		if byProv := c.sessionLimitsByProv[acctHash]; byProv != nil {
			if obs, ok := byProv[wantProviderID]; ok {
				return obs, true
			}
		}
	}
	obs, ok := c.sessionLimits[acctHash]
	if !ok || providerAccountMismatch(wantProviderID, obs.providerAccountID) {
		return sessionLimitObs{}, false
	}
	return obs, true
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
