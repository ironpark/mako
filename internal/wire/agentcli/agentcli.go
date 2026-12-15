// Package agentcli defines pure JSON wire DTOs and token-file helpers shared
// between the daemon's agent-facing Unix sockets (agents.sock, agent-cli.sock,
// hooks.sock) and the lightweight internal/agent/helper clients.
//
// It intentionally depends only on stdlib so helper binaries and the session
// core maintain a minimal TCB without protobuf or daemon dependencies.
package agentcli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// AgentCLISock is the Unix socket filename for agent CLI and sidecar ops.
	AgentCLISock = "agent-cli.sock"
	// AgentsSock is the Unix socket filename for the stdio MCP bridge.
	AgentsSock = "agents.sock"
	// HooksSock is the Unix socket filename for agent hooks, statusline, and clip.
	HooksSock = "hooks.sock"

	// HookTokenDir is the folder beside hooks.sock holding per-session hook tokens.
	HookTokenDir = "hook-tokens"
	// AgentTokenDir is the folder beside agents.sock and agent-cli.sock holding
	// per-session bearer tokens.
	AgentTokenDir = "agent-tokens"
	// SidecarTokenFile is the filename beside agent-cli.sock holding the
	// shared secret for sidecar_subscribe.
	SidecarTokenFile = "sidecar.token"

	// AgentMCPTokenEnv overrides the per-session agent token file when set.
	AgentMCPTokenEnv = "MAKO_AGENT_MCP_TOKEN"
)

// TokenFileKey returns the stable filename key for a session ID's token file.
func TokenFileKey(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return hex.EncodeToString(sum[:16])
}

// HookTokenFile returns the hook token file path for session under runDir.
func HookTokenFile(runDir, session string) string {
	return filepath.Join(runDir, HookTokenDir, TokenFileKey(session))
}

// AgentTokenFile returns the agent-MCP / CLI token file path for session under runDir.
func AgentTokenFile(runDir, session string) string {
	return filepath.Join(runDir, AgentTokenDir, TokenFileKey(session))
}

// ReadTokenFile reads and trims up to 256 bytes from path, returning "" if unreadable.
func ReadTokenFile(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, 256))
	return strings.TrimSpace(string(b))
}

// ReadHookToken reads session's hook token from the token file beside socket.
func ReadHookToken(socket, session string) string {
	if socket == "" || session == "" {
		return ""
	}
	return ReadTokenFile(HookTokenFile(filepath.Dir(socket), session))
}

// ReadAgentToken reads session's agent-MCP / CLI token from the token file beside socket.
func ReadAgentToken(socket, session string) string {
	if socket == "" || session == "" {
		return ""
	}
	return ReadTokenFile(AgentTokenFile(filepath.Dir(socket), session))
}

// AgentMCPHello is the initial authentication frame sent on agents.sock.
type AgentMCPHello struct {
	Session string `json:"session"`
	Token   string `json:"token"`
}

// HookMessage is sent by hook, statusline, and clip helpers on hooks.sock.
type HookMessage struct {
	Session  string          `json:"session"`
	Token    string          `json:"token,omitempty"`
	Agent    string          `json:"agent,omitempty"`
	External bool            `json:"external,omitempty"`
	Seq      int64           `json:"seq"`
	Kind     string          `json:"kind,omitempty"`
	Input    json.RawMessage `json:"input"`
}

// HookReply answers a hook request.
type HookReply struct {
	Decision string          `json:"decision,omitempty"`
	Message  string          `json:"message,omitempty"`
	Output   json.RawMessage `json:"output,omitempty"`
	Retry    bool            `json:"retry,omitempty"`
}

// AgentOpenInput is the JSON payload sent on hooks.sock with Kind == ArgAgentOpen
// by the single-word `mako-open` session $BROWSER shim.
type AgentOpenInput struct {
	Kind     string `json:"kind"` // "url" or "file"
	Target   string `json:"target"`
	NoTunnel bool   `json:"no_tunnel,omitempty"`
}

