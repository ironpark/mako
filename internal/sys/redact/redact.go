// Package redact scrubs secrets, credentials, private keys, sensitive
// configuration fields, and (optionally) machine-identifying metadata from
// diagnostic reports, logs, crash dumps, and exported support bundles.
//
// It is a pure L0 foundation package (stdlib only).
package redact

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
)

const (
	// Placeholder replaces scrubbed secret values.
	Placeholder = "[REDACTED]"
	// PrivateKeyPlaceholder replaces PEM and OpenSSH private key blocks.
	PrivateKeyPlaceholder = "[REDACTED PRIVATE KEY]"
	// DefaultMinSecretLen is the minimum length of a dynamically registered
	// secret value eligible for substring scrubbing, avoiding false matches on
	// short common tokens such as "true" or "auto".
	DefaultMinSecretLen = 6
)

// Options configures a Redactor instance.
type Options struct {
	// Anonymize hashes/truncates peer IDs, node IDs, node names, hostnames,
	// .b32.i2p overlay addresses, and $HOME paths.
	Anonymize bool
	// MinSecretLen overrides DefaultMinSecretLen when > 0.
	MinSecretLen int
	// Salt is mixed into Anonymize hashes when non-empty so pseudonyms stay
	// consistent within a single bundle without being reversible across users.
	Salt string
}

type replacement struct {
	old string
	new string
}

// Redactor scrubs secrets and optionally anonymizes host/mesh identifiers.
// Safe for concurrent use by multiple goroutines.
type Redactor struct {
	opts Options

	mu        sync.RWMutex
	rawSecret map[string]struct{}
	peerIDs   map[string]struct{}
	nodeNames map[string]struct{}
	hostnames map[string]struct{}
	homeDirs  map[string]struct{}

	dirty       bool
	secretRepls []replacement
	anonRepls   []replacement
}

// New creates a Redactor with default options.
func New() *Redactor {
	return NewWithOptions(Options{})
}

// NewWithOptions creates a Redactor with opts.
func NewWithOptions(opts Options) *Redactor {
	if opts.MinSecretLen <= 0 {
		opts.MinSecretLen = DefaultMinSecretLen
	}
	return &Redactor{
		opts:      opts,
		rawSecret: make(map[string]struct{}),
		peerIDs:   make(map[string]struct{}),
		nodeNames: make(map[string]struct{}),
		hostnames: make(map[string]struct{}),
		homeDirs:  make(map[string]struct{}),
	}
}

// AnonymizeEnabled reports whether identifier/path anonymization is active.
func (r *Redactor) AnonymizeEnabled() bool {
	if r == nil {
		return false
	}
	return r.opts.Anonymize
}

// RegisterSecret registers one or more secret values for exact, JSON-escaped,
// URL-escaped, and Base64-encoded scrubbing. Values shorter than MinSecretLen
// (after trimming whitespace) are ignored.
func (r *Redactor) RegisterSecret(values ...string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range values {
		for _, candidate := range []string{v, strings.TrimSpace(v)} {
			if len(candidate) < r.opts.MinSecretLen {
				continue
			}
			if _, exists := r.rawSecret[candidate]; !exists {
				r.rawSecret[candidate] = struct{}{}
				r.dirty = true
			}
		}
	}
}

// RegisterPeerID registers peer or node IDs to be hashed when Anonymize is on.
func (r *Redactor) RegisterPeerID(ids ...string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if len(id) < 4 {
			continue
		}
		if _, exists := r.peerIDs[id]; !exists {
			r.peerIDs[id] = struct{}{}
			r.dirty = true
		}
	}
}

// RegisterNodeName registers human-readable node names to be hashed when
// Anonymize is on.
func (r *Redactor) RegisterNodeName(names ...string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range names {
		name = strings.TrimSpace(name)
		if len(name) < 2 {
			continue
		}
		if _, exists := r.nodeNames[name]; !exists {
			r.nodeNames[name] = struct{}{}
			r.dirty = true
		}
	}
}

