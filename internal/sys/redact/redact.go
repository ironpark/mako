// Package redact scrubs secrets, credentials, private keys, sensitive
// configuration fields, and (optionally) machine-identifying metadata from
// diagnostic reports, logs, crash dumps, and exported support bundles.
//
// It is a pure L0 foundation package (stdlib only).
package redact

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/ironpark/ggrep/regexp"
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

	maxNestedRedactDepth = 4
)

// Options configures a Redactor instance.
type Options struct {
	// Anonymize hashes/truncates peer IDs, node IDs, node names, hostnames,
	// IP addresses, .b32.i2p overlay addresses, and $HOME paths.
	Anonymize bool
	// MinSecretLen overrides DefaultMinSecretLen when > 0.
	MinSecretLen int
	// Salt keys HMAC-SHA256 when Anonymize is true so pseudonyms stay
	// consistent within a single bundle without being reversible across users.
	// When empty and Anonymize is true, NewWithOptions generates a random
	// 16-byte cryptographic salt automatically.
	Salt string
}

type replacement struct {
	old    string
	new    string
	isPath bool
}

// Redactor scrubs secrets and optionally anonymizes host/mesh identifiers.
// Safe for concurrent use by multiple goroutines.
type Redactor struct {
	opts Options

	mu        sync.RWMutex
	rawSecret map[string]struct{}
	nodeIDs   map[string]struct{}
	peerIDs   map[string]struct{}
	nodeNames map[string]struct{}
	hostnames map[string]struct{}
	homeDirs  map[string]struct{}

	dirty       bool
	secretRepls []replacement
	anonRepls   []replacement
	knownTags   map[string]string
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
	if opts.Anonymize && opts.Salt == "" {
		var saltBytes [16]byte
		if _, err := rand.Read(saltBytes[:]); err == nil {
			opts.Salt = hex.EncodeToString(saltBytes[:])
		} else {
			opts.Salt = "mako-fallback-anon-salt"
		}
	}
	return &Redactor{
		opts:      opts,
		rawSecret: make(map[string]struct{}),
		nodeIDs:   make(map[string]struct{}),
		peerIDs:   make(map[string]struct{}),
		nodeNames: make(map[string]struct{}),
		hostnames: make(map[string]struct{}),
		homeDirs:  make(map[string]struct{}),
		knownTags: make(map[string]string),
	}
}

// AnonymizeEnabled reports whether identifier/path anonymization is active.
func (r *Redactor) AnonymizeEnabled() bool {
	if r == nil {
		return false
	}
	return r.opts.Anonymize
}

// Salt returns the HMAC salt configured (or generated) for this Redactor.
func (r *Redactor) Salt() string {
	if r == nil {
		return ""
	}
	return r.opts.Salt
}

// RegisterSecret registers one or more secret values for exact, strconv.Quote,
// JSON-escaped (HTML and non-HTML), URL-escaped, and Base64-encoded scrubbing.
// Values shorter than MinSecretLen (after trimming whitespace) are ignored.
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

// RegisterNodeID registers node IDs to be pseudonymized as <node-xxxxxxxx>
// when Anonymize is on.
func (r *Redactor) RegisterNodeID(ids ...string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if len(id) < 2 || isAlreadyPseudonym(id) {
			continue
		}
		if _, exists := r.nodeIDs[id]; !exists {
			r.nodeIDs[id] = struct{}{}
			r.dirty = true
		}
	}
}

// RegisterPeerID registers peer IDs or multiaddrs to be hashed when Anonymize is on.
func (r *Redactor) RegisterPeerID(ids ...string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if len(id) < 4 || isAlreadyPseudonym(id) {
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
		if len(name) < 2 || isAlreadyPseudonym(name) {
			continue
		}
		if _, exists := r.nodeNames[name]; !exists {
			r.nodeNames[name] = struct{}{}
			r.dirty = true
		}
	}
}

