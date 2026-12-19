// Package agentspec resolves an agent name, and one of its profiles, to the
// command and environment that launch it.
package agentspec

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/agent/registry"
)

// Canonical permission values shared by Agent and Profile configuration.
const (
	PermissionDefault = spec.PermissionDefault
	PermissionYOLO    = spec.PermissionYOLO
)

// Protocol modes select how Mako drives an agent process.
const (
	ProtocolPTY    = spec.ProtocolPTY
	ProtocolACP    = spec.ProtocolACP
	ProtocolOMPRPC = spec.ProtocolOMPRPC
)

// ACP protocol version preferences for ACPSettings.Version.
const (
	ACPVersionAuto = spec.ACPVersionAuto
	ACPVersion1    = spec.ACPVersion1
	ACPVersion2    = spec.ACPVersion2
)

// ACP transport modes for ACPSettings.Transport.
const (
	ACPTransportStdio    = spec.ACPTransportStdio
	ACPTransportHTTP     = spec.ACPTransportHTTP
	ACPTransportWS       = spec.ACPTransportWS
	ACPTransportUnix     = spec.ACPTransportUnix
	ACPTransportUnixHTTP = spec.ACPTransportUnixHTTP
)

// Sandbox modes shared by Agent and Profile configuration.
const (
	SandboxOff          = spec.SandboxOff
	SandboxWorkspace    = spec.SandboxWorkspace
	SandboxWorkspaceSSH = spec.SandboxWorkspaceSSH
)

// MCPMode values control how Mako exposes its built-in agent MCP tools.
const (
	MCPModeTools  = spec.MCPModeTools
	MCPModeHybrid = spec.MCPModeHybrid
	MCPModeCode   = spec.MCPModeCode
)

// NormalizeMCPMode normalizes a raw MCP mode string.
func NormalizeMCPMode(raw string) (string, error) { return spec.NormalizeMCPMode(raw) }

// EffectiveMCPMode resolves the active MCP exposure mode across profile -> agent -> global.
func EffectiveMCPMode(globalMode, agentMode, profileMode string) string {
	return spec.EffectiveMCPMode(globalMode, agentMode, profileMode)
}

// ShellName is what a session of the shell is started by: not an agent,
// but configured apart, as Shell, and launched as one.
const ShellName = spec.ShellName

// Pure schema types re-exported as Go type aliases for zero-churn compatibility.
type (
	ACPSettings    = spec.ACPSettings
	ACPPreset      = spec.ACPPreset
	ClaudeSettings = spec.ClaudeSettings
	AgySettings    = spec.AgySettings
	Agent          = spec.Agent
	Profile        = spec.Profile
	Shell          = spec.Shell
)

// ACPPresets returns the catalog of well-known third-party ACP CLI presets.
func ACPPresets() []ACPPreset { return spec.ACPPresets() }

// LookupACPPreset finds a built-in ACP preset by its ID (case-insensitive).
func LookupACPPreset(id string) (ACPPreset, bool) { return spec.LookupACPPreset(id) }

// Builtin holds the default command line for each known terminal agent.
var Builtin = spec.Builtin

// BuiltinYoloFlags holds the known standalone YOLO CLI flags for each built-in agent.
var BuiltinYoloFlags = spec.BuiltinYoloFlags

// LoopbackURL reports whether endpoint is a URL whose host is a literal
// loopback IP address (spec.LoopbackURL).
func LoopbackURL(endpoint string) bool { return spec.LoopbackURL(endpoint) }

// UnixEndpointPath validates and extracts the absolute filesystem path of a
// unix or unix-http ACP endpoint (spec.UnixEndpointPath).
func UnixEndpointPath(endpoint string) (string, error) { return spec.UnixEndpointPath(endpoint) }

// ErrSandboxEndpoint is why an agent mako only reaches at its ACP endpoint
// cannot run in a sandbox.
var ErrSandboxEndpoint = spec.ErrSandboxEndpoint

// InheritedSandbox is the sandbox a session runs in that a session in the
// sandbox parent starts, or that is the rewind of one, when its own agent
// would run it in own.
func InheritedSandbox(parent, own string) string { return spec.InheritedSandbox(parent, own) }

// IsACP reports whether agent name is configured to use the Agent Client Protocol.
func IsACP(name string, configured map[string]Agent) bool { return spec.IsACP(name, configured) }

// WithShell is agents with shell among them, as ShellName, for a session
// to be started with.
func WithShell(agents map[string]Agent, shell Shell) map[string]Agent {
	return spec.WithShell(agents, shell)
}

