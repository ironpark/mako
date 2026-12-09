package usage

import (
	"context"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent/codex/appserver"
)

const (
	// codexAppServerProbeTimeout bounds one-shot `codex app-server --stdio` auth probes.
	codexAppServerProbeTimeout = 5 * time.Second
	// codexLoginStatusTimeout bounds legacy `codex login status` fallback probes.
	codexLoginStatusTimeout = 3 * time.Second
	// codexUIAuthCacheTTL is the TTL for the UI-only auth probe cache inside Collector.Collect.
	codexUIAuthCacheTTL = 30 * time.Second
	// codexUIAuthCacheMaxEntries bounds the UI-only auth probe cache map size.
	codexUIAuthCacheMaxEntries = 64
)

type codexUIAuthEntry struct {
	auth appserver.EffectiveAuth
	at   time.Time
}

// ParseCodexLoginStatus parses `codex login status` output using exact-string
// matching only (never substring matching). Unrecognized, multi-line junk, or
// decorated strings fail closed with CodexAuthUnknown.
func ParseCodexLoginStatus(out string) appserver.EffectiveAuth {
	norm := strings.ReplaceAll(out, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	trimmed := strings.TrimSpace(norm)
	if trimmed == "" {
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown}
	}

	switch trimmed {
	case "Not logged in":
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthNotLoggedIn}
	case "Logged in using ChatGPT":
		return appserver.EffectiveAuth{
			Kind:        appserver.CodexAuthChatGPT,
			AuthMethod:  "chatgpt",
			AccountType: "chatgpt",
		}
	case "Logged in using personal access token":
		return appserver.EffectiveAuth{
			Kind:        appserver.CodexAuthChatGPT,
			AuthMethod:  "personalAccessToken",
			AccountType: "chatgpt",
		}
	case "Logged in using access token":
		// Legacy `login status` cannot distinguish a plan-bearing AgentIdentity
		// from a plan-less one; fail closed as non-ChatGPT here (1st-priority
		// `app-server --stdio` handles plan-bearing AgentIdentity via account/read).
		return appserver.EffectiveAuth{
			Kind:       appserver.CodexAuthUnsupported,
			AuthMethod: "agentIdentity",
			Via:        "an agent access token",
		}
	case "Logged in using workload identity":
		return appserver.EffectiveAuth{
			Kind:     appserver.CodexAuthExternalProv,
			Provider: "workload_identity",
			Via:      "workload identity",
		}
	case "Logged in using an API key",
		"API key configured (run codex login to use ChatGPT)":
		return appserver.EffectiveAuth{
			Kind:        appserver.CodexAuthAPIKey,
			AuthMethod:  "apikey",
			AccountType: "apiKey",
			Via:         "an API key",
		}
	case "Logged in using Amazon Bedrock API key":
		return appserver.EffectiveAuth{
			Kind:        appserver.CodexAuthExternalProv,
			AuthMethod:  "bedrockApiKey",
			AccountType: "amazonBedrock",
			Provider:    "bedrock",
			Via:         "Amazon Bedrock",
		}
	case "Logged in using Amazon Bedrock AWS access keys":
		return appserver.EffectiveAuth{
			Kind:        appserver.CodexAuthExternalProv,
			AuthMethod:  "bedrockAccessKeys",
			AccountType: "amazonBedrock",
			Provider:    "bedrock",
			Via:         "Amazon Bedrock",
		}
	}

	// Exact codex-cli 0.174.0 API key status format:
	//   "API key configured - <masked-with-***>"
	// optionally followed by the exact second line:
	//   "Authentication is checked when you send a request."
	lines := strings.Split(trimmed, "\n")
	if len(lines) == 1 || (len(lines) == 2 && strings.TrimSpace(lines[1]) == "Authentication is checked when you send a request.") {
		line0 := strings.TrimSpace(lines[0])
		if masked, ok := strings.CutPrefix(line0, "API key configured - "); ok && isValidMaskedAPIKey(masked) {
			return appserver.EffectiveAuth{
				Kind:        appserver.CodexAuthAPIKey,
				AuthMethod:  "apikey",
				AccountType: "apiKey",
				Via:         "an API key",
			}
		}
	}

	return appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown}
}

// isValidMaskedAPIKey verifies the masked API key token printed by
// `codex login status` (e.g. "***" or "sk-test-***67890"): non-empty printable
// ASCII with no whitespace and containing "***".
func isValidMaskedAPIKey(s string) bool {
	if s == "" || !strings.Contains(s, "***") {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] >= 0x7f {
			return false
		}
	}
	return true
}

