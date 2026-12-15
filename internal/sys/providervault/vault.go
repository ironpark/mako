// Package providervault stores AI provider API keys securely in the system
// keychain, falling back to a mode-0600 file when no keychain is available.
//
// It is intentionally neutral (layer L0) so both decision models and
// lightweight text-generation models can share the same underlying key store
// without coupling their provider allowlists.
package providervault

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/pkg/fsutil"
)

const (
	ProviderOpenRouter = "openrouter"
	ProviderTypeSafe   = "typesafe"
	ProviderOpenAI     = "openai"
	ProviderGoogle     = "google"
	ProviderAnthropic  = "anthropic"

	customSlotPrefix = "text_model:"
)

// NamedProviders lists all named cloud provider slots supported by the vault.
var NamedProviders = []string{
	ProviderOpenRouter,
	ProviderTypeSafe,
	ProviderOpenAI,
	ProviderGoogle,
	ProviderAnthropic,
}

// maxSecret bounds a key length to fit every platform keychain (Windows
// Credential Manager caps entries at 2560 bytes).
const maxSecret = 2048

// NormalizeNamedProvider maps aliases of a named cloud provider to its
// canonical vault slot ID, returning "" when unknown.
func NormalizeNamedProvider(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "openrouter", "openrouter.ai":
		return ProviderOpenRouter
	case "typesafe", "typesafe.ai", "typesafe-ai":
		return ProviderTypeSafe
	case "openai", "api.openai.com":
		return ProviderOpenAI
	case "google", "gemini", "google-ai-studio", "google_ai_studio", "aistudio", "google-ai":
		return ProviderGoogle
	case "anthropic", "claude", "api.anthropic.com":
		return ProviderAnthropic
	}
	return ""
}

// CanonicalOrigin validates a custom base URL (http or https, non-empty host,
// no userinfo, no query, no fragment) and returns its canonical lowercase
// scheme, host, and explicit port.
func CanonicalOrigin(baseURL string) (scheme, host, port string, err error) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return "", "", "", errors.New("base URL is required")
	}
	u, parseErr := url.Parse(raw)
	if parseErr != nil {
		return "", "", "", errors.New("invalid base URL")
	}
	scheme = strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", "", fmt.Errorf("base URL scheme %q must be http or https", u.Scheme)
	}
	if u.User != nil {
		return "", "", "", errors.New("base URL must not contain userinfo")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", "", "", errors.New("base URL must not contain query or fragment components")
	}
	host = strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return "", "", "", errors.New("base URL must include a host")
	}
	port = u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return scheme, host, port, nil
}

// CustomSlot derives the scheme- and origin-bound vault slot name
// ("text_model:<scheme>://<host:port>") for an OpenAI-compatible base URL.
func CustomSlot(baseURL string) (string, error) {
	scheme, host, port, err := CanonicalOrigin(baseURL)
	if err != nil {
		return "", err
	}
	return customSlotPrefix + scheme + "://" + net.JoinHostPort(host, port), nil
}

