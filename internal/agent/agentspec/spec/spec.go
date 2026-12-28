// Package spec defines the pure Go-stdlib configuration schema, built-in
// command table, target helpers, and argument/command-line utilities for mako
// agents without pulling in runtime agent drivers.
package spec

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// Canonical permission values shared by Agent and Profile configuration.
const (
	// PermissionDefault explicitly selects the agent's built-in normal mode
	// without YOLO (used on profiles to override an agent-level permission/YOLO).
	PermissionDefault = "default"
	// PermissionYOLO bypasses permission prompts and sandboxing via agent.YoloFlag.
	PermissionYOLO = "yolo"
)

// Protocol modes select how Mako drives an agent process.
const (
	// ProtocolPTY drives the agent interactively over a PTY (default).
	ProtocolPTY = ""
	// ProtocolACP drives the agent over the Agent Client Protocol (ACP)
	// via stdio JSON-RPC (v2 with automatic fallback to v1).
	ProtocolACP = "acp"
	// ProtocolOMPRPC drives OMP over its native stdio RPC protocol.
	ProtocolOMPRPC = "omp-rpc"
)

// ACP protocol version preferences for ACPSettings.Version.
const (
	ACPVersionAuto = "auto"
	ACPVersion1    = "v1"
	ACPVersion2    = "v2"
)

// ACP transport modes for ACPSettings.Transport.
const (
	ACPTransportStdio    = "stdio"
	ACPTransportHTTP     = "http"
	ACPTransportWS       = "ws"
	ACPTransportUnix     = "unix"
	ACPTransportUnixHTTP = "unix-http"
)

// ACPSettings configures Agent Client Protocol behavior for an agent whose
// Protocol is ProtocolACP.
type ACPSettings struct {
	// Version selects protocol negotiation: "" or "auto" tries v2 then falls
	// back to v1 (cached per binary mtime); "v1" or "v2" pins a single version.
	Version string `json:"version,omitempty"`
	// Transport selects how Mako connects to the ACP agent: "" or "stdio" (local
	// NDJSON subprocess inside --mode stdio core), "http" / "ws" (Streamable HTTP
	// or WebSocket acphttp), "unix" (raw NDJSON over Unix socket), or "unix-http"
	// (HTTP over Unix socket).
	Transport string `json:"transport,omitempty"`
	// Endpoint specifies the target URL or Unix socket path when Transport is not
	// "stdio".
	Endpoint string `json:"endpoint,omitempty"`
	// AllowFS opts in to ACP v1 client fs/read_text_file and fs/write_text_file
	// callbacks (strictly confined to workspace roots and gated by policies).
	// Off by default.
	AllowFS bool `json:"allow_fs,omitempty"`
	// AllowTerminal opts in to ACP v1 client terminal/* callbacks (wrapped in
	// the session's workspace sandbox and gated by policies). Off by default.
	AllowTerminal bool `json:"allow_terminal,omitempty"`
	// AuthMethod names an optional preferred ACP auth method ID when an agent
	// advertises authentication methods during initialize.
	AuthMethod string `json:"auth_method,omitempty"`
}

// EffectiveTransport returns the normalized ACP transport mode ("stdio", "http",
// "ws", "unix", or "unix-http"), or an error for an unrecognized value.
func (s *ACPSettings) EffectiveTransport() (string, error) {
	if s == nil {
		return ACPTransportStdio, nil
	}
	switch strings.ToLower(strings.TrimSpace(s.Transport)) {
	case "", ACPTransportStdio:
		return ACPTransportStdio, nil
	case ACPTransportHTTP:
		return ACPTransportHTTP, nil
	case ACPTransportWS, "websocket":
		return ACPTransportWS, nil
	case ACPTransportUnix:
		return ACPTransportUnix, nil
	case ACPTransportUnixHTTP:
		return ACPTransportUnixHTTP, nil
	default:
		return "", fmt.Errorf("unknown acp.transport %q (want %q, %q, %q, %q, or %q)", s.Transport, ACPTransportStdio, ACPTransportHTTP, ACPTransportWS, ACPTransportUnix, ACPTransportUnixHTTP)
	}
}

// EffectiveVersion returns the normalized ACP version preference
// ("auto", "v1", or "v2"), or an error for an unrecognized value.
func (s *ACPSettings) EffectiveVersion() (string, error) {
	if s == nil {
		return ACPVersionAuto, nil
	}
	switch strings.ToLower(strings.TrimSpace(s.Version)) {
	case "", ACPVersionAuto:
		return ACPVersionAuto, nil
	case ACPVersion1, "1":
		return ACPVersion1, nil
	case ACPVersion2, "2":
		return ACPVersion2, nil
	default:
		return "", fmt.Errorf("unknown acp.version %q (want %q, %q or %q)", s.Version, ACPVersionAuto, ACPVersion1, ACPVersion2)
	}
}