// RegisterHostname registers hostnames or SSH target hosts to be hashed when
// Anonymize is on.
func (r *Redactor) RegisterHostname(hosts ...string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if len(h) < 2 {
			continue
		}
		if _, exists := r.hostnames[h]; !exists {
			r.hostnames[h] = struct{}{}
			r.dirty = true
		}
	}
}

// RegisterHomeDir registers user home directory paths to be replaced with
// "$HOME" when Anonymize is on.
func (r *Redactor) RegisterHomeDir(dirs ...string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range dirs {
		d = strings.TrimSpace(d)
		if d == "" || d == "/" || d == `\` {
			continue
		}
		clean := filepath.Clean(d)
		if len(clean) < 3 {
			continue
		}
		if _, exists := r.homeDirs[clean]; !exists {
			r.homeDirs[clean] = struct{}{}
			r.dirty = true
		}
	}
}

func (r *Redactor) anonTag(prefix, value string) string {
	h := sha256.New()
	if r.opts.Salt != "" {
		h.Write([]byte(r.opts.Salt))
		h.Write([]byte{0})
	}
	h.Write([]byte(prefix))
	h.Write([]byte{0})
	h.Write([]byte(value))
	sum := h.Sum(nil)
	return prefix + "-" + hex.EncodeToString(sum[:4])
}

func (r *Redactor) rebuildLocked() {
	if !r.dirty {
		return
	}
	secretForms := make(map[string]struct{}, len(r.rawSecret)*4)
	for s := range r.rawSecret {
		addSecretEncodings(secretForms, s, r.opts.MinSecretLen)
	}
	sRepls := make([]replacement, 0, len(secretForms))
	for s := range secretForms {
		sRepls = append(sRepls, replacement{old: s, new: Placeholder})
	}
	sortReplacementsLongestFirst(sRepls)
	r.secretRepls = sRepls

	var aRepls []replacement
	if r.opts.Anonymize {
		seen := make(map[string]string)
		addAnon := func(raw, repl string) {
			if raw == "" || raw == repl {
				return
			}
			for _, form := range pathOrStringEncodings(raw) {
				if len(form) >= 2 {
					seen[form] = repl
				}
			}
		}
		for dir := range r.homeDirs {
			addAnon(dir, "$HOME")
			slash := filepath.ToSlash(dir)
			addAnon(slash, "$HOME")
		}
		for id := range r.peerIDs {
			addAnon(id, r.anonTag("peer", id))
		}
		for name := range r.nodeNames {
			addAnon(name, r.anonTag("node", name))
		}
		for host := range r.hostnames {
			addAnon(host, r.anonTag("host", host))
		}
		aRepls = make([]replacement, 0, len(seen))
		for k, v := range seen {
			aRepls = append(aRepls, replacement{old: k, new: v})
		}
		sortReplacementsLongestFirst(aRepls)
	}
	r.anonRepls = aRepls
	r.dirty = false
}

func sortReplacementsLongestFirst(repls []replacement) {
	slices.SortFunc(repls, func(a, b replacement) int {
		if len(a.old) != len(b.old) {
			return len(b.old) - len(a.old)
		}
		return strings.Compare(a.old, b.old)
	})
}

func addSecretEncodings(dst map[string]struct{}, s string, minLen int) {
	add := func(v string) {
		if len(v) >= minLen {
			dst[v] = struct{}{}
		}
	}
	add(s)
	if jb, err := json.Marshal(s); err == nil && len(jb) >= 2 {
		inner := string(jb[1 : len(jb)-1])
		add(inner)
		if strings.Contains(inner, "/") {
			add(strings.ReplaceAll(inner, "/", `\/`))
		}
	}
	add(url.QueryEscape(s))
	add(url.PathEscape(s))
	if len(s) >= 12 {
		add(base64.StdEncoding.EncodeToString([]byte(s)))
		add(base64.RawStdEncoding.EncodeToString([]byte(s)))
		add(base64.URLEncoding.EncodeToString([]byte(s)))
		add(base64.RawURLEncoding.EncodeToString([]byte(s)))
	}
}

func pathOrStringEncodings(s string) []string {
	out := []string{s}
	if jb, err := json.Marshal(s); err == nil && len(jb) >= 2 {
		inner := string(jb[1 : len(jb)-1])
		if inner != s {
			out = append(out, inner)
		}
	}
	return out
}

func (r *Redactor) snapshot() (secretRepls, anonRepls []replacement, opts Options) {
	if r == nil {
		return nil, nil, Options{MinSecretLen: DefaultMinSecretLen}
	}
	r.mu.RLock()
	if !r.dirty {
		s, a, o := r.secretRepls, r.anonRepls, r.opts
		r.mu.RUnlock()
		return s, a, o
	}
	r.mu.RUnlock()

	r.mu.Lock()
	r.rebuildLocked()
	s, a, o := r.secretRepls, r.anonRepls, r.opts
	r.mu.Unlock()
	return s, a, o
}

// Regular expressions compiled once at init for secret pattern detection.
var (
	// Closed PEM / OpenSSH / PGP private key blocks (multi-line).
	rePEMBlock = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 _-]*PRIVATE KEY[A-Z0-9 _-]*-----.*?-----END [A-Z0-9 _-]*PRIVATE KEY[A-Z0-9 _-]*-----`)
	// Single-line literal \n-escaped PEM private key blocks in JSON or logs.
	rePEMEscaped = regexp.MustCompile(`-----BEGIN [A-Z0-9 _-]*PRIVATE KEY[A-Z0-9 _-]*-----(?:\\[rn]|[A-Za-z0-9+/=: \t-])+-----END [A-Z0-9 _-]*PRIVATE KEY[A-Z0-9 _-]*-----`)
	// Unclosed/truncated PEM private key header (e.g. cut off at end of log tail).
	rePEMUnclosed = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 _-]*PRIVATE KEY[A-Z0-9 _-]*-----.*$`)

	// URL userinfo credentials: scheme://user:pass@host
	reURLUserInfo = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s:@"'` + "`" + `]+:[^/\s@"'` + "`" + `]+)@`)

	// HTTP Authorization / Proxy-Authorization headers in logs or dumps.
	reAuthHeader = regexp.MustCompile(`(?i)\b(proxy-authorization|authorization)(\s*[:=]\s*)(?:(?:bearer|basic|token|digest)\s+)?([^\s"'` + "`" + `,;}\]]+)`)

	// Standalone Bearer tokens: "Bearer <token>"
	reBearerToken = regexp.MustCompile(`(?i)\b(bearer)\s+([A-Za-z0-9._~+/=-]{8,})`)

	// Common API token prefixes:
	// - OpenAI / Anthropic / OpenRouter: sk-...
	// - GitHub PAT & OAuth: ghp_, gho_, ghu_, ghs_, ghr_, github_pat_
	// - Slack: xoxb-, xoxp-, xoxa-, xoxr-, xapp-
	// - Google API keys: AIza...
	// - GitLab PAT: glpat-...
	// - AWS Access Key ID: AKIA...
	// - JWT 3-part tokens: eyJ...
	reTokenPrefixes = regexp.MustCompile(
		`\b(?:` +
			`sk-[A-Za-z0-9_-]{12,}` +
			`|gh[pousr]_[A-Za-z0-9]{16,}` +
			`|github_pat_[A-Za-z0-9_]{16,}` +
			`|xox[bpar]-[A-Za-z0-9-]{10,}` +
			`|xapp-[A-Za-z0-9-]{10,}` +
			`|AIza[0-9A-Za-z_-]{20,}` +
			`|glpat-[A-Za-z0-9_=-]{12,}` +
			`|AKIA[0-9A-Z]{16}` +
			`|eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}` +
			`)`,
	)

	// External secret references (op://... and keychain://...).
	reSecretRefs = regexp.MustCompile(`\b(op|keychain)://[^\s"'` + "`" + `,;}\]]+`)

	// Inline JSON key-value pairs inside unstructured text/log lines.
	reInlineJSONKV = regexp.MustCompile(`"([A-Za-z0-9_.-]+)"(\s*:\s*)"((?:[^"\\]|\\.)*)"`)

	// CLI flags: --api-key=foo, --token foo, -password=bar
	reCLIFlagEq    = regexp.MustCompile(`(--?[A-Za-z0-9][A-Za-z0-9_-]*)=([^\s"'` + "`" + `]+|"[^"]*"|'[^']*')`)
	reCLIFlagSpace = regexp.MustCompile(`(--?[A-Za-z0-9][A-Za-z0-9_-]*)(\s+)("[^"]*"|'[^']*'|[^\s\-"'` + "`" + `][^\s"'` + "`" + `]*)`)

	// Key-value pairs in TOML, YAML, .env, or structured log output (slog key=val).
	reLineKVQuoted   = regexp.MustCompile(`^(\s*(?:export\s+)?['"]?[A-Za-z0-9_.-]+['"]?\s*[:=]\s*)(["'])((?:\\.|[^"'\\])*)(["'])(.*)$`)
	reLineKVUnquoted = regexp.MustCompile(`^(\s*(?:export\s+)?['"]?[A-Za-z0-9_.-]+['"]?\s*[:=]\s*)([^\s#"'][^#"']*)(.*)$`)
	reInlineSlogKV   = regexp.MustCompile(`\b([A-Za-z0-9_.-]+)=("[^"\\]*(?:\\.[^"\\]*)*"|'[^']*'|\S+)`)

	// TOML table header: [env], [agents.claude.env], [[profiles.env]]
	reTOMLSection = regexp.MustCompile(`^\s*\[\[?\s*([^\]]+?)\s*\]\]?\s*(?:#.*)?$`)
	// YAML mapping header with empty value: "  env:"
	reYAMLMapHeader = regexp.MustCompile(`^(\s*)['"]?([A-Za-z0-9_.-]+)['"]?\s*:\s*(?:#.*)?$`)
	// YAML/TOML generic assignment inside an env block.
	reEnvBlockEntry = regexp.MustCompile(`^(\s*(?:-\s*)?['"]?[A-Za-z0-9_.-]+['"]?\s*[:=]\s*)(.+)$`)

	// Anonymize patterns: .b32.i2p overlay addresses & Unix/Windows home paths.
	reB32Addr     = regexp.MustCompile(`\b([a-z2-7]{32,64})\.b32\.i2p\b`)
	reUnixHome    = regexp.MustCompile(`(/(?:Users|home)/)([^/\s"'` + "`" + `:\\]+)`)
	reWindowsHome = regexp.MustCompile(`(?i)(\b[A-Z]:\\+Users\\+)([^\\\s"'` + "`" + `/]+)`)
)