// Defaults is an agent for each built-in, as a fresh configuration has.
func Defaults() map[string]Agent { return spec.Defaults() }

// Lookup is the agent called name: the configured one, else the built-in.
func Lookup(name string, agents map[string]Agent) (Agent, bool) { return spec.Lookup(name, agents) }

// LiftYoloArgs removes known standalone YOLO flags for name from args and
// reports whether any were present.
func LiftYoloArgs(name string, args []string) (cleaned []string, lifted bool) {
	return spec.LiftYoloArgs(name, args)
}

// On reports whether the agent named is offered to start sessions with.
func On(name string, agents map[string]Agent) bool { return spec.On(name, agents) }

// Offered lists the agents a node offers to start sessions with, sorted.
func Offered(agents map[string]Agent) []string { return spec.Offered(agents) }

// Names lists the agents a node can launch, sorted.
func Names(agents map[string]Agent) []string { return spec.Names(agents) }

// Target joins an agent and a profile into a target.
func Target(agent, profile string) string { return spec.Target(agent, profile) }

// SplitTarget is Target's inverse.
func SplitTarget(target string) (agent, profile string) { return spec.SplitTarget(target) }

// Targets lists every target of the agents a node offers.
func Targets(agents map[string]Agent) []string { return spec.Targets(agents) }

// ValidName reports whether s can name an agent or a profile.
func ValidName(s string) bool { return spec.ValidName(s) }

// DefaultShell is the user's login shell, else the platform's.
func DefaultShell() string { return spec.DefaultShell() }

// Launch is what starts a session: the command with its path resolved,
// and the environment it adds to the daemon's, as the agent's driver
// readies it.
type Launch struct {
	agent.Launch
	// ContextServers are the MCP servers its profile picks, nil for the
	// node's enabled ones.
	ContextServers *[]string
	// Shown is Command as the session reports it, set before the daemon
	// adds its hooks and MCP servers: those are long, and sent with every
	// state. Nil reports Command.
	Shown []string
	// Sandbox is the sandbox the session runs in: SandboxWorkspace or
	// SandboxWorkspaceSSH, or "" for none.
	Sandbox string
	// Protocol is the resolved agent communication protocol.
	Protocol string
	// ACP holds resolved ACP settings when Protocol == ProtocolACP.
	ACP *ACPSettings
	// Model, Effort, and Permission record the resolved startup preferences
	// so protocol-driven agents (such as ACP) can apply them over RPC.
	Model      string
	Effort     string
	Permission string
	// SSHAgentSock and SSHAgentFallback record non-secret per-session dynamic
	// SSH-agent socket paths so core-hosted sessions rebind them across daemon
	// restarts.
	SSHAgentSock     string
	SSHAgentFallback string
}

// IsACP reports whether this launch uses the Agent Client Protocol.
func (l Launch) IsACP() bool {
	return strings.EqualFold(strings.TrimSpace(l.Protocol), ProtocolACP)
}

// agent is the part of an Agent that l carries, for the predicates both share.
func (l Launch) agent() Agent {
	return Agent{Command: l.Command, Protocol: l.Protocol, ACP: l.ACP}
}

// IsRemoteACP reports whether l reaches an ACP agent at its endpoint rather
// than starting a process: Agent.IsRemoteACP of what it was resolved from.
func (l Launch) IsRemoteACP() bool { return l.agent().IsRemoteACP() }

// Launchable reports whether mako can start or reach what l launches:
// Agent.Launchable of what it was resolved from.
func (l Launch) Launchable() bool { return l.agent().Launchable() }

// ResolveOptions supplies per-launch overrides and the working directory for
// drivers that need to resolve project-relative settings.
type ResolveOptions struct {
	Model                string
	Effort               string
	OrchestratorPlanner  string
	OrchestratorExecutor string
	Fast                 *bool
	Yolo                 *bool
	WorkDir              string
	OmpAcp               bool
}

// Resolve turns an agent name, a profile of it ("" for none) and extra
// arguments and environment into a command. Flags go agent, profile, then
// the request's, so a later one can override an earlier where the program
// takes the last; environment is merged in the same order.
//
// No shell starts the command, so the configured flags and environment
// values are expanded here as one would: $NAME and ${NAME} from the layers
// before, the daemon's environment under the agent's and the agent's under
// a profile's (not from their own, as in env A=1 B=$A), a leading ~ to the
// home directory, and $$ to a $. The request's own are taken as they are, as a
// shell has expanded them already.
func Resolve(name, profile string, args []string, env map[string]string, agents map[string]Agent) (Launch, error) {
	return ResolveWith(name, profile, args, env, ResolveOptions{}, agents)
}