// UnixEndpointPath validates and extracts the filesystem path of a unix or
// unix-http ACP endpoint, failing closed on empty or relative paths.
func UnixEndpointPath(endpoint string) (string, error) {
	raw := strings.TrimSpace(endpoint)
	if raw == "" {
		return "", errors.New("acp.endpoint is empty")
	}
	path := strings.TrimPrefix(raw, "unix://")
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("acp.endpoint %q must be an absolute path", endpoint)
	}
	return path, nil
}

// LocalEndpoint reports whether the agent behind s's endpoint runs on this
// machine and so sees its filesystem: an absolute Unix socket, or HTTP or
// WebSocket to a literal loopback address (LoopbackURL). It is false for
// stdio, which has no endpoint.
func (s *ACPSettings) LocalEndpoint() bool {
	t, err := s.EffectiveTransport()
	if err != nil {
		return false
	}
	switch t {
	case ACPTransportUnix, ACPTransportUnixHTTP:
		_, err := UnixEndpointPath(s.Endpoint)
		return err == nil
	case ACPTransportHTTP, ACPTransportWS:
		return LoopbackURL(s.Endpoint)
	}
	return false
}

// LoopbackURL reports whether endpoint is a URL whose host is a literal
// loopback IP address, such as 127.0.0.1 or [::1]. A name, localhost among
// them, is not: what it resolves to, or which proxy it goes through, is not
// this machine's to promise. A client dialing such an endpoint must use no
// proxy and follow no redirect, so that it reaches only that address.
func LoopbackURL(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	return err == nil && ip.Unmap().IsLoopback()
}

// Clone returns a shallow copy of s, or nil when s is nil.
func (s *ACPSettings) Clone() *ACPSettings {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}

// Sandbox modes shared by Agent and Profile configuration.
const (
	// SandboxOff runs sessions without the OS sandbox; on a profile it
	// turns off one its agent has.
	SandboxOff = "off"
	// SandboxWorkspace runs sessions in the workspace sandbox, which lets
	// them write to their project but not to the files that would make
	// code run outside it. See internal/sandbox.
	SandboxWorkspace = "workspace"
	// SandboxWorkspaceSSH is SandboxWorkspace with the user's SSH agent,
	// which lets sessions sign in to SSH hosts and git remotes: what they
	// run there runs outside the sandbox.
	SandboxWorkspaceSSH = "workspace-ssh"
)

// MCPMode values control how Mako exposes its built-in agent MCP tools.
const (
	// MCPModeTools exposes Mako's discrete MCP tools (default).
	MCPModeTools = "tools"
	// MCPModeHybrid exposes both discrete MCP tools and Code Mode tools
	// (search_mako_api, run_mako_script).
	MCPModeHybrid = "hybrid"
	// MCPModeCode exposes only the two Code Mode tools (search_mako_api,
	// run_mako_script) backed by the QuickJS mako.* host API.
	MCPModeCode = "code"
)

// NormalizeMCPMode normalizes a raw MCP mode string. Empty string returns ""
// (inherit from parent / default). Valid non-empty values return "tools",
// "hybrid", or "code".
func NormalizeMCPMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", nil
	case MCPModeTools:
		return MCPModeTools, nil
	case MCPModeHybrid:
		return MCPModeHybrid, nil
	case MCPModeCode:
		return MCPModeCode, nil
	default:
		return "", fmt.Errorf("unknown mcp_mode %q (want %q, %q, or %q)", raw, MCPModeTools, MCPModeHybrid, MCPModeCode)
	}
}

// EffectiveMCPMode resolves the active MCP exposure mode across profile ->
// agent -> global config, falling back to MCPModeTools ("tools").
func EffectiveMCPMode(globalMode, agentMode, profileMode string) string {
	for _, raw := range []string{profileMode, agentMode, globalMode} {
		if norm, err := NormalizeMCPMode(raw); err == nil && norm != "" {
			return norm
		}
	}
	return MCPModeTools
}

// InheritedSandbox is the sandbox a session runs in that a session in the
// sandbox parent starts, or that is the rewind of one, when its own agent
// would run it in own: always a sandbox, and the SSH agent only when both
// give it.
func InheritedSandbox(parent, own string) string {
	switch {
	case parent == "":
		return own
	case parent == SandboxWorkspaceSSH && own == SandboxWorkspaceSSH:
		return SandboxWorkspaceSSH
	default:
		return SandboxWorkspace
	}
}

