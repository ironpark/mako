package appserver

import (
	"cmp"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/ironpark/mako/internal/agent"
)

// ProbeSubcommand selects which Codex subcommand BuildProbeArgv constructs.
type ProbeSubcommand int

const (
	// ProbeAppServerStdio builds `... app-server --stdio ...`.
	// Accepts ONLY `-c`/`--config`, `--enable`, `--disable`, `--strict-config`.
	ProbeAppServerStdio ProbeSubcommand = iota
	// ProbeLoginStatus builds `... login status ...`.
	// Accepts ONLY `-c`/`--config`, `--enable`, `--disable` (NEVER `--strict-config`).
	ProbeLoginStatus
)

// ProbePlan is the subcommand-safe probe invocation plan built from a Codex
// session or AgentSpec command line.
type ProbePlan struct {
	// Immediate, when non-nil, determines auth without launching a subprocess
	// (e.g. --oss / --local-provider => CodexAuthExternalProv, or missing /
	// unparseable / ambiguous -p/--profile or external --remote => CodexAuthUnknown).
	Immediate *EffectiveAuth

	// Argv is the complete command line for the selected ProbeSubcommand.
	Argv []string

	// Profile is the -p/--profile name observed on the CLI, if any.
	Profile string

	// ProviderHint is the effective model_provider hint observed in CLI/profile overrides.
	ProviderHint string

	// CredStoreHint is the effective cli_auth_credentials_store hint observed in CLI/profile overrides.
	CredStoreHint string

	// StrictConfig reports whether --strict-config was present on the CLI.
	StrictConfig bool

	// EffectiveFlagsKey is a deterministic string encoding auth/provider-affecting
	// CLI flags (empty when none are present).
	EffectiveFlagsKey string
}

const maxProfileConfigBytes = 1 << 20 // 1 MiB guard for <CODEX_HOME>/<profile>.config.toml

// ambiguousProfileAuthKeys are top-level keys in `<name>.config.toml` that alter
// provider/endpoint/auth semantics in ways that cannot be projected reliably into
// simple `-c model_provider=...` / `-c cli_auth_credentials_store=...` overrides.
var ambiguousProfileAuthKeys = []string{
	"model_providers",
	"openai_base_url",
	"chatgpt_base_url",
	"oss_provider",
	"forced_login_method",
	"forced_chatgpt_workspace_id",
	"profile",
	"profiles",
	"auth",
}