// nonSensitiveNormalizedKeys lists structural, boolean, or counter field names
// that contain words like "token", "key", or "secret" without holding a secret.
var nonSensitiveNormalizedKeys = map[string]bool{
	"apikeyenv":        true,
	"hasapikey":        true,
	"keysource":        true,
	"secretstore":      true,
	"secretsnote":      true,
	"secretpub":        true,
	"budgettokens":     true,
	"tokenbudget":      true,
	"maxtokens":        true,
	"mintokens":        true,
	"inputtokens":      true,
	"outputtokens":     true,
	"totaltokens":      true,
	"prompttokens":     true,
	"completiontokens": true,
	"cachedtokens":     true,
	"cachereadtokens":  true,
	"cachewritetokens": true,
	"reasoningtokens":  true,
	"tokencount":       true,
}

var exactSensitiveNormalized = map[string]bool{
	"apikey":             true,
	"apisecret":          true,
	"token":              true,
	"accesstoken":        true,
	"refreshtoken":       true,
	"idtoken":            true,
	"authtoken":          true,
	"bottoken":           true,
	"sessiontoken":       true,
	"bearertoken":        true,
	"secret":             true,
	"secretkey":          true,
	"clientsecret":       true,
	"webhooksecret":      true,
	"signingsecret":      true,
	"password":           true,
	"passwd":             true,
	"passphrase":         true,
	"pwd":                true,
	"authorization":      true,
	"proxyauthorization": true,
	"bearer":             true,
	"privatekey":         true,
	"privatekeypem":      true,
	"seed":               true,
	"seedphrase":         true,
	"mnemonic":           true,
	"cookie":             true,
	"cookies":            true,
	"setcookie":          true,
	"credential":         true,
	"credentials":        true,
}