// Request is the JSON request envelope on agent-cli.sock.
type Request struct {
	Session string `json:"session"`
	Token   string `json:"token"`
	Op      string `json:"op"` // wait, read, send, list, profiles, inspect, plugin_list, plugin_call, sidecar_subscribe, mcp_exec, secret_request, secret_get, secret_drop, project_list, project_dirs, project_add

	// wait / read options:
	AfterID        uint64   `json:"after_id,omitempty"`
	AckThrough     uint64   `json:"ack_through,omitempty"`
	From           string   `json:"from,omitempty"`
	WatchID        string   `json:"watch_session_id,omitempty"`
	WatchIDs       []string `json:"watch_session_ids,omitempty"`
	WatchChildren  bool     `json:"watch_children,omitempty"`
	Limit          int      `json:"limit,omitempty"`
	TimeoutSec     int      `json:"timeout_seconds,omitempty"`
	NoTimeout      bool     `json:"no_timeout,omitempty"`
	Ack            bool     `json:"ack,omitempty"`
	IncludeHistory bool     `json:"include_history,omitempty"`
	State          string   `json:"state,omitempty"`
	IncludeSent    bool     `json:"include_sent,omitempty"`

	// sidecar_subscribe options:
	SidecarHome       string `json:"sidecar_home,omitempty"`
	SidecarAppDataDir string `json:"sidecar_app_data_dir,omitempty"`

	// send options:
	To   string `json:"to,omitempty"`
	Text string `json:"text,omitempty"`

	// profiles options:
	Node string `json:"node,omitempty"`

	// plugin_list / plugin_call options:
	PluginID string          `json:"plugin_id,omitempty"`
	ToolID   string          `json:"tool_id,omitempty"`
	Args     json.RawMessage `json:"args,omitempty"`

	// inspect options:
	Inspect string `json:"inspect_session_id,omitempty"`
	Turns   *int   `json:"turns,omitempty"`

	// project_add options:
	Target  string `json:"target,omitempty"`
	Name    string `json:"name,omitempty"`
	BaseDir string `json:"base_dir,omitempty"`
	Folder  string `json:"folder,omitempty"`
	Space   string `json:"space,omitempty"`

	// mcp_exec options:
	Server string `json:"server,omitempty"`

	// secret_request / secret_get / secret_drop options:
	SecretRequest *RequestSecretArgs `json:"secret_request,omitempty"`
	SecretID      string             `json:"secret_id,omitempty"`
}

// Response is the JSON response envelope on agent-cli.sock.
type Response struct {
	OK          bool                     `json:"ok"`
	Error       string                   `json:"error,omitempty"`
	Reason      string                   `json:"reason,omitempty"` // message, turn_ended, idle, waiting, exited, gone, timeout
	SessionID   string                   `json:"session_id,omitempty"`
	Messages    []Message                `json:"messages,omitempty"`
	NextAfterID uint64                   `json:"next_after_id,omitempty"`
	HasMore     bool                     `json:"has_more,omitempty"`
	Sent        *Message                 `json:"sent,omitempty"`
	Agents      *ListAgentsResult        `json:"agents,omitempty"`
	Profiles    *ListAgentProfilesResult `json:"profiles,omitempty"`
	Tools       []ContributedTool        `json:"tools,omitempty"`
	Output      json.RawMessage          `json:"output,omitempty"`
	Projects    []AgentProjectSummary    `json:"projects,omitempty"`
	ProjectDirs []string                 `json:"project_dirs,omitempty"`
	Added       *AgentProjectAddResult   `json:"added,omitempty"`
	Inspected   *ReadAgentResult         `json:"inspected,omitempty"`
	Status      string                   `json:"status,omitempty"`
	State       string                   `json:"state,omitempty"`
	Exec        *MCPExecSpec             `json:"exec,omitempty"`
	Secret      *RequestSecretResult     `json:"secret,omitempty"`
	SecretValue []byte                   `json:"secret_value,omitempty"`
}

// Message is an agent-to-agent message or system note/event.
type Message struct {
	ID      uint64    `json:"id"`
	From    string    `json:"from"`
	To      string    `json:"to"`
	Text    string    `json:"text"`
	Created time.Time `json:"created_at"`
	Note    bool      `json:"note,omitempty"`
	Event   bool      `json:"event,omitempty"`
	State   string    `json:"state,omitempty"`
}