func parseCodexLoginStatusStreams(stdout, stderr string) appserver.EffectiveAuth {
	outTrim := strings.TrimSpace(stdout)
	errTrim := strings.TrimSpace(stderr)
	switch {
	case outTrim != "" && errTrim == "":
		return ParseCodexLoginStatus(outTrim)
	case errTrim != "" && outTrim == "":
		return ParseCodexLoginStatus(errTrim)
	case outTrim != "" && errTrim != "":
		if a := ParseCodexLoginStatus(outTrim); a.Kind != appserver.CodexAuthUnknown {
			return a
		}
		return ParseCodexLoginStatus(errTrim)
	default:
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown}
	}
}

// specCommand returns the effective command prefix for spec (Command when
// populated, otherwise [Program] when Program is non-empty).
func specCommand(spec AgentSpec) []string {
	if len(spec.Command) > 0 {
		return spec.Command
	}
	if strings.TrimSpace(spec.Program) != "" {
		return []string{spec.Program}
	}
	return nil
}

// ProbeCodexAuthUncached probes Codex's effective auth directly for a session
// (e.g. Direct PTY fallback) WITHOUT reading or writing the UI auth-probe cache.
func (c *Collector) ProbeCodexAuthUncached(ctx context.Context, command, args []string, env map[string]string) appserver.EffectiveAuth {
	auth, _ := c.probeCodexAuthDirect(ctx, command, args, env)
	return auth
}

// probeCodexAuthForUI is strictly for Collector.Collect (UI panel).
// Sessions MUST NEVER call this or read codexUIAuthCache.
func (c *Collector) probeCodexAuthForUI(ctx context.Context, spec AgentSpec, refresh bool) appserver.EffectiveAuth {
	cmd := specCommand(spec)
	key := c.codexUIAuthCacheKey(cmd, spec.Args, spec.Env)
	now := c.now()

	if !refresh {
		c.mu.Lock()
		if e, ok := c.codexUIAuthCache[key]; ok && now.Sub(e.at) < codexUIAuthCacheTTL {
			c.mu.Unlock()
			return e.auth
		}
		c.mu.Unlock()
	}

	auth, cacheable := c.probeCodexAuthDirect(ctx, cmd, spec.Args, spec.Env)
	if cacheable {
		c.mu.Lock()
		if c.codexUIAuthCache == nil {
			c.codexUIAuthCache = make(map[string]codexUIAuthEntry)
		}
		if len(c.codexUIAuthCache) >= codexUIAuthCacheMaxEntries {
			for k, e := range c.codexUIAuthCache {
				if now.Sub(e.at) >= codexUIAuthCacheTTL {
					delete(c.codexUIAuthCache, k)
				}
			}
			if len(c.codexUIAuthCache) >= codexUIAuthCacheMaxEntries {
				clear(c.codexUIAuthCache)
			}
		}
		c.codexUIAuthCache[key] = codexUIAuthEntry{auth: auth, at: now}
		c.mu.Unlock()
	}
	return auth
}

func (c *Collector) codexUIAuthCacheKey(command, args []string, env map[string]string) string {
	var b strings.Builder
	prefix, _ := appserver.SplitCommandPrefix(command)
	b.WriteString(strings.Join(prefix, "\x00"))
	b.WriteByte('\x00')
	b.WriteString("home=")
	b.WriteString(codexHome(env))
	b.WriteByte('\x00')
	b.WriteString("flags=")
	b.WriteString(appserver.EffectiveAuthFlagsKey(command, args, env))
	if tok := envLookup(env, "CODEX_ACCESS_TOKEN"); tok != "" {
		b.WriteByte('\x00')
		b.WriteString("tok=")
		b.WriteString(codexAccessTokenHMAC(c.getHMACKey(), tok))
	}
	return b.String()
}

