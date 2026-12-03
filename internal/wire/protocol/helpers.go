package protocol

import "slices"

// Helper subcommand arguments shared between makod (HookMain) and mako-gui
// (legacy helper forwarding without linking internal/daemon).
const (
	ArgAgentMCP           = "agent-mcp"
	ArgAgentMCPExec       = "agent-mcp-exec"
	ArgAgentMsg           = "agent-msg"
	ArgAgentSecret        = "agent-secret"
	ArgAgentSecretAskpass = "agent-secret-askpass"
	ArgAgentPlugin        = "agent-plugin"
	ArgAgentProject       = "agent-project"
	ArgAgySidecar         = "agy-sidecar"
	ArgHook               = "hook"
	ArgClip               = "clip"
	ArgStatusLine         = "statusline"
	ArgSSHBridge          = "ssh-bridge"
	ArgSSHBridgeCheck     = "--ssh-bridge-check"
)

var helperArgs = []string{
	ArgAgentMCP,
	ArgAgentMCPExec,
	ArgAgentMsg,
	ArgAgentSecret,
	ArgAgentSecretAskpass,
	ArgAgentPlugin,
	ArgAgentProject,
	ArgAgySidecar,
	ArgHook,
	ArgClip,
	ArgStatusLine,
	ArgSSHBridge,
	ArgSSHBridgeCheck,
}

// HelperArgs returns the first-argument subcommands that HookMain handles when
// an agent invokes a mako binary as a hook, status line, MCP shim, or CLI helper.
func HelperArgs() []string {
	return slices.Clone(helperArgs)
}