// AgentSummary summarizes a session in ListAgentsResult.
type AgentSummary struct {
	ID        string `json:"id"`
	Agent     string `json:"agent"`
	Profile   string `json:"profile,omitempty"`
	Name      string `json:"name,omitempty"`
	ParentID  string `json:"parent_session_id,omitempty"`
	State     string `json:"state"`
	Status    string `json:"status,omitempty"`
	Messaging bool   `json:"messaging"`
	Folder    string `json:"folder,omitempty"`
	Worktree  string `json:"worktree,omitempty"`
	Branch    string `json:"branch,omitempty"`
	Node      string `json:"node,omitempty"`
	NodeID    string `json:"node_id,omitempty"`
	Hint      string `json:"hint,omitempty"`
}

// ProjectNode summarizes a node in ListAgentsResult.
type ProjectNode struct {
	ID        string           `json:"id"`
	Name      string           `json:"name"`
	Local     bool             `json:"local,omitempty"`
	OS        string           `json:"os,omitempty"`
	Arch      string           `json:"arch,omitempty"`
	Reachable bool             `json:"reachable"`
	Spawnable bool             `json:"spawnable"`
	Folders   []string         `json:"folders,omitempty"`
	Available []AvailableAgent `json:"available,omitempty"`
}

// RemoteNodeInfo summarizes a remote project node in ListAgentProfilesResult.
type RemoteNodeInfo struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	OS        string            `json:"os,omitempty"`
	Arch      string            `json:"arch,omitempty"`
	Reachable bool              `json:"reachable"`
	Spawnable bool              `json:"spawnable"`
	Folders   []string          `json:"folders,omitempty"`
	Presets   []SpawnablePreset `json:"presets,omitempty"`
}

// AvailableAgent describes an agent and its spawnable profiles.
type AvailableAgent struct {
	Name      string             `json:"name"`
	Spawnable bool               `json:"spawnable"`
	Profiles  []AvailableProfile `json:"profiles"`
}

// AvailableProfile describes a spawnable agent profile.
type AvailableProfile struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Spawnable   bool   `json:"spawnable"`
}

// SpawnablePreset describes a target agent/profile configuration.
type SpawnablePreset struct {
	Agent       string `json:"agent"`
	Profile     string `json:"profile,omitempty"`
	Target      string `json:"target"`
	Description string `json:"description,omitempty"`
	Model       string `json:"model,omitempty"`
	Effort      string `json:"effort,omitempty"`
	Yolo        bool   `json:"yolo,omitempty"`
}

// ListAgentProfilesResult is the response payload for list_agent_profiles / profiles.
type ListAgentProfilesResult struct {
	Node    string            `json:"node,omitempty"`
	NodeID  string            `json:"node_id,omitempty"`
	Folders []string          `json:"folders,omitempty"`
	Presets []SpawnablePreset `json:"presets"`
	Agents  []AvailableAgent  `json:"agents"`
	Nodes   []RemoteNodeInfo  `json:"nodes,omitempty"`
}

// ListAgentsResult is the response payload for list_agents / list.
type ListAgentsResult struct {
	SelfID      string           `json:"self_id"`
	SelfNode    string           `json:"self_node,omitempty"`
	Project     string           `json:"project"`
	ProjectName string           `json:"project_name,omitempty"`
	Agents      []AgentSummary   `json:"agents"`
	Nodes       []ProjectNode    `json:"nodes,omitempty"`
	Available   []AvailableAgent `json:"available"`
}

// AgentProjectSummary describes a workspace project returned by mako-project list.
type AgentProjectSummary struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Paths  []string `json:"paths"`
	Remote string   `json:"remote,omitempty"`
	Owner  string   `json:"owner,omitempty"`
	Spaces []string `json:"spaces,omitempty"`
}

// AgentProjectAddResult describes the result of mako-project add.
type AgentProjectAddResult struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Path           string `json:"path"`
	Remote         string `json:"remote,omitempty"`
	Owner          string `json:"owner,omitempty"`
	SpaceID        string `json:"space_id,omitempty"`
	Cloned         bool   `json:"cloned,omitempty"`
	AlreadyExisted bool   `json:"already_existed,omitempty"`
}

