// Package secretref reads the external secret references a node's
// configuration may give as an environment value in place of the secret
// itself: op://<vault>/<item>[/<section>]/<field> for 1Password's CLI, and
// keychain://<service>/<account> for the system's keychain.
//
// A value is a reference only as a whole: "op://a/b/c" is one, "x op://a/b/c"
// is not, and a reference is never looked for inside a value. What a
// reference reads is taken as it is: no $VAR in it is expanded, so a secret
// with a $ in it stays whole.
//
// Only the environments a node keeps to itself take references: an agent's
// or a profile's env, the shell's, and an MCP server's command env, none of
// which a peer's sync replicates. See Grants for what keeps a peer from
// pointing a local reference at a program of its own.
package secretref

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/internal/sys/safeexec"
)

const (
	// OpScheme starts a 1Password reference.
	OpScheme = "op://"
	// KeychainScheme starts a reference to the system's keychain.
	KeychainScheme = "keychain://"
)

// opTimeout bounds one `op read`, which may wait on the user's biometric
// unlock.
const opTimeout = 45 * time.Second

// cacheFor is how long a secret read is kept in memory, so that the
// variables of one session's start that name the same item ask the user
// to unlock once.
const cacheFor = 15 * time.Second

// maxSecret bounds what one reference reads.
const maxSecret = 64 << 10

// IsRef reports whether value, as a whole, is a reference.
func IsRef(value string) bool {
	return strings.HasPrefix(value, OpScheme) || strings.HasPrefix(value, KeychainScheme)
}

// ContainsRef reports whether text names a reference anywhere: for
// settings that do not take one, which must be refused rather than handed
// on.
func ContainsRef(text string) bool {
	return strings.Contains(text, OpScheme) || strings.Contains(text, KeychainScheme)
}

// ContainsRefJSON reports whether raw JSON contains a secret reference
// either literally or inside JSON-escaped string values (such as
// "op:\/\/..." or "op:\u002f\u002f...").
func ContainsRefJSON(raw []byte) bool {
	if ContainsRef(string(raw)) {
		return true
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return false
	}
	return jsonValueContainsRef(v)
}

func jsonValueContainsRef(v any) bool {
	switch x := v.(type) {
	case string:
		return ContainsRef(x)
	case []any:
		if slices.ContainsFunc(x, jsonValueContainsRef) {
			return true
		}
	case map[string]any:
		for k, val := range x {
			if ContainsRef(k) || jsonValueContainsRef(val) {
				return true
			}
		}
	}
	return false
}

// HasRefs reports whether any value of env is a reference.
func HasRefs(env map[string]string) bool {
	for _, v := range env {
		if IsRef(v) {
			return true
		}
	}
	return false
}

// Refs are the variables of env whose values are references, nil for none.
func Refs(env map[string]string) map[string]string {
	var out map[string]string
	for k, v := range env {
		if IsRef(v) {
			if out == nil {
				out = map[string]string{}
			}
			out[k] = v
		}
	}
	return out
}

// Ref is a reference parsed.
type Ref struct {
	// Raw is the reference as written.
	Raw string
	// Keychain is set for a keychain reference: Service and Account,
	// decoded.
	Keychain         bool
	Service, Account string
}

// ErrReserved is a keychain reference to a service mako or an agent keeps
// its own credentials under, which no configuration may read.
var ErrReserved = errors.New("the keychain service is reserved")

// reservedServices are the keychain services, by prefix and in any case,
// that hold mako's own secrets and those of the agents it runs. A
// reference to one could hand a program the keys mako keeps from it.
var reservedServices = []string{
	"mako ",       // mako's own services (plugin, providers, etc.)
	"mako-",       // mako's own hyphenated services
	"mako:",       // mako's own colon-prefixed services
	"mako.",       // mako's own probes
	"claude code", // Claude Code's credentials
	"codex",       // Codex's
	"gemini",      // Gemini CLI's
	"agy",         // Antigravity CLI's
	"antigravity", // Antigravity's
}