// ResolveWith resolves a launch with optional per-launch overrides.
func ResolveWith(name, profile string, args []string, env map[string]string, opts ResolveOptions, configured map[string]Agent) (Launch, error) {
	if name == "" {
		name = ShellName
	}
	if opts.OmpAcp && name != "omp" {
		return Launch{}, fmt.Errorf("OMP ACP is only available for the omp agent, not %q", name)
	}
	a, ok := Lookup(name, configured)
	if !ok {
		return Launch{}, fmt.Errorf("unknown agent %q", name)
	}
	if err := a.ValidateProtocol(); err != nil {
		return Launch{}, fmt.Errorf("agent %q: %w", name, err)
	}
	protocol := strings.ToLower(strings.TrimSpace(a.Protocol))
	configuredRPC := protocol == ProtocolOMPRPC
	if configuredRPC && name != "omp" {
		return Launch{}, fmt.Errorf("OMP native RPC is only available for the omp agent, not %q", name)
	}
	derivedACP := opts.OmpAcp && !a.IsACP()
	if derivedACP {
		a.Protocol = ProtocolACP
		a.ACP = &ACPSettings{Version: ACPVersion1}
		protocol = ProtocolACP
	}
	if !a.Launchable() {
		return Launch{}, fmt.Errorf("agent %q has an empty command", name)
	}
	remoteACP := a.IsRemoteACP()
	var p Profile
	if profile != "" {
		if p, ok = a.Profile(profile); !ok {
			return Launch{}, fmt.Errorf("agent %q has no profile %q", name, profile)
		}
	}
	var path string
	if !remoteACP {
		var err error
		path, err = findProgram(a.Command[0])
		if err != nil {
			return Launch{}, fmt.Errorf("agent %q: %w", name, err)
		}
	}
	merged := expandEnv(a.Env, p.Env)
	if len(env) > 0 && merged == nil {
		merged = map[string]string{}
	}
	maps.Copy(merged, env)

	effectiveModel := cmp.Or(opts.Model, p.Model, a.Model)
	effectiveEffort := cmp.Or(opts.Effort, p.Effort, a.Effort)
	effectiveOrchPlanner := cmp.Or(strings.TrimSpace(opts.OrchestratorPlanner), strings.TrimSpace(p.Agy.OrchestratorPlanner), strings.TrimSpace(a.Agy.OrchestratorPlanner))
	effectiveOrchExecutor := cmp.Or(strings.TrimSpace(opts.OrchestratorExecutor), strings.TrimSpace(p.Agy.OrchestratorExecutor), strings.TrimSpace(a.Agy.OrchestratorExecutor))
	isACP := a.IsACP()
	var yoloDriver agent.YoloFlag
	var permDriver agent.PermissionFlag
	var commitSigDriver agent.CommitSignatureFlag
	var agentsMDDriver agent.AgentsMDFallbackFlag
	var autoMemoryDriver agent.AutoMemoryFlag
	var fastDriver agent.FastFlag
	var orchDriver agent.OrchestratorFlag
	var settingsExtractor agent.SettingsArgsExtractor
	if !isACP {
		if e, ok := registry.Native(name, path); ok {
			if norm, ok := e.Driver.(agent.ModelEffortNormalizer); ok {
				effectiveModel, effectiveEffort = norm.NormalizeModelEffort(effectiveModel, effectiveEffort)
			}
			if yf, ok := e.Driver.(agent.YoloFlag); ok {
				yoloDriver = yf
			}
			if pf, ok := e.Driver.(agent.PermissionFlag); ok {
				permDriver = pf
			}
			if csf, ok := e.Driver.(agent.CommitSignatureFlag); ok {
				commitSigDriver = csf
			}
			if amf, ok := e.Driver.(agent.AgentsMDFallbackFlag); ok {
				agentsMDDriver = amf
			}
			if amem, ok := e.Driver.(agent.AutoMemoryFlag); ok {
				autoMemoryDriver = amem
			}
			if ff, ok := e.Driver.(agent.FastFlag); ok {
				fastDriver = ff
			}
			if of, ok := e.Driver.(agent.OrchestratorFlag); ok {
				orchDriver = of
			}
			if se, ok := e.Driver.(agent.SettingsArgsExtractor); ok {
				settingsExtractor = se
			}
		}
	}
	agentArgs, profileArgs := a.Args, p.Args
	if yoloDriver != nil {
		agentArgs, _ = LiftYoloArgs(name, agentArgs)
		profileArgs, _ = LiftYoloArgs(name, profileArgs)
	}
	var effectivePerm, effectiveSandbox string
	var err error
	if profile != "" {
		effectivePerm = p.EffectivePermission(name, a)
		effectiveSandbox, err = p.EffectiveSandbox(a)
	} else {
		effectivePerm = a.EffectivePermission(name)
		effectiveSandbox, err = a.EffectiveSandbox()
	}
	if err != nil {
		return Launch{}, fmt.Errorf("agent %q: %w", Target(name, profile), err)
	}
	if !a.Confinable(profile) {
		return Launch{}, fmt.Errorf("agent %q: %w", Target(name, profile), ErrSandboxEndpoint)
	}
	if opts.Yolo != nil {
		if *opts.Yolo {
			effectivePerm = PermissionYOLO
		} else if effectivePerm == PermissionYOLO {
			effectivePerm = ""
		}
	}

	var command []string
	if len(a.Command) > 0 {
		command = append([]string{path}, a.Command[1:]...)
		switch {
		case derivedACP:
			command = WithOMPACPSubcommand(command, true)
		case configuredRPC:
			command = WithOMPACPSubcommand(command, false)
		}
		var combinedArgs []string
		if profile != "" && p.ReplaceArgs {
			combinedArgs = profileArgs
		} else {
			combinedArgs = slices.Concat(agentArgs, profileArgs)
		}
		for _, arg := range combinedArgs {
			command = append(command, expand(arg, func(name string) string { return lookupEnv(merged, name) }))
		}
		if !isACP {
			command = append(command, modelArgs(name, path, effectiveModel)...)
			command = append(command, effortArgs(name, path, effectiveEffort)...)
		}
	}

	launch := Launch{ContextServers: p.ContextServers,
		Command: command, Env: merged, Dir: opts.WorkDir,
		Sandbox:    effectiveSandbox,
		Protocol:   protocol,
		ACP:        a.ACP.Clone(),
		Model:      effectiveModel,
		Effort:     effectiveEffort,
		Permission: effectivePerm,
	}
	if effectivePerm == PermissionYOLO {
		if yoloDriver != nil {
			yoloDriver.WithYolo(&launch.Launch)
		}
	} else if effectivePerm != "" && permDriver != nil {
		permDriver.WithPermission(&launch.Launch, effectivePerm)
	}
	reqArgs := args
	if settingsExtractor != nil && len(args) > 0 {
		var reqSettings []string
		reqSettings, reqArgs = settingsExtractor.ExtractSettingsArgs(args)
		launch.Command = append(launch.Command, reqSettings...)
	}
	if commitSigDriver != nil {
		commitSig := a.Claude.CommitSignature
		if profile != "" {
			commitSig = p.Claude.CommitSignature
		}
		commitSigDriver.WithCommitSignature(&launch.Launch, commitSig)
	}
	if agentsMDDriver != nil {
		agentsMD := a.Claude.AgentsMDFallbackEnabled()
		if profile != "" {
			agentsMD = p.EffectiveAgentsMDFallback(a)
		}
		agentsMDDriver.WithAgentsMDFallback(&launch.Launch, agentsMD)
	}
	if autoMemoryDriver != nil {
		autoMemory := a.Claude.AutoMemoryEnabled()
		if profile != "" {
			autoMemory = p.EffectiveAutoMemory(a)
		}
		autoMemoryDriver.WithAutoMemory(&launch.Launch, autoMemory)
	}
	if fastDriver != nil {
		effectiveFast := a.Fast
		if profile != "" && p.Fast != nil {
			effectiveFast = p.Fast
		}
		if opts.Fast != nil {
			effectiveFast = opts.Fast
		}
		if effectiveFast != nil {
			fastDriver.WithFast(&launch.Launch, *effectiveFast)
		}
	}
	if orchDriver != nil && (effectiveOrchPlanner != "" || effectiveOrchExecutor != "") {
		orchDriver.WithOrchestrator(&launch.Launch, effectiveOrchPlanner, effectiveOrchExecutor)
	}
	if !remoteACP {
		launch.Command = append(launch.Command, reqArgs...)
	}
	if configuredRPC {
		launch.Command = normalizeOMPMode(launch.Command, protocol == ProtocolOMPRPC)
	}
	return launch, nil
}

