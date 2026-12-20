// Package browserprofile discovers installed desktop browser profiles
// (Zen, Firefox, Chrome, Brave, Arc, Edge, Chromium, Vivaldi) and reads
// non-expired cookies from isolated read-only snapshots of their cookie stores.
// Decrypted cookie values are kept strictly in memory and never logged or
// written back to disk.
package browserprofile

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// BrowserKind identifies a supported external desktop browser.
type BrowserKind string

const (
	BrowserZen          BrowserKind = "zen"
	BrowserFirefox      BrowserKind = "firefox"
	BrowserChrome       BrowserKind = "chrome"
	BrowserChromeCanary BrowserKind = "chrome-canary"
	BrowserBrave        BrowserKind = "brave"
	BrowserArc          BrowserKind = "arc"
	BrowserEdge         BrowserKind = "edge"
	BrowserChromium     BrowserKind = "chromium"
	BrowserVivaldi      BrowserKind = "vivaldi"
)

// EngineKind identifies the storage/encryption format used by a browser.
type EngineKind string

const (
	EngineGecko    EngineKind = "gecko"
	EngineChromium EngineKind = "chromium"
)

// BrowserSpec describes a supported browser's metadata and platform secrets.
type BrowserSpec struct {
	Kind            BrowserKind
	Name            string
	Engine          EngineKind
	KeychainService string // macOS Keychain generic-password service name
	LinuxAppName    string // Linux Secret Service application attribute (v11)
}

var supportedBrowsers = []BrowserSpec{
	{Kind: BrowserZen, Name: "Zen", Engine: EngineGecko},
	{Kind: BrowserFirefox, Name: "Firefox", Engine: EngineGecko},
	{Kind: BrowserChrome, Name: "Chrome", Engine: EngineChromium, KeychainService: "Chrome Safe Storage", LinuxAppName: "chrome"},
	{Kind: BrowserChromeCanary, Name: "Chrome Canary", Engine: EngineChromium, KeychainService: "Chrome Canary Safe Storage", LinuxAppName: "chrome"},
	{Kind: BrowserBrave, Name: "Brave", Engine: EngineChromium, KeychainService: "Brave Safe Storage", LinuxAppName: "brave"},
	{Kind: BrowserArc, Name: "Arc", Engine: EngineChromium, KeychainService: "Arc Safe Storage", LinuxAppName: "arc"},
	{Kind: BrowserEdge, Name: "Microsoft Edge", Engine: EngineChromium, KeychainService: "Microsoft Edge Safe Storage", LinuxAppName: "microsoft-edge"},
	{Kind: BrowserChromium, Name: "Chromium", Engine: EngineChromium, KeychainService: "Chromium Safe Storage", LinuxAppName: "chromium"},
	{Kind: BrowserVivaldi, Name: "Vivaldi", Engine: EngineChromium, KeychainService: "Vivaldi Safe Storage", LinuxAppName: "vivaldi"},
}

// SupportedBrowsers returns all supported external browsers in display order.
func SupportedBrowsers() []BrowserSpec {
	out := make([]BrowserSpec, len(supportedBrowsers))
	copy(out, supportedBrowsers)
	return out
}

// LookupBrowser returns the BrowserSpec for kind, if supported.
func LookupBrowser(kind BrowserKind) (BrowserSpec, bool) {
	for _, b := range supportedBrowsers {
		if b.Kind == kind {
			return b, true
		}
	}
	return BrowserSpec{}, false
}

// ValidBrowser reports whether kind names a supported browser.
func ValidBrowser(kind string) bool {
	_, ok := LookupBrowser(BrowserKind(kind))
	return ok
}

// Profile describes one discovered profile on disk.
type Profile struct {
	Browser BrowserKind
	ID      string // stable key persisted in gui.json (e.g. "Default", "Profile 1", or Gecko Path)
	Name    string // human-readable profile name
	Dir     string // absolute directory on disk
	Default bool
}

// SameSite specifies the SameSite attribute of an HTTP cookie.
type SameSite uint8

const (
	SameSiteDefault SameSite = iota
	SameSiteNone
	SameSiteLax
	SameSiteStrict
)

// Cookie is an HTTP cookie read from an external browser profile.
type Cookie struct {
	Name     string
	Value    string
	Domain   string
	Path     string
	Expires  time.Time // zero means session cookie
	Secure   bool
	HTTPOnly bool
	SameSite SameSite
}

// ReadOptions filters cookies read from a profile.
type ReadOptions struct {
	// Domains restricts returned cookies to entries whose Domain matches at
	// least one domain suffix (e.g. "github.com" matches "github.com",
	// ".github.com", and "api.github.com"). Empty returns all non-expired cookies.
	Domains []string
	// Now overrides the current clock when filtering expired cookies (tests).
	Now time.Time
}

var (
	// ErrProfileNotFound is returned when the requested browser/profile does not exist.
	ErrProfileNotFound = errors.New("browser profile not found")
	// ErrCookieDBNotFound is returned when a profile directory has no cookie database.
	ErrCookieDBNotFound = errors.New("browser cookie database not found")
	// ErrDecryptionUnsupported is returned when OS restrictions prevent decrypting cookies.
	ErrDecryptionUnsupported = errors.New("browser cookie decryption is not supported on this platform")
)

// NormalizeDomain canonicalizes a user-supplied domain filter pattern
// (trimming whitespace, lowercasing, stripping scheme/path/port and leading
// "*." or "."). Returns "" if invalid.
func NormalizeDomain(raw string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return ""
	}
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndexByte(s, ':'); i >= 0 && !strings.Contains(s, "]") {
		s = s[:i]
	}
	s = strings.TrimPrefix(s, "*.")
	s = strings.Trim(s, ".")
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return ""
	}
	return s
}

// MatchDomain reports whether cookieDomain matches at least one pattern in
// patterns. An empty patterns slice matches every non-empty cookieDomain.
func MatchDomain(cookieDomain string, patterns []string) bool {
	host := strings.Trim(strings.ToLower(strings.TrimSpace(cookieDomain)), ".")
	if host == "" {
		return false
	}
	if len(patterns) == 0 {
		return true
	}
	for _, raw := range patterns {
		pat := NormalizeDomain(raw)
		if pat == "" {
			continue
		}
		if host == pat || strings.HasSuffix(host, "."+pat) {
			return true
		}
	}
	return false
}

// ReadCookies reads non-expired cookies from profile according to opts.
func ReadCookies(profile Profile, opts ReadOptions) ([]Cookie, error) {
	spec, ok := LookupBrowser(profile.Browser)
	if !ok {
		return nil, fmt.Errorf("unsupported browser %q", profile.Browser)
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	switch spec.Engine {
	case EngineGecko:
		return readGeckoCookies(profile, opts)
	case EngineChromium:
		return readChromiumCookies(spec, profile, opts)
	default:
		return nil, fmt.Errorf("unsupported browser engine %q", spec.Engine)
	}
}