// Reserved reports whether service is one no reference may read, nor mako
// secrets write.
func Reserved(service string) bool {
	s := strings.ToLower(strings.TrimSpace(service))
	for _, p := range reservedServices {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// Parse checks a reference and splits a keychain one into its service
// and account. It refuses one with control characters, or, for op, one
// that would read as a flag.
func Parse(raw string) (Ref, error) {
	if hasControl(raw) {
		return Ref{}, errors.New("a secret reference must not hold control characters or line breaks")
	}
	switch {
	case strings.HasPrefix(raw, OpScheme):
		rest := raw[len(OpScheme):]
		// op://vault/item/field at least: two slashes after the scheme,
		// and no segment op could read as a flag of its own.
		path, _, _ := strings.Cut(rest, "?")
		segs := strings.Split(path, "/")
		if len(segs) < 3 || len(segs) > 4 || slices.Contains(segs, "") {
			return Ref{}, fmt.Errorf("%s: want op://<vault>/<item>[/<section>]/<field>", redactRef(raw))
		}
		for _, s := range segs {
			if strings.HasPrefix(s, "-") {
				return Ref{}, fmt.Errorf("%s: a segment must not start with -", redactRef(raw))
			}
		}
		return Ref{Raw: raw}, nil
	case strings.HasPrefix(raw, KeychainScheme):
		rest := raw[len(KeychainScheme):]
		svc, acct, ok := strings.Cut(rest, "/")
		if !ok || svc == "" || acct == "" {
			return Ref{}, fmt.Errorf("%s: want keychain://<service>/<account>", redactRef(raw))
		}
		service, err := url.PathUnescape(svc)
		if err != nil {
			return Ref{}, fmt.Errorf("%s: service: %w", redactRef(raw), err)
		}
		account, err := url.PathUnescape(acct)
		if err != nil {
			return Ref{}, fmt.Errorf("%s: account: %w", redactRef(raw), err)
		}
		if strings.TrimSpace(service) == "" || account == "" || hasControl(service) || hasControl(account) {
			return Ref{}, fmt.Errorf("%s: want keychain://<service>/<account>", redactRef(raw))
		}
		if Reserved(service) {
			return Ref{}, fmt.Errorf("%s: %w", redactRef(raw), ErrReserved)
		}
		return Ref{Raw: raw, Keychain: true, Service: service, Account: account}, nil
	}
	return Ref{}, errors.New("not a secret reference")
}

func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return true
		}
	}
	return false
}

// redactRef is a reference as an error may name it: its scheme and first
// segment, which say where to look without the item.
func redactRef(raw string) string {
	for _, scheme := range []string{OpScheme, KeychainScheme} {
		if rest, ok := strings.CutPrefix(raw, scheme); ok {
			first, _, _ := strings.Cut(rest, "/")
			return scheme + strings.Map(func(r rune) rune {
				if unicode.IsControl(r) {
					return -1
				}
				return r
			}, first) + "/…"
		}
	}
	return "reference"
}

// Resolver reads references. Its zero value reads 1Password through the
// op found on the PATH and the system's keychain. Reads are kept for a
// short while, and concurrent reads of one reference wait on one read.
type Resolver struct {
	// Op is the op program to run; "" finds it.
	Op string
	// Keychain opens the keychain; nil is keychain.System.
	Keychain func() (keychain.Keychain, error)
	// Now is the clock; nil is time.Now.
	Now func() time.Time

	mu       sync.Mutex
	cache    map[string]cachedSecret
	inflight map[string]*flight
}

type cachedSecret struct {
	value string
	until time.Time
	timer *time.Timer
}

type flight struct {
	done  chan struct{}
	value string
	err   error
}