// HandoffRecord summarizes one prior agent segment before a mid-session switch.
type HandoffRecord struct {
	Agent         string `json:"agent"`
	Profile       string `json:"profile,omitempty"`
	Model         string `json:"model,omitempty"`
	SwitchedAt    string `json:"switched_at,omitempty"`
	TurnCount     int    `json:"turn_count,omitempty"`
	HandoffTokens int    `json:"handoff_tokens,omitempty"`
}

// ReadAgentResult is the response payload for read_agent / inspect.
type ReadAgentResult struct {
	Session         AgentSessionView `json:"session"`
	Turns           []AgentTurn      `json:"turns"`
	TotalTurns      int              `json:"total_turns,omitempty"`
	EarlierTurns    int              `json:"earlier_turns,omitempty"`
	Truncated       bool             `json:"truncated,omitempty"`
	ChatUnavailable string           `json:"chat_unavailable,omitempty"`
	HandoffHistory  []HandoffRecord  `json:"handoff_history,omitempty"`
}

// AgentSessionView describes a session in ReadAgentResult.
type AgentSessionView struct {
	ID          string          `json:"id"`
	Agent       string          `json:"agent"`
	Profile     string          `json:"profile,omitempty"`
	Name        string          `json:"name,omitempty"`
	Title       string          `json:"title,omitempty"`
	ParentID    string          `json:"parent_session_id,omitempty"`
	Node        string          `json:"node,omitempty"`
	NodeID      string          `json:"node_id,omitempty"`
	Folder      string          `json:"folder,omitempty"`
	Branch      string          `json:"branch,omitempty"`
	Worktree    string          `json:"worktree,omitempty"`
	State       string          `json:"state"`
	Status      string          `json:"status,omitempty"`
	StatusAt    string          `json:"status_at,omitempty"`
	Messaging   bool            `json:"messaging"`
	TurnsEnded  uint64          `json:"turns_ended,omitempty"`
	StartedAt   string          `json:"started_at,omitempty"`
	LastMessage string          `json:"last_message,omitempty"`
	WaitingOn   *AgentWaiting   `json:"waiting_on,omitempty"`
	AuthError   string          `json:"auth_error,omitempty"`
	Goal        *AgentGoal      `json:"goal,omitempty"`
	Tasks       []AgentTask     `json:"tasks,omitempty"`
	Subagents   []AgentSubagent `json:"subagents,omitempty"`
	Usage       *AgentUsage     `json:"usage,omitempty"`
}

// AgentWaiting describes what an agent is waiting on the user for.
type AgentWaiting struct {
	Kind      string   `json:"kind"`
	Tool      string   `json:"tool,omitempty"`
	Detail    string   `json:"detail,omitempty"`
	Questions []string `json:"questions,omitempty"`
	Options   []string `json:"options,omitempty"`
}

// AgentGoal summarizes a session's active goal.
type AgentGoal struct {
	Text   string `json:"text,omitempty"`
	Status string `json:"status,omitempty"`
}

// AgentTask summarizes a background task inside a session.
type AgentTask struct {
	Command     string `json:"command"`
	Description string `json:"description,omitempty"`
	Running     bool   `json:"running"`
	Status      string `json:"status,omitempty"`
}

// AgentSubagent summarizes an active or recent subagent.
type AgentSubagent struct {
	ID          string `json:"id"`
	Kind        string `json:"kind,omitempty"`
	Description string `json:"description,omitempty"`
	Running     bool   `json:"running"`
	Tool        string `json:"tool,omitempty"`
	Detail      string `json:"detail,omitempty"`
}

// AgentUsage summarizes model, effort, permission mode, and context usage.
type AgentUsage struct {
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	Mode    string `json:"permission_mode,omitempty"`
	Context int64  `json:"context,omitempty"`
	Window  int64  `json:"window,omitempty"`
}

// AgentTurn is one turn of conversation in ReadAgentResult.
type AgentTurn struct {
	Turn         int         `json:"turn,omitempty"`
	Agent        string      `json:"agent,omitempty"`
	Message      string      `json:"message,omitempty"`
	Parts        []AgentPart `json:"parts"`
	State        string      `json:"state"`
	OmittedParts int         `json:"omitted_parts,omitempty"`
}