// RegisterHostname registers hostnames or SSH target specs (including optional
// user@host:port forms) to be hashed when Anonymize is on.
func (r *Redactor) RegisterHostname(hosts ...string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	addHost := func(h string) {
		h = strings.TrimSpace(h)
		if len(h) < 2 || isAlreadyPseudonym(h) {
			return
		}
		if strings.EqualFold(h, "localhost") {
			return
		}
		if _, exists := r.hostnames[h]; !exists {
			r.hostnames[h] = struct{}{}
			r.dirty = true
		}
	}
	for _, raw := range hosts {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		// Handle comma-separated ProxyJump chains.
		for part := range strings.SplitSeq(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			hostPart := part
			if user, rest, hasAt := strings.Cut(part, "@"); hasAt {
				hostPart = rest
				_ = user
			}
			if h, _, err := net.SplitHostPort(hostPart); err == nil && h != "" {
				addHost(h)
			} else {
				addHost(hostPart)
			}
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
		if d == "" || d == "/" || d == `\` || strings.HasPrefix(d, "$HOME") {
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

var rePseudonymToken = regexp.MustCompile(`^<(?:node|peer|host|ip|addr|user|b32|router)-[0-9a-f]{8,16}>(?:\.b32\.i2p)?(?::[0-9]{1,5})?$`)

func isAlreadyPseudonym(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || s == Placeholder || s == PrivateKeyPlaceholder || s == "$HOME" || s == "[USER]" {
		return true
	}
	if strings.HasPrefix(s, "$HOME/") || strings.HasPrefix(s, `$HOME\`) {
		return true
	}
	return rePseudonymToken.MatchString(s)
}

func hmacAnonTag(salt, prefix, value string) string {
	if isAlreadyPseudonym(value) {
		return value
	}
	mac := hmac.New(sha256.New, []byte(salt))
	mac.Write([]byte(prefix))
	mac.Write([]byte{0})
	mac.Write([]byte(value))
	sum := mac.Sum(nil)
	return "<" + prefix + "-" + hex.EncodeToString(sum[:4]) + ">"
}

func anonymizeEndpointValue(salt string, known map[string]string, defaultPrefix, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || isAlreadyPseudonym(trimmed) {
		return raw
	}
	if tag, ok := known[trimmed]; ok {
		return tag
	}
	// Handle user@host[:port]
	if user, rest, hasAt := strings.Cut(trimmed, "@"); hasAt && user != "" && rest != "" && !strings.Contains(user, "://") {
		anonUser := user
		if !isAlreadyPseudonym(user) {
			anonUser = hmacAnonTag(salt, "user", user)
		}
		return anonUser + "@" + anonymizeEndpointValue(salt, known, "host", rest)
	}
	// Handle .b32.i2p overlay addresses (with optional :port).
	hostOnly, portOnly := trimmed, ""
	if h, p, err := net.SplitHostPort(trimmed); err == nil && h != "" {
		hostOnly, portOnly = h, p
	}
	if strings.HasSuffix(strings.ToLower(hostOnly), ".b32.i2p") {
		base := hostOnly[:len(hostOnly)-len(".b32.i2p")]
		out := base
		if !isAlreadyPseudonym(base) {
			out = hmacAnonTag(salt, "b32", strings.ToLower(base))
		}
		out += ".b32.i2p"
		if portOnly != "" {
			out += ":" + portOnly
		}
		return out
	}
	// Handle bare IP or IP:port.
	if ip, err := netip.ParseAddr(hostOnly); err == nil {
		if ip.IsLoopback() || ip.IsUnspecified() {
			return raw
		}
		ipTag := hmacAnonTag(salt, "ip", ip.String())
		if portOnly != "" {
			if ip.Is6() {
				return "[" + ipTag + "]:" + portOnly
			}
			return ipTag + ":" + portOnly
		}
		return ipTag
	}
	// Handle host:port where host is a hostname.
	if portOnly != "" {
		if strings.EqualFold(hostOnly, "localhost") {
			return raw
		}
		if tag, ok := known[hostOnly]; ok {
			return tag + ":" + portOnly
		}
		return hmacAnonTag(salt, "host", hostOnly) + ":" + portOnly
	}
	if strings.EqualFold(trimmed, "localhost") {
		return raw
	}
	return hmacAnonTag(salt, defaultPrefix, trimmed)
}

func (r *Redactor) rebuildLocked() {
	if !r.dirty {
		return
	}
	secretForms := make(map[string]struct{}, len(r.rawSecret)*8)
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
	known := make(map[string]string)
	if r.opts.Anonymize {
		salt := r.opts.Salt
		type anonEntry struct {
			repl   string
			isPath bool
		}
		seen := make(map[string]anonEntry)
		addPath := func(raw, repl string) {
			if raw == "" || raw == repl {
				return
			}
			for _, form := range pathOrStringEncodings(raw) {
				if len(form) >= 2 {
					seen[form] = anonEntry{repl: repl, isPath: true}
					known[form] = repl
				}
			}
		}
		addIdent := func(raw, defaultPrefix string) {
			if raw == "" || isAlreadyPseudonym(raw) {
				return
			}
			tag, exists := known[raw]
			if !exists {
				tag = anonymizeEndpointValue(salt, known, defaultPrefix, raw)
				known[raw] = tag
			}
			if tag == raw {
				return
			}
			for _, form := range pathOrStringEncodings(raw) {
				if len(form) >= 2 {
					if _, already := seen[form]; !already {
						seen[form] = anonEntry{repl: tag, isPath: false}
					}
					if _, kAlready := known[form]; !kAlready {
						known[form] = tag
					}
				}
			}
		}

		// Register home directories first (sorted longest-first so nested
		// makoDir under $HOME does not shadow $HOME itself when $HOME is parent).
		homeList := make([]string, 0, len(r.homeDirs))
		for dir := range r.homeDirs {
			homeList = append(homeList, dir)
		}
		// Sort shortest-first for homeDirs so if both /Users/alice and
		// /Users/alice/.config/mako were registered, /Users/alice -> $HOME
		// leaves $HOME/.config/mako readable, unless makoDir is outside $HOME!
		slices.SortFunc(homeList, func(a, b string) int {
			return len(a) - len(b)
		})
		var coveredHomes []string
		for _, dir := range homeList {
			underExisting := false
			for _, parent := range coveredHomes {
				if dir == parent || strings.HasPrefix(dir, parent+string(filepath.Separator)) || strings.HasPrefix(filepath.ToSlash(dir), filepath.ToSlash(parent)+"/") {
					underExisting = true
					break
				}
			}
			if underExisting {
				continue
			}
			coveredHomes = append(coveredHomes, dir)
			addPath(dir, "$HOME")
			addPath(filepath.ToSlash(dir), "$HOME")
		}

		// Canonical priority order so identical strings get a single deterministic
		// pseudonym across doctor.json, config.json, topology.json, and logs:
		// 1. nodeIDs (<node-xxxxxxxx>)
		// 2. hostnames (<host-xxxxxxxx>)
		// 3. nodeNames (<node-xxxxxxxx>, reusing <host-xxxxxxxx> if equal to hostname)
		// 4. peerIDs (<peer-xxxxxxxx> / <ip-xxxxxxxx> / <b32-xxxxxxxx>.b32.i2p)
		for _, id := range sortedKeys(r.nodeIDs) {
			addIdent(id, "node")
		}
		for _, host := range sortedKeys(r.hostnames) {
			addIdent(host, "host")
		}
		for _, name := range sortedKeys(r.nodeNames) {
			addIdent(name, "node")
		}
		for _, id := range sortedKeys(r.peerIDs) {
			addIdent(id, "peer")
		}

		aRepls = make([]replacement, 0, len(seen))
		for k, entry := range seen {
			aRepls = append(aRepls, replacement{old: k, new: entry.repl, isPath: entry.isPath})
		}
		sortReplacementsLongestFirst(aRepls)
	}
	r.anonRepls = aRepls
	r.knownTags = known
	r.dirty = false
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func sortReplacementsLongestFirst(repls []replacement) {
	slices.SortFunc(repls, func(a, b replacement) int {
		if len(a.old) != len(b.old) {
			return len(b.old) - len(a.old)
		}
		return strings.Compare(a.old, b.old)
	})
}

func jsonMarshalNoEscapeHTML(s string) (string, bool) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return "", false
	}
	b := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if len(b) < 2 || b[0] != '"' || b[len(b)-1] != '"' {
		return "", false
	}
	return string(b[1 : len(b)-1]), true
}

func addSecretEncodings(dst map[string]struct{}, s string, minLen int) {
	add := func(v string) {
		if len(v) >= minLen {
			dst[v] = struct{}{}
		}
	}
	add(s)

	// Go strconv.Quote / strconv.QuoteToASCII (used by slog.TextHandler and %q).
	if q := strconv.Quote(s); len(q) >= 2 {
		add(q[1 : len(q)-1])
	}
	if qa := strconv.QuoteToASCII(s); len(qa) >= 2 {
		add(qa[1 : len(qa)-1])
	}

	// Non-HTML-escaped JSON encoding (used by slog.JSONHandler / SetEscapeHTML(false)).
	if inner, ok := jsonMarshalNoEscapeHTML(s); ok {
		add(inner)
		if strings.Contains(inner, "/") {
			add(strings.ReplaceAll(inner, "/", `\/`))
		}
	}

	// HTML-escaped json.Marshal encoding (\u0026, \u003c, \u003e).
	if jb, err := json.Marshal(s); err == nil && len(jb) >= 2 {
		inner := string(jb[1 : len(jb)-1])
		add(inner)
		if strings.Contains(inner, "/") {
			add(strings.ReplaceAll(inner, "/", `\/`))
		}
	}

	// URL query and path encodings.
	add(url.QueryEscape(s))
	add(url.PathEscape(s))

	// Base64 forms for all registered secrets meeting minLen.
	if len(s) >= minLen {
		add(base64.StdEncoding.EncodeToString([]byte(s)))
		add(base64.RawStdEncoding.EncodeToString([]byte(s)))
		add(base64.URLEncoding.EncodeToString([]byte(s)))
		add(base64.RawURLEncoding.EncodeToString([]byte(s)))
	}
}

func pathOrStringEncodings(s string) []string {
	out := []string{s}
	if inner, ok := jsonMarshalNoEscapeHTML(s); ok && inner != s {
		out = append(out, inner)
	}
	if jb, err := json.Marshal(s); err == nil && len(jb) >= 2 {
		inner := string(jb[1 : len(jb)-1])
		if inner != s && !slices.Contains(out, inner) {
			out = append(out, inner)
		}
	}
	return out
}

func (r *Redactor) snapshot() (secretRepls, anonRepls []replacement, known map[string]string, opts Options) {
	if r == nil {
		return nil, nil, nil, Options{MinSecretLen: DefaultMinSecretLen}
	}
	r.mu.RLock()
	if !r.dirty {
		s, a, k, o := r.secretRepls, r.anonRepls, r.knownTags, r.opts
		r.mu.RUnlock()
		return s, a, k, o
	}
	r.mu.RUnlock()

	r.mu.Lock()
	r.rebuildLocked()
	s, a, k, o := r.secretRepls, r.anonRepls, r.knownTags, r.opts
	r.mu.Unlock()
	return s, a, k, o
}

// tokenPrefixes are the API tokens that say what they are, each with its
// issuer's shape of what follows, so that a word of the same start is left.
var tokenPrefixes = []string{
	`sk-[A-Za-z0-9_-]{12,}`,                    // OpenAI, Anthropic, OpenRouter
	`(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{10,}`, // Stripe
	`whsec_[A-Za-z0-9+/=]{20,}`,                // Stripe and Svix webhooks
	`gh[pousr]_[A-Za-z0-9]{16,}`,               // GitHub
	`github_pat_[A-Za-z0-9_]{16,}`,
	`gl(?:pat|dt|rt|ptt|cbt|soat|ft)-[A-Za-z0-9_=.-]{12,}`, // GitLab
	`xox[abcdeprs]-[A-Za-z0-9-]{10,}`,                      // Slack
	`xapp-[A-Za-z0-9-]{10,}`,
	`AIza[0-9A-Za-z_-]{20,}`,                                           // Google
	`GOCSPX-[A-Za-z0-9_-]{20,}`,                                        // Google OAuth clients
	`ya29\.[A-Za-z0-9_-]{20,}`,                                         // Google OAuth access
	`(?:AKIA|ASIA)[0-9A-Z]{16}`,                                        // AWS, lasting and temporary
	`npm_[A-Za-z0-9]{36,}`,                                             // npm
	`pypi-[A-Za-z0-9_-]{32,}`,                                          // PyPI
	`hf_[A-Za-z0-9]{30,}`,                                              // Hugging Face
	`gsk_[A-Za-z0-9]{32,}`,                                             // Groq
	`xai-[A-Za-z0-9]{32,}`,                                             // xAI
	`dckr_pat_[A-Za-z0-9_-]{20,}`,                                      // Docker Hub
	`tskey-[a-z]+-[A-Za-z0-9-]{12,}`,                                   // Tailscale
	`eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`, // JWT
}

// Regular expressions compiled once at init for secret pattern detection.
var (
	// Closed PEM / OpenSSH / PGP private key blocks (multi-line).
	rePEMBlock = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 _-]*PRIVATE KEY[A-Z0-9 _-]*-----.*?-----END [A-Z0-9 _-]*PRIVATE KEY[A-Z0-9 _-]*-----`)
	// Single-line literal \n-escaped PEM private key blocks in JSON or logs.
	rePEMEscaped = regexp.MustCompile(`-----BEGIN [A-Z0-9 _-]*PRIVATE KEY[A-Z0-9 _-]*-----(?:\\[rn]|[A-Za-z0-9+/=: \t_-])+-----END [A-Z0-9 _-]*PRIVATE KEY[A-Z0-9 _-]*-----`)
	// Headless / tail-sliced PEM private key blocks whose BEGIN banner was truncated
	// away (e.g. at the start of a 256 KiB log tail): matches preceding PEM headers,
	// cut banner tails, and base64 lines up through -----END ... PRIVATE KEY-----.
	rePEMHeadless = regexp.MustCompile(`(?m)(?:^[ \t]*(?:(?:Proc-Type|DEK-Info|Comment|Version):[^\r\n]*|[A-Za-z0-9 _-]*-----|[A-Za-z0-9+/=_-]+)?[ \t]*\r?\n)*^[ \t]*-----END [A-Z0-9 _-]*PRIVATE KEY[A-Z0-9 _-]*-----`)
	// Single-line \n-escaped headless PEM tail ending in -----END ... PRIVATE KEY-----.
	rePEMHeadlessEscaped = regexp.MustCompile(`(?:[A-Za-z0-9+/=_-]+(?:\\[rn])+)*[A-Za-z0-9+/=_-]*-----END [A-Z0-9 _-]*PRIVATE KEY[A-Z0-9 _-]*-----`)
	// Unclosed/truncated PEM private key header (e.g. cut off at end of log tail).
	rePEMUnclosed = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 _-]*PRIVATE KEY[A-Z0-9 _-]*-----.*$`)

	// URL userinfo: scheme://user:pass@host, scheme://:pass@host, scheme://token@host
	reURLUserInfo = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*)://([^/\s"'` + "`" + `\\]*:[^/\s"'` + "`" + `\\]*|[^/\s:@?#"'` + "`" + `\\]+)@`)
	// URL query parameters: ?api_key=SECRET&token=SECRET
	reURLQueryParam = regexp.MustCompile(`([?&])([A-Za-z0-9_.-]+)=(\[REDACTED\]|[^&#\s"'` + "`" + `<>\)\]]*)`)

	// A list of names and values as Go prints it: [API_KEY SECRET HOME /root]
	reEnvPairs = regexp.MustCompile(`\[([A-Z][A-Z0-9_]*[ \t][^\[\]\r\n]*)\]`)

	// Go http.Header / map formatted bracketed headers: Authorization:[Bearer SECRET], X-Api-Key:[SECRET]
	reBracketedHeader = regexp.MustCompile(`(?i)\b([A-Za-z0-9_-]+)(\s*:\s*\[)([^\]]*)(\])`)

	// HTTP Authorization / Proxy-Authorization / X-API-Key headers in logs or dumps.
	reAuthHeader = regexp.MustCompile(`(?i)\b(proxy-authorization|authorization|x-api-key|api-key|x-auth-token|private-token)(\s*[:=]\s*)(?:(?:bearer|basic|token|digest)\s+)?([^\s"'` + "`" + `,;}\[\]]+)`)

	// Standalone Bearer tokens: "Bearer <token>"
	reBearerToken = regexp.MustCompile(`(?i)\b(bearer)\s+([A-Za-z0-9._~+/=-]{6,})`)

	// API tokens known by their prefix (tokenPrefixes).
	reTokenPrefixes = regexp.MustCompile(`\b(?:` + strings.Join(tokenPrefixes, "|") + `)`)

	// External secret references (op://... and keychain://...).
	reSecretRefs = regexp.MustCompile(`\b(op|keychain)://[^\s"'` + "`" + `,;}\]\)]+`)

	// Escaped inline JSON key-value pairs inside quoted log strings: \"api_key\":\"SECRET\"
	reEscapedJSONKV = regexp.MustCompile(`\\"([A-Za-z0-9_.-]+)\\"(\s*:\s*)\\"((?:[^"\\]|\\\\|\\[^"\\])*)\\"`)
	// Inline JSON key-value pairs inside unstructured text/log lines.
	reInlineJSONKV = regexp.MustCompile(`"([A-Za-z0-9_.-]+)"(\s*:\s*)"((?:[^"\\]|\\.)*)"`)

	// CLI flags with leading word/whitespace/delimiter boundary so hyphenated
	// binary names like `mako-secret exec` or `my-token-tool run` never match!
	reCLIFlagEq     = regexp.MustCompile(`(^|[\s"'` + "`" + `(\[,;=])(--?[A-Za-z0-9][A-Za-z0-9_-]*)=("[^"\\]*(?:\\.[^"\\]*)*"|'(?:''|\\'|[^'])*'|[^\s"'` + "`" + `]+)`)
	reCLIFlagHeader = regexp.MustCompile(`(^|[\s"'` + "`" + `(\[,;=])(-H|--header|--proxy-header)(\s+)("[^"\\]*(?:\\.[^"\\]*)*"|'(?:''|\\'|[^'])*'|[^\s"'` + "`" + `]+)`)
	reCLIFlagSpace  = regexp.MustCompile(`(^|[\s"'` + "`" + `(\[,;=])(--?[A-Za-z0-9][A-Za-z0-9_-]*)(\s+)("[^"\\]*(?:\\.[^"\\]*)*"|'(?:''|\\'|[^'])*'|[^\s\-"'` + "`" + `][^\s"'` + "`" + `]*)`)

	// Key-value pairs in TOML, YAML, .env, or structured log output.
	// Double-quoted and single-quoted cases are split so "it's-secret" and
	// 'he said "secret"' (plus YAML '' escapes) match cleanly.
	reLineKVDoubleQuoted = regexp.MustCompile(`^(\s*(?:export\s+)?['"]?[A-Za-z0-9_.-]+['"]?\s*[:=]\s*)"((?:\\.|[^"\\])*)"(\s*(?:[,;]\s*)?(?:#.*)?)$`)
	reLineKVSingleQuoted = regexp.MustCompile(`^(\s*(?:export\s+)?['"]?[A-Za-z0-9_.-]+['"]?\s*[:=]\s*)'((?:''|\\'|[^'])*)'(\s*(?:[,;]\s*)?(?:#.*)?)$`)
	reLineKVGeneric      = regexp.MustCompile(`^(\s*(?:export\s+)?['"]?[A-Za-z0-9_.-]+['"]?\s*[:=]\s*)(.+)$`)

	// Inline TOML/YAML flow map assignment: env = { DB_PASSWORD = "x", FOO = "bar" }
	reInlineEnvBrace = regexp.MustCompile(`^(\s*['"]?([A-Za-z0-9_.-]+)['"]?\s*[:=]\s*\{)(.*)(\}\s*(?:#.*)?)$`)
	reBraceEntryKV   = regexp.MustCompile(`(['"]?[A-Za-z0-9_.-]+['"]?\s*[:=]\s*)("[^"\\]*(?:\\.[^"\\]*)*"|'(?:''|\\'|[^'])*'|[^,}#]+)`)

	// Inline slog key=val and spaced key = val pairs.
	reInlineSlogKV   = regexp.MustCompile(`\b([A-Za-z0-9_.-]+)=("[^"\\]*(?:\\.[^"\\]*)*"|'(?:''|\\'|[^'])*'|[^\s&]+)`)
	reInlineSpacedKV = regexp.MustCompile(`\b([A-Za-z0-9_.-]+)(\s*[=:]\s*)(\[REDACTED\]|"[^"\\]*(?:\\.[^"\\]*)*"|'(?:''|\\'|[^'])*'|[^\s,;}\]\?&]+)`)

	// Strict TOML table header: [env], [agents.claude.env], [[profiles.env]], [agents."my-agent".env]
	// Never matches bracketed log lines such as `[password=x]` or `[2026-12-15 token=y]`.
	reTOMLSection = regexp.MustCompile(`^\s*\[\[?\s*((?:[A-Za-z0-9_-]+|"[^"\r\n]+"|'[^'\r\n]+')(?:\s*\.\s*(?:[A-Za-z0-9_-]+|"[^"\r\n]+"|'[^'\r\n]+'))*)\s*\]\]?\s*(?:#.*)?$`)
	// YAML mapping header with empty value: "  env:"
	reYAMLMapHeader = regexp.MustCompile(`^(\s*)['"]?([A-Za-z0-9_.-]+)['"]?\s*:\s*(?:#.*)?$`)
	// YAML/TOML generic assignment inside an env block.
	reEnvBlockEntry = regexp.MustCompile(`^(\s*(?:-\s*)?['"]?[A-Za-z0-9_.-]+['"]?\s*[:=]\s*)(.+)$`)

	// Standalone double-quoted literals in unstructured log lines (for nested escaped JSON / KV).
	reQuotedLiteral = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

	// Anonymize patterns: .b32.i2p overlay addresses, IPs, & Unix/Windows home paths.
	reB32Addr       = regexp.MustCompile(`\b([a-z2-7]{32,64})\.b32\.i2p\b`)
	reUnixHome      = regexp.MustCompile(`(/(?:Users|home)/)([^/\s"'` + "`" + `:\\<>]+)`)
	reWindowsHome   = regexp.MustCompile(`(?i)(\b[A-Z]:\\+Users\\+)([^\\\s"'` + "`" + `/<>]+)`)
	reIPv4Candidate = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	reBracketedIPv6 = regexp.MustCompile(`\[([0-9a-fA-F:]{3,45})\]`)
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
	"sshkey":           true, // path to public key (~/.ssh/id_ed25519.pub) in config.json
	"updatepublickey":  true,
	"publickey":        true,
	"pubkey":           true,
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

var nonSensitiveTrailingWords = map[string]bool{
	"env":    true,
	"store":  true,
	"note":   true,
	"pub":    true,
	"public": true,
	"count":  true,
	"counts": true,
	"budget": true,
	"limit":  true,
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
	"securitytoken":      true,
	"secret":             true,
	"secretkey":          true,
	"secretaccesskey":    true,
	"awssecretaccesskey": true,
	"accesskey":          true,
	"clientsecret":       true,
	"consumersecret":     true,
	"consumerkey":        true,
	"webhooksecret":      true,
	"webhookkey":         true,
	"signingsecret":      true,
	"signingkey":         true,
	"encryptionkey":      true,
	"decryptionkey":      true,
	"masterkey":          true,
	"authkey":            true,
	"sessionkey":         true,
	"subscriptionkey":    true,
	"serviceaccountkey":  true,
	"deploykey":          true,
	"licensekey":         true,
	"hmackey":            true,
	"hmacsecret":         true,
	"jwtkey":             true,
	"jwtsecret":          true,
	"psk":                true,
	"presharedkey":       true,
	"sharedkey":          true,
	"sharedsecret":       true,
	"password":           true,
	"passwd":             true,
	"passphrase":         true,
	"pwd":                true,
	"authorization":      true,
	"proxyauthorization": true,
	"bearer":             true,
	"privatekey":         true,
	"privkey":            true,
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
	"securitytoken",
	"clientsecret",
	"consumersecret",
	"consumerkey",
	"privatekey",
	"privkey",
	"secretkey",
	"secretaccesskey",
	"accesskey",
	"signingsecret",
	"signingkey",
	"encryptionkey",
	"decryptionkey",
	"masterkey",
	"presharedkey",
	"sharedkey",
	"sharedsecret",
	"hmackey",
	"hmacsecret",
	"jwtkey",
	"jwtsecret",
	"authkey",
	"sessionkey",
	"subscriptionkey",
	"webhooksecret",
	"webhookkey",
	"deploykey",
	"servicekey",
	"accountkey",
	"appkey",
	"licensekey",
}

var sensitiveLeafWords = map[string]bool{
	"apikey":        true,
	"password":      true,
	"passwd":        true,
	"passphrase":    true,
	"pwd":           true,
	"psk":           true,
	"secret":        true,
	"secrets":       true,
	"token":         true,
	"authorization": true,
	"bearer":        true,
	"privkey":       true,
	"seed":          true,
	"mnemonic":      true,
	"cookie":        true,
	"cookies":       true,
	"credential":    true,
	"credentials":   true,
}

var sensitiveURLQueryNormalized = map[string]bool{
	"key":               true,
	"auth":              true,
	"sig":               true,
	"signature":         true,
	"xamzsignature":     true,
	"xamzsecuritytoken": true,
	"xamzcredential":    true,
	"xgoogsignature":    true,
	"xgoogcredential":   true,
	"clientkey":         true,
	"appkey":            true,
	"accesskeyid":       true,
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
	last := words[len(words)-1]
	if len(words) >= 2 && nonSensitiveTrailingWords[last] {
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
	if sensitiveLeafWords[last] {
		return true
	}
	// DB_PASS is a password; pass alone is a verdict of a test.
	if len(words) >= 2 && last == "pass" {
		return true
	}
	// Any compound identifier containing "secret", "password", "passwd", or
	// "passphrase" as a distinct word (e.g. AWS_SECRET_ACCESS_KEY, DB_PASSWORD_1)
	// that did not match a non-sensitive metadata suffix above is sensitive.
	for _, w := range words {
		switch w {
		case "secret", "password", "passwd", "passphrase":
			return true
		}
	}
	return false
}

func isSensitiveQueryParam(key string) bool {
	if IsSensitiveKey(key) {
		return true
	}
	words := splitIdentifierWords(key)
	if len(words) == 0 {
		return false
	}
	norm := strings.Join(words, "")
	return sensitiveURLQueryNormalized[norm]
}

func isSensitiveHeaderName(name string) bool {
	n := strings.TrimSpace(name)
	if n == "" {
		return false
	}
	if IsSensitiveKey(n) {
		return true
	}
	lower := strings.ToLower(n)
	return lower == "key" || strings.HasSuffix(lower, "-key") || strings.HasSuffix(lower, "_key")
}

func isSensitiveCLIFlag(flag string) bool {
	if !strings.HasPrefix(flag, "-") || flag == "-" || flag == "--" {
		return false
	}
	if flag == "-p" {
		return true
	}
	return IsSensitiveKey(flag)
}

func isHeaderCLIFlag(flag string) bool {
	return flag == "-H" || strings.EqualFold(flag, "--header") || strings.EqualFold(flag, "--proxy-header")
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
	secretRepls, anonRepls, known, opts := r.snapshot()
	return r.redactStringDepth(s, 0, secretRepls, anonRepls, known, opts)
}

// redactSecretsOnly scrubs registered secrets and pattern tokens from a JSON
// object key without applying identifier anonymization, so short hostnames such
// as "pi" or "id" never corrupt schema keys like "pid", "api", "id", or "node_id".
func (r *Redactor) redactSecretsOnly(key string) string {
	if key == "" {
		return ""
	}
	secretRepls, _, _, _ := r.snapshot()
	s := key
	for _, rep := range secretRepls {
		if strings.Contains(s, rep.old) {
			s = strings.ReplaceAll(s, rep.old, rep.new)
		}
	}
	if strings.Contains(s, "://") {
		s = redactURLUserInfo(s)
		s = reSecretRefs.ReplaceAllString(s, "${1}://"+Placeholder)
	}
	s = reTokenPrefixes.ReplaceAllString(s, Placeholder)
	return s
}

func (r *Redactor) redactStringDepth(s string, depth int, secretRepls, anonRepls []replacement, known map[string]string, opts Options) string {
	if s == "" || depth > maxNestedRedactDepth {
		return s
	}

	// 1. Registered explicit secrets (exact, strconv.Quote, JSON-escaped, URL-escaped, base64).
	for _, rep := range secretRepls {
		if strings.Contains(s, rep.old) {
			s = strings.ReplaceAll(s, rep.old, rep.new)
		}
	}

	// 2. Private key blocks (closed multi-line, \n-escaped single-line, headless tail-truncated, and unclosed).
	if strings.Contains(s, "PRIVATE KEY") {
		s = rePEMBlock.ReplaceAllString(s, PrivateKeyPlaceholder)
		s = rePEMEscaped.ReplaceAllString(s, PrivateKeyPlaceholder)
		if strings.Contains(s, "-----END ") {
			s = rePEMHeadless.ReplaceAllString(s, PrivateKeyPlaceholder)
			s = rePEMHeadlessEscaped.ReplaceAllString(s, PrivateKeyPlaceholder)
		}
		if strings.Contains(s, "-----BEGIN ") {
			s = rePEMUnclosed.ReplaceAllString(s, PrivateKeyPlaceholder)
		}
	}

	// 3. URL userinfo, URL query parameters, secretrefs, bracketed/plain HTTP headers, and token prefixes.
	if strings.Contains(s, "://") {
		s = redactURLUserInfo(s)
		s = reSecretRefs.ReplaceAllString(s, "${1}://"+Placeholder)
	}
	if strings.Contains(s, "?") || strings.Contains(s, "&") {
		s = redactURLQueryParams(s)
	}
	if strings.Contains(s, "[") {
		s = redactEnvPairs(s)
	}
	if strings.Contains(s, ":[") || strings.Contains(s, ": [") {
		s = reBracketedHeader.ReplaceAllStringFunc(s, func(m string) string {
			sub := reBracketedHeader.FindStringSubmatch(m)
			if len(sub) != 5 || !isSensitiveHeaderName(sub[1]) {
				return m
			}
			inner := strings.TrimSpace(sub[3])
			if inner == "" || "["+inner+"]" == Placeholder {
				return m
			}
			return sub[1] + sub[2] + Placeholder + sub[4]
		})
	}
	s = reAuthHeader.ReplaceAllString(s, "${1}${2}"+Placeholder)
	s = reBearerToken.ReplaceAllStringFunc(s, func(m string) string {
		sub := reBearerToken.FindStringSubmatch(m)
		if len(sub) != 3 || sub[2] == Placeholder {
			return m
		}
		return sub[1] + " " + Placeholder
	})
	s = reTokenPrefixes.ReplaceAllString(s, Placeholder)

	// 4. Escaped and unescaped inline JSON string fields inside logs or text.
	if strings.Contains(s, `\"`) && strings.Contains(s, ":") {
		s = reEscapedJSONKV.ReplaceAllStringFunc(s, func(m string) string {
			sub := reEscapedJSONKV.FindStringSubmatch(m)
			if len(sub) != 4 {
				return m
			}
			if IsSensitiveKey(sub[1]) {
				if sub[3] == "" || sub[3] == Placeholder {
					return m
				}
				return `\"` + sub[1] + `\"` + sub[2] + `\"` + Placeholder + `\"`
			}
			return m
		})
	}
	if strings.Contains(s, `"`) && strings.Contains(s, ":") {
		s = reInlineJSONKV.ReplaceAllStringFunc(s, func(m string) string {
			sub := reInlineJSONKV.FindStringSubmatch(m)
			if len(sub) != 4 {
				return m
			}
			if IsSensitiveKey(sub[1]) {
				if sub[3] == "" || sub[3] == Placeholder {
					return m
				}
				return `"` + sub[1] + `"` + sub[2] + `"` + Placeholder + `"`
			}
			if depth < maxNestedRedactDepth && needsNestedRescan(sub[3]) {
				if unquoted, err := strconv.Unquote(`"` + sub[3] + `"`); err == nil {
					redInner := r.redactNestedPayload(unquoted, depth+1, secretRepls, anonRepls, known, opts)
					if redInner != unquoted {
						if encoded, ok := jsonMarshalNoEscapeHTML(redInner); ok {
							return `"` + sub[1] + `"` + sub[2] + `"` + encoded + `"`
						}
					}
				}
			}
			return m
		})
	}

	// 5. Line-by-line TOML/YAML env blocks, assignments, CLI flags, and slog KV pairs.
	s = r.redactLines(s, depth, secretRepls, anonRepls, known, opts)

	// 6. Optional identifier & path anonymization.
	if opts.Anonymize {
		s = applyAnonymizeText(s, anonRepls, opts.Salt)
	}
	return s
}

// redactURLUserInfo redacts what a URL gives before its host: a user with a
// password, a password alone, or a token. A user alone is an account's name to
// a scheme of SSH, and is kept.
func redactURLUserInfo(s string) string {
	return reURLUserInfo.ReplaceAllStringFunc(s, func(m string) string {
		scheme, userinfo, _ := strings.Cut(m, "://")
		if !strings.Contains(userinfo, ":") {
			switch strings.ToLower(scheme) {
			case "ssh", "git+ssh", "ssh+git", "svn+ssh", "sftp":
				return m
			}
		}
		return scheme + "://" + Placeholder + "@"
	})
}

// redactEnvPairs redacts the secrets of a printed list of environment
// variables' names and values. Only a list that is all pairs is one, so that
// [API_KEY is missing] stays.
func redactEnvPairs(s string) string {
	return reEnvPairs.ReplaceAllStringFunc(s, func(m string) string {
		fields := strings.Fields(m[1 : len(m)-1])
		if len(fields)%2 != 0 {
			return m
		}
		found := false
		for i := 0; i < len(fields); i += 2 {
			if !isEnvName(fields[i]) {
				return m
			}
			if IsSensitiveKey(fields[i]) {
				fields[i+1], found = Placeholder, true
			}
		}
		if !found {
			return m
		}
		return "[" + strings.Join(fields, " ") + "]"
	})
}

// isEnvName reports whether s is spelled as an environment variable's name.
func isEnvName(s string) bool {
	for i := range len(s) {
		if c := s[i]; !(c >= 'A' && c <= 'Z' || c == '_' || i > 0 && c >= '0' && c <= '9') {
			return false
		}
	}
	return s != ""
}

func redactURLQueryParams(s string) string {
	return reURLQueryParam.ReplaceAllStringFunc(s, func(m string) string {
		sub := reURLQueryParam.FindStringSubmatch(m)
		if len(sub) != 4 || !isSensitiveQueryParam(sub[2]) {
			return m
		}
		if sub[3] == "" || sub[3] == Placeholder {
			return m
		}
		return sub[1] + sub[2] + "=" + Placeholder
	})
}

func needsNestedRescan(s string) bool {
	if len(s) < 4 {
		return false
	}
	return strings.ContainsAny(s, "=:&?-\"\n") || strings.Contains(s, "PRIVATE KEY") || strings.Contains(s, "Bearer") || strings.Contains(s, "bearer")
}

func (r *Redactor) redactNestedPayload(inner string, depth int, secretRepls, anonRepls []replacement, known map[string]string, opts Options) string {
	if depth > maxNestedRedactDepth || inner == "" {
		return inner
	}
	trimmed := strings.TrimSpace(inner)
	if len(trimmed) >= 2 && ((trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}') || (trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']')) {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		var doc any
		if err := dec.Decode(&doc); err == nil {
			var extra any
			if dec.Decode(&extra) != nil {
				sanitized := r.redactJSONValueWith(doc, false, secretRepls, anonRepls, known, opts)
				var buf bytes.Buffer
				enc := json.NewEncoder(&buf)
				enc.SetEscapeHTML(false)
				if err := enc.Encode(sanitized); err == nil {
					return string(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
				}
			}
		}
	}
	return r.redactStringDepth(inner, depth, secretRepls, anonRepls, known, opts)
}

func (r *Redactor) redactLines(s string, depth int, secretRepls, anonRepls []replacement, known map[string]string, opts Options) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	inTOMLEnv := false
	inYAMLEnv := false
	yamlEnvIndent := 0

	for i := 0; i < len(lines); i++ {
		cr := ""
		line := lines[i]
		if strings.HasSuffix(line, "\r") {
			cr = "\r"
			line = line[:len(line)-1]
		}
		trimmed := strings.TrimSpace(line)

		// Detect strict TOML table headers like [env] or [agents.claude.env].
		if m := reTOMLSection.FindStringSubmatch(line); len(m) == 2 {
			inTOMLEnv = isEnvMapKey(m[1])
			inYAMLEnv = false
			if opts.Anonymize {
				line = applyAnonymizeText(line, anonRepls, opts.Salt)
			}
			out = append(out, line+cr)
			continue
		}

		// Track YAML indented env: blocks, whose list's items may stand at the
		// column of env itself.
		content := trimmed != "" && !strings.HasPrefix(trimmed, "#")
		if inYAMLEnv && content {
			indent := leadingIndentWidth(line)
			inYAMLEnv = indent > yamlEnvIndent || indent == yamlEnvIndent && isListItem(trimmed)
		}

		// A secret that goes on over the lines that follow is taken whole.
		if red, n := redactValueLines(lines, i, inYAMLEnv || inTOMLEnv); n > 0 {
			out = append(out, red+cr)
			i += n - 1
			continue
		}

		if inYAMLEnv && content {
			out = append(out, redactEnvBlockAssignment(line)+cr)
			continue
		}
		if m := reYAMLMapHeader.FindStringSubmatch(line); len(m) == 3 {
			if isEnvMapKey(m[2]) {
				inYAMLEnv = true
				yamlEnvIndent = leadingIndentWidth(m[1])
				out = append(out, line+cr)
				continue
			}
		}

		if inTOMLEnv && content {
			out = append(out, redactEnvBlockAssignment(line)+cr)
			continue
		}

		out = append(out, r.redactSingleLineKV(line, depth, secretRepls, anonRepls, known, opts)+cr)
	}
	return strings.Join(out, "\n")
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
			if quote == '\'' && c == '\'' && i+1 < len(s) && s[i+1] == '\'' {
				i++ // YAML/TOML doubled '' escape
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			if i == 0 || s[i-1] == ' ' || s[i-1] == '\t' {
				quote = c
				continue
			}
		}
		if c == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return i
		}
	}
	return -1
}

