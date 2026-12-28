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
	ArgHook               = "hook"
	ArgClip               = "clip"
	ArgCloud              = "cloud"
	ArgStatusLine         = "statusline"
	ArgSSHBridge          = "ssh-bridge"
	ArgSSHBridgeCheck     = "--ssh-bridge-check"
)

// The program of Claude Code's cloud sessions (internal/agent/cloud), which
// ArgCloud runs, and its flags.
const (
	CloudAgent   = "claude-cloud" // the agent, as a launch target names it
	CloudProgram = "mako-cloud"
	// CloudPromptFlag gives it the session's first message.
	CloudPromptFlag = "--prompt"
	// CloudNoContextFlag has it leave out the user's own instructions and
	// memory, which the first message otherwise carries.
	CloudNoContextFlag = "--no-context"
	// CloudSessionFlag gives it the ID mako knows the conversation by, which
	// names its log in CloudLogs, a folder in the user's home.
	CloudSessionFlag = "--session-id"
	CloudLogs        = ".mako/cloud-logs"
	// CloudPermissionFlag gives it the permission mode, one of
	// CloudPermissionModes, that the cloud session is created in.
	CloudPermissionFlag = "--permission-mode"
)

// CloudPermissionModes are the permission modes a cloud session can start in,
// as Claude Code names them. None of them bypasses permissions.
var CloudPermissionModes = []string{"auto", "acceptEdits", "plan"}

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