var sensitiveWordSuffixes = []string{
	"apikey",
	"apisecret",
	"accesstoken",
	"refreshtoken",
	"authtoken",
	"sessiontoken",
	"bearertoken",
	"clientsecret",
	"privatekey",
	"secretkey",
	"signingsecret",
	"webhooksecret",
}

var sensitiveLeafWords = map[string]bool{
	"apikey":        true,
	"password":      true,
	"passwd":        true,
	"passphrase":    true,
	"pwd":           true,
	"secret":        true,
	"token":         true,
	"authorization": true,
	"bearer":        true,
	"seed":          true,
	"mnemonic":      true,
	"cookie":        true,
	"cookies":       true,
	"credential":    true,
	"credentials":   true,
}

// IsSensitiveKey reports whether a configuration, JSON, YAML, TOML, CLI flag,
// or environment key name denotes a secret or credential field.
func IsSensitiveKey(key string) bool {
	k := strings.TrimSpace(key)
	k = strings.Trim(k, `"'`)
	k = strings.TrimLeft(k, "-")
	if k == "" {
		return false
	}
	// If dotted/slashed path (e.g. "auth.api_key"), check the leaf key.
	if idx := strings.LastIndexAny(k, "./"); idx >= 0 && idx+1 < len(k) {
		k = k[idx+1:]
	}
	words := splitIdentifierWords(k)
	if len(words) == 0 {
		return false
	}
	norm := strings.Join(words, "")
	if nonSensitiveNormalizedKeys[norm] {
		return false
	}
	if words[0] == "has" || words[0] == "is" {
		return false
	}
	if len(words) >= 2 && words[len(words)-1] == "env" {
		return false
	}
	if exactSensitiveNormalized[norm] {
		return true
	}
	for _, suf := range sensitiveWordSuffixes {
		if strings.HasSuffix(norm, suf) {
			return true
		}
	}
	last := words[len(words)-1]
	return sensitiveLeafWords[last]
}

func isEnvMapKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(strings.Trim(key, `"'`)))
	if idx := strings.LastIndex(k, "."); idx >= 0 {
		k = k[idx+1:]
	}
	return k == "env" || k == "environment" || k == "environ"
}

func splitIdentifierWords(s string) []string {
	var words []string
	var cur strings.Builder
	runes := []rune(s)
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, strings.ToLower(cur.String()))
			cur.Reset()
		}
	}
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if i > 0 && unicode.IsUpper(r) {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur.WriteRune(r)
	}
	flush()
	return words
}

// RedactBytes scrubs secrets from b and returns a newly allocated slice.
func (r *Redactor) RedactBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return []byte(r.RedactString(string(b)))
}

// RedactString scrubs registered secrets, private keys, tokens, sensitive
// key-value assignments, env blocks, and (when enabled) anonymized identifiers.
func (r *Redactor) RedactString(s string) string {
	if s == "" {
		return ""
	}
	secretRepls, anonRepls, opts := r.snapshot()

	// 1. Registered explicit secrets (exact, JSON-escaped, URL-escaped, base64).
	for _, rep := range secretRepls {
		if strings.Contains(s, rep.old) {
			s = strings.ReplaceAll(s, rep.old, rep.new)
		}
	}

	// 2. Private key blocks (closed multi-line, \n-escaped single-line, and truncated).
	if strings.Contains(s, "PRIVATE KEY") {
		s = rePEMBlock.ReplaceAllString(s, PrivateKeyPlaceholder)
		s = rePEMEscaped.ReplaceAllString(s, PrivateKeyPlaceholder)
		s = rePEMUnclosed.ReplaceAllString(s, PrivateKeyPlaceholder)
	}

	// 3. URL userinfo, Authorization/Bearer headers, secretrefs, and token prefixes.
	if strings.Contains(s, "://") {
		s = reURLUserInfo.ReplaceAllString(s, "${1}"+Placeholder+"@")
		s = reSecretRefs.ReplaceAllString(s, "${1}://"+Placeholder)
	}
	s = reAuthHeader.ReplaceAllString(s, "${1}${2}"+Placeholder)
	s = reBearerToken.ReplaceAllString(s, "${1} "+Placeholder)
	s = reTokenPrefixes.ReplaceAllString(s, Placeholder)

	// 4. Inline JSON string fields inside logs or text.
	if strings.Contains(s, `"`) && strings.Contains(s, ":") {
		s = reInlineJSONKV.ReplaceAllStringFunc(s, func(m string) string {
			sub := reInlineJSONKV.FindStringSubmatch(m)
			if len(sub) != 4 || !IsSensitiveKey(sub[1]) {
				return m
			}
			if sub[3] == "" || sub[3] == Placeholder {
				return m
			}
			return `"` + sub[1] + `"` + sub[2] + `"` + Placeholder + `"`
		})
	}

	// 5. Line-by-line TOML/YAML env blocks, assignments, CLI flags, and slog KV pairs.
	s = redactLines(s)

	// 6. Optional identifier & path anonymization.
	if opts.Anonymize {
		s = r.applyAnonymizeText(s, anonRepls)
	}
	return s
}