// AgentPart is a text block or tool call within an AgentTurn.
type AgentPart struct {
	Kind    string `json:"kind"`
	Text    string `json:"text,omitempty"`
	Tool    string `json:"tool,omitempty"`
	Call    string `json:"call_kind,omitempty"`
	Detail  string `json:"detail,omitempty"`
	Result  string `json:"result,omitempty"`
	Error   bool   `json:"error,omitempty"`
	Pending bool   `json:"pending,omitempty"`
}

// MCPExecSpec describes the command and resolved env an agent-mcp-exec launcher executes.
type MCPExecSpec struct {
	Path string            `json:"path"`
	Args []string          `json:"args,omitempty"`
	Env  map[string]string `json:"env,omitempty"`
}

// RequestSecretArgs are the arguments for secret_request / mako-secret request.
type RequestSecretArgs struct {
	Name       string `json:"name"`
	Prompt     string `json:"prompt,omitempty"`
	Env        string `json:"env,omitempty"`
	TTLSeconds int    `json:"ttl_seconds,omitempty"`
	SingleUse  bool   `json:"single_use,omitempty"`
}

// RequestSecretResult is returned by secret_request (never containing the secret itself).
type RequestSecretResult struct {
	ID        string `json:"id"`
	Env       string `json:"env,omitempty"`
	ExpiresAt string `json:"expires_at"`
	SingleUse bool   `json:"single_use"`
	Usage     string `json:"usage"`
}

// ContributedTool is the JSON wire representation of plugin.ContributedTool.
// Field names match plugin.ContributedTool without JSON tags for wire compatibility.
type ContributedTool struct {
	PluginID    string
	ID          string
	MCPName     string
	Description string
	Scope       string
	Schema      map[string]any
}

// ToolParam describes one parameter of a contributed tool.
type ToolParam struct {
	Name        string
	Type        string
	Description string
	Required    bool
}

// ScopeContext is the lightweight scope metadata used to check tool visibility
// without pulling in the plugin runtime.
type ScopeContext struct {
	Scope       string   `json:"scope"`
	ScopeKey    string   `json:"scopeKey"`
	SpaceID     string   `json:"spaceId"`
	SpaceName   string   `json:"spaceName"`
	ProjectID   string   `json:"projectId"`
	ProjectName string   `json:"projectName"`
	SessionID   string   `json:"sessionId"`
	Node        string   `json:"node"`
	Folder      string   `json:"folder"`
	Roots       []string `json:"roots"`
	Folders     []string `json:"folders,omitempty"`
	Locale      string   `json:"locale"`
	Embedded    bool     `json:"embedded,omitempty"`
}

// ToolUsableInScope reports whether a contributed tool declaring scope can be
// invoked by a session whose resolved ScopeContext is sc.
func ToolUsableInScope(scope string, sc ScopeContext) bool {
	switch scope {
	case "", ScopeGlobal:
		return true
	case ScopeSession:
		return sc.SessionID != ""
	case ScopeProject:
		return sc.ProjectID != ""
	case ScopeSpace:
		return sc.SpaceID != ""
	default:
		return false
	}
}

// SidecarPush is a message delivered from the daemon to agy-sidecar.
type SidecarPush struct {
	ID             uint64 `json:"id"`
	SessionID      string `json:"session_id"`
	ConversationID string `json:"conversation_id"`
	Title          string `json:"title"`
	Text           string `json:"text"`
	Home           string `json:"home,omitempty"`
	AppDataDir     string `json:"app_data_dir,omitempty"`
}

// SidecarAck acknowledges delivery of a SidecarPush from agy-sidecar to the daemon.
type SidecarAck struct {
	ID          uint64 `json:"id"`
	OK          bool   `json:"ok"`
	Uncertain   bool   `json:"uncertain,omitempty"`
	Unsupported bool   `json:"unsupported,omitempty"`
	Error       string `json:"error,omitempty"`
}

// SidecarFrame is a single newline-delimited JSON frame sent to agy-sidecar.
type SidecarFrame struct {
	SidecarPush
	Error string `json:"error,omitempty"`
}