// WithOMPACPSubcommand returns a freshly allocated copy of command with the
// "acp" subcommand inserted (when on is true) or removed (when on is false)
// immediately after the omp / omp.exe executable token (or after command[0]
// for custom wrapper scripts that do not name omp explicitly).
func WithOMPACPSubcommand(command []string, on bool) []string {
	if len(command) == 0 {
		return slices.Clone(command)
	}
	at := ompSubcommandIndex(command)
	has := at < len(command) && command[at] == "acp"
	switch {
	case on && !has:
		out := make([]string, 0, len(command)+1)
		out = append(out, command[:at]...)
		out = append(out, "acp")
		out = append(out, command[at:]...)
		return out
	case !on && has:
		out := make([]string, 0, len(command)-1)
		out = append(out, command[:at]...)
		out = append(out, command[at+1:]...)
		return out
	default:
		return slices.Clone(command)
	}
}

// ompSubcommandIndex returns the index right after the omp / omp.exe
// executable token in command, or 1 if no token names omp (such as a custom
// wrapper binary).
func ompSubcommandIndex(command []string) int {
	for i, tok := range command {
		if strings.HasPrefix(tok, "-") || isEnvAssignment(tok) {
			continue
		}
		if isOMPExecutable(tok) {
			return i + 1
		}
	}
	return 1
}

