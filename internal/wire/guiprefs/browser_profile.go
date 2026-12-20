package guiprefs

import (
	"slices"
	"strings"
)

// BrowserProfileBrowsers enumerates every valid BrowserProfileConfig.Browser value.
var BrowserProfileBrowsers = []string{
	"zen",
	"firefox",
	"chrome",
	"chrome-canary",
	"brave",
	"arc",
	"edge",
	"chromium",
	"vivaldi",
}

// BrowserProfileConfig configures syncing login cookies from an external
// desktop browser profile (such as Zen, Firefox, Chrome, Brave, Arc, Edge,
// Chromium, or Vivaldi) into Mako's in-app browser.
type BrowserProfileConfig struct {
	// Browser names the external browser ("", "zen", "firefox", "chrome",
	// "chrome-canary", "brave", "arc", "edge", "chromium", "vivaldi").
	// Empty disables external browser profile sync.
	Browser string `json:"browser,omitempty"`
	// Profile identifies the profile within Browser (e.g. "Default",
	// "Profile 1", or a Gecko profiles.ini path). Empty selects the
	// browser's default profile.
	Profile string `json:"profile,omitempty"`
	// Domains optionally restricts synced cookies to domain suffixes
	// (e.g. "github.com", "localhost"). Empty syncs all non-expired cookies.
	Domains []string `json:"domains,omitempty"`
	// SyncOnOpen automatically refreshes cookies from the external browser
	// profile when opening a browser tab if not yet synced for the current
	// configuration.
	SyncOnOpen bool `json:"sync_on_open,omitempty"`
	// ShareWithAgent also injects synced cookies into agent-opened browser
	// tabs while keeping their proxy and loopback isolation intact.
	ShareWithAgent bool `json:"share_with_agent,omitempty"`
}

// ValidBrowserProfile reports whether b names a supported browser (or empty).
func ValidBrowserProfile(b string) bool {
	return b == "" || slices.Contains(BrowserProfileBrowsers, b)
}

// Normalized returns c with trimmed/canonicalized fields and deduplicated domains.
func (c BrowserProfileConfig) Normalized() BrowserProfileConfig {
	c.Browser = strings.ToLower(strings.TrimSpace(c.Browser))
	if !ValidBrowserProfile(c.Browser) {
		c.Browser = ""
	}
	c.Profile = strings.TrimSpace(c.Profile)
	if len(c.Domains) > 0 {
		seen := make(map[string]bool, len(c.Domains))
		out := make([]string, 0, len(c.Domains))
		for _, raw := range c.Domains {
			d := NormalizeBrowserDomain(raw)
			if d == "" || seen[d] {
				continue
			}
			seen[d] = true
			out = append(out, d)
		}
		if len(out) == 0 {
			c.Domains = nil
		} else {
			c.Domains = out
		}
	} else {
		c.Domains = nil
	}
	return c
}

// Enabled reports whether an external browser source is selected.
func (c BrowserProfileConfig) Enabled() bool {
	return c.Browser != ""
}

// IsZero reports whether no browser profile settings are set.
func (c BrowserProfileConfig) IsZero() bool {
	return c.Browser == "" && c.Profile == "" && len(c.Domains) == 0 && !c.SyncOnOpen && !c.ShareWithAgent
}

// NormalizeBrowserDomain canonicalizes a domain suffix entry for gui.json.
func NormalizeBrowserDomain(raw string) string {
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
