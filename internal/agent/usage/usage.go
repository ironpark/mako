// Package usage collects session-independent account quota and rate-limit
// snapshots for installed agents (claude, codex, agy).
package usage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	defaultCacheTTL      = 2 * time.Minute
	defaultErrorCacheTTL = 30 * time.Second
	defaultHTTPTimeout   = 15 * time.Second
	defaultFetchTimeout  = 25 * time.Second
)

// AgentSpec describes one installed agent whose account quota should be queried.
type AgentSpec struct {
	Name       string            // "claude", "codex", "agy"
	Program    string            // resolved binary path (empty if not found)
	Env        map[string]string // effective environment overrides for the agent
	SignInNote string            // optional diagnostic explaining where sign-in credentials live
}

type cacheEntry struct {
	accountKeyHash string
	usage          *protocol.AgentAccountUsage
	expiresAt      time.Time
	lastGood       *protocol.AgentAccountUsage // last clean "available" snapshot
	lastGoodAt     time.Time
	apiFetchedAt   time.Time // last time an upstream API/CLI call returned "available"
}

type inflightCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	res     *protocol.AgentAccountUsage
}

// Collector queries and caches account-level usage across agents.
type Collector struct {
	HTTPClient         *http.Client
	CacheTTL           time.Duration
	MaxStaleAge        time.Duration
	CachePath          string // optional path for 0600 disk-persisted cache
	Now                func() time.Time
	RunCommand         func(ctx context.Context, bin string, args []string, env map[string]string) ([]byte, error)
	ReadClaudeKeychain func(ctx context.Context, service, account string) (string, error)
	// CodexLoginStatus, if set, stands in for running `program login status`
	// and returns what it prints.
	CodexLoginStatus func(ctx context.Context, program string, env map[string]string) (string, error)
	ClaudeEndpoint   string
	CodexEndpoint    string

	mu                 sync.Mutex
	codexSignIns       map[string]codexSignInEntry
	diskLoaded         bool
	lastDiskSave       time.Time
	cache              map[string]cacheEntry
	claudeLimitedUntil map[string]time.Time
	sessionLimits      map[string]sessionLimitObs
	inflight           map[string]*inflightCall

	saveMu sync.Mutex // serializes disk writes outside mu
}

// NewCollector returns a Collector with default HTTP timeouts and cache TTL.
func NewCollector() *Collector {
	return &Collector{
		HTTPClient:  &http.Client{Timeout: defaultHTTPTimeout},
		CacheTTL:    defaultCacheTTL,
		MaxStaleAge: defaultMaxStaleAge,
		Now:         time.Now,
	}
}

func (c *Collector) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Collector) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: defaultHTTPTimeout}
}

func (c *Collector) cacheTTL() time.Duration {
	if c.CacheTTL > 0 {
		return c.CacheTTL
	}
	return defaultCacheTTL
}