// IsCustomSlot reports whether slot is a valid scheme- and origin-bound custom
// text model slot ("text_model:<http|https>://<host:port>").
func IsCustomSlot(slot string) bool {
	rest, ok := strings.CutPrefix(slot, customSlotPrefix)
	if !ok || rest == "" {
		return false
	}
	if strings.ContainsAny(rest, " \t\r\n?#") {
		return false
	}
	scheme, hp, ok := strings.Cut(rest, "://")
	if !ok {
		return false
	}
	scheme = strings.ToLower(scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	host, port, err := net.SplitHostPort(hp)
	return err == nil && host != "" && port != ""
}

// NormalizeSlot normalizes either a named provider slot or a scheme- and
// origin-bound custom text_model:<scheme>://<host:port> slot, returning ""
// when unrecognized or invalid.
func NormalizeSlot(slot string) string {
	s := strings.TrimSpace(slot)
	if s == "" {
		return ""
	}
	if p := NormalizeNamedProvider(s); p != "" {
		return p
	}
	if IsCustomSlot(s) {
		rest := strings.TrimPrefix(s, customSlotPrefix)
		scheme, hp, _ := strings.Cut(rest, "://")
		host, port, err := net.SplitHostPort(hp)
		if err != nil {
			return ""
		}
		return customSlotPrefix + strings.ToLower(scheme) + "://" + net.JoinHostPort(strings.ToLower(host), port)
	}
	return ""
}

// EnvKey looks up a named provider's environment-variable API key fallback.
// Custom origin-bound slots never fall back to environment variables here.
func EnvKey(slot string) (string, bool) {
	switch NormalizeNamedProvider(slot) {
	case ProviderOpenRouter:
		if v := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")); v != "" {
			return v, true
		}
	case ProviderTypeSafe:
		if v := strings.TrimSpace(os.Getenv("TYPESAFE_API_KEY")); v != "" {
			return v, true
		}
	case ProviderOpenAI:
		if v := strings.TrimSpace(os.Getenv("OPENAI_API_KEY")); v != "" {
			return v, true
		}
	case ProviderGoogle:
		for _, k := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"} {
			if v := strings.TrimSpace(os.Getenv(k)); v != "" {
				return v, true
			}
		}
	case ProviderAnthropic:
		if v := strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")); v != "" {
			return v, true
		}
	}
	return "", false
}

// Vault keeps provider API keys in the system keychain, falling back to a
// mode-0600 file when no keychain is available.
type Vault struct {
	kc      keychain.Keychain
	note    string
	service string
	index   string
	file    string

	mu     sync.Mutex
	loaded bool
	names  map[string]bool
	values map[string]string
}

// New creates a Vault rooted in the daemon's configuration directory.
func New(dir string, kc keychain.Keychain, note string) *Vault {
	return &Vault{
		kc:      kc,
		note:    note,
		service: keychainService(dir),
		index:   filepath.Join(dir, "provider-keys-index.json"),
		file:    filepath.Join(dir, "provider-keys.json"),
	}
}

func keychainService(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	sum := sha256.Sum256([]byte(abs))
	return "mako providers (" + hex.EncodeToString(sum[:4]) + ")"
}

// SecretStore reports which secret backend holds provider keys ("file" or the
// keychain's name) and an optional note when no keychain is available.
func (v *Vault) SecretStore() (string, string) {
	if v.kc == nil {
		return "file", v.note
	}
	return v.kc.Name(), ""
}

func accountFor(slot string) string { return "key:" + slot }

func (v *Vault) loadLocked() {
	if v.loaded {
		return
	}
	v.loaded = true
	v.names, v.values = map[string]bool{}, map[string]string{}
	var file map[string]string
	if b, err := os.ReadFile(v.file); err == nil {
		_ = json.Unmarshal(b, &file)
	}
	if v.kc == nil {
		for k, val := range file {
			v.names[k], v.values[k] = true, val
		}
		return
	}
	var names []string
	if b, err := os.ReadFile(v.index); err == nil {
		_ = json.Unmarshal(b, &names)
	}
	for _, n := range names {
		v.names[n] = true
	}
	if len(file) == 0 {
		return
	}
	left := map[string]string{}
	for k, val := range file {
		if err := v.kc.Set(v.service, k, val); err != nil {
			left[k] = val
			continue
		}
		v.names[k], v.values[k] = true, val
	}
	if v.saveIndexLocked() != nil {
		return
	}
	_ = v.writeFileLocked(left)
}

func (v *Vault) saveIndexLocked() error {
	names := make([]string, 0, len(v.names))
	for n := range v.names {
		names = append(names, n)
	}
	sort.Strings(names)
	b, _ := json.Marshal(names)
	if err := os.MkdirAll(filepath.Dir(v.index), 0o700); err != nil {
		return err
	}
	return fsutil.Write(v.index, b)
}

func (v *Vault) writeFileLocked(values map[string]string) error {
	if len(values) == 0 {
		if err := os.Remove(v.file); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	b, err := json.Marshal(values)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(v.file), 0o700); err != nil {
		return err
	}
	return fsutil.Write(v.file, b)
}