func findTrailingCommentUnquoted(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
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

func (r *Redactor) redactHTTPHeaderValue(hdr string, depth int, secretRepls, anonRepls []replacement, known map[string]string, opts Options) string {
	trimmed := strings.TrimSpace(hdr)
	quote := byte(0)
	if len(trimmed) >= 2 && ((trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"') || (trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'')) {
		quote = trimmed[0]
		trimmed = trimmed[1 : len(trimmed)-1]
	}
	name, val, hasColon := strings.Cut(trimmed, ":")
	if hasColon && isSensitiveHeaderName(name) {
		valTrim := strings.TrimSpace(val)
		out := strings.TrimSpace(name) + ": " + Placeholder
		if valTrim == "" {
			out = trimmed
		}
		if quote != 0 {
			return string(quote) + out + string(quote)
		}
		return out
	}
	return r.redactStringDepth(hdr, depth+1, secretRepls, anonRepls, known, opts)
}

func (r *Redactor) redactSingleLineKV(line string, depth int, secretRepls, anonRepls []replacement, known map[string]string, opts Options) string {
	// 0. Inline TOML/YAML env brace table: env = { DB_PASSWORD = "x", FOO = "y" }
	if m := reInlineEnvBrace.FindStringSubmatch(line); len(m) == 5 && isEnvMapKey(m[2]) {
		body := reBraceEntryKV.ReplaceAllStringFunc(m[3], func(entry string) string {
			sub := reBraceEntryKV.FindStringSubmatch(entry)
			if len(sub) != 3 {
				return entry
			}
			v := strings.TrimSpace(sub[2])
			if v == "" {
				return entry
			}
			if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') {
				q := string(v[0])
				return sub[1] + q + Placeholder + q
			}
			return sub[1] + `"` + Placeholder + `"`
		})
		return m[1] + body + m[4]
	}

	// 1. Whole-line double-quoted, single-quoted, or unquoted assignment.
	if m := reLineKVDoubleQuoted.FindStringSubmatch(line); len(m) == 4 {
		key := extractLHSKey(m[1])
		if IsSensitiveKey(key) {
			if m[2] != "" && m[2] != Placeholder {
				return m[1] + `"` + Placeholder + `"` + m[3]
			}
			return line
		}
		if depth < maxNestedRedactDepth && needsNestedRescan(m[2]) {
			if unq, err := strconv.Unquote(`"` + m[2] + `"`); err == nil {
				redInner := r.redactNestedPayload(unq, depth+1, secretRepls, anonRepls, known, opts)
				if redInner != unq {
					return m[1] + strconv.Quote(redInner) + m[3]
				}
			}
		}
	} else if m := reLineKVSingleQuoted.FindStringSubmatch(line); len(m) == 4 {
		key := extractLHSKey(m[1])
		if IsSensitiveKey(key) {
			if m[2] != "" && m[2] != Placeholder {
				return m[1] + `'` + Placeholder + `'` + m[3]
			}
			return line
		}
		if depth < maxNestedRedactDepth && needsNestedRescan(m[2]) {
			unq := strings.ReplaceAll(strings.ReplaceAll(m[2], `''`, `'`), `\'`, `'`)
			redInner := r.redactNestedPayload(unq, depth+1, secretRepls, anonRepls, known, opts)
			if redInner != unq {
				return m[1] + `'` + strings.ReplaceAll(redInner, `'`, `''`) + `'` + m[3]
			}
		}
	} else if m := reLineKVGeneric.FindStringSubmatch(line); len(m) == 3 {
		key := extractLHSKey(m[1])
		rawRHS := m[2]
		trimRHS := strings.TrimSpace(rawRHS)
		if IsSensitiveKey(key) && trimRHS != "" &&
			!strings.HasPrefix(trimRHS, `"`) &&
			!strings.HasPrefix(trimRHS, `'`) &&
			!strings.HasPrefix(trimRHS, `{`) &&
			!strings.HasPrefix(trimRHS, `[`) &&
			!strings.HasPrefix(trimRHS, `#`) {
			comment := ""
			valPart := rawRHS
			if idx := findTrailingCommentUnquoted(rawRHS); idx >= 0 {
				valPart = rawRHS[:idx]
				comment = " " + strings.TrimSpace(rawRHS[idx:])
			}
			val := strings.TrimSpace(valPart)
			if val != "" && val != "{}" && val != "[]" && val != "null" && val != "true" && val != "false" && val != Placeholder {
				return m[1] + Placeholder + comment
			}
		}
	}

	// 2. Inline slog/env key=value tokens on log lines (including recursive
	// unquoting and rescanning of non-sensitive quoted values such as err="api_key=SECRET").
	if strings.Contains(line, "=") {
		line = reInlineSlogKV.ReplaceAllStringFunc(line, func(tok string) string {
			sub := reInlineSlogKV.FindStringSubmatch(tok)
			if len(sub) != 3 {
				return tok
			}
			key, v := sub[1], sub[2]
			if IsSensitiveKey(key) {
				if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
					if len(v) == 2 || v[1:len(v)-1] == Placeholder {
						return tok
					}
					return key + "=" + string(v[0]) + Placeholder + string(v[len(v)-1])
				}
				if v == "" || v == Placeholder || strings.HasPrefix(v, Placeholder) {
					return tok
				}
				return key + "=" + Placeholder
			}
			if depth < maxNestedRedactDepth && len(v) < len(tok) && needsNestedRescan(v) {
				if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
					if unq, err := strconv.Unquote(v); err == nil {
						redInner := r.redactNestedPayload(unq, depth+1, secretRepls, anonRepls, known, opts)
						if redInner != unq {
							return key + "=" + strconv.Quote(redInner)
						}
					}
					return tok
				}
				if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
					inner := strings.ReplaceAll(strings.ReplaceAll(v[1:len(v)-1], `''`, `'`), `\'`, `'`)
					redInner := r.redactNestedPayload(inner, depth+1, secretRepls, anonRepls, known, opts)
					if redInner != inner {
						return key + "='" + strings.ReplaceAll(redInner, `'`, `''`) + "'"
					}
					return tok
				}
				redVal := r.redactStringDepth(v, depth+1, secretRepls, anonRepls, known, opts)
				if redVal != v {
					return key + "=" + redVal
				}
			}
			return tok
		})
	}

	// 3. Inline spaced/colon KV inside braces or bracketed log lines (e.g. [password=x], { DB_PASSWORD = "x" }).
	if strings.ContainsAny(line, "=:") {
		line = reInlineSpacedKV.ReplaceAllStringFunc(line, func(tok string) string {
			sub := reInlineSpacedKV.FindStringSubmatch(tok)
			if len(sub) != 4 || !IsSensitiveKey(sub[1]) {
				return tok
			}
			v := sub[3]
			if v == "" || v == Placeholder || strings.HasPrefix(v, Placeholder) || v == "true" || v == "false" || v == "null" || v == "{}" || v == "[]" ||
				v == "=" { // compared or, by :=, given what follows
				return tok
			}
			if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
				if len(v) == 2 || v[1:len(v)-1] == Placeholder {
					return tok
				}
				return sub[1] + sub[2] + string(v[0]) + Placeholder + string(v[len(v)-1])
			}
			return sub[1] + sub[2] + Placeholder
		})
	}

	// 4. CLI flags: -H/--header, --api-key=value, and --api-key value (with strict leading boundary).
	if strings.Contains(line, "-") {
		line = reCLIFlagHeader.ReplaceAllStringFunc(line, func(tok string) string {
			sub := reCLIFlagHeader.FindStringSubmatch(tok)
			if len(sub) != 5 {
				return tok
			}
			return sub[1] + sub[2] + sub[3] + r.redactHTTPHeaderValue(sub[4], depth, secretRepls, anonRepls, known, opts)
		})
		line = reCLIFlagEq.ReplaceAllStringFunc(line, func(tok string) string {
			sub := reCLIFlagEq.FindStringSubmatch(tok)
			if len(sub) != 4 {
				return tok
			}
			if isHeaderCLIFlag(sub[2]) {
				return sub[1] + sub[2] + "=" + r.redactHTTPHeaderValue(sub[3], depth, secretRepls, anonRepls, known, opts)
			}
			if !isSensitiveCLIFlag(sub[2]) {
				return tok
			}
			return sub[1] + sub[2] + "=" + Placeholder
		})
		line = reCLIFlagSpace.ReplaceAllStringFunc(line, func(tok string) string {
			sub := reCLIFlagSpace.FindStringSubmatch(tok)
			if len(sub) != 5 || !isSensitiveCLIFlag(sub[2]) {
				return tok
			}
			return sub[1] + sub[2] + sub[3] + Placeholder
		})
		line = redactCommandCredentials(line)
	}

	// 5. Standalone double-quoted literals containing escaped JSON or nested KV
	// (e.g. `failed with "{\"api_key\":\"SECRET\"}"`).
	if depth < maxNestedRedactDepth && strings.Contains(line, `\"`) {
		line = reQuotedLiteral.ReplaceAllStringFunc(line, func(lit string) string {
			if !strings.Contains(lit, `\"`) {
				return lit
			}
			unq, err := strconv.Unquote(lit)
			if err != nil || !needsNestedRescan(unq) {
				return lit
			}
			redInner := r.redactNestedPayload(unq, depth+1, secretRepls, anonRepls, known, opts)
			if redInner == unq {
				return lit
			}
			return strconv.Quote(redInner)
		})
	}

	return line
}

