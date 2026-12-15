package agentcli

// Helper subcommand arguments shared between cmd/mako-core, makod (HookMain),
// and mako-gui without requiring protobuf/wire/protocol in minimal helper builds.
const (
	ArgAgentMCP           = "agent-mcp"
	ArgAgentMCPExec       = "agent-mcp-exec"
	ArgAgentMsg           = "agent-msg"
	ArgAgentSecret        = "agent-secret"
	ArgAgentSecretAskpass = "agent-secret-askpass"
	ArgAgentPlugin        = "agent-plugin"
	ArgAgentProject       = "agent-project"
	ArgAgentOpen          = "agent-open"
	ArgAgySidecar         = "agy-sidecar"
	ArgHook               = "hook"
	ArgClip               = "clip"
	ArgStatusLine         = "statusline"
	ArgSSHBridge          = "ssh-bridge"
	ArgSSHBridgeCheck     = "--ssh-bridge-check"
)

// Decisions of an AnswerApproval.
const (
	DecisionAllow    = "allow"
	DecisionDeny     = "deny"
	DecisionTerminal = "terminal" // ask in the terminal, as without mako
)

// Plugin scope kinds declared in plugin.toml and reported on PluginBlock,
// PluginTool, and PluginSetting.
const (
	ScopeGlobal  = "global"
	ScopeSpace   = "space"
	ScopeProject = "project"
	ScopeSession = "session"
)
