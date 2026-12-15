package protocol

import (
	"slices"

	"github.com/ironpark/mako/internal/wire/agentcli"
)

// Helper subcommand arguments shared between makod (HookMain) and mako-gui
// (legacy helper forwarding without linking internal/daemon).
const (
	ArgAgentMCP           = agentcli.ArgAgentMCP
	ArgAgentMCPExec       = agentcli.ArgAgentMCPExec
	ArgAgentMsg           = agentcli.ArgAgentMsg
	ArgAgentSecret        = agentcli.ArgAgentSecret
	ArgAgentSecretAskpass = agentcli.ArgAgentSecretAskpass
	ArgAgentPlugin        = agentcli.ArgAgentPlugin
	ArgAgentProject       = agentcli.ArgAgentProject
	ArgAgentOpen          = agentcli.ArgAgentOpen
	ArgAgySidecar         = agentcli.ArgAgySidecar
	ArgHook               = agentcli.ArgHook
	ArgClip               = agentcli.ArgClip
	ArgStatusLine         = agentcli.ArgStatusLine
	ArgSSHBridge          = agentcli.ArgSSHBridge
	ArgSSHBridgeCheck     = agentcli.ArgSSHBridgeCheck
)

var helperArgs = []string{
	ArgAgentMCP,
	ArgAgentMCPExec,
	ArgAgentMsg,
	ArgAgentSecret,
	ArgAgentSecretAskpass,
	ArgAgentPlugin,
	ArgAgentProject,
	ArgAgentOpen,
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