func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isPathBoundaryAfter(s string, end int) bool {
	if end >= len(s) {
		return true
	}
	switch s[end] {
	case '/', '\\', ' ', '\t', '\r', '\n', '"', '\'', '`', ':', ',', ';', ')', ']', '}':
		return true
	}
	return false
}

func insideAnglePseudonym(s string, start, end int) bool {
	// Never replace inside an already-emitted <prefix-xxxxxxxx> pseudonym token.
	open := strings.LastIndexByte(s[:start], '<')
	if open < 0 {
		return false
	}
	if strings.IndexByte(s[open:start], '>') >= 0 {
		return false
	}
	closeRel := strings.IndexByte(s[end:], '>')
	if closeRel < 0 {
		return false
	}
	candidate := s[open : end+closeRel+1]
	return rePseudonymToken.MatchString(candidate)
}

func replaceBounded(s, old, repl string, isPath bool) string {
	if old == "" || !strings.Contains(s, old) {
		return s
	}
	var out strings.Builder
	idx := 0
	for {
		pos := strings.Index(s[idx:], old)
		if pos < 0 {
			out.WriteString(s[idx:])
			break
		}
		absStart := idx + pos
		absEnd := absStart + len(old)
		ok := false
		if isPath {
			ok = isPathBoundaryAfter(s, absEnd)
		} else {
			prevAlnum := absStart > 0 && isASCIIAlnum(s[absStart-1])
			nextAlnum := absEnd < len(s) && isASCIIAlnum(s[absEnd])
			ok = !prevAlnum && !nextAlnum && !insideAnglePseudonym(s, absStart, absEnd)
		}
		if ok {
			out.WriteString(s[idx:absStart])
			out.WriteString(repl)
			idx = absEnd
		} else {
			out.WriteString(s[idx : absStart+1])
			idx = absStart + 1
		}
	}
	return out.String()
}