// SplitCommandPrefix separates an executable + optional wrapper prefix
// (e.g. `npx -y @openai/codex`, `env FOO=1 /path/to/codex`, `sh /path/to/wrap.sh`)
// from trailing Codex CLI arguments.
func SplitCommandPrefix(cmd []string) (prefix, codexArgs []string) {
	if len(cmd) == 0 {
		return nil, nil
	}
	prog := strings.ToLower(agent.ProgramName(cmd[0]))
	if prog == "codex" {
		return slices.Clone(cmd[:1]), slices.Clone(cmd[1:])
	}

	splitAt := 1
	switch prog {
	case "env":
		// Skip env options and KEY=VAL assignments, then consume the wrapped program.
		i := 1
		for i < len(cmd) {
			a := cmd[i]
			if a == "--" {
				i++
				break
			}
			if a == "-u" || a == "-C" || a == "-S" || a == "--unset" || a == "--chdir" {
				i += 2
				continue
			}
			if strings.HasPrefix(a, "-") || strings.Contains(a, "=") {
				i++
				continue
			}
			break
		}
		if i < len(cmd) {
			subPrefix, subArgs := SplitCommandPrefix(cmd[i:])
			return append(slices.Clone(cmd[:i]), subPrefix...), subArgs
		}
		splitAt = len(cmd)

	case "sh", "bash", "zsh", "dash", "ksh":
		// `sh -c <script> [--]` vs `sh /path/to/wrapper.sh [codex-args...]`
		i := 1
		for i < len(cmd) && strings.HasPrefix(cmd[i], "-") {
			flag := cmd[i]
			i++
			if flag == "-c" || flag == "-lc" || flag == "-ec" {
				if i < len(cmd) {
					i++ // script body
				}
				if i < len(cmd) && cmd[i] == "--" {
					i++
				}
				splitAt = i
				return slices.Clone(cmd[:splitAt]), slices.Clone(cmd[splitAt:])
			}
			if flag == "--" {
				break
			}
		}
		if i < len(cmd) {
			subPrefix, subArgs := SplitCommandPrefix(cmd[i:])
			return append(slices.Clone(cmd[:i]), subPrefix...), subArgs
		}
		splitAt = len(cmd)

	case "npx", "bunx", "pnpx", "uvx", "pnpm", "npm", "yarn", "bun", "deno", "node", "python", "python3":
		i := 1
		// Skip runner subcommands like `pnpm dlx` / `npm exec` / `deno run` and leading runner flags.
		if (prog == "pnpm" || prog == "yarn") && i < len(cmd) && cmd[i] == "dlx" {
			i++
		} else if (prog == "npm" || prog == "bun") && i < len(cmd) && (cmd[i] == "exec" || cmd[i] == "x") {
			i++
		} else if prog == "deno" && i < len(cmd) && cmd[i] == "run" {
			i++
		}
		for i < len(cmd) {
			a := cmd[i]
			if a == "--" {
				i++
				break
			}
			if strings.HasPrefix(a, "-") {
				// Runner flag before package/script target (e.g. npx -y, node --no-warnings).
				if a == "-p" || a == "--package" || a == "-c" || a == "--call" {
					i += 2
					continue
				}
				i++
				continue
			}
			// First non-flag token is the wrapped package or script (e.g. @openai/codex, codex.js).
			i++
			break
		}
		splitAt = min(i, len(cmd))
	}

	return slices.Clone(cmd[:splitAt]), slices.Clone(cmd[splitAt:])
}

type parsedProbeFlags struct {
	configOverrides []string
	enableFlags     []string
	disableFlags    []string
	strictConfig    bool

	oss            bool
	localProvider  string
	profile        string
	profileInvalid bool
	externalRemote bool

	providerHint  string
	credStoreHint string
	authFlagsKey  string
}

func parseProbeCLIArgs(args []string) parsedProbeFlags {
	var out parsedProbeFlags
	var authKeyParts []string

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		name, val, hasEq := strings.Cut(arg, "=")
		nextVal := func() (string, bool) {
			if hasEq {
				return val, true
			}
			if i+1 < len(args) && args[i+1] != "--" {
				i++
				return args[i], true
			}
			return "", false
		}

		switch name {
		case "--remote", "--remote-auth-token-env":
			out.externalRemote = true
			if !hasEq && i+1 < len(args) && args[i+1] != "--" {
				i++
			}
		case "--oss":
			out.oss = true
			authKeyParts = append(authKeyParts, "--oss")
		case "--local-provider":
			out.oss = true
			if v, ok := nextVal(); ok {
				out.localProvider = strings.TrimSpace(v)
				authKeyParts = append(authKeyParts, "--local-provider="+out.localProvider)
			} else {
				authKeyParts = append(authKeyParts, "--local-provider")
			}
		case "-p", "--profile":
			if v, ok := nextVal(); ok {
				out.profile = strings.TrimSpace(v)
				out.profileInvalid = out.profile == ""
				authKeyParts = append(authKeyParts, "--profile="+out.profile)
			} else {
				out.profileInvalid = true
				authKeyParts = append(authKeyParts, "--profile=<missing>")
			}
		case "-c", "--config":
			if v, ok := nextVal(); ok {
				out.recordConfigOverride(v, &authKeyParts)
			}
		case "--enable":
			if v, ok := nextVal(); ok {
				out.enableFlags = append(out.enableFlags, v)
			}
		case "--disable":
			if v, ok := nextVal(); ok {
				out.disableFlags = append(out.disableFlags, v)
			}
		case "--strict-config":
			out.strictConfig = true
			authKeyParts = append(authKeyParts, "--strict-config")
		default:
			if !strings.HasPrefix(arg, "--") && len(arg) > 2 {
				switch arg[:2] {
				case "-c":
					out.recordConfigOverride(arg[2:], &authKeyParts)
					continue
				case "-p":
					out.profile = strings.TrimSpace(arg[2:])
					out.profileInvalid = out.profile == ""
					authKeyParts = append(authKeyParts, "--profile="+out.profile)
					continue
				}
			}
			if !hasEq && codexFlagTakesValue(name) && i+1 < len(args) && args[i+1] != "--" {
				i++
			}
		}
	}

	if len(authKeyParts) > 0 {
		out.authFlagsKey = strings.Join(authKeyParts, "\x00")
	}
	return out
}