func (r *Resolver) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Resolve reads the secret raw names. Its error never holds the secret.
func (r *Resolver) Resolve(ctx context.Context, raw string) (string, error) {
	ref, err := Parse(raw)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	if c, ok := r.cache[raw]; ok && r.now().Before(c.until) {
		r.mu.Unlock()
		return c.value, nil
	}
	f, waiting := r.inflight[raw]
	if !waiting {
		f = &flight{done: make(chan struct{})}
		if r.inflight == nil {
			r.inflight = map[string]*flight{}
		}
		r.inflight[raw] = f
		readCtx := context.WithoutCancel(ctx)
		// Run in a goroutine so the initiating caller honors ctx cancellation
		// just like concurrent waiters, and recover/cleanup guarantees f.done
		// is always closed even if r.read panics.
		go func() {
			var (
				val      string
				readErr  error
				panicked bool
			)
			defer func() {
				if rec := recover(); rec != nil {
					panicked = true
					readErr = fmt.Errorf("secret read panicked: %v", rec)
				}
				f.value, f.err = val, readErr
				r.mu.Lock()
				delete(r.inflight, raw)
				if !panicked && f.err == nil {
					if r.cache == nil {
						r.cache = map[string]cachedSecret{}
					}
					if prev, ok := r.cache[raw]; ok && prev.timer != nil {
						prev.timer.Stop()
					}
					until := r.now().Add(cacheFor)
					var t *time.Timer
					t = time.AfterFunc(cacheFor, func() {
						r.mu.Lock()
						if cur, ok := r.cache[raw]; ok && cur.timer == t && !r.now().Before(cur.until) {
							delete(r.cache, raw)
						}
						r.mu.Unlock()
					})
					r.cache[raw] = cachedSecret{value: f.value, until: until, timer: t}
					r.pruneLocked()
				}
				r.mu.Unlock()
				close(f.done)
			}()
			val, readErr = r.read(readCtx, ref)
		}()
	}
	r.mu.Unlock()

	select {
	case <-f.done:
		return f.value, f.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (r *Resolver) pruneLocked() {
	now := r.now()
	for k, c := range r.cache {
		if !now.Before(c.until) {
			if c.timer != nil {
				c.timer.Stop()
			}
			delete(r.cache, k)
		}
	}
}

// Forget drops every secret kept.
func (r *Resolver) Forget() {
	r.mu.Lock()
	for _, c := range r.cache {
		if c.timer != nil {
			c.timer.Stop()
		}
	}
	clear(r.cache)
	r.mu.Unlock()
}

// CachedValues returns a snapshot of currently cached resolved secret values
// without triggering any new keychain or 1Password reads (used by diagnostic
// secret redaction).
func (r *Resolver) CachedValues() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked()
	if len(r.cache) == 0 {
		return nil
	}
	out := make([]string, 0, len(r.cache))
	for _, c := range r.cache {
		if c.value != "" {
			out = append(out, c.value)
		}
	}
	return out
}

// ResolveEnv is env with every reference read, a new map; env itself is
// left as it is. Its error names the variable, never a value.
func (r *Resolver) ResolveEnv(ctx context.Context, env map[string]string) (map[string]string, error) {
	out := maps.Clone(env)
	for _, k := range slices.Sorted(maps.Keys(env)) {
		v := env[k]
		if !IsRef(v) {
			continue
		}
		secret, err := r.Resolve(ctx, v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		out[k] = secret
	}
	return out, nil
}

func (r *Resolver) read(ctx context.Context, ref Ref) (string, error) {
	if ref.Keychain {
		return r.readKeychain(ctx, ref)
	}
	return r.readOp(ctx, ref)
}

func (r *Resolver) readKeychain(ctx context.Context, ref Ref) (string, error) {
	var (
		kc  keychain.Keychain
		err error
	)
	// No keychain, or MAKO_KEYCHAIN=file, is an error: never a file of
	// secrets in plain text in its place.
	if r.Keychain != nil {
		kc, err = r.Keychain()
	} else {
		kc, err = keychain.SystemContext(ctx)
	}
	if err != nil {
		return "", fmt.Errorf("%s: this node has no keychain to read: %w", redactRef(ref.Raw), err)
	}
	var v string
	if cg, ok := kc.(interface {
		GetContext(context.Context, string, string) (string, error)
	}); ok {
		v, err = cg.GetContext(ctx, ref.Service, ref.Account)
	} else {
		v, err = kc.Get(ref.Service, ref.Account)
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", redactRef(ref.Raw), err)
	}
	return v, nil
}

func (r *Resolver) readOp(ctx context.Context, ref Ref) (string, error) {
	program := r.Op
	if program == "" {
		var err error
		if program, err = safeexec.FindBinary("op"); err != nil {
			return "", fmt.Errorf("%s: 1Password's CLI (op) is not installed: %w", redactRef(ref.Raw), err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, "read", "--no-newline", "--", ref.Raw)
	cmd.Env = os.Environ()
	cmd.Stdin = nil // /dev/null: op never waits on a terminal of the daemon's
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitWriter{buf: &stdout, n: maxSecret + 1}
	cmd.Stderr = &limitWriter{buf: &stderr, n: 4 << 10}
	if err := safeexec.Run(cmd); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("%s: op did not answer within %v; it may be waiting for you to unlock 1Password", redactRef(ref.Raw), opTimeout)
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("%s: op: %w: %s", redactRef(ref.Raw), err, firstLine(msg))
		}
		return "", fmt.Errorf("%s: op: %w", redactRef(ref.Raw), err)
	}
	if stdout.Len() > maxSecret {
		return "", fmt.Errorf("%s: the secret is larger than %d bytes", redactRef(ref.Raw), maxSecret)
	}
	return stdout.String(), nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	if len(line) > 200 {
		line = line[:200] + "…"
	}
	return line
}

// limitWriter keeps the first n bytes written to it and drops the rest.
type limitWriter struct {
	buf *bytes.Buffer
	n   int
}

func (w *limitWriter) Write(p []byte) (int, error) {
	if room := w.n - w.buf.Len(); room > 0 {
		w.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}