// probeCodexAuthDirect resolves Codex's effective auth with 1st-priority
// one-shot `codex app-server --stdio` (2-stage getAuthStatus + conditional
// account/read), falling back to legacy `codex login status` exact-string
// parsing only when `app-server` is unsupported or fails before responding.
func (c *Collector) probeCodexAuthDirect(ctx context.Context, command, args []string, env map[string]string) (appserver.EffectiveAuth, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if c.ProbeCodexAuth != nil {
		auth := c.ProbeCodexAuth(ctx, command, args, env)
		return auth, auth.Kind != appserver.CodexAuthUnknown
	}

	asPlan := appserver.BuildProbeArgv(command, args, env, appserver.ProbeAppServerStdio)
	if asPlan.Immediate != nil {
		return *asPlan.Immediate, true
	}

	// 1st priority: one-shot `codex app-server --stdio` (2-stage auth pipeline).
	asCtx, asCancel := context.WithTimeout(ctx, codexAppServerProbeTimeout)
	var (
		auth appserver.EffectiveAuth
		err  error
	)
	if c.QueryCodexAuthStdio != nil {
		auth, err = c.QueryCodexAuthStdio(asCtx, asPlan.Argv, env, asPlan.ProviderHint)
	} else {
		auth, err = appserver.QueryAuthStdio(asCtx, asPlan.Argv, env, asPlan.ProviderHint)
	}
	asTimedOut := asCtx.Err() != nil
	asCancel()

	if err == nil {
		return auth, auth.Kind != appserver.CodexAuthUnknown
	}
	if ctx.Err() != nil || asTimedOut {
		// Transient timeout or caller cancellation: fail closed and do not cache.
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown}, false
	}
	if asPlan.StrictConfig {
		// Legacy `codex login status` does not accept --strict-config; never
		// strip --strict-config and trust a looser fallback after strict failure.
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown}, false
	}

	// Legacy fallback: `codex login status` for older Codex builds lacking app-server.
	lsPlan := appserver.BuildProbeArgv(command, args, env, appserver.ProbeLoginStatus)
	if lsPlan.Immediate != nil {
		return *lsPlan.Immediate, true
	}
	lsCtx, lsCancel := context.WithTimeout(ctx, codexLoginStatusTimeout)
	defer lsCancel()

	var stdout, stderr string
	if c.RunCodexLoginStatus != nil {
		var lerr error
		stdout, stderr, lerr = c.RunCodexLoginStatus(lsCtx, lsPlan.Argv, env)
		if lerr != nil && (ctx.Err() != nil || lsCtx.Err() != nil || (strings.TrimSpace(stdout) == "" && strings.TrimSpace(stderr) == "")) {
			return appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown}, false
		}
	} else {
		out := runBoundedCommand(lsCtx, lsPlan.Argv[0], lsPlan.Argv[1:], env)
		if ctx.Err() != nil || lsCtx.Err() != nil || (out.ExitCode < 0 && strings.TrimSpace(out.Stdout) == "" && strings.TrimSpace(out.Stderr) == "") {
			return appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown}, false
		}
		stdout, stderr = out.Stdout, out.Stderr
	}

	// Even if legacy `login status` prints "Logged in using ChatGPT", an explicit
	// non-OpenAI `model_provider` override (from CLI, profile, or <CODEX_HOME>/config.toml)
	// controls billing (Requirement #2).
	effProvider := lsPlan.ProviderHint
	if effProvider == "" {
		cfgProvider, _, ok := appserver.ReadHomeConfigAuth(env)
		if !ok {
			// <CODEX_HOME>/config.toml exists but is unreadable, oversized, or unparseable.
			return appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown}, false
		}
		effProvider = cfgProvider
	}
	if effProvider != "" && !strings.EqualFold(effProvider, "openai") {
		return appserver.EffectiveAuth{
			Kind:     appserver.CodexAuthExternalProv,
			Provider: effProvider,
			Via:      appserver.ExternalProviderLabel(effProvider),
		}, true
	}

	parsed := parseCodexLoginStatusStreams(stdout, stderr)
	return parsed, parsed.Kind != appserver.CodexAuthUnknown
}

// shouldSkipCodexAuthFile reports whether Codex is authenticating via a non-file
// credential source so $CODEX_HOME/auth.json must NOT be read or sent to wham/usage.
func shouldSkipCodexAuthFile(spec AgentSpec, auth appserver.EffectiveAuth) bool {
	if envLookup(spec.Env, "CODEX_ACCESS_TOKEN") != "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(auth.AuthMethod)) {
	case "personalaccesstoken", "agentidentity", "chatgptauthtokens":
		return true
	}
	switch strings.ToLower(appserver.EffectiveCredentialsStore(specCommand(spec), spec.Args, spec.Env)) {
	case "keyring", "ephemeral":
		return true
	}
	return false
}