func applyAnonymizeText(s string, anonRepls []replacement, salt string) string {
	for _, rep := range anonRepls {
		s = replaceBounded(s, rep.old, rep.new, rep.isPath)
	}
	if strings.Contains(s, ".b32.i2p") {
		s = reB32Addr.ReplaceAllStringFunc(s, func(addr string) string {
			base := strings.TrimSuffix(addr, ".b32.i2p")
			if isAlreadyPseudonym(base) {
				return addr
			}
			return hmacAnonTag(salt, "b32", strings.ToLower(base)) + ".b32.i2p"
		})
	}
	s = reUnixHome.ReplaceAllStringFunc(s, func(m string) string {
		sub := reUnixHome.FindStringSubmatch(m)
		if len(sub) != 3 || isAlreadyPseudonym(sub[2]) {
			return m
		}
		return sub[1] + hmacAnonTag(salt, "user", sub[2])
	})
	s = reWindowsHome.ReplaceAllStringFunc(s, func(m string) string {
		sub := reWindowsHome.FindStringSubmatch(m)
		if len(sub) != 3 || isAlreadyPseudonym(sub[2]) {
			return m
		}
		return sub[1] + hmacAnonTag(salt, "user", sub[2])
	})
	// Anonymize non-loopback IPv4 and bracketed IPv6 addresses in free text.
	if strings.Contains(s, ".") {
		idxs := reIPv4Candidate.FindAllStringIndex(s, -1)
		if len(idxs) > 0 {
			var out strings.Builder
			prev := 0
			for _, loc := range idxs {
				start, end := loc[0], loc[1]
				// Skip version strings like "v1.2.3.4" or multi-dot OIDs "1.2.3.4.5".
				if (start > 0 && (s[start-1] == '.' || s[start-1] == 'v' || s[start-1] == 'V')) ||
					(end < len(s) && s[end] == '.') {
					continue
				}
				cand := s[start:end]
				ip, err := netip.ParseAddr(cand)
				if err != nil || !ip.Is4() || ip.IsLoopback() || ip.IsUnspecified() {
					continue
				}
				out.WriteString(s[prev:start])
				out.WriteString(hmacAnonTag(salt, "ip", ip.String()))
				prev = end
			}
			if prev > 0 {
				out.WriteString(s[prev:])
				s = out.String()
			}
		}
	}
	if strings.Contains(s, "[") && strings.Contains(s, ":") {
		s = reBracketedIPv6.ReplaceAllStringFunc(s, func(m string) string {
			inner := m[1 : len(m)-1]
			ip, err := netip.ParseAddr(inner)
			if err != nil || !ip.Is6() || ip.IsLoopback() || ip.IsUnspecified() {
				return m
			}
			return "[" + hmacAnonTag(salt, "ip", ip.String()) + "]"
		})
	}
	return s
}