func (c *Collector) runCommand(ctx context.Context, bin string, args []string, env map[string]string) ([]byte, error) {
	if c.RunCommand != nil {
		return c.RunCommand(ctx, bin, args, env)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = agent.BuildChildEnv(os.Environ(), env)
	return safeexec.Output(cmd)
}

// Collect queries all specified agents concurrently and returns their snapshots
// in the same order as specs.
func (c *Collector) Collect(ctx context.Context, specs []AgentSpec, refresh bool) *protocol.AccountUsage {
	results := make([]*protocol.AgentAccountUsage, len(specs))
	var wg sync.WaitGroup
	for i, spec := range specs {
		wg.Go(func() {
			results[i] = c.collectOne(ctx, spec, refresh)
		})
	}
	wg.Wait()

	out := &protocol.AccountUsage{Accounts: make([]*protocol.AgentAccountUsage, 0, len(results))}
	for _, r := range results {
		if r != nil {
			out.Accounts = append(out.Accounts, r)
		}
	}
	return out
}

func (c *Collector) collectOne(ctx context.Context, spec AgentSpec, refresh bool) *protocol.AgentAccountUsage {
	if !isSupportedUsageAgent(spec.Name) {
		return nil
	}
	acct := AccountOf(spec.Name, spec.Env)
	// Codex signed in without a ChatGPT account spends no plan quota: no
	// cached snapshot or live session of the account stands in for that.
	if spec.Name == "codex" && !acct.Custom {
		if signIn := c.CodexSignInOf(ctx, spec.Program, spec.Env); signIn.NoAccount {
			return &protocol.AgentAccountUsage{Agent: spec.Name, Status: "unavailable", Detail: signIn.detail(), FetchedAt: c.now().Unix()}
		}
	}
	res := c.collectAccount(ctx, spec, acct, refresh)
	if res != nil && acct.APIKey != "" {
		res.Detail = joinDetail(res.GetDetail(), mayBillAPIKeyNote(acct.APIKey))
	}
	return res
}

func joinDetail(a, b string) string {
	if a == "" {
		return b
	}
	return a + " · " + b
}

func (c *Collector) collectAccount(ctx context.Context, spec AgentSpec, acct Account, refresh bool) *protocol.AgentAccountUsage {
	keyHash := sha256Hex(cacheKeyForSpec(spec, acct))
	acctHash := acct.Hash
	now := c.now()
	ttl := c.cacheTTL()

	c.mu.Lock()
	c.ensureLoadedLocked()

	if !refresh {
		entry, ok := c.cache[keyHash]
		if ok && entry.usage != nil && now.Before(entry.expiresAt) {
			res := proto.CloneOf(entry.usage)
			if res.GetStatus() == "available" {
				if obs, hasObs := c.sessionLimits[acctHash]; hasObs {
					overlaySessionLimits(res, obs)
				}
			}
			c.mu.Unlock()
			return res
		}
		// If we have a recent API snapshot (preserving Plan/Credits/grouped
		// buckets) and a live session reported fresher limits within CacheTTL,
		// overlay them without making another upstream API/CLI call.
		if ok && entry.lastGood != nil && (entry.apiFetchedAt.IsZero() || now.Sub(entry.apiFetchedAt) < maxOverlayRefreshAge) {
			if obs, hasObs := c.sessionLimits[acctHash]; hasObs && now.Sub(obs.observedAt) < ttl {
				merged := proto.CloneOf(entry.lastGood)
				if overlaySessionLimits(merged, obs) {
					entry.lastGood = proto.CloneOf(merged)
					entry.lastGoodAt = obs.observedAt
					entry.usage = proto.CloneOf(merged)
					entry.expiresAt = obs.observedAt.Add(ttl)
					entry.accountKeyHash = acctHash
					c.cache[keyHash] = entry
					c.mu.Unlock()
					return merged
				}
			}
		}
	}

	if ctx.Err() != nil {
		c.mu.Unlock()
		return nil
	}

	// Singleflight: join an already in-flight upstream fetch for this cache key.
	if call := c.inflight[keyHash]; call != nil {
		call.waiters++
		c.mu.Unlock()
		return c.waitInflight(ctx, call)
	}

	fctx, fcancel := context.WithTimeout(context.WithoutCancel(ctx), defaultFetchTimeout)
	call := &inflightCall{
		done:    make(chan struct{}),
		cancel:  fcancel,
		waiters: 1,
	}
	if c.inflight == nil {
		c.inflight = map[string]*inflightCall{}
	}
	c.inflight[keyHash] = call
	c.mu.Unlock()

	go c.runInflight(fctx, call, spec, keyHash, acctHash)
	return c.waitInflight(ctx, call)
}

func (c *Collector) waitInflight(ctx context.Context, call *inflightCall) *protocol.AgentAccountUsage {
	select {
	case <-call.done:
		return proto.CloneOf(call.res)
	case <-ctx.Done():
		c.mu.Lock()
		call.waiters--
		shouldCancel := call.waiters == 0
		c.mu.Unlock()
		if shouldCancel {
			call.cancel()
		}
		return nil
	}
}

func (c *Collector) runInflight(fctx context.Context, call *inflightCall, spec AgentSpec, keyHash, acctHash string) {
	defer call.cancel()

	var raw *protocol.AgentAccountUsage
	switch spec.Name {
	case "claude":
		raw = c.collectClaude(fctx, spec)
	case "codex":
		raw = c.collectCodex(fctx, spec)
	case "agy":
		raw = c.collectAgy(fctx, spec)
	}

	var diskBytes []byte
	var shouldSave bool

	c.mu.Lock()
	abandoned := fctx.Err() != nil && call.waiters == 0
	if !abandoned && raw != nil {
		res, save := c.finalizeResultLocked(spec, keyHash, acctHash, raw)
		call.res = res
		if save {
			diskBytes, shouldSave = c.snapshotDiskLocked(c.now())
		}
	}
	if c.inflight[keyHash] == call {
		delete(c.inflight, keyHash)
	}
	c.mu.Unlock()

	if shouldSave {
		c.writeDisk(diskBytes)
	}
	close(call.done)
}

// finalizeResultLocked updates cache, lastGood, live-session overlays, and
// stale-on-error fallback for a completed upstream fetch. Caller holds c.mu.
func (c *Collector) finalizeResultLocked(spec AgentSpec, keyHash, acctHash string, raw *protocol.AgentAccountUsage) (*protocol.AgentAccountUsage, bool) {
	now := c.now()
	if raw.FetchedAt == 0 {
		raw.FetchedAt = now.Unix()
	}
	ttl := c.cacheTTL()
	errTTL := min(ttl, defaultErrorCacheTTL)
	maxStale := c.maxStaleAge()

	if c.cache == nil {
		c.cache = map[string]cacheEntry{}
	}
	prev := c.cache[keyHash]
	entry := cacheEntry{
		accountKeyHash: acctHash,
		lastGood:       prev.lastGood,
		lastGoodAt:     prev.lastGoodAt,
		apiFetchedAt:   prev.apiFetchedAt,
	}

	obs, hasObs := c.sessionLimits[acctHash]
	freshObs := hasObs && now.Sub(obs.observedAt) < ttl
	usableObs := hasObs && now.Sub(obs.observedAt) <= maxStale
	usableLastGood := entry.lastGood != nil && (entry.lastGoodAt.IsZero() || now.Sub(entry.lastGoodAt) <= maxStale)

	switch raw.GetStatus() {
	case "available":
		clean := proto.CloneOf(raw)
		if hasObs {
			overlaySessionLimits(clean, obs)
		}
		entry.lastGood = proto.CloneOf(clean)
		entry.lastGoodAt = now
		entry.apiFetchedAt = now
		entry.usage = proto.CloneOf(clean)
		entry.expiresAt = now.Add(ttl)
		c.cache[keyHash] = entry
		return clean, true

	case "error":
		var out *protocol.AgentAccountUsage
		switch {
		case usableLastGood:
			out = proto.CloneOf(entry.lastGood)
			if usableObs {
				overlaySessionLimits(out, obs)
			}
			out.Status = "available"
			out.Detail = formatStaleDetail(out.GetDetail(), raw.GetDetail())
		case usableObs && !usesCustomEndpoint(spec.Name, spec.Env):
			out = synthesizeFromSessionLimits(spec.Name, obs, formatSessionFallbackDetail(raw.GetDetail()))
		default:
			out = proto.CloneOf(raw)
		}
		entry.usage = proto.CloneOf(out)
		entry.expiresAt = now.Add(errTTL)
		c.cache[keyHash] = entry
		return out, true

	default: // "unavailable"
		// If a live session for this exact non-custom account is actively
		// reporting limits right now, prefer it over missing local credentials
		// (for example locked keychain or headless credential storage), unless
		// the upstream explicitly rejected auth or uses a custom endpoint.
		if freshObs && !usesCustomEndpoint(spec.Name, spec.Env) && !isExplicitAuthOrEndpointUnavailable(raw.GetDetail()) {
			out := synthesizeFromSessionLimits(spec.Name, obs, "From active session")
			entry.usage = proto.CloneOf(out)
			entry.expiresAt = now.Add(errTTL)
			c.cache[keyHash] = entry
			return out, true
		}
		// Signed out, rejected (401/403), expired token, or custom endpoint:
		// clear lastGood so stale data from a prior sign-in is never shown.
		entry.lastGood = nil
		entry.lastGoodAt = time.Time{}
		entry.apiFetchedAt = time.Time{}
		entry.usage = proto.CloneOf(raw)
		entry.expiresAt = now.Add(ttl)
		c.cache[keyHash] = entry
		return proto.CloneOf(raw), true
	}
}

func isExplicitAuthOrEndpointUnavailable(detail string) bool {
	d := strings.ToLower(strings.TrimSpace(detail))
	for _, marker := range []string{
		"custom", "bedrock", "vertex", "rejected", "expired", "not installed",
	} {
		if strings.Contains(d, marker) {
			return true
		}
	}
	return false
}

func formatStaleDetail(baseDetail, errDetail string) string {
	errDetail = strings.TrimSpace(errDetail)
	baseDetail = strings.TrimSpace(baseDetail)
	if errDetail == "" {
		if baseDetail != "" {
			return fmt.Sprintf("Cached snapshot (%s)", baseDetail)
		}
		return "Cached snapshot"
	}
	if baseDetail != "" {
		return fmt.Sprintf("Cached snapshot (%s) · %s", errDetail, baseDetail)
	}
	return fmt.Sprintf("Cached snapshot (%s)", errDetail)
}

func formatSessionFallbackDetail(errDetail string) string {
	errDetail = strings.TrimSpace(errDetail)
	if errDetail == "" {
		return "From active session"
	}
	return fmt.Sprintf("From active session (%s)", errDetail)
}

func cacheKeyForSpec(spec AgentSpec, acct Account) string {
	var b strings.Builder
	b.WriteString(spec.Name)
	b.WriteByte('\x00')
	b.WriteString(spec.Program)
	b.WriteByte('\x00')
	b.WriteString(strings.TrimSpace(spec.SignInNote))
	keys := []string{
		"HOME", "USERPROFILE", "USER",
		"CLAUDE_CONFIG_DIR", "ANTHROPIC_BASE_URL", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX",
		"CODEX_HOME", "OPENAI_BASE_URL",
		"ANTIGRAVITY_HOME", "SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY",
	}
	for _, k := range keys {
		b.WriteByte('\x00')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(envLookup(spec.Env, k))
	}
	// Which key, never its value, and only when there is one, so the keys of
	// caches persisted before keys were told apart still match.
	if acct.APIKey != "" {
		b.WriteString("\x00api-key=")
		b.WriteString(acct.APIKey)
	}
	return b.String()
}

// envLookup is key as an agent launched with env (its configured or
// session overrides) gets it, trimmed.
func envLookup(env map[string]string, key string) string {
	return strings.TrimSpace(agent.LookupChildEnv(env, key))
}

func userHome(env map[string]string) string {
	if h := envLookup(env, "HOME"); h != "" {
		return h
	}
	if h := envLookup(env, "USERPROFILE"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func parseISO8601Unix(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.Unix()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Unix()
	}
	return 0
}

func clampPct(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func envEnabled(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}
