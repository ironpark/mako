package guiprefs

import (
	"path/filepath"
	"strings"
)

// MaxBrowserExtensions caps how many browser extensions can be registered in gui.json.
const MaxBrowserExtensions = 64

// BrowserExtensionEntry describes one installed or linked WebExtension for
// Mako's in-app browser.
type BrowserExtensionEntry struct {
	ID      string `json:"id"`
	Name    string `json:"name,omitempty"`
	Path    string `json:"path"`
	Enabled bool   `json:"enabled"`
	// Managed is true when the extension files were copied/extracted into
	// Mako's managed browser-extensions directory (safe to delete on removal).
	Managed bool `json:"managed,omitempty"`
}

// Normalized returns e with trimmed ID/Name and cleaned Path.
func (e BrowserExtensionEntry) Normalized() BrowserExtensionEntry {
	e.ID = strings.TrimSpace(e.ID)
	e.Name = strings.TrimSpace(e.Name)
	e.Path = strings.TrimSpace(e.Path)
	if e.Path != "" {
		e.Path = filepath.Clean(e.Path)
	}
	return e
}

// BrowserExtensionsConfig configures WebExtensions loaded into Mako's in-app
// browser.
type BrowserExtensionsConfig struct {
	// ShareWithAgent also loads enabled extensions into agent-opened browser
	// verification tabs while keeping their proxy and loopback isolation intact.
	ShareWithAgent bool                    `json:"share_with_agent,omitempty"`
	Items          []BrowserExtensionEntry `json:"items,omitempty"`
}

// Normalized returns c with invalid/duplicate entries removed and length capped.
func (c BrowserExtensionsConfig) Normalized() BrowserExtensionsConfig {
	if len(c.Items) == 0 {
		c.Items = nil
		return c
	}
	seen := make(map[string]bool, len(c.Items))
	out := make([]BrowserExtensionEntry, 0, min(len(c.Items), MaxBrowserExtensions))
	for _, item := range c.Items {
		item = item.Normalized()
		if item.ID == "" || item.Path == "" || seen[item.ID] {
			continue
		}
		seen[item.ID] = true
		out = append(out, item)
		if len(out) >= MaxBrowserExtensions {
			break
		}
	}
	if len(out) == 0 {
		c.Items = nil
	} else {
		c.Items = out
	}
	return c
}

// HasEnabled reports whether at least one extension is enabled.
func (c BrowserExtensionsConfig) HasEnabled() bool {
	for _, item := range c.Items {
		if item.Enabled && item.ID != "" && item.Path != "" {
			return true
		}
	}
	return false
}

// IsZero reports whether no browser extension settings are set.
func (c BrowserExtensionsConfig) IsZero() bool {
	return !c.ShareWithAgent && len(c.Items) == 0
}
