// Package usage collects session-independent account quota and rate-limit
// snapshots for installed agents (claude, codex, agy).
package usage

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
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
	Command    []string          // resolved program + wrapper Command[1:] (takes precedence over Program)
	Args       []string          // agent CLI arguments (e.g. -c cli_auth_credentials_store=ephemeral)
	Env        map[string]string // effective environment overrides for the agent
	SignInNote string            // optional diagnostic explaining where sign-in credentials live
}

type collectResult struct {
	usage               *protocol.AgentAccountUsage
	explicitUnavailable bool   // true => never synthesize from sessionLimits when Status == "unavailable"
	providerAccountID   string // non-secret provider account ID (e.g. Codex chatgptAccountId)
}

type cacheEntry struct {
	accountKeyHash    string
	providerAccountID string
	usage             *protocol.AgentAccountUsage
	expiresAt         time.Time
	lastGood          *protocol.AgentAccountUsage // last clean "available" snapshot
	lastGoodAt        time.Time
	apiFetchedAt      time.Time // last time an upstream API/CLI call returned "available"
}

type inflightCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	res     *protocol.AgentAccountUsage
}

// Collector queries and caches account-level usage across agents.
type Collector struct {
	HTTPClient          *http.Client
	CacheTTL            time.Duration
	MaxStaleAge         time.Duration
	CachePath           string // optional path for 0600 disk-persisted cache
	HMACKeyPath         string // optional path for 0600 32-byte daemon-local HMAC key
	Now                 func() time.Time
	RunCommand          func(ctx context.Context, bin string, args []string, env map[string]string) ([]byte, error)
	ReadClaudeKeychain  func(ctx context.Context, service, account string) (string, error)
	ProbeCodexAuth      func(ctx context.Context, command, args []string, env map[string]string) appserver.EffectiveAuth
	QueryCodexAuthStdio func(ctx context.Context, argv []string, env map[string]string, providerHint string) (appserver.EffectiveAuth, error)
	RunCodexLoginStatus func(ctx context.Context, argv []string, env map[string]string) (stdout, stderr string, err error)
	ClaudeEndpoint      string
	CodexEndpoint       string

	mu                  sync.Mutex
	diskLoaded          bool
	lastDiskSave        time.Time
	cache               map[string]cacheEntry
	claudeLimitedUntil  map[string]time.Time
	sessionLimits       map[string]sessionLimitObs
	sessionLimitsByProv map[string]map[string]sessionLimitObs
	inflight            map[string]*inflightCall
	// codexUIAuthCache is strictly isolated to Collector.Collect (UI panel).
	// Session attribution MUST NEVER read or write this cache.
	codexUIAuthCache map[string]codexUIAuthEntry

	hmacMu  sync.Mutex
	hmacKey []byte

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
	out := runBoundedCommand(ctx, bin, args, env)
	if out.Err != nil {
		return []byte(out.Stdout), out.Err
	}
	return []byte(out.Stdout), nil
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

// CollectCached returns locally cached quota snapshots and active session
// rate-limit observations without making any upstream API or CLI calls.
func (c *Collector) CollectCached(specs []AgentSpec) *protocol.AccountUsage {
	out := &protocol.AccountUsage{Accounts: make([]*protocol.AgentAccountUsage, 0, len(specs))}
	for _, spec := range specs {
		if r := c.collectCachedOne(spec); r != nil {
			out.Accounts = append(out.Accounts, r)
		}
	}
	return out
}

func withAPIKeyDetail(res *protocol.AgentAccountUsage, acct Account) *protocol.AgentAccountUsage {
	if res != nil && acct.APIKey != "" {
		res.Detail = joinDetail(res.GetDetail(), mayBillAPIKeyNote(acct.APIKey))
	}
	return res
}

func (c *Collector) collectOne(ctx context.Context, spec AgentSpec, refresh bool) *protocol.AgentAccountUsage {
	if !isSupportedUsageAgent(spec.Name) {
		return nil
	}
	acct := c.AccountOfSpec(spec)
	return withAPIKeyDetail(c.collectAccount(ctx, spec, acct, refresh), acct)
}

func (c *Collector) collectCachedOne(spec AgentSpec) *protocol.AgentAccountUsage {
	if !isSupportedUsageAgent(spec.Name) {
		return nil
	}
	acct := c.AccountOfSpec(spec)
	keyHash := sha256Hex(c.cacheKeyForSpec(spec, acct))
	acctHash := acct.Hash
	now := c.now()
	maxStale := c.maxStaleAge()

	c.mu.Lock()
	c.ensureLoadedLocked()
	entry, ok := c.cache[keyHash]
	obs, hasObs := c.sessionLimitObsLocked(acctHash, entry.providerAccountID)
	custom := usesCustomEndpoint(spec.Name, spec.Env)
	obsUsable := hasObs && !custom && (obs.observedAt.IsZero() || now.Sub(obs.observedAt) <= maxStale)

	var res *protocol.AgentAccountUsage
	switch {
	case ok && entry.usage != nil && entry.usage.GetStatus() == "available":
		res = proto.CloneOf(entry.usage)
		if obsUsable {
			overlaySessionLimits(res, obs)
		}
	case ok && entry.lastGood != nil && (entry.lastGoodAt.IsZero() || now.Sub(entry.lastGoodAt) <= maxStale):
		res = proto.CloneOf(entry.lastGood)
		if obsUsable {
			overlaySessionLimits(res, obs)
		}
		res.Status = "available"
	case obsUsable:
		res = synthesizeFromSessionLimits(spec.Name, obs, "From active session")
		if ok && entry.usage != nil && entry.usage.GetPlan() != "" && res != nil && res.GetPlan() == "" {
			res.Plan = entry.usage.GetPlan()
		}
	case ok && entry.usage != nil:
		res = proto.CloneOf(entry.usage)
	}
	c.mu.Unlock()

	return withAPIKeyDetail(res, acct)
}

func joinDetail(a, b string) string {
	if a == "" {
		return b
	}
	return a + " · " + b
}

func (c *Collector) collectAccount(ctx context.Context, spec AgentSpec, acct Account, refresh bool) *protocol.AgentAccountUsage {
	keyHash := sha256Hex(c.cacheKeyForSpec(spec, acct))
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
				if obs, hasObs := c.sessionLimitObsLocked(acctHash, entry.providerAccountID); hasObs {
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
			if obs, hasObs := c.sessionLimitObsLocked(acctHash, entry.providerAccountID); hasObs && now.Sub(obs.observedAt) < ttl {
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

	go c.runInflight(fctx, call, spec, keyHash, acctHash, refresh)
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

func (c *Collector) runInflight(fctx context.Context, call *inflightCall, spec AgentSpec, keyHash, acctHash string, refresh bool) {
	defer call.cancel()

	var rawRes collectResult
	switch spec.Name {
	case "claude":
		rawRes = c.collectClaude(fctx, spec)
	case "codex":
		rawRes = c.collectCodex(fctx, spec, refresh)
	case "agy":
		rawRes = c.collectAgy(fctx, spec)
	}

	var diskBytes []byte
	var shouldSave bool

	c.mu.Lock()
	abandoned := fctx.Err() != nil && call.waiters == 0
	if !abandoned && rawRes.usage != nil {
		res, save := c.finalizeResultLocked(spec, keyHash, acctHash, rawRes)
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
func (c *Collector) finalizeResultLocked(spec AgentSpec, keyHash, acctHash string, rawRes collectResult) (*protocol.AgentAccountUsage, bool) {
	raw := rawRes.usage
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
		accountKeyHash:    acctHash,
		providerAccountID: prev.providerAccountID,
		lastGood:          prev.lastGood,
		lastGoodAt:        prev.lastGoodAt,
		apiFetchedAt:      prev.apiFetchedAt,
	}

	usableLastGood := entry.lastGood != nil && (entry.lastGoodAt.IsZero() || now.Sub(entry.lastGoodAt) <= maxStale)

	switch raw.GetStatus() {
	case "available":
		clean := proto.CloneOf(raw)
		entry.providerAccountID = rawRes.providerAccountID
		if obs, hasObs := c.sessionLimitObsLocked(acctHash, rawRes.providerAccountID); hasObs {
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
		effProviderID := cmp.Or(rawRes.providerAccountID, prev.providerAccountID)
		if rawRes.providerAccountID != "" && providerAccountMismatch(prev.providerAccountID, rawRes.providerAccountID) {
			// Fresh provider account ID contradicts cached lastGood: do not reuse stale snapshot.
			usableLastGood = false
			entry.lastGood = nil
			entry.lastGoodAt = time.Time{}
			entry.apiFetchedAt = time.Time{}
			entry.providerAccountID = rawRes.providerAccountID
		} else if rawRes.providerAccountID != "" {
			entry.providerAccountID = rawRes.providerAccountID
		}
		obs, hasObs := c.sessionLimitObsLocked(acctHash, effProviderID)
		obsAllowed := hasObs && now.Sub(obs.observedAt) <= maxStale
		var out *protocol.AgentAccountUsage
		switch {
		case usableLastGood:
			out = proto.CloneOf(entry.lastGood)
			if obsAllowed {
				overlaySessionLimits(out, obs)
			}
			out.Status = "available"
			out.Detail = formatStaleDetail(out.GetDetail(), raw.GetDetail())
		case obsAllowed && !usesCustomEndpoint(spec.Name, spec.Env):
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
		// (for example locked keychain or non-auth.json Codex credential store),
		// unless the fetch was explicitly unavailable (signed out, external
		// provider, API key, rejected 401/403, expired token, CLI missing) or
		// the session's providerAccountID contradicts the probed account.
		obs, hasObs := c.sessionLimitObsLocked(acctHash, rawRes.providerAccountID)
		freshObs := hasObs && now.Sub(obs.observedAt) < ttl
		if freshObs && !usesCustomEndpoint(spec.Name, spec.Env) && !rawRes.explicitUnavailable {
			out := synthesizeFromSessionLimits(spec.Name, obs, "From active session")
			if raw.GetPlan() != "" && out.GetPlan() == "" {
				out.Plan = raw.GetPlan()
			}
			entry.providerAccountID = cmp.Or(rawRes.providerAccountID, obs.providerAccountID)
			entry.usage = proto.CloneOf(out)
			entry.expiresAt = now.Add(errTTL)
			c.cache[keyHash] = entry
			return out, true
		}
		// Signed out, external provider, API key, rejected (401/403), expired token,
		// or custom endpoint: clear lastGood so stale data from a prior sign-in is never shown.
		entry.lastGood = nil
		entry.lastGoodAt = time.Time{}
		entry.apiFetchedAt = time.Time{}
		entry.providerAccountID = ""
		entry.usage = proto.CloneOf(raw)
		entry.expiresAt = now.Add(ttl)
		c.cache[keyHash] = entry
		return proto.CloneOf(raw), true
	}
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

func (c *Collector) cacheKeyForSpec(spec AgentSpec, acct Account) string {
	return cacheKeyForSpecWithKey(spec, acct, c.getHMACKey())
}

func cacheKeyForSpec(spec AgentSpec, acct Account) string {
	return cacheKeyForSpecWithKey(spec, acct, processEphemeralHMACKey())
}

func cacheKeyForSpecWithKey(spec AgentSpec, acct Account, hmacKey []byte) string {
	var b strings.Builder
	b.WriteString(spec.Name)
	b.WriteByte('\x00')
	prog := spec.Program
	if prog == "" && len(spec.Command) > 0 {
		prog = spec.Command[0]
	}
	b.WriteString(prog)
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
	if spec.Name == "codex" {
		if tok := envLookup(spec.Env, "CODEX_ACCESS_TOKEN"); tok != "" {
			b.WriteString("\x00codex-access-token=")
			b.WriteString(codexAccessTokenHMAC(hmacKey, tok))
		}
		if len(spec.Command) > 1 {
			b.WriteString("\x00cmd=")
			b.WriteString(strings.Join(spec.Command, "\x00"))
		}
		if flagsKey := appserver.EffectiveAuthFlagsKey(specCommand(spec), spec.Args, spec.Env); flagsKey != "" {
			b.WriteString("\x00codex-flags=")
			b.WriteString(flagsKey)
		}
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