func (p *parsedProbeFlags) recordConfigOverride(kv string, authKeyParts *[]string) {
	p.configOverrides = append(p.configOverrides, kv)
	if mp, ok := parseStringConfig(kv, "model_provider"); ok {
		p.providerHint = mp
	}
	if cs, ok := parseStringConfig(kv, "cli_auth_credentials_store"); ok {
		p.credStoreHint = cs
	}
	if isAuthAffectingConfigKey(kv) {
		*authKeyParts = append(*authKeyParts, "-c:"+strings.TrimSpace(kv))
	}
}

// isAuthAffectingConfigKey reports whether a `-c <key>=<val>` override can
// change Codex's authentication store, provider, or billing endpoint.
// Session-local overrides injected by Mako (hooks.*, mcp_servers.*,
// model_reasoning_effort, service_tier, sandbox_mode, approval_policy,
// writable_roots) return false so live sessions share the same Account.Hash as
// the UI panel.
func isAuthAffectingConfigKey(kv string) bool {
	key, _, ok := strings.Cut(kv, "=")
	if !ok {
		return false
	}
	k := strings.ToLower(strings.TrimSpace(key))
	switch k {
	case "model_provider",
		"cli_auth_credentials_store",
		"openai_base_url",
		"chatgpt_base_url",
		"oss_provider",
		"forced_login_method",
		"forced_chatgpt_workspace_id",
		"profile":
		return true
	}
	return strings.HasPrefix(k, "model_providers.") ||
		k == "model_providers" ||
		strings.HasPrefix(k, "auth.") ||
		k == "auth"
}

type profileAuthOverrides struct {
	modelProvider string
	credStore     string
	cFlags        []string // synthesized ["-c", "k=\"v\"", ...]
}

type codexTOMLStatus uint8

const (
	codexTOMLNotExist codexTOMLStatus = iota
	codexTOMLInvalid
	codexTOMLOK
)

type codexProfileModelEffort struct {
	model  string
	effort string
}

type codexProfileAuth struct {
	modelProvider    string
	modelProviderBad bool
	credStore        string
	credStoreBad     bool
}

// parsedCodexTOML is an immutable projection of the fields Mako reads from a
// Codex TOML config file (config.toml or <profile>.config.toml).
type parsedCodexTOML struct {
	model         string
	effort        string
	profile       string
	profileBad    bool
	profileValues map[string]codexProfileModelEffort

	developerInstructions    string
	hasDeveloperInstructions bool
	profileDevInstructions   map[string]string

	modelProvider    string
	modelProviderBad bool
	credStore        string
	credStoreBad     bool
	profileAuth      map[string]codexProfileAuth
	hasAmbiguousAuth bool
}

type codexTOMLCacheEntry struct {
	fi       fs.FileInfo
	modTime  time.Time
	size     int64
	mode     fs.FileMode
	loadedAt time.Time
	status   codexTOMLStatus
	doc      *parsedCodexTOML
}

func (e codexTOMLCacheEntry) matches(fi fs.FileInfo) bool {
	return e.fi != nil &&
		fi.Size() == e.size &&
		fi.ModTime().Equal(e.modTime) &&
		fi.Mode() == e.mode &&
		os.SameFile(e.fi, fi)
}