func redactLines(s string) string {
	lines := strings.Split(s, "\n")
	inTOMLEnv := false
	inYAMLEnv := false
	yamlEnvIndent := 0

	for i, rawLine := range lines {
		cr := ""
		line := rawLine
		if strings.HasSuffix(line, "\r") {
			cr = "\r"
			line = line[:len(line)-1]
		}
		trimmed := strings.TrimSpace(line)

		// Detect TOML table headers like [env] or [agents.claude.env].
		if m := reTOMLSection.FindStringSubmatch(line); len(m) == 2 {
			inTOMLEnv = isEnvMapKey(m[1])
			inYAMLEnv = false
			continue
		}

		// Track YAML indented env: blocks.
		if inYAMLEnv {
			if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
				indent := leadingIndentWidth(line)
				if indent <= yamlEnvIndent {
					inYAMLEnv = false
				} else {
					lines[i] = redactEnvBlockAssignment(line) + cr
					continue
				}
			}
		}
		if m := reYAMLMapHeader.FindStringSubmatch(line); len(m) == 3 {
			if isEnvMapKey(m[2]) {
				inYAMLEnv = true
				yamlEnvIndent = leadingIndentWidth(m[1])
				continue
			}
		}

		if inTOMLEnv {
			if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
				lines[i] = redactEnvBlockAssignment(line) + cr
				continue
			}
		}

		line = redactSingleLineKV(line)
		lines[i] = line + cr
	}
	return strings.Join(lines, "\n")
}

func leadingIndentWidth(s string) int {
	n := 0
	for _, ch := range s {
		switch ch {
		case ' ':
			n++
		case '\t':
			n += 2
		default:
			return n
		}
	}
	return n
}

func redactEnvBlockAssignment(line string) string {
	m := reEnvBlockEntry.FindStringSubmatch(line)
	if len(m) != 3 {
		return line
	}
	prefix, rest := m[1], strings.TrimSpace(m[2])
	if rest == "" || strings.HasPrefix(rest, "#") {
		return line
	}
	comment := ""
	if idx := findUnquotedComment(m[2]); idx >= 0 {
		comment = " " + strings.TrimSpace(m[2][idx:])
	}
	if strings.HasPrefix(rest, `"`) || strings.HasPrefix(rest, `'`) {
		q := string(rest[0])
		return prefix + q + Placeholder + q + comment
	}
	return prefix + `"` + Placeholder + `"` + comment
}

func findUnquotedComment(s string) int {
	var quote byte
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && quote == '"' {
			escaped = true
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return i
		}
	}
	return -1
}

func extractLHSKey(prefix string) string {
	p := strings.TrimSpace(prefix)
	p = strings.TrimPrefix(p, "export ")
	p = strings.TrimSpace(p)
	p = strings.TrimRight(p, ":=")
	p = strings.TrimSpace(p)
	return strings.Trim(p, `"'`)
}

