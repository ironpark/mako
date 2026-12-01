// Package mcp defines the configuration types and pure-Go helpers for
// MCP servers (Zed's context servers): those of installed Zed extensions
// and those configured by hand. The runtime resolver that executes Zed
// extension Wasm modules lives in internal/mcp/resolver.
package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// Server configures one MCP server, by its ID: a context server of a Zed
// extension installed, or with Command one of the user's own. It is the
// shape of Zed's own context_servers settings.
type Server struct {
	// Enabled turns the server off with false; unset is on, so a server
	// comes with the extension that has it.
	Enabled *bool `json:"enabled,omitempty"`
	// Settings are the extension's settings for the server, as its
	// configuration describes them: keys, URLs and the like.
	Settings json.RawMessage `json:"settings,omitempty"`
	// Command starts the server instead of what its extension says.
	Command *Command `json:"command,omitempty"`
}

// On reports whether the server is enabled.
func (s Server) On() bool { return s.Enabled == nil || *s.Enabled }

// Command is how to start a server: its program, flags and environment.
type Command struct {
	Path string            `json:"path"`
	Args []string          `json:"args,omitempty"`
	Env  map[string]string `json:"env,omitempty"`
}

// ExpandHome is p with a leading ~ in the home directory.
func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			rest := p[2:]
			if strings.HasPrefix(p, `~\`) {
				rest = filepath.FromSlash(strings.ReplaceAll(rest, `\`, "/"))
			}
			return filepath.Join(home, rest)
		}
	}
	return p
}