func isOMPExecutable(tok string) bool {
	base := tok
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}
	return strings.EqualFold(base, "omp") || strings.EqualFold(base, "omp.exe")
}

func isEnvAssignment(tok string) bool {
	name, _, ok := strings.Cut(tok, "=")
	if !ok || name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

// normalizeOMPMode gives the selected transport precedence over configured
// mode flags, while leaving everything after "--" as positional input.
func normalizeOMPMode(command []string, nativeRPC bool) []string {
	if len(command) == 0 {
		return nil
	}
	start := ompSubcommandIndex(command)
	out := make([]string, 0, len(command)+2)
	out = append(out, command[:start]...)
	for i := start; i < len(command); i++ {
		switch arg := command[i]; {
		case arg == "--":
			at := len(out)
			out = append(out, command[i:]...)
			if nativeRPC {
				out = slices.Insert(out, at, "--mode", "rpc-ui")
			}
			return out
		case arg == "--mode":
			if i+1 < len(command) && !strings.HasPrefix(command[i+1], "-") {
				i++
			}
		case strings.HasPrefix(arg, "--mode="):
		case nativeRPC && arg == "--no-ui":
		default:
			out = append(out, arg)
		}
	}
	if nativeRPC {
		out = append(out, "--mode", "rpc-ui")
	}
	return out
}

// expandEnv merges configured environment layers, agent then profile, each
// value expanded as Resolve documents: from the layers before it and the
// daemon's environment, never its own. Nil for no variables.
func expandEnv(layers ...map[string]string) map[string]string {
	var merged map[string]string
	for _, layer := range layers {
		expanded := make(map[string]string, len(layer))
		for k, v := range layer {
			expanded[k] = expand(v, func(name string) string { return lookupEnv(merged, name) })
		}
		if len(expanded) > 0 && merged == nil {
			merged = map[string]string{}
		}
		maps.Copy(merged, expanded)
	}
	return merged
}

// lookupEnv is name's value for expansion: env's, else the daemon's own
// but for a session-scoped variable.
func lookupEnv(env map[string]string, name string) string {
	if v, ok := env[name]; ok {
		return v
	}
	if agent.IsSessionScopedEnv(name) {
		return ""
	}
	return os.Getenv(name)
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

// findProgram is where program is, as the agent it runs is installed when
// mako knows it.
func findProgram(program string) (string, error) {
	var dirs []string
	if e, ok := registry.ByProgram(program); ok {
		dirs = e.Info.Dirs
	}
	return agent.Find(program, dirs...)
}

// modelArgs are the flags that start the agent called name, run as
// program, on model, after its own flags and its profile's, which it
// overrides; none for no model, or an agent run through a wrapper of the
// user's, whose flags mako does not know.
func modelArgs(name, program, model string) []string {
	if model == "" {
		return nil
	}
	e, ok := registry.Native(name, program)
	if flag, flags := e.Driver.(agent.ModelFlag); ok && flags {
		return flag.ModelArgs(model)
	}
	return nil
}

// effortArgs are the flags that start the agent called name, run as
// program, with effort, after its own flags, its profile's, and its model.
func effortArgs(name, program, effort string) []string {
	if effort == "" {
		return nil
	}
	e, ok := registry.Native(name, program)
	if flag, flags := e.Driver.(agent.EffortFlag); ok && flags {
		return flag.EffortArgs(effort)
	}
	return nil
}
