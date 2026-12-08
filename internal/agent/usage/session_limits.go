package usage

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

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

// AccountEnvKeys lists the non-secret environment variables that identify
// which account and endpoint an agent session targets. Callers can copy only
// these keys when forwarding session rate limits to Collector.
var AccountEnvKeys = []string{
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

// apiKeyEnvKeys are, by agent, the variables that have it bill an API key
// instead of the account it is signed in to.
var apiKeyEnvKeys = map[string][]string{
	"claude": {"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"},
	"codex":  {"OPENAI_API_KEY", "CODEX_API_KEY"},
}

// APIKeyOverride returns which variable of env, the environment an agent's
// configuration or profile gives it, has agentName bill an API key rather
// than its signed-in account, or "" for none: the account's quota is then
// not what the agent spends. The daemon's own environment is not read: an
// agent inherits it, but Claude Code asks before it uses a key from there,
// and mako's own text features read the same variables.
func APIKeyOverride(agentName string, env map[string]string) string {
	for _, k := range apiKeyEnvKeys[agentName] {
		if strings.TrimSpace(env[k]) != "" {
			return k
		}
	}
	return ""
}

// accountKeyHash returns a deterministic hash identifying the account (agent +
// relevant home/config/endpoint env vars) independent of binary path or
// diagnostic notes, so live session limits match AccountUsage specs safely.
func accountKeyHash(agentName string, env map[string]string) string {
	var b strings.Builder
	b.WriteString(agentName)
	for _, k := range AccountEnvKeys {
		b.WriteByte('\x00')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(envLookup(env, k))
	}
	return sha256Hex(b.String())
}

// RecordSessionLimits ingests real-time rate-limit windows reported by a live
// local agent session (e.g. Claude/Agy statusLine hooks or Codex app-server).
// Observations are keyed by (agentName, account env) so custom endpoints,
// alternate homes, or isolated profiles never pollute the default account.
func (c *Collector) RecordSessionLimits(agentName string, env map[string]string, limits []*protocol.RateLimit) {
	if !isSupportedUsageAgent(agentName) || len(limits) == 0 || usesCustomEndpoint(agentName, env) {
		return
	}
	valid := sanitizeSessionLimits(limits)
	if len(valid) == 0 {
		return
	}

	acctHash := accountKeyHash(agentName, env)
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