// ClaudeSettings holds Claude Code-specific settings for an agent or profile.
// A nil field is the built-in default on an agent, and the agent's own setting
// on a profile.
type ClaudeSettings struct {
	// CommitSignature allows Claude Code to append its commit and PR
	// attribution signatures (e.g. Co-Authored-By and Generated with Claude
	// Code). False (the default when nil) disables both via Claude Code's
	// --settings flag.
	CommitSignature *bool `json:"commit_signature,omitempty"`
	// AgentsMDFallback enables Claude Code's AGENTS.md project-instruction
	// fallback when no CLAUDE.md is present (default true when nil).
	AgentsMDFallback *bool `json:"agents_md_fallback,omitempty"`
	// AutoMemory enables Claude Code's automatic memory feature (default true
	// when nil). False disables it via autoMemoryEnabled=false in --settings.
	AutoMemory *bool `json:"auto_memory,omitempty"`
}

// CommitSignatureEnabled reports whether Claude Code signs its commits and PRs
// (default false).
func (c ClaudeSettings) CommitSignatureEnabled() bool {
	return c.CommitSignature != nil && *c.CommitSignature
}

// AgentsMDFallbackEnabled reports whether Claude Code's AGENTS.md fallback is
// enabled (default true).
func (c ClaudeSettings) AgentsMDFallbackEnabled() bool {
	return c.AgentsMDFallback == nil || *c.AgentsMDFallback
}

// AutoMemoryEnabled reports whether Claude Code's automatic memory is enabled
// (default true).
func (c ClaudeSettings) AutoMemoryEnabled() bool {
	return c.AutoMemory == nil || *c.AutoMemory
}

// IsZero reports whether c has no explicit fields set. This is used by
// encoding/json omitzero so an explicit override on a profile is not
// dropped when marshaling.
func (c ClaudeSettings) IsZero() bool {
	return c.CommitSignature == nil && c.AgentsMDFallback == nil && c.AutoMemory == nil
}

// IsDefault reports whether c matches an agent's built-in defaults
// (CommitSignature off, AgentsMDFallback on, AutoMemory on).
func (c ClaudeSettings) IsDefault() bool {
	return !c.CommitSignatureEnabled() && c.AgentsMDFallbackEnabled() && c.AutoMemoryEnabled()
}

// Clone returns a copy of c with independent pointer fields.
func (c ClaudeSettings) Clone() ClaudeSettings {
	if c.CommitSignature != nil {
		v := *c.CommitSignature
		c.CommitSignature = &v
	}
	if c.AgentsMDFallback != nil {
		v := *c.AgentsMDFallback
		c.AgentsMDFallback = &v
	}
	if c.AutoMemory != nil {
		v := *c.AutoMemory
		c.AutoMemory = &v
	}
	return c
}

// AgySettings holds Antigravity CLI (agy)-specific settings for an agent or profile.
type AgySettings struct {
	// OrchestratorPlanner overrides agy's Orchestrator planner model and effort
	// (e.g. "gemini-4-carbon-medium") via `--settings {"orchestrator":{"planner":...}}`.
	OrchestratorPlanner string `json:"orchestrator_planner,omitempty"`
	// OrchestratorExecutor overrides agy's Orchestrator executor model and effort
	// (e.g. "gemini-4-neon-high") via `--settings {"orchestrator":{"executor":...}}`.
	OrchestratorExecutor string `json:"orchestrator_executor,omitempty"`
}

// IsZero reports whether a has no explicit agy overrides set.
func (a AgySettings) IsZero() bool {
	return strings.TrimSpace(a.OrchestratorPlanner) == "" && strings.TrimSpace(a.OrchestratorExecutor) == ""
}

// Clone returns a copy of a with trimmed values.
func (a AgySettings) Clone() AgySettings {
	return AgySettings{
		OrchestratorPlanner:  strings.TrimSpace(a.OrchestratorPlanner),
		OrchestratorExecutor: strings.TrimSpace(a.OrchestratorExecutor),
	}
}