var (
	anonymizeIDKeys = map[string]string{
		"node_id":        "node",
		"nodeid":         "node",
		"node_name":      "node",
		"nodename":       "node",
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

// RedactJSON parses raw JSON, scrubs sensitive keys, CLI flag pairs in string
// arrays, arbitrary values inside "env" maps/arrays, registered secrets, and
// (optionally) anonymized fields, and returns formatted JSON without corrupting
// JSON schema keys. If raw is not valid JSON, it falls back to RedactBytes so
// malformed or truncated JSON files never leak secrets.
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
	secretRepls, anonRepls, known, opts := r.snapshot()
	sanitized := r.redactJSONValueWith(doc, false, secretRepls, anonRepls, known, opts)
	out, err := json.MarshalIndent(sanitized, "", "  ")
	if err != nil {
		return r.RedactBytes(raw)
	}
	return append(out, '\n')
}

func (r *Redactor) redactNDJSONOrText(raw []byte) []byte {
	secretRepls, anonRepls, known, opts := r.snapshot()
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
				var extra any
				if dec.Decode(&extra) != nil {
					sanitized := r.redactJSONValueWith(v, false, secretRepls, anonRepls, known, opts)
					if b, err := json.Marshal(sanitized); err == nil {
						out.Write(b)
						continue
					}
				}
			}
		}
		out.WriteString(r.redactStringDepth(string(line), 0, secretRepls, anonRepls, known, opts))
	}
	return out.Bytes()
}