const maxCodexTOMLCacheEntries = 64

type codexTOMLCache struct {
	mu      sync.RWMutex
	entries map[string]codexTOMLCacheEntry
	parses  atomic.Int64 // number of TOML decode operations (for tests)
}

var sharedCodexTOMLCache codexTOMLCache

func canonicalCodexConfigPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

func (c *codexTOMLCache) evict(key string) {
	c.mu.RLock()
	_, exists := c.entries[key]
	c.mu.RUnlock()
	if !exists {
		return
	}
	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}

func (c *codexTOMLCache) store(key string, entry codexTOMLCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]codexTOMLCacheEntry, 8)
	}
	if prev, ok := c.entries[key]; ok && prev.loadedAt.After(entry.loadedAt) {
		return
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= maxCodexTOMLCacheEntries {
		var oldestKey string
		var oldestAt time.Time
		for k, v := range c.entries {
			if oldestKey == "" || v.loadedAt.Before(oldestAt) {
				oldestKey, oldestAt = k, v.loadedAt
			}
		}
		if oldestKey != "" {
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = entry
}

func (c *codexTOMLCache) load(path string) (*parsedCodexTOML, codexTOMLStatus) {
	key := canonicalCodexConfigPath(path)
	fi, err := os.Stat(path)
	if err != nil {
		c.evict(key)
		if os.IsNotExist(err) {
			return nil, codexTOMLNotExist
		}
		return nil, codexTOMLInvalid
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxProfileConfigBytes {
		c.evict(key)
		return nil, codexTOMLInvalid
	}

	c.mu.RLock()
	entry, hit := c.entries[key]
	c.mu.RUnlock()
	if hit && entry.matches(fi) {
		return entry.doc, entry.status
	}

	started := time.Now()
	fh, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			c.evict(key)
			return nil, codexTOMLNotExist
		}
		c.store(key, codexTOMLCacheEntry{
			fi:       fi,
			modTime:  fi.ModTime(),
			size:     fi.Size(),
			mode:     fi.Mode(),
			loadedAt: started,
			status:   codexTOMLInvalid,
		})
		return nil, codexTOMLInvalid
	}
	readInfo, statErr := fh.Stat()
	if statErr != nil || !readInfo.Mode().IsRegular() || readInfo.Size() > maxProfileConfigBytes {
		_ = fh.Close()
		c.evict(key)
		return nil, codexTOMLInvalid
	}
	raw, readErr := io.ReadAll(io.LimitReader(fh, maxProfileConfigBytes+1))
	_ = fh.Close()
	if readErr != nil || len(raw) > maxProfileConfigBytes {
		c.evict(key)
		return nil, codexTOMLInvalid
	}

	c.parses.Add(1)
	var rawDoc map[string]any
	if _, err := toml.Decode(string(raw), &rawDoc); err != nil {
		c.store(key, codexTOMLCacheEntry{
			fi:       readInfo,
			modTime:  readInfo.ModTime(),
			size:     readInfo.Size(),
			mode:     readInfo.Mode(),
			loadedAt: started,
			status:   codexTOMLInvalid,
		})
		return nil, codexTOMLInvalid
	}

	parsed := extractParsedCodexTOML(rawDoc)
	c.store(key, codexTOMLCacheEntry{
		fi:       readInfo,
		modTime:  readInfo.ModTime(),
		size:     readInfo.Size(),
		mode:     readInfo.Mode(),
		loadedAt: started,
		status:   codexTOMLOK,
		doc:      parsed,
	})
	return parsed, codexTOMLOK
}

func extractParsedCodexTOML(doc map[string]any) *parsedCodexTOML {
	p := &parsedCodexTOML{}
	if s, ok := doc["model"].(string); ok {
		p.model = strings.TrimSpace(s)
	}
	if s, ok := doc["model_reasoning_effort"].(string); ok {
		p.effort = strings.TrimSpace(s)
	}
	if s, ok := doc["developer_instructions"].(string); ok {
		p.developerInstructions = s
		p.hasDeveloperInstructions = true
	}
	if v, exists := doc["profile"]; exists {
		if s, ok := v.(string); ok {
			p.profile = strings.TrimSpace(s)
		} else {
			p.profileBad = true
		}
	}
	if v, exists := doc["model_provider"]; exists {
		if s, ok := v.(string); ok {
			p.modelProvider = strings.TrimSpace(s)
		} else {
			p.modelProviderBad = true
		}
	}
	if v, exists := doc["cli_auth_credentials_store"]; exists {
		if s, ok := v.(string); ok {
			p.credStore = strings.TrimSpace(s)
		} else {
			p.credStoreBad = true
		}
	}
	for _, k := range ambiguousProfileAuthKeys {
		if _, exists := doc[k]; exists {
			p.hasAmbiguousAuth = true
			break
		}
	}
	if profiles, ok := doc["profiles"].(map[string]any); ok && len(profiles) > 0 {
		for name, rawSub := range profiles {
			sub, isMap := rawSub.(map[string]any)
			if !isMap {
				continue
			}
			var me codexProfileModelEffort
			if s, ok := sub["model"].(string); ok {
				me.model = strings.TrimSpace(s)
			}
			if s, ok := sub["model_reasoning_effort"].(string); ok {
				me.effort = strings.TrimSpace(s)
			}
			if me.model != "" || me.effort != "" {
				if p.profileValues == nil {
					p.profileValues = make(map[string]codexProfileModelEffort, len(profiles))
				}
				p.profileValues[name] = me
			}
			if s, ok := sub["developer_instructions"].(string); ok {
				if p.profileDevInstructions == nil {
					p.profileDevInstructions = make(map[string]string, len(profiles))
				}
				p.profileDevInstructions[name] = s
			}

			var pa codexProfileAuth
			hasAuth := false
			if pv, exists := sub["model_provider"]; exists {
				hasAuth = true
				if s, ok := pv.(string); ok {
					pa.modelProvider = strings.TrimSpace(s)
				} else {
					pa.modelProviderBad = true
				}
			}
			if pv, exists := sub["cli_auth_credentials_store"]; exists {
				hasAuth = true
				if s, ok := pv.(string); ok {
					pa.credStore = strings.TrimSpace(s)
				} else {
					pa.credStoreBad = true
				}
			}
			if hasAuth {
				if p.profileAuth == nil {
					p.profileAuth = make(map[string]codexProfileAuth, len(profiles))
				}
				p.profileAuth[name] = pa
			}
		}
	}
	return p
}

func readProfileAuthOverrides(profile string, env map[string]string) (profileAuthOverrides, bool) {
	if profile == "" || strings.ContainsAny(profile, "/\\\x00") || profile == "." || profile == ".." || strings.Contains(profile, "..") {
		return profileAuthOverrides{}, false
	}
	homeDir := codexHomeFromEnv(env)
	if homeDir == "" {
		return profileAuthOverrides{}, false
	}
	doc, status := sharedCodexTOMLCache.load(filepath.Join(homeDir, profile+".config.toml"))
	if status != codexTOMLOK || doc.hasAmbiguousAuth || doc.modelProviderBad || doc.credStoreBad {
		return profileAuthOverrides{}, false
	}

	var out profileAuthOverrides
	if doc.modelProvider != "" {
		out.modelProvider = doc.modelProvider
		out.cFlags = append(out.cFlags, "-c", "model_provider="+tomlString(doc.modelProvider))
	}
	if doc.credStore != "" {
		out.credStore = doc.credStore
		out.cFlags = append(out.cFlags, "-c", "cli_auth_credentials_store="+tomlString(doc.credStore))
	}
	return out, true
}

// HomeDir resolves Codex's effective CODEX_HOME directory from env (falling
// back to ~/.codex), or "" when no home directory can be determined.
func HomeDir(env map[string]string) string {
	return codexHomeFromEnv(env)
}

func codexHomeFromEnv(env map[string]string) string {
	if dir := strings.TrimSpace(agent.LookupChildEnv(env, "CODEX_HOME")); dir != "" {
		return dir
	}
	home := strings.TrimSpace(agent.LookupChildEnv(env, "HOME"))
	if home == "" {
		home = strings.TrimSpace(agent.LookupChildEnv(env, "USERPROFILE"))
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".codex")
}

// BuildProbeArgv builds a subcommand-specific Codex probe invocation plan from
// command (resolved program + optional wrapper prefix / inline flags) and args.
//
// Rules (verified against codex-cli 0.174.0):
//   - `ProbeAppServerStdio`: passes ONLY `-c`/`--config`, `--enable`, `--disable`,
//     and `--strict-config` (NEVER `-p`/`--profile`, `--oss`, or `--local-provider`).
//   - `ProbeLoginStatus`: passes ONLY `-c`/`--config`, `--enable`, and `--disable`
//     (NEVER `-p`/`--profile`, `--oss`, `--local-provider`, or `--strict-config`).
//   - `--oss` / `--local-provider` => immediate `CodexAuthExternalProv`.
//   - `--remote` / `--remote-auth-token-env` => immediate fail-closed `CodexAuthUnknown`.
//   - `-p <name>` / `--profile=<name>` => reads `<CODEX_HOME>/<name>.config.toml`
//     top-level `model_provider` / `cli_auth_credentials_store` into `-c` overrides,
//     or returns immediate fail-closed `CodexAuthUnknown` when missing, unparseable,
//     or ambiguous.
func BuildProbeArgv(command, args []string, env map[string]string, subcmd ProbeSubcommand) ProbePlan {
	prefix, inlineArgs := SplitCommandPrefix(command)
	allArgs := slices.Concat(inlineArgs, args)
	parsed := parseProbeCLIArgs(allArgs)

	plan := ProbePlan{
		Profile:           parsed.profile,
		ProviderHint:      parsed.providerHint,
		CredStoreHint:     parsed.credStoreHint,
		StrictConfig:      parsed.strictConfig,
		EffectiveFlagsKey: parsed.authFlagsKey,
	}

	if parsed.oss {
		prov := cmp.Or(parsed.localProvider, "oss")
		plan.ProviderHint = prov
		plan.Immediate = &EffectiveAuth{
			Kind:     CodexAuthExternalProv,
			Provider: prov,
			Via:      ExternalProviderLabel(prov),
		}
		return plan
	}
	if parsed.externalRemote {
		plan.Immediate = &EffectiveAuth{Kind: CodexAuthUnknown}
		return plan
	}

	var profileFlags []string
	if parsed.profileInvalid {
		plan.Immediate = &EffectiveAuth{Kind: CodexAuthUnknown}
		return plan
	}
	if parsed.profile != "" {
		prof, ok := readProfileAuthOverrides(parsed.profile, env)
		if !ok {
			plan.Immediate = &EffectiveAuth{Kind: CodexAuthUnknown}
			return plan
		}
		profileFlags = prof.cFlags
		if plan.ProviderHint == "" && prof.modelProvider != "" {
			plan.ProviderHint = prof.modelProvider
		}
		if plan.CredStoreHint == "" && prof.credStore != "" {
			plan.CredStoreHint = prof.credStore
		}
	}

	if len(prefix) == 0 || strings.TrimSpace(prefix[0]) == "" {
		plan.Immediate = &EffectiveAuth{Kind: CodexAuthUnknown}
		return plan
	}

	argv := make([]string, 0, len(prefix)+2+len(profileFlags)+len(parsed.configOverrides)*2+len(parsed.enableFlags)*2+len(parsed.disableFlags)*2+1)
	argv = append(argv, prefix...)
	switch subcmd {
	case ProbeAppServerStdio:
		argv = append(argv, "app-server", "--stdio")
	case ProbeLoginStatus:
		argv = append(argv, "login", "status")
	}
	// Profile overrides precede explicit CLI -c overrides so CLI wins on conflict.
	argv = append(argv, profileFlags...)
	for _, kv := range parsed.configOverrides {
		argv = append(argv, "-c", kv)
	}
	for _, en := range parsed.enableFlags {
		argv = append(argv, "--enable", en)
	}
	for _, dis := range parsed.disableFlags {
		argv = append(argv, "--disable", dis)
	}
	if subcmd == ProbeAppServerStdio && parsed.strictConfig {
		argv = append(argv, "--strict-config")
	}
	plan.Argv = argv
	return plan
}

// ReadHomeConfigAuth inspects `<CODEX_HOME>/config.toml` (bounded to 1 MiB)
// for top-level `model_provider` and `cli_auth_credentials_store` (plus an
// active `[profiles.<name>]` table when top-level `profile` is set in
// `config.toml`).
//
// Missing `config.toml` returns ("", "", true). An existing file that is
// unreadable, oversized, unparseable TOML, or has non-string auth fields
// returns ("", "", false) so callers can fail closed.
func ReadHomeConfigAuth(env map[string]string) (modelProvider, credStore string, ok bool) {
	homeDir := codexHomeFromEnv(env)
	if homeDir == "" {
		return "", "", true
	}
	doc, status := sharedCodexTOMLCache.load(filepath.Join(homeDir, "config.toml"))
	switch status {
	case codexTOMLNotExist:
		return "", "", true
	case codexTOMLInvalid:
		return "", "", false
	}
	if doc.modelProviderBad || doc.credStoreBad || doc.profileBad {
		return "", "", false
	}
	modelProvider = doc.modelProvider
	credStore = doc.credStore
	if doc.profile != "" {
		if sub, hasSub := doc.profileAuth[doc.profile]; hasSub {
			if sub.modelProviderBad || sub.credStoreBad {
				return "", "", false
			}
			if sub.modelProvider != "" {
				modelProvider = sub.modelProvider
			}
			if sub.credStore != "" {
				credStore = sub.credStore
			}
		}
	}
	return modelProvider, credStore, true
}

func validCodexProfileName(name string) bool {
	return name != "" && !strings.ContainsAny(name, `/\`) && name != "." && name != ".."
}

// ConfigModelEffortPaths returns the Codex TOML file paths consulted by
// ReadConfigModelEffort for command and env (empty when CLI flags already
// supply both model and effort or no CODEX_HOME can be resolved).
func ConfigModelEffortPaths(command []string, env map[string]string) []string {
	var cliProfile string
	if len(command) > 1 {
		split := SplitRemoteLaunch(command)
		if strings.TrimSpace(split.Model) != "" && strings.TrimSpace(split.Effort) != "" {
			return nil
		}
		if !split.ProfileInvalid {
			cliProfile = strings.TrimSpace(split.Profile)
		}
	}
	homeDir := codexHomeFromEnv(env)
	if homeDir == "" {
		return nil
	}
	cfgPath := filepath.Join(homeDir, "config.toml")
	profName := cliProfile
	if profName == "" {
		if doc, status := sharedCodexTOMLCache.load(cfgPath); status == codexTOMLOK {
			profName = doc.profile
		}
	}
	if validCodexProfileName(profName) {
		return []string{cfgPath, filepath.Join(homeDir, profName+".config.toml")}
	}
	return []string{cfgPath}
}

// ReadConfigModelEffort resolves Codex's effective default model and reasoning
// effort from CLI launch flags (--model/-m, -c model=..., -c model_reasoning_effort=...,
// -p/--profile) and `<CODEX_HOME>/config.toml` (bounded to maxProfileConfigBytes).
func ReadConfigModelEffort(command []string, env map[string]string) (model, effort string) {
	var cliProfile string
	if len(command) > 1 {
		split := SplitRemoteLaunch(command)
		model = strings.TrimSpace(split.Model)
		effort = strings.TrimSpace(split.Effort)
		if !split.ProfileInvalid {
			cliProfile = strings.TrimSpace(split.Profile)
		}
		if model != "" && effort != "" {
			return model, effort
		}
	}
	homeDir := codexHomeFromEnv(env)
	if homeDir == "" {
		return model, effort
	}
	doc, status := sharedCodexTOMLCache.load(filepath.Join(homeDir, "config.toml"))
	hasDoc := status == codexTOMLOK
	profName := cliProfile
	if profName == "" && hasDoc {
		profName = doc.profile
	}
	if validCodexProfileName(profName) {
		if hasDoc {
			if sub, ok := doc.profileValues[profName]; ok {
				if model == "" {
					model = sub.model
				}
				if effort == "" {
					effort = sub.effort
				}
			}
		}
		if model == "" || effort == "" {
			if pdoc, pstatus := sharedCodexTOMLCache.load(filepath.Join(homeDir, profName+".config.toml")); pstatus == codexTOMLOK {
				if model == "" {
					model = pdoc.model
				}
				if effort == "" {
					effort = pdoc.effort
				}
			}
		}
	}
	if hasDoc {
		if model == "" {
			model = doc.model
		}
		if effort == "" {
			effort = doc.effort
		}
	}
	return model, effort
}

// EffectiveCredentialsStore resolves the effective `cli_auth_credentials_store`
// setting from CLI `-c` flags (highest precedence), `-p`/`--profile` config,
// and `<CODEX_HOME>/config.toml` (lowest precedence).
func EffectiveCredentialsStore(command, args []string, env map[string]string) string {
	_, inlineArgs := SplitCommandPrefix(command)
	allArgs := slices.Concat(inlineArgs, args)
	parsed := parseProbeCLIArgs(allArgs)
	if parsed.credStoreHint != "" {
		return parsed.credStoreHint
	}
	if parsed.profile != "" && !parsed.profileInvalid {
		if prof, ok := readProfileAuthOverrides(parsed.profile, env); ok && prof.credStore != "" {
			return prof.credStore
		}
	}
	_, cfgStore, ok := ReadHomeConfigAuth(env)
	if ok {
		return cfgStore
	}
	return ""
}

// EffectiveAuthFlagsKey returns a canonical string capturing auth/provider-affecting
// CLI flags in command+args (empty when none are set).
func EffectiveAuthFlagsKey(command, args []string, _ map[string]string) string {
	_, inlineArgs := SplitCommandPrefix(command)
	allArgs := slices.Concat(inlineArgs, args)
	return parseProbeCLIArgs(allArgs).authFlagsKey
}

// InspectProfileAuth checks whether a managed `--remote` Codex session launched
// with `-p`/`--profile` (which `codex app-server` itself cannot accept) forces an
// external provider or fail-closed auth state. Returns nil when the profile is
// absent or only overrides non-auth settings so live app-server auth can proceed.
func InspectProfileAuth(profile string, profileInvalid bool, serverArgs []string, env map[string]string) *EffectiveAuth {
	if profileInvalid {
		return &EffectiveAuth{Kind: CodexAuthUnknown}
	}
	if profile == "" {
		return nil
	}
	prof, ok := readProfileAuthOverrides(profile, env)
	if !ok {
		return &EffectiveAuth{Kind: CodexAuthUnknown}
	}

	var hasCLIMP, hasCLIStore bool
	parsedServer := parseProbeCLIArgs(serverArgs)
	for _, kv := range parsedServer.configOverrides {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "model_provider":
			hasCLIMP = true
		case "cli_auth_credentials_store":
			hasCLIStore = true
		}
	}

	if prof.modelProvider != "" && !strings.EqualFold(prof.modelProvider, "openai") && !hasCLIMP {
		return &EffectiveAuth{
			Kind:     CodexAuthExternalProv,
			Provider: prof.modelProvider,
			Via:      ExternalProviderLabel(prof.modelProvider),
		}
	}
	if prof.credStore != "" && !hasCLIStore {
		// Managed app-server did not receive `-p`, so its effective credential
		// store does not reflect the profile's `cli_auth_credentials_store`.
		return &EffectiveAuth{Kind: CodexAuthUnknown}
	}
	return nil
}