// Agent is how a node launches one agent: its command, the flags and
// environment every session of it gets, and named profiles that add their
// own on top.
type Agent struct {
	Command  []string          `json:"command"`
	Args     []string          `json:"args,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Profiles []Profile         `json:"profiles,omitempty"`
	// Model is the default model its sessions start on; "" leaves the agent's own default.
	Model string `json:"model,omitempty"`
	// Effort is the default reasoning effort its sessions start with; "" leaves the agent's own default.
	Effort string `json:"effort,omitempty"`
	// Fast sets the default startup fast mode when non-nil (true turns fast
	// mode on, false explicitly turns it off; nil leaves the agent's own default).
	Fast *bool `json:"fast,omitempty"`
	// Permission is the startup permission mode ("", "manual", "acceptEdits",
	// "auto", "plan", "dontAsk", "readOnly", or "yolo").
	Permission string `json:"permission,omitempty"`
	// Yolo skips permission prompts and sandboxing when the agent's driver
	// supports it. Synchronized with Permission == "yolo" for backward compatibility.
	Yolo bool `json:"yolo,omitempty"`
	// Sandbox runs its sessions in an OS sandbox: "workspace", or
	// "workspace-ssh" with the user's SSH agent, or "" or "off" for none.
	Sandbox string `json:"sandbox,omitempty"`
	// MCPMode overrides the global agent_mcp_mode ("tools", "hybrid", or "code")
	// for sessions of this agent. Empty inherits from global config.
	MCPMode string `json:"mcp_mode,omitempty"`
	// Enabled offers the agent to start sessions with, or not; unset, it
	// is offered while its program is installed.
	Enabled *bool `json:"enabled,omitempty"`
	// AllowAgent controls whether AI models/agents may delegate to the default
	// (no-profile) agent configuration via MCP. Nil defaults to true.
	AllowAgent *bool `json:"allow_agent,omitempty"`
	// AllowMetaPrompt controls whether meta prompts may run the default
	// (no-profile) agent configuration via mako.ask / mako.spawn. Nil defaults to true.
	AllowMetaPrompt *bool `json:"allow_meta_prompt,omitempty"`
	// Claude holds Claude Code-specific settings.
	Claude ClaudeSettings `json:"claude,omitzero"`
	// Agy holds Antigravity CLI (agy)-specific settings.
	Agy AgySettings `json:"agy,omitzero"`
	// Avatar is what its sessions are shown with; unset, the front-end's pick.
	Avatar Avatar `json:"avatar,omitzero"`
	// Protocol selects PTY (default), "acp", or OMP's native "omp-rpc".
	Protocol string `json:"protocol,omitempty"`
	// ACP holds Agent Client Protocol settings when Protocol is "acp".
	ACP *ACPSettings `json:"acp,omitempty"`
}

// IsACP reports whether this agent uses the Agent Client Protocol.
func (a Agent) IsACP() bool {
	return strings.EqualFold(strings.TrimSpace(a.Protocol), ProtocolACP)
}

// IsRemoteACP reports whether a is a remote (endpoint-only) non-stdio ACP agent
// configured with no local command.
func (a Agent) IsRemoteACP() bool {
	if !a.IsACP() || len(a.Command) != 0 || a.ACP == nil || strings.TrimSpace(a.ACP.Endpoint) == "" {
		return false
	}
	t, err := a.ACP.EffectiveTransport()
	return err == nil && t != ACPTransportStdio
}

// Launchable reports whether mako can start or reach a: it has a command to
// run, or it is an ACP agent reached at its endpoint (IsRemoteACP). Every
// path that starts, spawns, asks or probes an agent asks this rather than
// whether it has a command.
func (a Agent) Launchable() bool {
	return len(a.Command) > 0 || a.IsRemoteACP()
}

// Confinable reports whether the sandbox a's profile ("" for none, else one
// of a's) runs its sessions in can be applied. Only an endpoint-only ACP
// agent's cannot, as there is no process of it to confine: one of those is
// confinable only while it, or the profile, sets no sandbox.
func (a Agent) Confinable(profile string) bool {
	if !a.IsRemoteACP() {
		return true
	}
	sandbox, err := a.EffectiveSandbox()
	if p, ok := a.Profile(profile); ok && profile != "" {
		sandbox, err = p.EffectiveSandbox(a)
	}
	return err == nil && sandbox == ""
}

// ErrSandboxEndpoint is why an agent mako only reaches at its ACP endpoint
// cannot run in a sandbox: mako starts no process of it to confine.
var ErrSandboxEndpoint = errors.New("a sandbox can't confine an ACP agent mako doesn't start (one configured with only acp.endpoint); remove sandbox or give it a command")

// ValidateProtocol checks that Protocol and ACP settings are valid.
func (a Agent) ValidateProtocol() error {
	switch strings.ToLower(strings.TrimSpace(a.Protocol)) {
	case ProtocolPTY, ProtocolOMPRPC:
		return nil
	case ProtocolACP:
		if _, err := a.ACP.EffectiveVersion(); err != nil {
			return err
		}
		t, err := a.ACP.EffectiveTransport()
		if err != nil {
			return err
		}
		if t == ACPTransportUnix || t == ACPTransportUnixHTTP {
			var ep string
			if a.ACP != nil {
				ep = a.ACP.Endpoint
			}
			if _, err := UnixEndpointPath(ep); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unknown protocol %q (want %q, %q, or %q)", a.Protocol, ProtocolPTY, ProtocolACP, ProtocolOMPRPC)
	}
}

// IsACP reports whether agent name is configured to use the Agent Client Protocol.
func IsACP(name string, configured map[string]Agent) bool {
	a, ok := Lookup(name, configured)
	return ok && a.IsACP()
}

// AgentAllowed reports whether models/agents may spawn this agent's default configuration via MCP.
func (a Agent) AgentAllowed() bool { return a.AllowAgent == nil || *a.AllowAgent }

// MetaPromptAllowed reports whether meta prompts may execute this agent's default configuration.
func (a Agent) MetaPromptAllowed() bool { return a.AllowMetaPrompt == nil || *a.AllowMetaPrompt }

// EffectivePermission returns the agent's resolved startup permission mode,
// honoring explicit Permission, Yolo, and legacy YOLO flags in Args.
func (a Agent) EffectivePermission(name string) string {
	return a.knownPermission(name, a.permission(name))
}

// knownPermission is perm, but for YOLO on a built-in agent that has none,
// such as Claude's cloud sessions, which counts as nothing chosen.
func (a Agent) knownPermission(name, perm string) string {
	if _, builtin := Builtin[name]; builtin && perm == PermissionYOLO && len(BuiltinYoloFlags[name]) == 0 && !a.IsACP() {
		return ""
	}
	return perm
}

func (a Agent) permission(name string) string {
	if perm := strings.TrimSpace(a.Permission); perm != "" {
		if perm == PermissionDefault {
			return ""
		}
		return perm
	}
	if a.Yolo {
		return PermissionYOLO
	}
	if _, lifted := LiftYoloArgs(name, a.Args); lifted {
		return PermissionYOLO
	}
	return ""
}

// EffectiveYolo reports whether agent name runs in YOLO mode, honoring
// Permission, the explicit Yolo switch, and legacy standalone YOLO flags in Args.
func (a Agent) EffectiveYolo(name string) bool {
	return a.EffectivePermission(name) == PermissionYOLO
}

// Profile is a named set of flags and environment for an agent, such as a
// claude that runs another model or with another account's key.
type Profile struct {
	Name string `json:"name"`
	// Description explains when to choose this profile, including its
	// specialties. It is discovery metadata, not a startup prompt.
	Description string   `json:"description,omitempty"`
	Args        []string `json:"args,omitempty"`
	// ReplaceArgs replaces the agent's base Args with this profile's Args
	// instead of appending after them.
	ReplaceArgs bool              `json:"replace_args,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	// Model is the model its sessions start on, by the name the agent's
	// own model flag takes; "" leaves the agent's default. An agent mako
	// starts no model of its own on (agent.ModelFlag) ignores it.
	Model string `json:"model,omitempty"`
	// Effort is the reasoning effort its sessions start with; "" leaves the
	// agent's default. An agent without agent.EffortFlag ignores it.
	Effort string `json:"effort,omitempty"`
	// Fast overrides the agent's startup fast mode when non-nil (true turns
	// fast mode on, false explicitly turns it off; nil inherits from the agent).
	Fast *bool `json:"fast,omitempty"`
	// Permission overrides the agent's startup permission mode when non-empty
	// ("default" resets to the agent's built-in default without YOLO; "yolo"
	// enables YOLO; driver modes select that mode).
	Permission string `json:"permission,omitempty"`
	// Yolo overrides the agent's YOLO switch for this profile when set.
	Yolo *bool `json:"yolo,omitempty"`
	// Sandbox overrides the agent's sandbox when set: "workspace",
	// "workspace-ssh", or "off" for none; "" takes the agent's.
	Sandbox string `json:"sandbox,omitempty"`
	// MCPMode overrides the agent/global agent_mcp_mode ("tools", "hybrid", or
	// "code") for sessions of this profile. Empty inherits from the agent/global.
	MCPMode string `json:"mcp_mode,omitempty"`
	// ContextServers picks the MCP servers its sessions get, by ID, an
	// empty list none; unset, they get every server enabled. A server
	// picked here is given even when turned off for the node.
	ContextServers *[]string `json:"context_servers,omitempty"`
	// AllowAgent controls whether AI models/agents may delegate to this profile
	// via MCP (spawn_agent / list_agent_profiles). Nil inherits from the agent.
	AllowAgent *bool `json:"allow_agent,omitempty"`
	// AllowMetaPrompt controls whether meta prompts may run this profile via
	// mako.ask / mako.spawn. Nil inherits from the agent.
	AllowMetaPrompt *bool `json:"allow_meta_prompt,omitempty"`
	// Claude holds Claude Code-specific settings for this profile.
	Claude ClaudeSettings `json:"claude,omitzero"`
	// Agy holds Antigravity CLI (agy)-specific settings for this profile.
	Agy AgySettings `json:"agy,omitzero"`
	// Avatar is what its sessions are shown with; unset, the agent's.
	Avatar Avatar `json:"avatar,omitzero"`
}