// redactJSONArrayArgs redacts the strings of an array as the arguments they
// may be: of program, a program of credentialFlags, or of the last such one
// among them.
func (r *Redactor) redactJSONArrayArgs(x []any, program string, secretRepls, anonRepls []replacement, known map[string]string, opts Options) []any {
	out := make([]any, len(x))
	for i := 0; i < len(x); i++ {
		if s, ok := x[i].(string); ok {
			trimmed := strings.TrimSpace(s)
			if p := programOf(trimmed); p != "" {
				program = p
			}
			if program != "" {
				if f := credentialFlags[program].FindStringSubmatch(trimmed); f != nil {
					if f[2] != "" {
						out[i] = f[1] + Placeholder
						continue
					}
					if i+1 < len(x) {
						if _, ok := x[i+1].(string); ok {
							out[i], out[i+1] = s, Placeholder
							i++
							continue
						}
					}
				}
			}
			// Attached short header flag: "-HAuthorization: Bearer SECRET"
			if strings.HasPrefix(trimmed, "-H") && len(trimmed) > 2 && trimmed[2] != '=' && strings.Contains(trimmed[2:], ":") {
				out[i] = "-H" + r.redactHTTPHeaderValue(trimmed[2:], 0, secretRepls, anonRepls, known, opts)
				continue
			}
			// Single-element "--flag=value" or "--header=Name: Val" or "-p=SECRET"
			if strings.HasPrefix(trimmed, "-") {
				if flagPart, valPart, hasEq := strings.Cut(trimmed, "="); hasEq && flagPart != "-" && flagPart != "--" {
					if isHeaderCLIFlag(flagPart) {
						out[i] = flagPart + "=" + r.redactHTTPHeaderValue(valPart, 0, secretRepls, anonRepls, known, opts)
						continue
					}
					if isSensitiveCLIFlag(flagPart) {
						if valPart == "" {
							out[i] = s
						} else {
							out[i] = flagPart + "=" + Placeholder
						}
						continue
					}
				}
			}
			// Adjacent two-element ["flag", "value"] pairs in command/args arrays.
			if i+1 < len(x) {
				if nextStr, nextOK := x[i+1].(string); nextOK {
					if isHeaderCLIFlag(trimmed) {
						out[i] = r.redactStringDepth(s, 0, secretRepls, anonRepls, known, opts)
						out[i+1] = r.redactHTTPHeaderValue(nextStr, 0, secretRepls, anonRepls, known, opts)
						i++
						continue
					}
					if isSensitiveCLIFlag(trimmed) && !(trimmed == "-p" && strings.HasPrefix(strings.TrimSpace(nextStr), "-")) {
						out[i] = r.redactStringDepth(s, 0, secretRepls, anonRepls, known, opts)
						if nextStr == "" {
							out[i+1] = ""
						} else {
							out[i+1] = Placeholder
						}
						i++
						continue
					}
				}
			}
		}
		out[i] = r.redactJSONValueWith(x[i], false, secretRepls, anonRepls, known, opts)
	}
	return out
}

