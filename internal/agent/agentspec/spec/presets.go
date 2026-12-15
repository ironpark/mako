package spec

import (
	"os"
	"runtime"
	"slices"
	"strings"
)

// ACPPreset describes a pre-configured quick-add entry for a well-known
// third-party CLI that speaks the Agent Client Protocol (ACP) over stdio.
type ACPPreset struct {
	// ID is the default Mako agent configuration key (e.g. "copilot").
	ID string `json:"id"`
	// Label is the human-readable display name shown in Settings and CLI tables.
	Label string `json:"label"`
	// Description summarizes the CLI and its ACP invocation flags.
	Description string `json:"description"`
	// Command is the default argv (executable + required ACP mode flags).
	Command []string `json:"command"`
	// Version is the recommended ACP protocol version preference ("auto", "v1", or "v2").
	Version string `json:"version"`
	// Sandbox is the recommended workspace sandbox mode (applied on platforms
	// supporting OS workspace sandboxing).
	Sandbox string `json:"sandbox"`
	// AllowFS opts in to ACP v1 client fs/* callbacks when true.
	AllowFS bool `json:"allow_fs,omitempty"`
	// AllowTerminal opts in to ACP v1 client terminal/* callbacks when true.
	AllowTerminal bool `json:"allow_terminal,omitempty"`
	// Binary is the primary executable name used for PATH and installer lookups.
	Binary string `json:"binary"`
}

var builtinACPPresets = []ACPPreset{
	{
		ID:          "copilot",
		Label:       "GitHub Copilot CLI",
		Description: "GitHub Copilot CLI over ACP stdio (copilot --acp)",
		Command:     []string{"copilot", "--acp"},
		Version:     ACPVersionAuto,
		Sandbox:     SandboxWorkspace,
		Binary:      "copilot",
	},
	{
		ID:          "opencode-acp",
		Label:       "OpenCode ACP",
		Description: "OpenCode CLI over ACP stdio (opencode acp)",
		Command:     []string{"opencode", "acp"},
		Version:     ACPVersionAuto,
		Sandbox:     SandboxWorkspace,
		Binary:      "opencode",
	},
	{
		ID:          "gemini-acp",
		Label:       "Gemini CLI ACP",
		Description: "Google Gemini CLI over ACP stdio (gemini --experimental-acp)",
		Command:     []string{"gemini", "--experimental-acp"},
		Version:     ACPVersionAuto,
		Sandbox:     SandboxWorkspace,
		Binary:      "gemini",
	},
	{
		ID:          "goose-acp",
		Label:       "Goose ACP",
		Description: "Block Goose CLI over ACP stdio (goose acp)",
		Command:     []string{"goose", "acp"},
		Version:     ACPVersionAuto,
		Sandbox:     SandboxWorkspace,
		Binary:      "goose",
	},
	{
		ID:          "claude-acp",
		Label:       "Claude Code ACP",
		Description: "Claude Code ACP adapter over stdio (claude-code-acp)",
		Command:     []string{"claude-code-acp"},
		Version:     ACPVersionAuto,
		Sandbox:     SandboxWorkspace,
		Binary:      "claude-code-acp",
	},
}

// ACPPresets returns the catalog of well-known third-party ACP CLI presets.
func ACPPresets() []ACPPreset {
	out := make([]ACPPreset, len(builtinACPPresets))
	for i, p := range builtinACPPresets {
		p.Command = slices.Clone(p.Command)
		out[i] = p
	}
	return out
}

// LookupACPPreset finds a built-in ACP preset by its ID (case-insensitive).
func LookupACPPreset(id string) (ACPPreset, bool) {
	needle := strings.ToLower(strings.TrimSpace(id))
	if needle == "" {
		return ACPPreset{}, false
	}
	for _, p := range builtinACPPresets {
		if p.ID == needle {
			p.Command = slices.Clone(p.Command)
			return p, true
		}
	}
	return ACPPreset{}, false
}

// EffectiveSandboxForOS returns the sandbox setting to pre-populate on goos.
// Workspace sandboxing uses macOS Seatbelt today, so non-darwin hosts default
// to "" (off) so quick-added presets launch out of the box everywhere.
func (p ACPPreset) EffectiveSandboxForOS(goos string) string {
	if goos == "darwin" {
		return p.Sandbox
	}
	return ""
}

// Agent builds a configured Agent entry for the current host OS.
func (p ACPPreset) Agent() Agent {
	return p.AgentForOS(runtime.GOOS)
}

// AgentForOS builds a configured Agent entry targeting goos.
func (p ACPPreset) AgentForOS(goos string) Agent {
	ver := strings.TrimSpace(p.Version)
	var acpCfg *ACPSettings
	if (ver != "" && ver != ACPVersionAuto) || p.AllowFS || p.AllowTerminal {
		acpCfg = &ACPSettings{
			Version:       ver,
			AllowFS:       p.AllowFS,
			AllowTerminal: p.AllowTerminal,
		}
	}
	return Agent{
		Command:  slices.Clone(p.Command),
		Sandbox:  p.EffectiveSandboxForOS(goos),
		Protocol: ProtocolACP,
		ACP:      acpCfg,
	}
}

// Installed reports whether the preset's binary is available on PATH.
func (p ACPPreset) Installed() bool {
	bin := strings.TrimSpace(p.Binary)
	if bin == "" && len(p.Command) > 0 {
		bin = p.Command[0]
	}
	return bin != "" && installed(expand(bin, os.Getenv))
}