// EffectiveAgentAllowed reports whether models/agents may spawn profile p via
// MCP: p's own setting when set, else a's.
func (p Profile) EffectiveAgentAllowed(a Agent) bool {
	if p.AllowAgent != nil {
		return *p.AllowAgent
	}
	return a.AgentAllowed()
}

// EffectiveMetaPromptAllowed reports whether meta prompts may execute profile
// p: p's own setting when set, else a's.
func (p Profile) EffectiveMetaPromptAllowed(a Agent) bool {
	if p.AllowMetaPrompt != nil {
		return *p.AllowMetaPrompt
	}
	return a.MetaPromptAllowed()
}

// EffectivePermission returns the profile's resolved startup permission mode
// ("" for the agent's built-in default without extra flags, "yolo" for YOLO,
// or a driver-specific mode).
func (p Profile) EffectivePermission(name string, a Agent) string {
	return a.knownPermission(name, p.permission(name, a))
}

func (p Profile) permission(name string, a Agent) string {
	if perm := strings.TrimSpace(p.Permission); perm != "" {
		if perm == PermissionDefault {
			return ""
		}
		return perm
	}
	if p.Yolo != nil {
		if *p.Yolo {
			return PermissionYOLO
		}
		return ""
	}
	if _, lifted := LiftYoloArgs(name, p.Args); lifted {
		return PermissionYOLO
	}
	if p.ReplaceArgs {
		if perm := strings.TrimSpace(a.Permission); perm != "" {
			if perm == PermissionDefault {
				return ""
			}
			return perm
		}
		if a.Yolo {
			return PermissionYOLO
		}
		return ""
	}
	return a.permission(name)
}