func (r *Redactor) redactJSONValueWith(v any, insideEnv bool, secretRepls, anonRepls []replacement, known map[string]string, opts Options) any {
	switch x := v.(type) {
	case string:
		if insideEnv {
			return Placeholder
		}
		return r.redactStringDepth(x, 0, secretRepls, anonRepls, known, opts)
	case []any:
		if insideEnv {
			out := make([]any, len(x))
			for i, elem := range x {
				if s, ok := elem.(string); ok {
					if k, _, hasEq := strings.Cut(s, "="); hasEq && k != "" {
						out[i] = r.redactSecretsOnly(k) + "=" + Placeholder
						continue
					}
					out[i] = Placeholder
					continue
				}
				out[i] = r.redactJSONValueWith(elem, true, secretRepls, anonRepls, known, opts)
			}
			return out
		}
		return r.redactJSONArrayArgs(x, "", secretRepls, anonRepls, known, opts)
	case map[string]any:
		out := make(map[string]any, len(x))
		_, hasNodeSibling := x["node_id"]
		if !hasNodeSibling {
			_, hasNodeSibling = x["revision"]
		}
		if !hasNodeSibling {
			_, hasNodeSibling = x["ssh_hosts"]
		}
		command, _ := x["command"].(string)
		commandProgram := programOf(command)
		for k, val := range x {
			// Preserve JSON object keys against identifier anonymization!
			cleanKey := r.redactSecretsOnly(k)
			if insideEnv {
				out[cleanKey] = Placeholder
				continue
			}
			if isEnvMapKey(k) {
				switch envVal := val.(type) {
				case map[string]any:
					redactedEnv := make(map[string]any, len(envVal))
					for ek := range envVal {
						redactedEnv[r.redactSecretsOnly(ek)] = Placeholder
					}
					out[cleanKey] = redactedEnv
					continue
				case []any:
					out[cleanKey] = r.redactJSONValueWith(envVal, true, secretRepls, anonRepls, known, opts)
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
			if args, ok := val.([]any); ok && commandProgram != "" && strings.EqualFold(k, "args") {
				out[cleanKey] = r.redactJSONArrayArgs(args, commandProgram, secretRepls, anonRepls, known, opts)
				continue
			}
			if opts.Anonymize {
				if sval, ok := val.(string); ok && sval != "" {
					// Scrub secrets first before pseudonymizing identifier fields.
					scrubbed := r.redactStringDepth(sval, 0, secretRepls, nil, nil, Options{MinSecretLen: opts.MinSecretLen})
					if scrubbed == Placeholder || scrubbed == PrivateKeyPlaceholder {
						out[cleanKey] = scrubbed
						continue
					}
					lk := strings.ToLower(strings.TrimSpace(k))
					if prefix, match := anonymizeIDKeys[lk]; match {
						out[cleanKey] = anonymizeEndpointValue(opts.Salt, known, prefix, scrubbed)
						continue
					}
					if prefix, match := anonymizeHostKeys[lk]; match {
						out[cleanKey] = anonymizeEndpointValue(opts.Salt, known, prefix, scrubbed)
						continue
					}
					if lk == "name" && hasNodeSibling {
						out[cleanKey] = anonymizeEndpointValue(opts.Salt, known, "node", scrubbed)
						continue
					}
					if lk == "tailnet_hosts" || lk == "peers" {
						out[cleanKey] = anonymizeEndpointValue(opts.Salt, known, "peer", scrubbed)
						continue
					}
				}
				if arr, ok := val.([]any); ok {
					lk := strings.ToLower(strings.TrimSpace(k))
					if lk == "tailnet_hosts" || lk == "peers" || lk == "addrs" || lk == "multiaddrs" {
						defaultPrefix := "addr"
						if lk == "tailnet_hosts" {
							defaultPrefix = "host"
						}
						anonArr := make([]any, len(arr))
						for i, item := range arr {
							if s, ok := item.(string); ok && s != "" {
								anonArr[i] = anonymizeEndpointValue(opts.Salt, known, defaultPrefix, s)
							} else {
								anonArr[i] = r.redactJSONValueWith(item, false, secretRepls, anonRepls, known, opts)
							}
						}
						out[cleanKey] = anonArr
						continue
					}
				}
			}
			out[cleanKey] = r.redactJSONValueWith(val, false, secretRepls, anonRepls, known, opts)
		}
		return out
	default:
		if insideEnv && v != nil {
			return Placeholder
		}
		return v
	}
}