func redactSingleLineKV(line string) string {
	// Whole-line quoted assignment: KEY = "secret" or password: 'secret'
	if m := reLineKVQuoted.FindStringSubmatch(line); len(m) == 6 {
		key := extractLHSKey(m[1])
		if IsSensitiveKey(key) && m[3] != "" {
			line = m[1] + m[2] + Placeholder + m[4] + m[5]
		}
	} else if m := reLineKVUnquoted.FindStringSubmatch(line); len(m) == 4 {
		key := extractLHSKey(m[1])
		val := strings.TrimSpace(m[2])
		if IsSensitiveKey(key) && val != "" && val != "{}" && val != "[]" && val != "null" && val != "true" && val != "false" {
			line = m[1] + Placeholder + m[3]
		}
	}

	// Inline slog/env key=value tokens on log lines.
	if strings.Contains(line, "=") {
		line = reInlineSlogKV.ReplaceAllStringFunc(line, func(tok string) string {
			sub := reInlineSlogKV.FindStringSubmatch(tok)
			if len(sub) != 3 || !IsSensitiveKey(sub[1]) {
				return tok
			}
			v := sub[2]
			if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
				if len(v) == 2 {
					return tok
				}
				return sub[1] + "=" + string(v[0]) + Placeholder + string(v[len(v)-1])
			}
			return sub[1] + "=" + Placeholder
		})
	}

	// CLI flags: --api-key=value and --api-key value.
	if strings.Contains(line, "-") {
		line = reCLIFlagEq.ReplaceAllStringFunc(line, func(tok string) string {
			sub := reCLIFlagEq.FindStringSubmatch(tok)
			if len(sub) != 3 || !IsSensitiveKey(sub[1]) {
				return tok
			}
			return sub[1] + "=" + Placeholder
		})
		line = reCLIFlagSpace.ReplaceAllStringFunc(line, func(tok string) string {
			sub := reCLIFlagSpace.FindStringSubmatch(tok)
			if len(sub) != 4 || !IsSensitiveKey(sub[1]) {
				return tok
			}
			return sub[1] + sub[2] + Placeholder
		})
	}
	return line
}

func (r *Redactor) applyAnonymizeText(s string, anonRepls []replacement) string {
	for _, rep := range anonRepls {
		if strings.Contains(s, rep.old) {
			s = strings.ReplaceAll(s, rep.old, rep.new)
		}
	}
	if strings.Contains(s, ".b32.i2p") {
		s = reB32Addr.ReplaceAllStringFunc(s, func(addr string) string {
			base := strings.TrimSuffix(addr, ".b32.i2p")
			return r.anonTag("b32", base) + ".b32.i2p"
		})
	}
	s = reUnixHome.ReplaceAllStringFunc(s, func(m string) string {
		sub := reUnixHome.FindStringSubmatch(m)
		if len(sub) != 3 || sub[2] == "[USER]" {
			return m
		}
		return sub[1] + "[USER]"
	})
	s = reWindowsHome.ReplaceAllStringFunc(s, func(m string) string {
		sub := reWindowsHome.FindStringSubmatch(m)
		if len(sub) != 3 || sub[2] == "[USER]" {
			return m
		}
		return sub[1] + "[USER]"
	})
	return s
}

var (
	anonymizeIDKeys = map[string]string{
		"node_id":        "node",
		"nodeid":         "node",
		"peer_id":        "peer",
		"peerid":         "peer",
		"parent_node_id": "node",
		"router_hash":    "router",
	}
	anonymizeHostKeys = map[string]string{
		"hostname":   "host",
		"host":       "host",
		"jump_host":  "host",
		"proxy_jump": "host",
		"addr":       "addr",
	}
)

// RedactJSON parses raw JSON, scrubs sensitive keys, arbitrary values inside
// "env" maps/arrays, registered secrets, and (optionally) anonymized fields,
// and returns formatted JSON. If raw is not valid JSON, it falls back to
// RedactBytes so malformed or truncated JSON files never leak secrets.
func (r *Redactor) RedactJSON(raw []byte) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return r.RedactBytes(raw)
	}
	// Reject trailing non-whitespace tokens (e.g. NDJSON streams) -> line-by-line JSON/text.
	var extra any
	if dec.Decode(&extra) == nil {
		return r.redactNDJSONOrText(raw)
	}
	sanitized := r.redactJSONValue(doc, false)
	out, err := json.MarshalIndent(sanitized, "", "  ")
	if err != nil {
		return r.RedactBytes(raw)
	}
	return append(out, '\n')
}