// EffectiveSandbox is the sandbox the agent's own sessions run in:
// SandboxWorkspace, or "" for none.
func (a Agent) EffectiveSandbox() (string, error) {
	return sandboxMode(a.Sandbox)
}

// EffectiveSandbox is the sandbox the profile's sessions run in: its own
// when set, else its agent's.
func (p Profile) EffectiveSandbox(a Agent) (string, error) {
	if strings.TrimSpace(p.Sandbox) == "" {
		return a.EffectiveSandbox()
	}
	return sandboxMode(p.Sandbox)
}

// sandboxMode reads a configured sandbox, refusing one it does not know
// rather than run without it.
func sandboxMode(mode string) (string, error) {
	switch strings.TrimSpace(mode) {
	case "", SandboxOff:
		return "", nil
	case SandboxWorkspace:
		return SandboxWorkspace, nil
	case SandboxWorkspaceSSH:
		return SandboxWorkspaceSSH, nil
	}
	return "", fmt.Errorf("unknown sandbox %q (want %q, %q or %q)", mode, SandboxWorkspace, SandboxWorkspaceSSH, SandboxOff)
}

// EffectiveYolo reports whether profile p of agent name runs in YOLO mode:
// p's explicit permission/Yolo override wins, else any legacy YOLO flag in
// p.Args, else a's.
func (p Profile) EffectiveYolo(name string, a Agent) bool {
	return p.EffectivePermission(name, a) == PermissionYOLO
}

// EffectiveCommitSignature reports whether profile p lets Claude Code sign its
// commits and PRs: p's own setting when set, else a's.
func (p Profile) EffectiveCommitSignature(a Agent) bool {
	if p.Claude.CommitSignature != nil {
		return *p.Claude.CommitSignature
	}
	return a.Claude.CommitSignatureEnabled()
}

// EffectiveAgentsMDFallback reports whether profile p enables Claude Code's
// AGENTS.md fallback: p's own setting when set, else a's.
func (p Profile) EffectiveAgentsMDFallback(a Agent) bool {
	if p.Claude.AgentsMDFallback != nil {
		return *p.Claude.AgentsMDFallback
	}
	return a.Claude.AgentsMDFallbackEnabled()
}

// EffectiveAutoMemory reports whether profile p enables Claude Code's
// automatic memory feature: p's own setting when set, else a's.
func (p Profile) EffectiveAutoMemory(a Agent) bool {
	if p.Claude.AutoMemory != nil {
		return *p.Claude.AutoMemory
	}
	return a.Claude.AutoMemoryEnabled()
}

// UnmarshalJSON also reads an agent written as its command alone, as
// configurations did before agents had flags and profiles, and absorbs legacy
// "allow_template" into AllowMetaPrompt when "allow_meta_prompt" is unset.
func (a *Agent) UnmarshalJSON(b []byte) error {
	var command []string
	if err := json.Unmarshal(b, &command); err == nil {
		*a = Agent{Command: command}
		return nil
	}
	type plain Agent
	aux := struct {
		*plain
		LegacyAllowTemplate *bool `json:"allow_template"`
	}{plain: (*plain)(a)}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	if a.AllowMetaPrompt == nil && aux.LegacyAllowTemplate != nil {
		a.AllowMetaPrompt = aux.LegacyAllowTemplate
	}
	return nil
}

// UnmarshalJSON decodes a profile, absorbing legacy "allow_template" into
// AllowMetaPrompt when "allow_meta_prompt" is unset.
func (p *Profile) UnmarshalJSON(b []byte) error {
	type plain Profile
	aux := struct {
		*plain
		LegacyAllowTemplate *bool `json:"allow_template"`
	}{plain: (*plain)(p)}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	if p.AllowMetaPrompt == nil && aux.LegacyAllowTemplate != nil {
		p.AllowMetaPrompt = aux.LegacyAllowTemplate
	}
	return nil
}