// Has reports whether a key for slot is persisted in the vault.
func (v *Vault) Has(slot string) bool {
	s := NormalizeSlot(slot)
	if s == "" {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.loadLocked()
	return v.names[accountFor(s)]
}

// Get reads slot's persisted key without consulting environment variables.
func (v *Vault) Get(slot string) (string, bool, error) {
	s := NormalizeSlot(slot)
	if s == "" {
		return "", false, fmt.Errorf("unknown provider %q", slot)
	}
	acct := accountFor(s)
	v.mu.Lock()
	defer v.mu.Unlock()
	v.loadLocked()
	if !v.names[acct] {
		return "", false, nil
	}
	if val, ok := v.values[acct]; ok {
		return val, true, nil
	}
	if v.kc == nil {
		return "", false, nil
	}
	val, err := v.kc.Get(v.service, acct)
	if errors.Is(err, keychain.ErrNotFound) {
		delete(v.names, acct)
		_ = v.saveIndexLocked()
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	v.values[acct] = val
	return val, true, nil
}

// Set stores or clears slot's API key. An empty value removes it.
func (v *Vault) Set(slot, value string) error {
	s := NormalizeSlot(slot)
	if s == "" {
		return fmt.Errorf("unknown provider %q", slot)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return v.Delete(s)
	}
	if !utf8.ValidString(value) {
		return errors.New("API key must be valid UTF-8")
	}
	if len(value) > maxSecret {
		return fmt.Errorf("API key is longer than %d bytes", maxSecret)
	}
	acct := accountFor(s)
	v.mu.Lock()
	defer v.mu.Unlock()
	v.loadLocked()
	if v.kc == nil {
		next := maps.Clone(v.values)
		if next == nil {
			next = map[string]string{}
		}
		next[acct] = value
		if err := v.writeFileLocked(next); err != nil {
			return err
		}
		v.names[acct] = true
		v.values[acct] = value
		return nil
	}
	had := v.names[acct]
	v.names[acct] = true
	if err := v.saveIndexLocked(); err != nil {
		if !had {
			delete(v.names, acct)
		}
		return err
	}
	if err := v.kc.Set(v.service, acct, value); err != nil {
		if !had {
			delete(v.names, acct)
			_ = v.saveIndexLocked()
		}
		return err
	}
	v.values[acct] = value
	return nil
}

// Delete removes slot's persisted API key.
func (v *Vault) Delete(slot string) error {
	s := NormalizeSlot(slot)
	if s == "" {
		return fmt.Errorf("unknown provider %q", slot)
	}
	acct := accountFor(s)
	v.mu.Lock()
	defer v.mu.Unlock()
	v.loadLocked()
	if v.kc == nil {
		next := maps.Clone(v.values)
		delete(next, acct)
		if err := v.writeFileLocked(next); err != nil {
			return err
		}
		delete(v.names, acct)
		delete(v.values, acct)
		return nil
	}
	if err := v.kc.Delete(v.service, acct); err != nil && !errors.Is(err, keychain.ErrNotFound) {
		return err
	}
	delete(v.names, acct)
	delete(v.values, acct)
	return v.saveIndexLocked()
}

// ResolveKey returns the API key for slot, preferring the vault over
// environment variables.
func (v *Vault) ResolveKey(slot string) (key, source string, err error) {
	if val, ok, err := v.Get(slot); err != nil {
		return "", "", err
	} else if ok && val != "" {
		return val, "vault", nil
	}
	if val, ok := EnvKey(slot); ok {
		return val, "env", nil
	}
	return "", "", nil
}

// CachedValues returns a snapshot of secret values already unlocked and cached
// in memory for this Vault without ever calling the underlying OS keychain or
// touching index/storage files on disk.
func (v *Vault) CachedValues() []string {
	if v == nil {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.values) == 0 {
		return nil
	}
	out := make([]string, 0, len(v.values))
	for _, val := range v.values {
		if val != "" {
			out = append(out, val)
		}
	}
	return out
}