func (r *Redactor) redactNDJSONOrText(raw []byte) []byte {
	lines := bytes.Split(raw, []byte("\n"))
	var out bytes.Buffer
	for i, line := range lines {
		if i > 0 {
			out.WriteByte('\n')
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
			dec := json.NewDecoder(bytes.NewReader(trimmed))
			dec.UseNumber()
			var v any
			if err := dec.Decode(&v); err == nil {
				sanitized := r.redactJSONValue(v, false)
				if b, err := json.Marshal(sanitized); err == nil {
					out.Write(b)
					continue
				}
			}
		}
		out.WriteString(r.RedactString(string(line)))
	}
	return out.Bytes()
}

func (r *Redactor) redactJSONValue(v any, insideEnv bool) any {
	switch x := v.(type) {
	case string:
		if insideEnv {
			return Placeholder
		}
		return r.RedactString(x)
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			if insideEnv {
				if s, ok := elem.(string); ok {
					if k, _, hasEq := strings.Cut(s, "="); hasEq && k != "" {
						out[i] = r.RedactString(k) + "=" + Placeholder
						continue
					}
					out[i] = Placeholder
					continue
				}
			}
			out[i] = r.redactJSONValue(elem, insideEnv)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		_, hasNodeSibling := x["node_id"]
		if !hasNodeSibling {
			_, hasNodeSibling = x["revision"]
		}
		for k, val := range x {
			cleanKey := r.RedactString(k)
			if insideEnv {
				out[cleanKey] = Placeholder
				continue
			}
			if isEnvMapKey(k) {
				switch envVal := val.(type) {
				case map[string]any:
					redactedEnv := make(map[string]any, len(envVal))
					for ek := range envVal {
						redactedEnv[r.RedactString(ek)] = Placeholder
					}
					out[cleanKey] = redactedEnv
					continue
				case []any:
					out[cleanKey] = r.redactJSONValue(envVal, true)
					continue
				}
			}
			if IsSensitiveKey(k) {
				switch tv := val.(type) {
				case nil:
					out[cleanKey] = nil
				case bool:
					out[cleanKey] = tv
				case string:
					if tv == "" {
						out[cleanKey] = ""
					} else {
						out[cleanKey] = Placeholder
					}
				default:
					out[cleanKey] = Placeholder
				}
				continue
			}
			if r != nil && r.opts.Anonymize {
				if sval, ok := val.(string); ok && sval != "" {
					lk := strings.ToLower(strings.TrimSpace(k))
					if prefix, match := anonymizeIDKeys[lk]; match {
						out[cleanKey] = r.anonTag(prefix, sval)
						continue
					}
					if prefix, match := anonymizeHostKeys[lk]; match {
						out[cleanKey] = r.anonTag(prefix, sval)
						continue
					}
					if lk == "name" && hasNodeSibling {
						out[cleanKey] = r.anonTag("node", sval)
						continue
					}
					if (lk == "tailnet_hosts" || lk == "peers") && sval != "" {
						out[cleanKey] = r.anonTag("peer", sval)
						continue
					}
				}
				if arr, ok := val.([]any); ok {
					lk := strings.ToLower(strings.TrimSpace(k))
					if lk == "tailnet_hosts" || lk == "peers" || lk == "addrs" || lk == "multiaddrs" {
						anonArr := make([]any, len(arr))
						for i, item := range arr {
							if s, ok := item.(string); ok && s != "" {
								anonArr[i] = r.anonTag("addr", s)
							} else {
								anonArr[i] = r.redactJSONValue(item, false)
							}
						}
						out[cleanKey] = anonArr
						continue
					}
				}
			}
			out[cleanKey] = r.redactJSONValue(val, false)
		}
		return out
	default:
		if insideEnv && v != nil {
			return Placeholder
		}
		return v
	}
}