// Profile returns the profile called name.
func (a Agent) Profile(name string) (Profile, bool) {
	i := slices.IndexFunc(a.Profiles, func(p Profile) bool { return p.Name == name })
	if i < 0 {
		return Profile{}, false
	}
	return a.Profiles[i], true
}

// ProfileNames lists the agent's profiles in order.
func (a Agent) ProfileNames() []string {
	names := make([]string, len(a.Profiles))
	for i, p := range a.Profiles {
		names[i] = p.Name
	}
	return names
}

// Builtin holds the default command line for each known terminal agent.
// Kept in sync with internal/agent/registry.All() (enforced by tests in internal/agent/registry).
var Builtin = map[string][]string{
	"claude":       {"claude"},
	"codex":        {"codex"},
	"agy":          {"agy"},
	"pi":           {"pi"},
	"omp":          {"omp"},
	"omo":          {"omo"},
	"opencode":     {"opencode"},
	"claude-cloud": {"mako-cloud"},
}

// builtinNeeds is the program a built-in agent runs in turn, for one whose
// own program is mako's and always there: without it the agent is not
// offered.
var builtinNeeds = map[string]string{
	"claude-cloud": "claude",
}

// BuiltinYoloFlags holds the known standalone YOLO CLI flags for each built-in
// agent that supports YOLO mode. Kept in sync with internal/agent/registry.All()
// (enforced by tests in internal/agent/registry).
var BuiltinYoloFlags = map[string][]string{
	"claude":   {"--dangerously-skip-permissions"},
	"codex":    {"--dangerously-bypass-approvals-and-sandbox", "--yolo"},
	"agy":      {"--dangerously-skip-permissions"},
	"omp":      {"--yolo", "--auto-approve"},
	"opencode": {"--yolo", "--dangerously-skip-permissions"},
}

// LiftYoloArgs removes known standalone YOLO flags for name from args and
// reports whether any were present.
func LiftYoloArgs(name string, args []string) (cleaned []string, lifted bool) {
	flags := BuiltinYoloFlags[name]
	if len(flags) == 0 {
		return slices.Clone(args), false
	}
	out := make([]string, 0, len(args))
	for _, a := range args {
		if slices.Contains(flags, a) {
			lifted = true
			continue
		}
		out = append(out, a)
	}
	return out, lifted
}

// ShellName is what a session of the shell is started by: not an agent,
// but configured apart, as Shell, and launched as one.
const ShellName = "shell"

// Shell is how a node starts its shell: its program, empty for the user's
// login shell, and the arguments and environment it adds.
type Shell struct {
	Command []string          `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// Agent is the shell as an agent is launched.
func (s Shell) Agent() Agent {
	command := s.Command
	if len(command) == 0 {
		command = []string{DefaultShell()}
	}
	return Agent{Command: command, Args: s.Args, Env: s.Env}
}

// WithShell is agents with shell among them, as ShellName, for a session
// to be started with.
func WithShell(agents map[string]Agent, shell Shell) map[string]Agent {
	out := maps.Clone(agents)
	if out == nil {
		out = map[string]Agent{}
	}
	out[ShellName] = shell.Agent()
	return out
}

// Defaults is an agent for each built-in, as a fresh configuration has.
func Defaults() map[string]Agent {
	out := make(map[string]Agent, len(Builtin))
	for name, command := range Builtin {
		out[name] = Agent{Command: slices.Clone(command)}
	}
	return out
}

// Lookup is the agent called name: the configured one, else the built-in.
// A configured built-in without a command of its own keeps the built-in's,
// so a node can give claude flags or profiles without restating it.
func Lookup(name string, agents map[string]Agent) (Agent, bool) {
	if a, ok := agents[name]; ok {
		if !a.Launchable() {
			a.Command = slices.Clone(Builtin[name])
		}
		return a, true
	}
	if command, ok := Builtin[name]; ok {
		return Agent{Command: slices.Clone(command)}, true
	}
	return Agent{}, false
}

// expand writes $NAME, ${NAME} and a leading ~ out, and $$ as $.
func expand(s string, lookup func(string) string) string {
	if s == "~" || strings.HasPrefix(s, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			s = home + s[1:]
		}
	}
	if !strings.Contains(s, "$") {
		return s
	}
	const dollar = "\x00"
	s = strings.ReplaceAll(s, "$$", dollar)
	s = os.Expand(s, lookup)
	return strings.ReplaceAll(s, dollar, "$")
}

// Installed reports whether the agent's program is there to run: on the
// PATH, or at the path its command names.
func (a Agent) Installed() bool {
	if a.IsRemoteACP() {
		return true
	}
	return len(a.Command) > 0 && installed(expand(a.Command[0], os.Getenv))
}

// On reports whether the agent named is offered to start sessions with:
// as its configuration says, else while it is installed.
func On(name string, agents map[string]Agent) bool {
	a, ok := Lookup(name, agents)
	switch {
	case !ok:
		return false
	case a.Enabled != nil:
		return *a.Enabled
	}
	if needs := builtinNeeds[name]; needs != "" && !installed(needs) {
		return false
	}
	return a.Installed()
}

// Offered lists the agents a node offers to start sessions with, sorted:
// those On. Any of Names may still be started by name.
func Offered(agents map[string]Agent) []string {
	return slices.DeleteFunc(Names(agents), func(name string) bool { return !On(name, agents) })
}

// installedFor is how long a program found, or not, is taken to be so:
// a node lists its agents every few seconds, and one installed shows up
// within this.
const installedFor = 30 * time.Second

// installedSeen is what installed last found, by program and PATH. Its
// key is a struct, not the two joined: a lookup then copies neither, as
// os.Getenv returns a piece of the environment it keeps. A sync.Map would
// box the key on every lookup.
var installedSeen struct {
	sync.Mutex
	m map[installedKey]installedAt
}

type installedKey struct{ program, path, makoHome string }

type installedAt struct {
	ok bool
	at time.Time
}

// installed reports whether program can be run, looking it up on the PATH
// at most every installedFor and checking Mako's managed bin directories
// (<mako-config-dir>/bin and ~/.mako/bin).
func installed(program string) bool {
	if program == "" {
		return false
	}
	key := installedKey{program, os.Getenv("PATH"), os.Getenv("MAKO_HOME")}
	installedSeen.Lock()
	seen, ok := installedSeen.m[key]
	installedSeen.Unlock()
	if ok && seen.ok && time.Since(seen.at) < installedFor {
		return true
	}
	if !ok || time.Since(seen.at) >= installedFor {
		_, err := exec.LookPath(program)
		found := err == nil
		installedSeen.Lock()
		if installedSeen.m == nil {
			installedSeen.m = map[installedKey]installedAt{}
		}
		installedSeen.m[key] = installedAt{ok: found, at: time.Now()}
		installedSeen.Unlock()
		if found {
			return true
		}
	}
	return installedInMakoBin(program)
}

func installedInMakoBin(program string) bool {
	if strings.ContainsAny(program, `/\`) {
		return false
	}
	var dirs []string
	if mh := strings.TrimSpace(os.Getenv("MAKO_HOME")); mh != "" {
		dirs = append(dirs, filepath.Join(mh, "bin"))
	} else if cfgBase, err := os.UserConfigDir(); err == nil && cfgBase != "" {
		dirs = append(dirs, filepath.Join(cfgBase, "mako", "bin"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, ".mako", "bin"))
	}
	names := []string{program}
	if runtime.GOOS == "windows" && filepath.Ext(program) == "" {
		names = []string{program + ".exe", program + ".cmd", program + ".bat", program + ".com"}
	}
	for _, dir := range dirs {
		for _, name := range names {
			fi, err := os.Stat(filepath.Join(dir, name))
			if err != nil || !fi.Mode().IsRegular() {
				continue
			}
			if runtime.GOOS == "windows" || fi.Mode().Perm()&0o111 != 0 {
				return true
			}
		}
	}
	return false
}

// Names lists the agents a node can launch, sorted.
func Names(agents map[string]Agent) []string {
	names := slices.Collect(maps.Keys(Builtin))
	for name := range agents {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// A target names what to launch: an agent, or one of its profiles as
// agent:profile, as `mako run claude:opus` and the GUI's picker write it.

// Target joins an agent and a profile into a target.
func Target(agent, profile string) string {
	if profile == "" {
		return agent
	}
	return agent + ":" + profile
}

// SplitTarget is Target's inverse.
func SplitTarget(target string) (agent, profile string) {
	agent, profile, _ = strings.Cut(target, ":")
	return agent, profile
}

// Targets lists every target of the agents a node offers: each agent,
// then each of its profiles.
func Targets(agents map[string]Agent) []string {
	var out []string
	for _, name := range Offered(agents) {
		out = append(out, name)
		a, _ := Lookup(name, agents)
		for _, p := range a.Profiles {
			out = append(out, Target(name, p.Name))
		}
	}
	return out
}

// ValidName reports whether s can name an agent or a profile: not empty,
// and without the colon a target joins them with or any space.
func ValidName(s string) bool {
	return s != "" && !strings.ContainsAny(s, ": \t\n")
}

// DefaultShell is the user's login shell, else the platform's.
func DefaultShell() string {
	if runtime.GOOS == "windows" {
		return "powershell.exe"
	}
	if sh := os.Getenv("SHELL"); sh != "" {
		return sh
	}
	return "/bin/sh"
}
