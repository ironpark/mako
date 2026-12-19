package gui

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"maps"
	"math"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/agy"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/sys/secretref"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// agentDraft is one row of the agents page's draft: an agent's own
// settings when IsProfile is false, else one of its profiles. Flags are edited
// as a command line and the environment as NAME=value lines, so the row
// stays comparable. ID keeps a row's editor in place while its name is
// typed.
type agentDraft struct {
	ID                     int
	Agent, Profile         string
	OrigAgent, OrigProfile string // identity read from base ("" for newly added rows)
	Description            string
	Command, Args, Env     string
	ReplaceArgs            bool // profile: overwrite agent base flags instead of appending
	// Enabled is "on" or "off" as the user set it, or "" for while the
	// program is installed.
	Enabled   string
	IsProfile bool // a profile's name may be blank while it is typed
	// PickServers gives a profile's sessions the MCP servers in Servers,
	// one ID a line, rather than every one enabled.
	PickServers            bool
	Servers                string
	Model                  string // "" for default (agent) or inherit (profile)
	Effort                 string // "" for default (agent) or inherit (profile)
	Fast                   string // "", "on", or "off"
	Permission             string // "", "default", driver mode, or "yolo"
	AllowAgent             bool   // allow models/agents to spawn via MCP
	AllowMetaPrompt        bool   // allow meta prompts to run
	ClaudeCommitSignature  bool   // claude: include commit and PR attribution signatures (off by default)
	ClaudeAgentsMDFallback string // claude: "", "on", or "off" (agent: default on; profile: inherit)
	ClaudeAutoMemory       string // claude: "", "on", or "off" (agent: default on; profile: inherit)
	// Sandbox is the workspace sandbox sessions run in: "" for none (agent)
	// or the agent's (profile), "workspace", or "off" (profile).
	Sandbox string
	// MCPMode overrides the global agent_mcp_mode ("", "tools", "hybrid", "code").
	MCPMode string
	// Protocol selects how Mako communicates with the agent: "" (PTY) or "acp".
	Protocol string
	// ACPVersion, ACPTransport, ACPEndpoint, ACPAllowFS, ACPAllowTerminal, and
	// ACPAuthMethod configure ACP agents when Protocol is "acp".
	ACPVersion              string
	ACPTransport            string
	ACPEndpoint             string
	ACPAllowFS              bool
	ACPAllowTerminal        bool
	ACPAuthMethod           string
	AgyOrchestratorPlanner  string
	AgyOrchestratorExecutor string
}

func normDraftACPTransport(raw string) string {
	t := strings.ToLower(strings.TrimSpace(raw))
	switch t {
	case "", agentspec.ACPTransportStdio:
		return ""
	case "websocket":
		return agentspec.ACPTransportWS
	default:
		return t
	}
}

func normDraftACPVersion(raw string) string {
	ver := strings.ToLower(strings.TrimSpace(raw))
	switch ver {
	case "", agentspec.ACPVersionAuto:
		return ""
	case "1":
		return agentspec.ACPVersion1
	case "2":
		return agentspec.ACPVersion2
	default:
		return ver
	}
}

func acpTransportBadge(transport string) string {
	switch normDraftACPTransport(transport) {
	case agentspec.ACPTransportHTTP:
		return "HTTP"
	case agentspec.ACPTransportWS:
		return "WS"
	case agentspec.ACPTransportUnix:
		return "UNIX"
	case agentspec.ACPTransportUnixHTTP:
		return "UNIX-HTTP"
	default:
		return "STDIO"
	}
}

func acpTransportOptionLabel(transport string) string {
	switch normDraftACPTransport(transport) {
	case "":
		return T("Stdio (local command)")
	case agentspec.ACPTransportHTTP:
		return "HTTP"
	case agentspec.ACPTransportWS:
		return "WebSocket"
	case agentspec.ACPTransportUnix:
		return T("Unix socket")
	case agentspec.ACPTransportUnixHTTP:
		return T("HTTP over Unix socket")
	default:
		return transport
	}
}

func acpEndpointPlaceholder(transport string) string {
	switch normDraftACPTransport(transport) {
	case agentspec.ACPTransportWS:
		return "ws://127.0.0.1:8080/acp"
	case agentspec.ACPTransportUnix, agentspec.ACPTransportUnixHTTP:
		return "/path/to/agent.sock"
	default:
		return "http://127.0.0.1:8080/acp"
	}
}

// redactEndpointForDisplay formats an ACP endpoint for UI display while
// stripping URL credentials (userinfo), query strings, and fragments. When
// url.Parse fails or produces an opaque URL (such as partial user input
// containing '@' or '#'), it falls back to masking credentials before '@'
// and stripping '?'/'#' suffixes so secrets are never shown verbatim.
func redactEndpointForDisplay(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "/") || (len(s) >= 3 && s[1] == ':' && (s[2] == '\\' || s[2] == '/')) {
		return s
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Scheme != "" && u.Opaque == "" {
			u.User = nil
			u.RawQuery = ""
			u.Fragment = ""
			u.RawFragment = ""
			return u.String()
		}
	}
	return fallbackRedactEndpoint(s)
}

func fallbackRedactEndpoint(s string) string {
	if i := strings.IndexByte(s, '#'); i >= 0 {
		s = s[:i]
	}
	if i := strings.IndexByte(s, '?'); i >= 0 {
		s = s[:i]
	}
	schemePrefix := ""
	rest := s
	if idx := strings.Index(rest, "://"); idx >= 0 {
		schemePrefix = rest[:idx+3]
		rest = rest[idx+3:]
	}
	authority := rest
	pathPart := ""
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		authority = rest[:slash]
		pathPart = rest[slash:]
	}
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}
	return schemePrefix + authority + pathPart
}

// draftLaunchSpec builds the launch-relevant subset of agentspec.Agent from a
// base agentDraft row so applyAgentsWithRenames, draftInstalled, agentReady,
// draftIsRemoteACP, and canonicalAgentRow all share one SSOT rule.
func draftLaunchSpec(r agentDraft) (agentspec.Agent, error) {
	agentName := strings.TrimSpace(r.Agent)
	command, err := agentspec.SplitArgs(r.Command)
	if err != nil {
		return agentspec.Agent{}, fmt.Errorf(T("%s, command: %v"), agentName, err)
	}
	protoMode := strings.ToLower(strings.TrimSpace(r.Protocol))
	if protoMode == agentspec.ProtocolPTY {
		protoMode = ""
	}
	sb := strings.TrimSpace(r.Sandbox)
	if sb == agentspec.SandboxOff {
		sb = ""
	}
	a := agentspec.Agent{
		Command:  command,
		Sandbox:  sb,
		MCPMode:  normDraftMCPMode(r.MCPMode),
		Protocol: protoMode,
	}
	var transport string
	if a.IsACP() {
		ver := normDraftACPVersion(r.ACPVersion)
		transport = normDraftACPTransport(r.ACPTransport)
		endpoint := strings.TrimSpace(r.ACPEndpoint)
		authMethod := strings.TrimSpace(r.ACPAuthMethod)
		if ver != "" || transport != "" || endpoint != "" || r.ACPAllowFS || r.ACPAllowTerminal || authMethod != "" {
			a.ACP = &agentspec.ACPSettings{
				Version:       ver,
				Transport:     transport,
				Endpoint:      endpoint,
				AllowFS:       r.ACPAllowFS,
				AllowTerminal: r.ACPAllowTerminal,
				AuthMethod:    authMethod,
			}
		}
	}
	// Restore built-in default command when empty ONLY for PTY/omp-rpc or stdio ACP,
	// never for non-stdio ACP (where empty command means endpoint-only).
	if len(a.Command) == 0 && (!a.IsACP() || transport == "") {
		if def, builtin := agentspec.Builtin[agentName]; builtin {
			a.Command = slices.Clone(def)
		}
	}
	return a, nil
}

// draftToAgentSpec converts a base agentDraft row into a full agentspec.Agent.
func draftToAgentSpec(r agentDraft) (agentspec.Agent, error) {
	agentName := strings.TrimSpace(r.Agent)
	a, err := draftLaunchSpec(r)
	if err != nil {
		return agentspec.Agent{}, err
	}
	args, err := agentspec.SplitArgs(r.Args)
	if err != nil {
		return agentspec.Agent{}, fmt.Errorf(T("%s, flags: %v"), agentName, err)
	}
	env, err := parseEnvLocalized(r.Env)
	if err != nil {
		return agentspec.Agent{}, fmt.Errorf(T("%s, environment: %v"), agentName, err)
	}
	args, lifted := agentspec.LiftYoloArgs(agentName, args)
	perm := strings.TrimSpace(r.Permission)
	if perm == agentspec.PermissionDefault {
		perm = ""
	}
	if perm == "" && lifted {
		perm = agentspec.PermissionYOLO
	}
	a.Args = args
	a.Env = env
	a.Model = strings.TrimSpace(r.Model)
	a.Effort = strings.TrimSpace(r.Effort)
	a.Fast = parseBoolOption(r.Fast)
	a.Permission = perm
	a.Yolo = perm == agentspec.PermissionYOLO
	a.Claude = claudeSettingsFromDraft(r)
	a.Agy = agentspec.AgySettings{
		OrchestratorPlanner:  strings.TrimSpace(r.AgyOrchestratorPlanner),
		OrchestratorExecutor: strings.TrimSpace(r.AgyOrchestratorExecutor),
	}
	if r.Enabled != "" {
		on := r.Enabled == "on"
		a.Enabled = &on
	}
	if !r.AllowAgent {
		off := false
		a.AllowAgent = &off
	}
	if !r.AllowMetaPrompt {
		off := false
		a.AllowMetaPrompt = &off
	}
	return a, nil
}

// draftAgents lays out cfg's agents for editing: every agent the node can
// launch, built-ins included, each followed by its profiles.
func draftAgents(configured map[string]agentspec.Agent) []agentDraft {
	var out []agentDraft
	for _, name := range agentspec.Names(configured) {
		a, _ := agentspec.Lookup(name, configured)
		agentArgs, lifted := agentspec.LiftYoloArgs(name, a.Args)
		agentPerm := strings.TrimSpace(a.Permission)
		if agentPerm == agentspec.PermissionDefault {
			agentPerm = ""
		}
		if agentPerm == "" && (a.Yolo || lifted) {
			agentPerm = agentspec.PermissionYOLO
		}
		d := agentDraft{
			ID: len(out) + 1, Agent: name, OrigAgent: name,
			Command: agentspec.JoinArgs(a.Command), Args: agentspec.JoinArgs(agentArgs), Env: agentspec.FormatEnv(a.Env),
			Model: a.Model, Effort: a.Effort, Fast: boolOptionString(a.Fast), Permission: agentPerm,
			AllowAgent: a.AgentAllowed(), AllowMetaPrompt: a.MetaPromptAllowed(),
			ClaudeCommitSignature:   a.Claude.CommitSignature,
			ClaudeAgentsMDFallback:  boolOptionString(a.Claude.AgentsMDFallback),
			ClaudeAutoMemory:        boolOptionString(a.Claude.AutoMemory),
			AgyOrchestratorPlanner:  strings.TrimSpace(a.Agy.OrchestratorPlanner),
			AgyOrchestratorExecutor: strings.TrimSpace(a.Agy.OrchestratorExecutor),
			Sandbox:                 strings.TrimSpace(a.Sandbox),
			MCPMode:                 normDraftMCPMode(a.MCPMode),
			Protocol:                strings.ToLower(strings.TrimSpace(a.Protocol)),
		}
		if a.ACP != nil {
			d.ACPVersion = normDraftACPVersion(a.ACP.Version)
			d.ACPTransport = normDraftACPTransport(a.ACP.Transport)
			d.ACPEndpoint = strings.TrimSpace(a.ACP.Endpoint)
			d.ACPAllowFS = a.ACP.AllowFS
			d.ACPAllowTerminal = a.ACP.AllowTerminal
			d.ACPAuthMethod = strings.TrimSpace(a.ACP.AuthMethod)
		}
		if name == "omp" && d.Protocol == agentspec.ProtocolPTY && a.ACP == nil {
			d.ACPVersion = agentspec.ACPVersion1
		}
		if d.Sandbox == agentspec.SandboxOff {
			d.Sandbox = ""
		}
		if a.Enabled != nil {
			d.Enabled = pick(*a.Enabled, "on", "off")
		}
		out = append(out, d)
		for _, p := range a.Profiles {
			pArgs, pLifted := agentspec.LiftYoloArgs(name, p.Args)
			profPerm := strings.TrimSpace(p.Permission)
			if profPerm == "" {
				if p.Yolo != nil {
					if *p.Yolo {
						profPerm = agentspec.PermissionYOLO
					} else {
						profPerm = agentspec.PermissionDefault
					}
				} else if pLifted {
					profPerm = agentspec.PermissionYOLO
				}
			}
			d := agentDraft{
				ID: len(out) + 1, Agent: name, OrigAgent: name, Profile: p.Name, OrigProfile: p.Name, IsProfile: true,
				Description: p.Description, Args: agentspec.JoinArgs(pArgs), ReplaceArgs: p.ReplaceArgs, Env: agentspec.FormatEnv(p.Env),
				Model: p.Model, Effort: p.Effort, Fast: boolOptionString(p.Fast), Permission: profPerm,
				AllowAgent: p.AgentAllowed(), AllowMetaPrompt: p.MetaPromptAllowed(),
				ClaudeCommitSignature:   p.Claude.CommitSignature,
				ClaudeAgentsMDFallback:  boolOptionString(p.Claude.AgentsMDFallback),
				ClaudeAutoMemory:        boolOptionString(p.Claude.AutoMemory),
				AgyOrchestratorPlanner:  strings.TrimSpace(p.Agy.OrchestratorPlanner),
				AgyOrchestratorExecutor: strings.TrimSpace(p.Agy.OrchestratorExecutor),
				Sandbox:                 strings.TrimSpace(p.Sandbox),
				MCPMode:                 normDraftMCPMode(p.MCPMode),
			}
			if p.ContextServers != nil {
				d.PickServers, d.Servers = true, strings.Join(*p.ContextServers, "\n")
			}
			out = append(out, d)
		}
	}
	return out
}

// sameAgents compares two drafts by what they say, not by their rows' IDs or
// origin markers.
func sameAgents(a, b []agentDraft) bool {
	return slices.EqualFunc(a, b, func(x, y agentDraft) bool {
		return canonicalAgentRow(x) == canonicalAgentRow(y)
	})
}

// sameAgentsAgainstBase reports whether rows hold no edits or renames relative
// to baseRows.
func sameAgentsAgainstBase(rows, baseRows []agentDraft) bool {
	if len(rows) != len(baseRows) {
		return false
	}
	for i := range rows {
		r := rows[i]
		if !r.IsProfile && r.OrigAgent != "" && strings.TrimSpace(r.Agent) != r.OrigAgent {
			return false
		}
		if r.IsProfile && r.OrigProfile != "" && strings.TrimSpace(r.Profile) != r.OrigProfile {
			return false
		}
		if canonicalAgentRow(r) != canonicalAgentRow(baseRows[i]) {
			return false
		}
	}
	return true
}

// applyAgents reads a draft back into agents, or names the first field it
// cannot read.
func applyAgents(rows []agentDraft) (map[string]agentspec.Agent, error) {
	out, _, err := applyAgentsWithRenames(rows)
	return out, err
}

func applyAgentsWithRenames(rows []agentDraft) (map[string]agentspec.Agent, config.AgentsMergeOptions, error) {
	out := map[string]agentspec.Agent{}
	opts := config.AgentsMergeOptions{
		ProfileRenames: map[string][]config.Rename{},
	}
	for _, r := range rows {
		if r.IsProfile {
			continue
		}
		agentName := strings.TrimSpace(r.Agent)
		if !agentspec.ValidName(agentName) {
			return nil, opts, fmt.Errorf(T("agent %q: a name has no spaces or colons"), r.Agent)
		}
		if r.OrigAgent != "" && r.OrigAgent != agentName {
			opts.AgentRenames = append(opts.AgentRenames, config.Rename{From: r.OrigAgent, To: agentName})
		}
		a, err := draftToAgentSpec(r)
		if err != nil {
			return nil, opts, err
		}
		if err := a.ValidateProtocol(); err != nil {
			return nil, opts, fmt.Errorf(T("%s, protocol: %v"), agentName, err)
		}
		if !a.Launchable() {
			return nil, opts, fmt.Errorf(T("%s needs a command or an ACP endpoint"), agentName)
		}
		out[agentName] = a
	}
	for _, r := range rows {
		if !r.IsProfile {
			continue
		}
		agentName := strings.TrimSpace(r.Agent)
		profName := strings.TrimSpace(r.Profile)
		where := agentName + ":" + profName
		if !agentspec.ValidName(profName) {
			return nil, opts, fmt.Errorf(T("%s has a profile named %q: a name has no spaces or colons"), agentName, r.Profile)
		}
		a := out[agentName]
		if _, dup := a.Profile(profName); dup {
			return nil, opts, fmt.Errorf(T("%s has two profiles named %s"), agentName, profName)
		}
		if r.OrigProfile != "" && r.OrigProfile != profName {
			opts.ProfileRenames[agentName] = append(opts.ProfileRenames[agentName], config.Rename{
				From: r.OrigProfile,
				To:   profName,
			})
		}
		args, err := agentspec.SplitArgs(r.Args)
		if err != nil {
			return nil, opts, fmt.Errorf(T("%s, flags: %v"), where, err)
		}
		env, err := parseEnvLocalized(r.Env)
		if err != nil {
			return nil, opts, fmt.Errorf(T("%s, environment: %v"), where, err)
		}
		args, lifted := agentspec.LiftYoloArgs(agentName, args)
		perm := strings.TrimSpace(r.Permission)
		if perm == "" && lifted {
			perm = agentspec.PermissionYOLO
		}
		p := agentspec.Profile{
			Name:        profName,
			Description: r.Description,
			Args:        args,
			ReplaceArgs: r.ReplaceArgs,
			Env:         env,
			Model:       strings.TrimSpace(r.Model),
			Effort:      strings.TrimSpace(r.Effort),
			Fast:        parseBoolOption(r.Fast),
			Permission:  perm,
			Claude:      claudeSettingsFromDraft(r),
			Agy: agentspec.AgySettings{
				OrchestratorPlanner:  strings.TrimSpace(r.AgyOrchestratorPlanner),
				OrchestratorExecutor: strings.TrimSpace(r.AgyOrchestratorExecutor),
			},
			Sandbox: strings.TrimSpace(r.Sandbox),
			MCPMode: normDraftMCPMode(r.MCPMode),
		}
		if !r.AllowAgent {
			off := false
			p.AllowAgent = &off
		}
		if !r.AllowMetaPrompt {
			off := false
			p.AllowMetaPrompt = &off
		}
		switch perm {
		case agentspec.PermissionYOLO:
			on := true
			p.Yolo = &on
		case "":
			// Inherit from agent.
		default:
			off := false
			p.Yolo = &off
		}
		if r.PickServers {
			ids := lines(r.Servers)
			if ids == nil {
				ids = []string{} // JSON [] means none; null would restore all servers.
			}
			p.ContextServers = &ids
		}
		a.Profiles = append(a.Profiles, p)
		out[agentName] = a
	}
	return out, opts, nil
}

// validateAgentEndpointPolicies enforces endpoint-only ACP save-time policies
// without blocking unrelated edits when a pre-existing config already carries
// an untouched sandbox or secret: env violation on another agent.
func validateAgentEndpointPolicies(baseAgents, oursAgents map[string]agentspec.Agent, opts config.AgentsMergeOptions) error {
	agentOrig := map[string]string{}
	for _, r := range opts.AgentRenames {
		if r.From != "" && r.To != "" {
			agentOrig[r.To] = r.From
		}
	}
	profOrig := map[string]map[string]string{}
	for ag, list := range opts.ProfileRenames {
		m := map[string]string{}
		for _, r := range list {
			if r.From != "" && r.To != "" {
				m[r.To] = r.From
			}
		}
		profOrig[ag] = m
	}

	for _, name := range slices.Sorted(maps.Keys(oursAgents)) {
		a := oursAgents[name]
		if !a.IsRemoteACP() {
			continue
		}
		origName := name
		if from, ok := agentOrig[name]; ok {
			origName = from
		}
		baseA, hadBase := baseAgents[origName]
		baseWasRemote := hadBase && baseA.IsRemoteACP()

		// 1) Agent-level sandbox confinement check.
		baseUnconfinablePreExisting := baseWasRemote && !baseA.Confinable("") &&
			strings.TrimSpace(baseA.Sandbox) == strings.TrimSpace(a.Sandbox)
		if !a.Confinable("") && !baseUnconfinablePreExisting {
			return fmt.Errorf(T("%s: %v"), name, agentspec.ErrSandboxEndpoint)
		}

		// 2) Agent-level secret: env refs check.
		if refs := secretref.Refs(a.Env); len(refs) > 0 {
			var baseRefs map[string]string
			if baseWasRemote {
				baseRefs = secretref.Refs(baseA.Env)
			}
			if !baseWasRemote || !maps.Equal(refs, baseRefs) {
				return fmt.Errorf(T("%s: secret references require a local command and cannot be used with endpoint-only ACP agents"), name)
			}
		}

		// 3) Profile-level sandbox confinement and secret: env refs checks.
		for _, p := range a.Profiles {
			origProfName := p.Name
			if from, ok := profOrig[name][p.Name]; ok {
				origProfName = from
			}
			baseProf, hadBaseProf := baseA.Profile(origProfName)

			if !a.Confinable(p.Name) {
				var preExisting bool
				if strings.TrimSpace(p.Sandbox) == "" {
					// Inheriting a pre-existing base sandbox violation.
					preExisting = baseUnconfinablePreExisting
				} else {
					preExisting = baseWasRemote && hadBaseProf &&
						!baseA.Confinable(origProfName) &&
						strings.TrimSpace(baseProf.Sandbox) == strings.TrimSpace(p.Sandbox)
				}
				if !preExisting {
					return fmt.Errorf(T("%s:%s: %v"), name, p.Name, agentspec.ErrSandboxEndpoint)
				}
			}

			if pRefs := secretref.Refs(p.Env); len(pRefs) > 0 {
				var basePRefs map[string]string
				if baseWasRemote && hadBaseProf {
					basePRefs = secretref.Refs(baseProf.Env)
				}
				if !baseWasRemote || !hadBaseProf || !maps.Equal(pRefs, basePRefs) {
					return fmt.Errorf(T("%s:%s: secret references require a local command and cannot be used with endpoint-only ACP agents"), name, p.Name)
				}
			}
		}
	}
	return nil
}

func parseEnvLocalized(s string) (map[string]string, error) {
	env, err := agentspec.ParseEnv(s)
	if err == nil {
		return env, nil
	}
	if perr, ok := errors.AsType[*agentspec.EnvParseError](err); ok {
		if perr.Unclosed != 0 {
			return nil, fmt.Errorf(T("line %d: unterminated %c quote"), perr.Line, perr.Unclosed)
		}
		return nil, fmt.Errorf(T("line %d: write it as NAME=value"), perr.Line)
	}
	return nil, err
}

// targetLabel shows a launch target as the pickers and tabs name it.
func targetLabel(target string) string {
	agent, profile := agentspec.SplitTarget(target)
	if profile == "" {
		return agent
	}
	return agent + " · " + profile
}

// sessionTitle is the title a session displays: Name > AutoTitle > Title > label.
func sessionTitle(s *protocol.SessionInfo, title string) string {
	if s.GetName() != "" {
		return s.GetName()
	}
	if s.GetAutoTitle() != "" {
		return s.GetAutoTitle()
	}
	if title != "" {
		return title
	}
	return sessionLabel(s)
}

func sessionLabel(s *protocol.SessionInfo) string {
	return targetLabel(agentspec.Target(s.GetAgent(), s.GetProfile()))
}

// nodeTargets are what can be launched on a node: what it advertises, or,
// for a daemon too old to, this node's own agents.
func nodeTargets(nodes []*protocol.Node, nodeID string, local []string) []string {
	for _, n := range nodes {
		if n.GetId() != nodeID || len(n.GetAgents()) == 0 {
			continue
		}
		var out []string
		for _, a := range n.GetAgents() {
			out = append(out, a.GetName())
			for _, p := range a.GetProfiles() {
				out = append(out, agentspec.Target(a.GetName(), p))
			}
		}
		return out
	}
	return local
}

// nodeInfoIn finds nodeID in conn.Self or nodes.
func nodeInfoIn(conn connState, nodes []*protocol.Node, nodeID string) *protocol.Node {
	if nodeID == "" || conn.Self.GetId() == nodeID {
		return conn.Self
	}
	for _, n := range nodes {
		if n.GetId() == nodeID {
			return n
		}
	}
	return nil
}

// nodeAgentLaunchCaps resolves node-level AgentInfo launch capability bits
// (bits 12..16: CapLaunchFastFlag..CapNoToolsOneShot) for agentName on nodeID.
// When nodeID supports RevisionProviderParity (>= 77), it uses that node's
// advertised AgentInfo.Caps as authoritative (falling back to local registry
// only for uninstalled/unoffered local built-in drafts on self). Legacy (< 77)
// or disconnected nodes fall back to local registry.Lookup.
func nodeAgentLaunchCaps(conn connState, nodes []*protocol.Node, nodeID, agentName string) uint32 {
	if nodeID == "" {
		nodeID = conn.Self.GetId()
	}
	if nodeID != "" && nodeSupportsRevision(conn, nodes, nodeID, protocol.RevisionProviderParity) {
		if n := nodeInfoIn(conn, nodes, nodeID); n != nil {
			for _, ag := range n.GetAgents() {
				if ag.GetName() == agentName {
					return ag.GetCaps()
				}
			}
			// Remote >= 77 node does not advertise agentName: never guess from local registry.
			if conn.Self.GetId() != nodeID {
				return 0
			}
		}
	}
	if e, ok := registry.Lookup(agentName); ok {
		return agent.LaunchCaps(e.Driver)
	}
	return 0
}

func nodeTargetsFor(conn connState, nodes []*protocol.Node, nodeID string, local []string) []string {
	if n := nodeInfoIn(conn, nodes, nodeID); n != nil && len(n.GetAgents()) > 0 {
		out := make([]string, 0, len(n.GetAgents()))
		for _, a := range n.GetAgents() {
			out = append(out, a.GetName())
			for _, p := range a.GetProfiles() {
				out = append(out, agentspec.Target(a.GetName(), p))
			}
		}
		return out
	}
	return nodeTargets(nodes, nodeID, local)
}

// nodeOneShotTargets returns the agent/profile targets offered on nodeID for
// one-shot prompts. When noTools is true on a RevisionProviderParity (>= 77)
// node, only agents advertising CapNoToolsOneShot are included; normal
// one-shot and session pickers (noTools == false) remain unrestricted.
func nodeOneShotTargets(conn connState, nodes []*protocol.Node, nodeID string, local []string, noTools bool) []string {
	if nodeID == "" {
		nodeID = conn.Self.GetId()
	}
	targets := sessionAgentTargets(nodeTargetsFor(conn, nodes, nodeID, local))
	if !noTools {
		return targets
	}
	parity := nodeID != "" && nodeSupportsRevision(conn, nodes, nodeID, protocol.RevisionProviderParity)
	out := make([]string, 0, len(targets))
	for _, t := range targets {
		ag, _ := agentspec.SplitTarget(t)
		if parity {
			if nodeAgentLaunchCaps(conn, nodes, nodeID, ag)&protocol.CapNoToolsOneShot != 0 {
				out = append(out, t)
			}
			continue
		}
		if nt, ok := registry.As[agent.NoToolsOneShot](ag); ok && nt.SupportsNoToolsOneShot() {
			out = append(out, t)
		}
	}
	return out
}

// draftAgentLaunchCaps resolves native launch capability bits for agentName
// while editing conn.Self in Settings -> Agents. It inspects the current
// unsaved draft row (Protocol and Command) first so switching to ACP or typing
// a custom wrapper Command hides native launch toggles reactively before save.
func draftAgentLaunchCaps(conn connState, nodes []*protocol.Node, rows []agentDraft, agentName string) uint32 {
	for i := range rows {
		r := rows[i]
		if r.IsProfile || r.Agent != agentName {
			continue
		}
		if r.Protocol == agentspec.ProtocolACP {
			return 0
		}
		if strings.TrimSpace(r.Command) != "" {
			cmd, err := agentspec.SplitArgs(r.Command)
			if err != nil || len(cmd) == 0 {
				return 0
			}
			if _, isBuiltin := registry.Lookup(agentName); isBuiltin {
				if _, native := registry.Native(agentName, cmd[0]); !native {
					return 0
				}
			}
		}
		break
	}
	return nodeAgentLaunchCaps(conn, nodes, conn.Self.GetId(), agentName)
}

// Editing ---------------------------------------------------------------------

// agentField binds one field of the draft row id.
func (m *model) agentField(id int, f func(*agentDraft) *string) ggui.Binding[string] {
	return ggui.Bind(func(read ggui.Read) string {
		for _, r := range read.Get(m.settings.AgentDraft) {
			if r.ID == id {
				return *f(&r)
			}
		}
		return ""
	}, func(turn ggui.UI, v string) {
		rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
		for i := range rows {
			if rows[i].ID == id {
				*f(&rows[i]) = v
			}
		}
		turn.Set(m.settings.AgentDraft, rows)
	})
}

func (m *model) agentBoolField(id int, f func(*agentDraft) *bool) ggui.Binding[bool] {
	return ggui.Bind(func(read ggui.Read) bool {
		for _, r := range read.Get(m.settings.AgentDraft) {
			if r.ID == id {
				return *f(&r)
			}
		}
		return false
	}, func(turn ggui.UI, v bool) {
		rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
		for i := range rows {
			if rows[i].ID == id {
				*f(&rows[i]) = v
			}
		}
		turn.Set(m.settings.AgentDraft, rows)
	})
}

func (d *agentDraft) setOmpProtocol(mode string) error {
	command, err := agentspec.SplitArgs(d.Command)
	if err != nil {
		return err
	}
	wantACP := mode == agentspec.ProtocolACP
	if wantACP && normDraftACPTransport(d.ACPTransport) != "" && len(command) == 0 {
		d.Protocol = mode
		return nil
	}
	if !wantACP && len(command) == 0 {
		d.Command = agentspec.JoinArgs(agentspec.Builtin["omp"])
		d.Protocol = mode
		return nil
	}
	if wantACP && len(command) == 0 {
		command = slices.Clone(agentspec.Builtin["omp"])
	}
	if len(command) > 0 {
		updated := agentspec.WithOMPACPSubcommand(command, wantACP)
		if !slices.Equal(updated, command) || (wantACP && strings.TrimSpace(d.Command) == "") {
			d.Command = agentspec.JoinArgs(updated)
		}
	}
	d.Protocol = mode
	return nil
}

func (m *model) nextAgentID() int {
	id := 0
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		id = max(id, r.ID)
	}
	return id + 1
}

// addProfile adds a profile to agent after its last one, named so it does
// not clash.
func (m *model) addProfile(agent string) {
	rows := slices.Clone(signal.Peek(m.settings.AgentDraft))
	at, taken := 0, map[string]bool{}
	for i, r := range rows {
		if r.Agent == agent {
			at = i + 1
			taken[r.Profile] = true
		}
	}
	name := "profile"
	for n := 2; taken[name]; n++ {
		name = "profile" + strconv.Itoa(n)
	}
	row := agentDraft{ID: m.nextAgentID(), Agent: agent, OrigAgent: agent, Profile: name, IsProfile: true, AllowAgent: true, AllowMetaPrompt: true}
	signal.Set(m.settings.AgentDraft, slices.Insert(rows, at, row))
}

// addAgent adds an agent the node can launch by name.
func (m *model) addAgent(name string) error {
	name = strings.TrimSpace(name)
	if !agentspec.ValidName(name) {
		return errors.New(T("an agent's name has no spaces or colons"))
	}
	rows := signal.Peek(m.settings.AgentDraft)
	if slices.ContainsFunc(rows, func(r agentDraft) bool { return strings.TrimSpace(r.Agent) == name }) {
		return fmt.Errorf(T("there is already an agent named %s"), name)
	}
	signal.Set(m.settings.AgentDraft, append(slices.Clone(rows), agentDraft{ID: m.nextAgentID(), Agent: name, Command: name, AllowAgent: true, AllowMetaPrompt: true}))
	return nil
}

// addACPPreset quick-adds a built-in ACP CLI preset (command, protocol,
// version preference, and OS-effective sandbox) to the draft.
func (m *model) addACPPreset(presetID string) (string, error) {
	preset, ok := agentspec.LookupACPPreset(presetID)
	if !ok {
		return "", fmt.Errorf(T("unknown ACP preset %s"), presetID)
	}
	rows := signal.Peek(m.settings.AgentDraft)
	if slices.ContainsFunc(rows, func(r agentDraft) bool { return strings.TrimSpace(r.Agent) == preset.ID }) {
		return "", fmt.Errorf(T("there is already an agent named %s"), preset.ID)
	}
	ag := preset.Agent()
	draft := agentDraft{
		ID:               m.nextAgentID(),
		Agent:            preset.ID,
		Command:          agentspec.JoinArgs(ag.Command),
		Sandbox:          strings.TrimSpace(ag.Sandbox),
		Protocol:         agentspec.ProtocolACP,
		ACPVersion:       normDraftACPVersion(preset.Version),
		ACPAllowFS:       preset.AllowFS,
		ACPAllowTerminal: preset.AllowTerminal,
		AllowAgent:       true,
		AllowMetaPrompt:  true,
	}
	signal.Set(m.settings.AgentDraft, append(slices.Clone(rows), draft))
	return preset.ID, nil
}

// removeAgentRow drops a profile, or an agent with its profiles.
func (m *model) removeAgentRow(id int) {
	rows := signal.Peek(m.settings.AgentDraft)
	i := slices.IndexFunc(rows, func(r agentDraft) bool { return r.ID == id })
	if i < 0 {
		return
	}
	gone := rows[i]
	signal.Set(m.settings.AgentDraft, slices.DeleteFunc(slices.Clone(rows), func(r agentDraft) bool {
		return r.ID == id || (!gone.IsProfile && r.Agent == gone.Agent)
	}))
}

// Page ------------------------------------------------------------------------

func agentSettings(m *model) ggui.Widget {
	// One agent unfolds at a time, by name, and stays so as rows come and
	// go; beside the list, on a wide page, the one open shows, or the
	// first while none is.
	open := ggui.State("")
	advancedOpen := ggui.State(map[int]bool{})
	shown := ggui.Derived(func(read ggui.Read) string {
		rows := read.Get(m.settings.AgentDraft)
		o := read.Get(open)
		if slices.ContainsFunc(rows, func(r agentDraft) bool { return !r.IsProfile && r.Agent == o }) {
			return o
		}
		for _, r := range rows {
			if !r.IsProfile {
				return r.Agent
			}
		}
		return ""
	})
	// The editors are rebuilt when rows come or go, not as their text is
	// typed, so a field keeps its focus.
	// An agent whose program is not installed moves to a card of its own,
	// below the ones that can start.
	shape := ggui.Derived(func(read ggui.Read) string {
		var b strings.Builder
		for _, r := range read.Get(m.settings.AgentDraft) {
			fmt.Fprintf(&b, "%d", r.ID)
			if !agentReady(r) {
				b.WriteByte('-')
			}
			b.WriteByte(',')
		}
		return b.String()
	})

	name := ggui.State("")
	note := ggui.State("")
	add := func() {
		n := strings.TrimSpace(signal.Peek(name))
		if err := m.addAgent(n); err != nil {
			signal.Set(note, err.Error())
			return
		}
		signal.Set(name, "")
		signal.Set(note, "")
		signal.Set(open, n)
	}
	addAgent := func(compact bool) ggui.Widget {
		return card(
			addField(T("Add an agent"), T("Any program that runs in a terminal, by a name sessions start it with."),
				"name", T("New agent name"), name, note, add, compact),
		)
	}
	acpPresets := func() ggui.Widget {
		mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
		rows := signal.Peek(m.settings.AgentDraft)
		presets := agentspec.ACPPresets()
		items := make([]ggui.Widget, 0, len(presets)*2+1)
		items = append(items, widget.Box(widget.Column(
			widget.Text(T("ACP presets")).Size(13).Weight(ggui.WeightMedium),
			muted(widget.Text(T("Quick-add well-known ACP CLIs with their recommended command, version, and sandbox settings.")).Size(11.5)),
		).Gap(2).Stretch()).Pad(10, 14, 6, 14))
		for _, p := range presets {
			preset := p
			already := slices.ContainsFunc(rows, func(r agentDraft) bool {
				return !r.IsProfile && strings.TrimSpace(r.Agent) == preset.ID
			})
			titleRow := []ggui.Widget{
				widget.Text(preset.Label).Size(12.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis(),
			}
			if preset.Installed() {
				titleRow = append(titleRow,
					widget.Box(widget.Text(T("Installed")).Size(10.5).Color(skin.Muted)).
						Fill(skin.Surface2).Radius(999).Pad(1, 7),
				)
			}
			var action ggui.Widget
			if already {
				action = muted(widget.Text(T("Already added")).Size(11.5).NoWrap())
			} else {
				action = ui.Button(T("Add"), func(turn ggui.UI) {
					added, err := m.addACPPreset(preset.ID)
					if err != nil {
						turn.Set(note, err.Error())
						return
					}
					turn.Set(note, "")
					turn.Set(open, added)
				}).Outline().Pad(4, 10).Radius(6).Name(Tf("Add %s preset", preset.ID))
			}
			items = append(items,
				hline(),
				widget.Box(widget.Row(
					widget.Expanded(widget.Column(
						widget.Row(titleRow...).Gap(6).Align(widget.AlignCenter),
						muted(widget.Text(agentspec.JoinArgs(preset.Command)).Size(11.5).Style(mono).NoWrap().Ellipsis()),
					).Gap(2).Stretch()),
					action,
				).Gap(10).Align(widget.AlignCenter)).Pad(8, 14),
			)
		}
		return card(items...)
	}

	agents := ggui.Remount(shape, func(ggui.Build, string) ggui.Widget {
		groups := agentDraftGroups(signal.Peek(m.settings.AgentDraft))
		list := func(inline bool) ggui.Widget {
			var ready, missing []ggui.Widget
			for _, g := range groups {
				item := agentItem(m, open, shown, advancedOpen, g.agent, g.profiles, inline)
				if agentReady(g.agent) {
					ready = append(ready, item)
				} else {
					missing = append(missing, item)
				}
			}
			var out []ggui.Widget
			if len(ready) > 0 {
				out = append(out, card(ready...))
			}
			if len(missing) > 0 {
				out = append(out, section(T("Not installed"), card(missing...)))
			}
			return widget.Column(append(out, addAgent(!inline), acpPresets())...).Gap(pick[float64](inline, pageGap, 20)).Stretch()
		}
		detail := ggui.Remount(shown, func(_ ggui.Build, name string) ggui.Widget {
			for _, g := range groups {
				if g.agent.Agent == name {
					return agentDetailWithState(m, g.agent, g.profiles, advancedOpen)
				}
			}
			return widget.EmptyBox()
		})
		return listBeside(list(false), detail, list(true))
	})

	return listPage(T("Agents"), T("The programs a session can start on this node, the flags and environment each starts with, and profiles: named variations of an agent, such as claude on another model or account. A session picks one as agent:profile. Changes apply to the next session started."),
		// What waits for approval goes first, a gap of its own under it,
		// so that the page keeps its spacing while nothing does.
		widget.Column(heldSecretsCard(m), isolateHomeCard(m)).Stretch(),
		builtinMCPCard(m),
		agentSyncCard(m),
		agents,
		handoffBudgetCard(m),
		saveBar(m),
	)
}

func agentSyncCard(m *model) ggui.Widget {
	return card(row(
		T("Sync agents across nodes"),
		T("Share agent profiles, MCP servers, customized skills and meta prompts with mutually trusted nodes. Environment variables stay on each node."),
		ui.Switch(signal.Bind(signal.Getter(m.settings.AgentSync), m.setAgentSync), "").Name(T("Sync agents across nodes")).
			BindDisabled(ggui.Not(m.settings.WorkspaceSync)),
	))
}

var agentMCPModeOptions = []string{
	agentspec.MCPModeTools,
	agentspec.MCPModeHybrid,
	agentspec.MCPModeCode,
}

func normDraftMCPMode(raw string) string {
	if norm, err := agentspec.NormalizeMCPMode(raw); err == nil {
		return norm
	}
	return strings.ToLower(strings.TrimSpace(raw))
}

func agentMCPModeLabel(mode string) string {
	switch mode {
	case agentspec.MCPModeTools:
		return T("Tools (default)")
	case agentspec.MCPModeHybrid:
		return T("Hybrid (Tools + Code Mode)")
	case agentspec.MCPModeCode:
		return T("Code Mode")
	default:
		return mode
	}
}

func (m *model) setAgentMCPMode(mode string) {
	norm, err := agentspec.NormalizeMCPMode(mode)
	if err != nil || norm == "" {
		norm = agentspec.MCPModeTools
	}
	res, err := config.Edit(config.EditOptions{Fallback: m.cfg, Base: m.cfg}, func(doc *config.Document) (config.MergeReport, error) {
		doc.Config.AgentMCPMode = norm
		doc.MarkSection("agent_mcp_mode")
		return config.MergeReport{}, nil
	})
	if err != nil {
		if m.toaster != nil {
			m.toaster.Push(ui.Toast(T("Could not save settings"), fmt.Sprintf("%v", err)).Destructive())
		}
		return
	}
	m.applyImmediateSave(res)
	if res.Changed && m.link != nil {
		m.link.pollNow()
	}
}

func builtinMCPCard(m *model) ggui.Widget {
	on := ggui.Bind(func(read ggui.Read) bool {
		return read.Get(m.ext.MCPServers)["mako"].On()
	}, func(turn ggui.UI, v bool) {
		m.setMCPServerEnabled("mako", v)
	})
	modeBind := ggui.Bind(func(read ggui.Read) string {
		return agentspec.EffectiveMCPMode(read.Get(m.settings.AgentMCPMode), "", "")
	}, func(_ ggui.UI, v string) {
		m.setAgentMCPMode(v)
	})
	mcpDisabled := ggui.Derived(func(read ggui.Read) bool {
		return !read.Get(m.ext.MCPServers)["mako"].On()
	})
	return card(
		row(
			T("Built-in Mako MCP"),
			T("Give supported agents built-in tools to spawn teammates, exchange messages, show UI blocks and propose layouts. Changes apply immediately to running sessions unless a profile overrides MCP servers."),
			ui.Switch(on, "").Name(T("Built-in Mako MCP")),
		),
		row(
			T("Built-in Mako MCP mode"),
			T("Choose whether Mako exposes discrete MCP tools, both discrete tools and QuickJS Code Mode (hybrid), or only Code Mode (search_mako_api + run_mako_script) for lower token overhead and scripted multi-step workflows."),
			ui.Select(modeBind).Options(agentMCPModeOptions).Format(agentMCPModeLabel).Name(T("Built-in Mako MCP mode")).
				BindDisabled(mcpDisabled),
		),
	)
}

// agentEntry is an agent's row of the draft and its profiles' after it.
type agentEntry struct {
	agent    agentDraft
	profiles []agentDraft
}

// agentDraftGroups are the draft's agents, each with its profiles.
func agentDraftGroups(rows []agentDraft) []agentEntry {
	var out []agentEntry
	for i := 0; i < len(rows); {
		j := i + 1
		for j < len(rows) && rows[j].IsProfile && rows[j].Agent == rows[i].Agent {
			j++
		}
		out = append(out, agentEntry{rows[i], rows[i+1 : j]})
		i = j
	}
	return out
}

// agentItem is an agent's line in the list: its glyph, its name, summary of
// its profiles and mode, and whether it is offered. Inline, tapped, it unfolds
// its settings and its profile cards under it; otherwise it is the one shown
// beside the list.
func agentItem(m *model, open *ggui.StateValue[string], shown ggui.Readable[string], advancedOpen *ggui.StateValue[map[int]bool], a agentDraft, profiles []agentDraft, inline bool) ggui.Widget {
	name := a.Agent
	offered := agentOffered(m, a.ID, name)
	summary := ggui.Reactive(func() ggui.Widget {
		d := m.agentRow(a.ID)
		var parts []string
		if d.Protocol == agentspec.ProtocolACP {
			if draftIsRemoteACP(d) {
				parts = append(parts, "ACP", acpTransportBadge(d.ACPTransport))
				if ep := redactEndpointForDisplay(d.ACPEndpoint); ep != "" {
					parts = append(parts, ep)
				}
			} else {
				parts = append(parts, "ACP")
			}
		}
		if d.Model != "" {
			parts = append(parts, modelName(d.Model))
		}
		if d.Fast == "on" {
			parts = append(parts, T("Fast mode"))
		}
		if d.Permission != "" {
			parts = append(parts, permissionOptionLabel(d.Permission, false))
		}
		if d.Sandbox == agentspec.SandboxWorkspace || d.Sandbox == agentspec.SandboxWorkspaceSSH {
			parts = append(parts, T("Sandboxed"))
		}
		if n := m.profileCount(name); n > 0 {
			parts = append(parts, Tf("%d profiles", n))
		}
		if len(parts) == 0 {
			if args := strings.TrimSpace(d.Args); args != "" {
				parts = append(parts, args)
			}
		}
		return widget.Text(strings.Join(parts, " · ")).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()
	})
	label := []ggui.Widget{
		agentGlyph(name, skin.Muted).Size(15),
		widget.Text(name).Size(13.5).Weight(ggui.WeightMedium).NoWrap(),
		widget.Expanded(summary),
	}
	if !inline {
		chosen := ggui.Map(shown, func(s string) bool { return s == name })
		return widget.Box(widget.Row(
			widget.Expanded(listItem(widget.Row(label...).Gap(10).Align(widget.AlignCenter), chosen, func() { signal.Set(open, name) }, Tf("%s settings", name))),
			offered,
		).Gap(10).Align(widget.AlignCenter)).Pad(4, 8)
	}
	isOpen := ggui.Map(open, func(o string) bool { return o == name })
	head := widget.Row(
		widget.Expanded(ui.ButtonWith(widget.Row(append(label, chevron(isOpen, 13, skin.ExtraMuted))...).Gap(10).Align(widget.AlignCenter),
			func(turn ggui.UI) { turn.Set(open, pick(turn.Peek(open) == name, "", name)) }).
			Ghost().Pad(8, 10).Radius(7).Name(Tf("%s settings", name))),
		offered,
	).Gap(10).Align(widget.AlignCenter)
	return widget.Box(widget.Column(
		head,
		reveal(isOpen, func() ggui.Widget {
			return widget.Padding(agentEditorWithState(m, a, profiles, advancedOpen, false), 6, 10, 12, 24)
		}),
	).Stretch()).Pad(4, 8)
}

// agentDetail is the agent shown beside the list: a raised base-settings card
// followed by separated cards for each profile.
func agentDetail(m *model, a agentDraft, profiles []agentDraft) ggui.Widget {
	return agentDetailWithState(m, a, profiles, nil)
}

func agentDetailWithState(m *model, a agentDraft, profiles []agentDraft, advancedOpen *ggui.StateValue[map[int]bool]) ggui.Widget {
	return agentEditorWithState(m, a, profiles, advancedOpen, true)
}

// agentEditor renders an agent's base settings card followed by its separated
// per-profile cards.
func agentEditor(m *model, a agentDraft, profiles []agentDraft) ggui.Widget {
	return agentEditorWithState(m, a, profiles, nil, false)
}

func agentEditorWithState(m *model, a agentDraft, profiles []agentDraft, advancedOpen *ggui.StateValue[map[int]bool], wide bool) ggui.Widget {
	m.ensureAgentCatalog(a.Agent)
	_, builtin := agentspec.Builtin[a.Agent]
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}

	baseBody := agentBaseBody(m, a, mono, !builtin, advancedOpen)
	var baseCard ggui.Widget
	if wide {
		headItems := []ggui.Widget{
			agentGlyph(a.Agent, skin.Muted).Size(18),
			widget.Text(a.Agent).Size(16).Weight(ggui.WeightSemibold).NoWrap(),
			widget.Spacer(),
		}
		if !builtin {
			id := a.ID
			headItems = append(headItems, ui.Button(T("Remove agent"), func(ggui.UI) { m.removeAgentRow(id) }).Ghost().Name(Tf("Remove %s", a.Agent)))
		}
		baseCard = detailCard(widget.Row(headItems...).Gap(10).Align(widget.AlignCenter), baseBody)
	} else {
		if !builtin {
			id := a.ID
			baseBody = widget.Column(
				baseBody,
				widget.Row(widget.Spacer(), ui.Button(T("Remove agent"), func(ggui.UI) { m.removeAgentRow(id) }).Ghost().Name(Tf("Remove %s", a.Agent))),
			).Gap(10).Stretch()
		}
		baseCard = widget.Box(baseBody).Fill(skin.Surface0).Border(1, skin.Border).Radius(10).Pad(14, 16)
	}

	cards := []ggui.Widget{baseCard}

	// Profiles section header + separated per-profile cards.
	profileHeadItems := []ggui.Widget{
		widget.Text(T("Profiles")).Size(13).Weight(ggui.WeightSemibold).Color(skin.Muted),
	}
	if len(profiles) > 0 {
		profileHeadItems = append(profileHeadItems,
			widget.Box(widget.Text(strconv.Itoa(len(profiles))).Size(11).Color(skin.Muted)).
				Fill(skin.Surface2).Radius(999).Pad(1, 7),
		)
	}
	profileHeadItems = append(profileHeadItems,
		widget.Spacer(),
		ui.ButtonWith(widget.Row(icon("plus").Size(14), widget.Text(T("Add profile")).Size(12.5)).Gap(6),
			func(ggui.UI) { m.addProfile(a.Agent) }).Outline().Pad(5, 10).Radius(7).Name(Tf("Add %s profile", a.Agent)),
	)
	cards = append(cards, widget.Box(widget.Row(profileHeadItems...).Gap(8).Align(widget.AlignCenter)).Pad(4, 2, 0, 2))

	if len(profiles) == 0 {
		emptyFill := pick(wide, skin.Surface1, skin.Surface0)
		cards = append(cards, widget.Box(
			muted(widget.Text(T("No profiles yet. Add a profile to customize model, effort, permission, flags, or MCP servers.")).Size(12)),
		).Fill(emptyFill).Border(1, skin.Border).Radius(10).Pad(14, 16))
	} else {
		for _, p := range profiles {
			cards = append(cards, profileCardWithState(m, p, mono, advancedOpen, wide))
		}
	}

	return widget.Column(cards...).Gap(12).Stretch()
}

func agentBaseBody(m *model, a agentDraft, mono ggui.TextStyle, showCommand bool, advancedOpen *ggui.StateValue[map[int]bool]) ggui.Widget {
	var children []ggui.Widget
	agentName := a.Agent
	signInNote := ggui.Derived(func(read ggui.Read) string {
		for _, ag := range m.sessions.conn().Self.GetAgents() {
			if ag.GetName() == agentName {
				return ag.GetSignInNote()
			}
		}
		return ""
	})
	children = append(children, ggui.View(signInNote, func(note string) ggui.Widget {
		if note == "" {
			return widget.EmptyBox()
		}
		return widget.Box(widget.Row(
			icon("info").Size(14).Color(skin.Muted),
			widget.Expanded(widget.Column(
				widget.Text(T("Sign-in store")).Size(12).Weight(ggui.WeightMedium),
				muted(widget.Text(note).Size(11.5).Selectable()),
			).Gap(2).Stretch()),
		).Gap(8).Align(widget.AlignStart)).Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(8, 10)
	}))
	children = append(children, ggui.Reactive(func() ggui.Widget {
		d := m.agentRow(a.ID)
		spec, err := draftLaunchSpec(d)
		if err != nil || !spec.IsRemoteACP() || spec.ACP == nil {
			return widget.EmptyBox()
		}
		tBadge := acpTransportBadge(spec.ACP.Transport)
		ep := redactEndpointForDisplay(spec.ACP.Endpoint)
		locality := T("Remote endpoint")
		if spec.ACP.LocalEndpoint() {
			locality = T("Local endpoint")
		}
		return widget.Box(widget.Row(
			icon("info").Size(14).Color(skin.Muted),
			widget.Expanded(widget.Column(
				widget.Row(
					widget.Text(Tf("ACP · %s · %s", tBadge, ep)).Size(12).Weight(ggui.WeightMedium).Style(mono),
					widget.Spacer(),
					widget.Box(widget.Text(locality).Size(11).Color(skin.Muted)).Fill(skin.Surface2).Radius(999).Pad(1, 8),
				).Gap(8).Align(widget.AlignCenter),
				muted(widget.Text(T("Reached via endpoint (no local binary required)")).Size(11.5)),
			).Gap(3).Stretch()),
		).Gap(8).Align(widget.AlignStart)).Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(8, 10)
	}))
	syncConflict := ggui.Derived(func(read ggui.Read) string {
		self := m.sessions.conn().Self
		if msg := self.GetAgentSyncConflicts()[agentName]; msg != "" {
			return msg
		}
		for _, ag := range self.GetAgents() {
			if ag.GetName() == agentName {
				return ag.GetSyncConflict()
			}
		}
		return ""
	})
	children = append(children, ggui.View(syncConflict, func(msg string) ggui.Widget {
		if msg == "" {
			return widget.EmptyBox()
		}
		return widget.Box(widget.Row(
			icon("shield-alert").Size(14).Color(skin.DotWaiting),
			widget.Expanded(widget.Column(
				widget.Text(T("Sync conflict — local configuration kept")).Size(12).Weight(ggui.WeightMedium).Color(skin.DotWaiting),
				muted(widget.Text(msg).Size(11.5).Selectable()),
			).Gap(2).Stretch()),
		).Gap(8).Align(widget.AlignStart)).Fill(skin.Surface0).Border(1, skin.DotWaiting).Radius(8).Pad(8, 10)
	}))
	children = append(children,
		modelEffortPermissionRow(m, a, a.Agent, mono, false),
		fastModeSection(m, a.ID, a.Agent, a.Agent, false),
		claudeSettingsSection(m, a.ID, a.Agent, a.Agent, false),
		acpProtocolSection(m, a.ID, a.Agent, mono),
		sandboxSection(m, a.ID, a.Agent, false),
		mcpModeSection(m, a.ID, a.Agent, false),
		executionSwitches(m, a.ID, a.Agent, false),
		advancedOptionsSection(m, a, a.Agent, mono, false, showCommand, advancedOpen),
	)
	return widget.Column(children...).Gap(12).Stretch()
}

// compactField is a field under its label, its hint as the label's
// tooltip, for the list's unfolded agent.
func compactField(label, hint string, field ggui.Widget) ggui.Widget {
	return widget.Column(
		ui.Tooltip(widget.Text(label).Size(12).Color(skin.Muted), hint),
		field,
	).Gap(4).Stretch()
}

// agentRow is the draft's row id, its zero value once gone. Reactive.
func (m *model) agentRow(id int) agentDraft {
	for _, r := range signal.Get(m.settings.AgentDraft) {
		if r.ID == id {
			return r
		}
	}
	return agentDraft{}
}

// profileCount is how many profiles the draft gives agent. Reactive.
func (m *model) profileCount(agent string) int {
	n := 0
	for _, r := range signal.Get(m.settings.AgentDraft) {
		if r.IsProfile && r.Agent == agent {
			n++
		}
	}
	return n
}

// agentOffered is an agent's switch, whether new sessions can start it.
// Until the user sets it, it follows whether the program is installed, as
// its command now reads.
func agentOffered(m *model, id int, name string) ggui.Widget {
	installed := ggui.Derived(func(read ggui.Read) bool { return draftInstalled(m.agentRow(id)) })
	on := ggui.Bind(func(read ggui.Read) bool {
		switch m.agentRow(id).Enabled {
		case "on":
			return true
		case "off":
			return false
		}
		return read.Get(installed)
	}, func(turn ggui.UI, v bool) {
		rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
		for i := range rows {
			if rows[i].ID == id {
				rows[i].Enabled = pick(v, "on", "off")
			}
		}
		turn.Set(m.settings.AgentDraft, rows)
	})
	hint := T("Offered to start sessions with, in the new session dialog and beside the +.")
	return ui.Tooltip(ui.Switch(on, "").Name(Tf("Offer %s", name)), hint)
}

// agentReady reports whether the row r goes in the card of agents that
// can start: a profile goes with its agent.
func agentReady(r agentDraft) bool { return r.IsProfile || draftInstalled(r) }

// draftInstalled reports whether the agent row d can launch on this node:
// either its program is installed, or it is a valid endpoint-only ACP agent.
func draftInstalled(d agentDraft) bool {
	a, err := draftLaunchSpec(d)
	if err != nil {
		return false
	}
	return a.Installed()
}

// draftIsRemoteACP reports whether the agent row d is configured as an
// endpoint-only (non-stdio, no command) ACP agent.
func draftIsRemoteACP(d agentDraft) bool {
	a, err := draftLaunchSpec(d)
	if err != nil {
		return false
	}
	return a.IsRemoteACP()
}

// draftSandboxUnconfinable reports whether the agent or profile row id sets
// (or inherits) a sandbox that cannot confine an endpoint-only ACP agent.
func draftSandboxUnconfinable(rows []agentDraft, id int, isProfile bool) bool {
	var row, baseRow agentDraft
	for _, r := range rows {
		if r.ID == id {
			row = r
			break
		}
	}
	if row.ID == 0 {
		return false
	}
	if !isProfile {
		baseRow = row
	} else {
		for _, r := range rows {
			if !r.IsProfile && r.Agent == row.Agent {
				baseRow = r
				break
			}
		}
	}
	a, err := draftLaunchSpec(baseRow)
	if err != nil || !a.IsRemoteACP() {
		return false
	}
	if !isProfile {
		return !a.Confinable("")
	}
	profName := strings.TrimSpace(row.Profile)
	if profName == "" {
		profName = "__draft__"
	}
	a.Profiles = []agentspec.Profile{{
		Name:    profName,
		Sandbox: strings.TrimSpace(row.Sandbox),
	}}
	return !a.Confinable(profName)
}

// profileCard is a standalone separated card for one agent profile: its name
// and delete action in the header, description, a single row for Model /
// Effort / Permission (including YOLO), execution switches, MCP server
// selection, and a collapsible Advanced section for Flags (with Append /
// Overwrite mode) and Environment.
func profileCard(m *model, p agentDraft, mono ggui.TextStyle) ggui.Widget {
	return profileCardWithState(m, p, mono, nil, true)
}

func profileCardWithState(m *model, p agentDraft, mono ggui.TextStyle, advancedOpen *ggui.StateValue[map[int]bool], raised bool) ggui.Widget {
	id := p.ID
	target := p.Agent + ":" + p.Profile
	nameField := ui.TextField(m.agentField(id, func(d *agentDraft) *string { return &d.Profile })).
		Style(mono).Name(Tf("%s profile name", p.Agent))
	head := widget.Row(
		icon("layers").Size(14).Color(skin.Muted),
		muted(widget.Text(p.Agent+":").Size(13).Style(mono)),
		widget.Box(nameField).Width(180),
		widget.Spacer(),
		ui.ButtonWith(icon("trash-2").Size(14), func(ggui.UI) { m.removeAgentRow(id) }).Ghost().Pad(6).Radius(6).
			Name(Tf("Remove %s", target)),
	).Gap(8).Align(widget.AlignCenter)

	body := []ggui.Widget{
		compactField(T("Description"), T("Describe its specialties and when to choose it. Agents use this to select a profile when delegating work."),
			ui.TextField(m.agentField(id, func(d *agentDraft) *string { return &d.Description })).
				Multiline().Lines(2).Placeholder(T("For example: Reviews Go concurrency, cancellation and race conditions.")).
				Name(Tf("%s description", target))),
	}
	body = append(body,
		modelEffortPermissionRow(m, p, target, mono, true),
		fastModeSection(m, id, p.Agent, target, true),
		claudeSettingsSection(m, id, p.Agent, target, true),
		sandboxSection(m, id, target, true),
		mcpModeSection(m, id, target, true),
		executionSwitches(m, id, target, true),
		profileServers(m, id, target),
		advancedOptionsSection(m, p, target, mono, true, false, advancedOpen),
	)

	fill := pick(raised, skin.Surface1, skin.Surface0)
	return widget.Box(widget.Column(
		head,
		hline(),
		widget.Column(body...).Gap(12).Stretch(),
	).Gap(12).Stretch()).Fill(fill).Border(1, skin.Border).Radius(10).Pad(16, 20)
}

// advancedOptionsSection collapses Flags (with Append/Overwrite mode on
// profiles) and Environment behind a compact disclosure toggle.
func advancedOptionsSection(m *model, rowDraft agentDraft, target string, mono ggui.TextStyle, isProfile, showCommand bool, openMap *ggui.StateValue[map[int]bool]) ggui.Widget {
	id := rowDraft.ID
	var isOpen ggui.Readable[bool]
	var toggle func()
	if openMap != nil {
		isOpen = ggui.Map(openMap, func(cur map[int]bool) bool { return cur[id] })
		toggle = func() {
			next := maps.Clone(signal.Peek(openMap))
			if next == nil {
				next = map[int]bool{}
			}
			next[id] = !next[id]
			signal.Set(openMap, next)
		}
	} else {
		local := ggui.State(false)
		isOpen = local
		toggle = func() { signal.Set(local, !signal.Peek(local)) }
	}

	summary := ggui.Reactive(func() ggui.Widget {
		d := m.agentRow(id)
		var parts []string
		if isProfile && d.ReplaceArgs {
			parts = append(parts, Tf("Flags (%s)", T("Overwrite")))
		} else if strings.TrimSpace(d.Args) != "" {
			parts = append(parts, T("Flags"))
		}
		if strings.TrimSpace(d.Env) != "" {
			parts = append(parts, T("Environment"))
		}
		if len(parts) == 0 {
			return widget.EmptyBox()
		}
		return widget.Text(strings.Join(parts, " · ")).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()
	})

	head := ui.ButtonWith(widget.Row(
		icon("sliders-horizontal").Size(13).Color(skin.Muted),
		widget.Text(T("Advanced")).Size(12.5).Weight(ggui.WeightMedium).NoWrap(),
		widget.Expanded(summary),
		chevron(isOpen, 13, skin.ExtraMuted),
	).Gap(8).Align(widget.AlignCenter), signal.Action(toggle)).Ghost().Pad(9, 12).Radius(8).Name(Tf("%s advanced options", target))

	body := reveal(isOpen, func() ggui.Widget {
		var fields []ggui.Widget
		if !isProfile {
			cmdMode := ggui.Derived(func(read ggui.Read) string {
				d := m.agentRow(id)
				if d.Protocol == agentspec.ProtocolACP && normDraftACPTransport(d.ACPTransport) != "" {
					return "optional"
				}
				if showCommand {
					return "required"
				}
				return "hidden"
			})
			fields = append(fields, ggui.View(cmdMode, func(mode string) ggui.Widget {
				switch mode {
				case "optional":
					return compactField(
						T("Command"),
						T("Optional — leave empty to connect to an already-running endpoint."),
						ui.TextField(m.agentField(id, func(d *agentDraft) *string { return &d.Command })).
							Style(mono).Placeholder(T("Endpoint only (leave empty)")).Name(Tf("%s command", target)),
					)
				case "required":
					return compactField(
						T("Command"),
						T("The program and any arguments it always needs."),
						ui.TextField(m.agentField(id, func(d *agentDraft) *string { return &d.Command })).
							Style(mono).Name(Tf("%s command", target)),
					)
				default:
					return widget.EmptyBox()
				}
			}))
		}

		flagsInput := ui.TextField(m.agentField(id, func(d *agentDraft) *string { return &d.Args })).
			Style(mono).Placeholder("--flag value").Name(Tf("%s flags", target))
		if isProfile {
			flagsMode := ggui.Bind(func(read ggui.Read) string {
				if m.agentRow(id).ReplaceArgs {
					return "overwrite"
				}
				return "append"
			}, func(turn ggui.UI, v string) {
				rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
				for i := range rows {
					if rows[i].ID == id {
						rows[i].ReplaceArgs = v == "overwrite"
					}
				}
				turn.Set(m.settings.AgentDraft, rows)
			})
			modeToggle := ui.ToggleGroup(flagsMode).Options([]string{"append", "overwrite"}).
				Format(func(v string) string {
					if v == "overwrite" {
						return T("Overwrite")
					}
					return T("Append")
				}).Name(Tf("%s flags mode", target))
			flagsHint := ggui.Reactive(func() ggui.Widget {
				hint := T("Added after the agent's own.")
				if m.agentRow(id).ReplaceArgs {
					hint = T("Replaces the agent's base flags instead of appending to them.")
				}
				return muted(widget.Text(hint).Size(11.5))
			})
			fields = append(fields, widget.Column(
				widget.Row(
					widget.Text(T("Flags")).Size(12).Color(skin.Muted),
					widget.Spacer(),
					modeToggle,
				).Gap(8).Align(widget.AlignCenter),
				flagsInput,
				flagsHint,
			).Gap(5).Stretch())
		} else {
			fields = append(fields, compactField(T("Flags"), T("Added to every session of it, before a profile's. Quote as in a shell."), flagsInput))
		}

		envHint := T("One per line as NAME=value, added to the daemon's. $NAME, ${NAME} and a leading ~ expand when a session starts; $$ is a $.")
		if isProfile {
			envHint = T("NAME=value lines over the agent's own, which $NAME reads.")
		}
		fields = append(fields, compactField(T("Environment"), envHint,
			ui.TextField(m.agentField(id, func(d *agentDraft) *string { return &d.Env })).
				Multiline().Lines(2).Style(mono).Name(Tf("%s environment", target))))

		return widget.Column(
			hline(),
			widget.Box(widget.Column(fields...).Gap(10).Stretch()).Pad(10, 12, 12, 12),
		).Stretch()
	})

	return widget.Box(widget.Column(head, body).Stretch()).
		Fill(skin.Surface0).Border(1, skin.Border).Radius(8)
}

func fastModeSection(m *model, id int, agentName, target string, isProfile bool) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		caps := draftAgentLaunchCaps(m.sessions.conn(), m.sessions.nodes(), signal.Get(m.settings.AgentDraft), agentName)
		if caps&protocol.CapLaunchFastFlag == 0 {
			return widget.EmptyBox()
		}
		fastBind := m.agentField(id, func(d *agentDraft) *string { return &d.Fast })
		fastCtrl := ui.Select(fastBind).Options([]string{"", "on", "off"}).Format(func(s string) string {
			return fastOptionLabel(s, isProfile)
		}).Name(Tf("%s fast mode", target))
		row := widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("Fast mode")).Size(12.5).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Start sessions with fast mode enabled or disabled, over the agent's default.")).Size(11.5)),
			).Gap(2).Stretch()),
			widget.Box(fastCtrl).Width(164),
		).Gap(10).Align(widget.AlignCenter)
		return widget.Box(row).
			Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(10, 12)
	})
}

func claudeSettingsFromDraft(r agentDraft) agentspec.ClaudeSettings {
	return agentspec.ClaudeSettings{
		CommitSignature:  r.ClaudeCommitSignature,
		AgentsMDFallback: parseBoolOption(r.ClaudeAgentsMDFallback),
		AutoMemory:       parseBoolOption(r.ClaudeAutoMemory),
	}
}

func claudeOverrideOptionLabel(mode string) string {
	switch mode {
	case "on":
		return T("On")
	case "off":
		return T("Off")
	default:
		return T("Inherit from agent")
	}
}

func claudeSettingsSection(m *model, id int, agentName, target string, isProfile bool) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		caps := draftAgentLaunchCaps(m.sessions.conn(), m.sessions.nodes(), signal.Get(m.settings.AgentDraft), agentName)
		hasCommitSig := caps&protocol.CapCommitSignature != 0
		hasAgentsMD := caps&protocol.CapAgentsMDFallback != 0
		hasAutoMemory := caps&protocol.CapAutoMemory != 0
		if !hasCommitSig && !hasAgentsMD && !hasAutoMemory {
			return widget.EmptyBox()
		}
		items := []ggui.Widget{
			widget.Text(T("Claude settings")).Size(12).Weight(ggui.WeightSemibold).Color(skin.Muted),
			hline(),
		}
		if hasCommitSig {
			items = append(items, widget.Row(
				widget.Expanded(widget.Column(
					widget.Text(T("Commit signature")).Size(12.5).Weight(ggui.WeightMedium),
					muted(widget.Text(T("Include Claude's commit and PR attribution signatures (Co-Authored-By / Generated with Claude Code). Off by default.")).Size(11.5)),
				).Gap(2).Stretch()),
				ui.Switch(m.agentBoolField(id, func(d *agentDraft) *bool { return &d.ClaudeCommitSignature }), "").
					Name(Tf("%s commit signature", target)),
			).Gap(10).Align(widget.AlignCenter))
		}
		if hasAgentsMD {
			desc := T("Read AGENTS.md as project instructions when no CLAUDE.md is present. On by default.")
			var ctrl ggui.Widget
			if isProfile {
				desc = T("Read AGENTS.md as project instructions when no CLAUDE.md is present. Inherits from the agent by default.")
				ctrl = widget.Box(ui.Select(m.agentField(id, func(d *agentDraft) *string { return &d.ClaudeAgentsMDFallback })).
					Options([]string{"", "on", "off"}).Format(claudeOverrideOptionLabel).
					Name(Tf("%s AGENTS.md fallback", target))).Width(164)
			} else {
				bind := ggui.Bind(func(read ggui.Read) bool {
					return m.agentRow(id).ClaudeAgentsMDFallback != "off"
				}, func(turn ggui.UI, v bool) {
					rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
					for i := range rows {
						if rows[i].ID == id {
							rows[i].ClaudeAgentsMDFallback = pick(v, "", "off")
						}
					}
					turn.Set(m.settings.AgentDraft, rows)
				})
				ctrl = ui.Switch(bind, "").Name(Tf("%s AGENTS.md fallback", target))
			}
			items = append(items, widget.Row(
				widget.Expanded(widget.Column(
					widget.Text(T("AGENTS.md fallback")).Size(12.5).Weight(ggui.WeightMedium),
					muted(widget.Text(desc).Size(11.5)),
				).Gap(2).Stretch()),
				ctrl,
			).Gap(10).Align(widget.AlignCenter))
		}
		if hasAutoMemory {
			desc := T("Allow Claude to automatically save project memories across sessions. On by default.")
			var ctrl ggui.Widget
			if isProfile {
				desc = T("Allow Claude to automatically save project memories across sessions. Inherits from the agent by default.")
				ctrl = widget.Box(ui.Select(m.agentField(id, func(d *agentDraft) *string { return &d.ClaudeAutoMemory })).
					Options([]string{"", "on", "off"}).Format(claudeOverrideOptionLabel).
					Name(Tf("%s auto memory", target))).Width(164)
			} else {
				bind := ggui.Bind(func(read ggui.Read) bool {
					return m.agentRow(id).ClaudeAutoMemory != "off"
				}, func(turn ggui.UI, v bool) {
					rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
					for i := range rows {
						if rows[i].ID == id {
							rows[i].ClaudeAutoMemory = pick(v, "", "off")
						}
					}
					turn.Set(m.settings.AgentDraft, rows)
				})
				ctrl = ui.Switch(bind, "").Name(Tf("%s auto memory", target))
			}
			items = append(items, widget.Row(
				widget.Expanded(widget.Column(
					widget.Text(T("Auto memory")).Size(12.5).Weight(ggui.WeightMedium),
					muted(widget.Text(desc).Size(11.5)),
				).Gap(2).Stretch()),
				ctrl,
			).Gap(10).Align(widget.AlignCenter))
		}
		return widget.Box(widget.Column(items...).Gap(8).Stretch()).
			Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(10, 12)
	})
}

// acpProtocolSection selects the launch protocol and shows the ACP options
// when ACP is enabled.
func acpProtocolSection(m *model, id int, target string, mono ggui.TextStyle) ggui.Widget {
	var head ggui.Widget
	if target == "omp" {
		mode := ggui.Bind(func(read ggui.Read) string {
			return m.agentRow(id).Protocol
		}, func(turn ggui.UI, mode string) {
			rows := turn.Peek(m.settings.AgentDraft)
			for i, row := range rows {
				if row.ID != id {
					continue
				}
				if err := row.setOmpProtocol(mode); err != nil {
					turn.Set(m.settings.HostNote, Tf("%s, command: %v", target, err))
					return
				}
				next := slices.Clone(rows)
				next[i] = row
				turn.Set(m.settings.AgentDraft, next)
				return
			}
		})
		label := T("Protocol")
		protoSelect := ui.Select(mode).Options([]string{agentspec.ProtocolPTY, agentspec.ProtocolACP, agentspec.ProtocolOMPRPC}).
			Format(func(mode string) string {
				switch mode {
				case agentspec.ProtocolACP:
					return T("ACP (Agent Client Protocol)")
				case agentspec.ProtocolOMPRPC:
					return T("OMP native RPC")
				default:
					return T("Terminal (PTY)")
				}
			}).Name(Tf("%s protocol", target))
		head = widget.Row(
			widget.Shrinkable(hintedLabel(label, T("Applies to new OMP sessions. Existing sessions keep their protocol."))),
			widget.Spacer(),
			widget.Box(protoSelect).Width(200),
		).Gap(10).Align(widget.AlignCenter)
	} else {
		protoBind := ggui.Bind(func(read ggui.Read) string {
			return m.agentRow(id).Protocol
		}, func(turn ggui.UI, mode string) {
			rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
			for i := range rows {
				if rows[i].ID != id {
					continue
				}
				rows[i].Protocol = mode
				if mode != agentspec.ProtocolACP && strings.TrimSpace(rows[i].Command) == "" {
					if def, builtin := agentspec.Builtin[rows[i].Agent]; builtin {
						rows[i].Command = agentspec.JoinArgs(def)
					}
				}
				break
			}
			turn.Set(m.settings.AgentDraft, rows)
		})
		protoSelect := ui.Select(protoBind).Options([]string{agentspec.ProtocolPTY, agentspec.ProtocolACP}).Format(func(v string) string {
			if v == agentspec.ProtocolACP {
				return T("ACP (Agent Client Protocol)")
			}
			return T("Terminal (PTY)")
		}).Name(Tf("%s protocol", target))

		head = widget.Row(
			widget.Shrinkable(hintedLabel(T("Protocol"), T("How Mako talks to this agent: interactive terminal (PTY) or structured Agent Client Protocol (ACP) over stdio or an HTTP, WebSocket, or Unix endpoint."))),
			widget.Spacer(),
			widget.Box(protoSelect).Width(200),
		).Gap(10).Align(widget.AlignCenter)
	}

	isACP := ggui.Derived(func(read ggui.Read) bool {
		return m.agentRow(id).Protocol == agentspec.ProtocolACP
	})
	acpDetails := ggui.View(isACP, func(show bool) ggui.Widget {
		if !show {
			return widget.EmptyBox()
		}

		transportBind := ggui.Bind(func(read ggui.Read) string {
			return normDraftACPTransport(m.agentRow(id).ACPTransport)
		}, func(turn ggui.UI, v string) {
			t := normDraftACPTransport(v)
			rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
			for i := range rows {
				if rows[i].ID != id {
					continue
				}
				rows[i].ACPTransport = t
				if t == "" && strings.TrimSpace(rows[i].Command) == "" {
					if def, builtin := agentspec.Builtin[rows[i].Agent]; builtin {
						cmd := slices.Clone(def)
						if rows[i].Agent == "omp" {
							cmd = agentspec.WithOMPACPSubcommand(cmd, true)
						}
						rows[i].Command = agentspec.JoinArgs(cmd)
					}
				}
				break
			}
			turn.Set(m.settings.AgentDraft, rows)
		})
		transportSelect := ui.Select(transportBind).Options([]string{
			"",
			agentspec.ACPTransportHTTP,
			agentspec.ACPTransportWS,
			agentspec.ACPTransportUnix,
			agentspec.ACPTransportUnixHTTP,
		}).Format(acpTransportOptionLabel).Name(Tf("%s acp transport", target))

		transportRow := widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("ACP transport")).Size(12).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Connect over local stdio, or reach an HTTP, WebSocket, or Unix socket ACP endpoint.")).Size(11.5)),
			).Gap(2).Stretch()),
			widget.Box(transportSelect).Width(184),
		).Gap(10).Align(widget.AlignCenter)

		transportState := ggui.Derived(func(read ggui.Read) string {
			return normDraftACPTransport(m.agentRow(id).ACPTransport)
		})
		endpointSection := ggui.View(transportState, func(t string) ggui.Widget {
			if t == "" {
				return widget.EmptyBox()
			}
			endpointField := compactField(
				T("ACP endpoint"),
				T("Target URL or Unix socket path. Stays local to this node and is not synced across nodes."),
				ui.TextField(m.agentField(id, func(d *agentDraft) *string { return &d.ACPEndpoint })).
					Style(mono).Placeholder(acpEndpointPlaceholder(t)).Name(Tf("%s acp endpoint", target)),
			)
			cmdStatus := ggui.Reactive(func() ggui.Widget {
				d := m.agentRow(id)
				if strings.TrimSpace(d.Command) == "" {
					return muted(widget.Text(T("Endpoint only — no local command will be started.")).Size(11.5))
				}
				return widget.Row(
					widget.Expanded(muted(widget.Text(T("A local command is set. Clear it to connect endpoint-only.")).Size(11.5))),
					ui.Button(T("Endpoint only (clear command)"), func(turn ggui.UI) {
						rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
						for i := range rows {
							if rows[i].ID == id {
								rows[i].Command = ""
								break
							}
						}
						turn.Set(m.settings.AgentDraft, rows)
					}).Ghost().Pad(4, 8).Radius(6).Name(Tf("%s clear command", target)),
				).Gap(8).Align(widget.AlignCenter)
			})
			return widget.Column(endpointField, cmdStatus).Gap(6).Stretch()
		})

		verBind := m.agentField(id, func(d *agentDraft) *string { return &d.ACPVersion })
		verSelect := ui.Select(verBind).Options([]string{"", agentspec.ACPVersion2, agentspec.ACPVersion1}).Format(func(v string) string {
			switch v {
			case agentspec.ACPVersion2:
				return T("ACP v2")
			case agentspec.ACPVersion1:
				return T("ACP v1")
			default:
				return T("Auto (v2 → v1)")
			}
		}).Name(Tf("%s acp version", target))

		verRow := widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("ACP version")).Size(12).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Auto negotiates v2 and falls back to v1 automatically.")).Size(11.5)),
			).Gap(2).Stretch()),
			widget.Box(verSelect).Width(164),
		).Gap(10).Align(widget.AlignCenter)

		fsRow := widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("Allow client file access (v1)")).Size(12).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Handle ACP v1 fs/read_text_file and fs/write_text_file callbacks inside workspace roots, checked by Mako policies. Off by default.")).Size(11.5)),
			).Gap(2).Stretch()),
			ui.Switch(m.agentBoolField(id, func(d *agentDraft) *bool { return &d.ACPAllowFS }), "").
				Name(Tf("%s acp allow fs", target)),
		).Gap(10).Align(widget.AlignCenter)

		termRow := widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("Allow client terminals (v1)")).Size(12).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Handle ACP v1 terminal/* callbacks, wrapped in the session's workspace sandbox and checked by Mako policies. Off by default.")).Size(11.5)),
			).Gap(2).Stretch()),
			ui.Switch(m.agentBoolField(id, func(d *agentDraft) *bool { return &d.ACPAllowTerminal }), "").
				Name(Tf("%s acp allow terminal", target)),
		).Gap(10).Align(widget.AlignCenter)

		authRow := compactField(
			T("ACP auth method"),
			T("Optional authentication method ID advertised by the ACP agent during initialization."),
			ui.TextField(m.agentField(id, func(d *agentDraft) *string { return &d.ACPAuthMethod })).
				Style(mono).Placeholder(T("Optional")).Name(Tf("%s acp auth method", target)),
		)

		return widget.Column(
			hline(),
			transportRow,
			endpointSection,
			hline(),
			verRow,
			hline(),
			fsRow,
			hline(),
			termRow,
			hline(),
			authRow,
		).Gap(8).Stretch()
	})

	return widget.Box(widget.Column(head, acpDetails).Gap(8).Stretch()).
		Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(10, 12)
}

// sandboxOptionLabel names a Sandbox choice.
func sandboxOptionLabel(mode string, isProfile bool) string {
	switch mode {
	case "":
		if isProfile {
			return T("Inherit from agent")
		}
		return T("Off")
	case agentspec.SandboxOff:
		return T("Off")
	case agentspec.SandboxWorkspace:
		return T("Workspace")
	case agentspec.SandboxWorkspaceSSH:
		return T("Workspace with SSH agent")
	default:
		return mode
	}
}

// sandboxSection chooses the OS sandbox sessions run in.
func sandboxSection(m *model, id int, target string, isProfile bool) ggui.Widget {
	options := []string{"", agentspec.SandboxWorkspace, agentspec.SandboxWorkspaceSSH}
	if isProfile {
		options = append(options, agentspec.SandboxOff)
	}
	bind := m.agentField(id, func(d *agentDraft) *string { return &d.Sandbox })
	if v := signal.Peek(bind); v != "" && !slices.Contains(options, v) {
		options = append(options, v)
	}
	choose := ui.Select(bind).Options(options).Format(func(s string) string {
		return sandboxOptionLabel(s, isProfile)
	}).Name(Tf("%s sandbox", target))
	unconfinable := ggui.Derived(func(read ggui.Read) bool {
		return draftSandboxUnconfinable(read.Get(m.settings.AgentDraft), id, isProfile)
	})
	warnBanner := ggui.View(unconfinable, func(show bool) ggui.Widget {
		if !show {
			return widget.EmptyBox()
		}
		return widget.Box(widget.Row(
			icon("shield-alert").Size(14).Color(skin.DotWaiting),
			widget.Expanded(widget.Text(T("A sandbox cannot confine an endpoint-only ACP agent because Mako does not start a local process for it. Choose Off or add a local command.")).Size(11.5).Color(skin.DotWaiting)),
		).Gap(8).Align(widget.AlignStart)).Fill(skin.Surface1).Border(1, skin.DotWaiting).Radius(6).Pad(8, 10)
	})
	return widget.Box(widget.Column(
		widget.Row(
			widget.Shrinkable(hintedLabel(T("Workspace sandbox"), T("Run sessions in an OS sandbox that lets them write to their project but not to Mako's settings, git hooks, or agent settings, which would run code outside it. The agent keeps its own settings and sign-in for sandboxed sessions. With the SSH agent, sessions can also sign in to SSH hosts and push to git remotes over SSH, where what they run is outside the sandbox. A session keeps the sandbox it started in. macOS only: elsewhere, sandboxed sessions do not start."))),
			widget.Spacer(),
			widget.Box(choose).Width(156),
		).Gap(10).Align(widget.AlignCenter),
		warnBanner,
	).Gap(8).Stretch()).
		Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(10, 12)
}

// dashedUnderlined paints a subtle dashed rule beneath its child, signaling
// that hovering the label reveals a tooltip explanation.
type dashedUnderlined struct {
	child    ggui.Widget
	color    color.Color
	resolved color.Color
	childSz  ggui.Size
}

func (d *dashedUnderlined) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	d.resolved = ggui.ResolveColor(d.color, env)
	const underPad = 2.0
	inner := c
	if inner.MaxH < math.Inf(1) {
		inner.MaxH = max(inner.MaxH-underPad, 0)
	}
	inner.MinH = max(inner.MinH-underPad, 0)
	d.childSz = ggui.MeasureWidget(d.child, inner, env)
	return c.Constrain(ggui.Sz(d.childSz.W, d.childSz.H+underPad))
}

func (d *dashedUnderlined) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(d.child, ggui.Rct(r.Origin, d.childSz))
	const (
		dash = 3.0
		gap  = 2.0
	)
	y := r.Origin.Y + r.Size.H - 1
	endX := r.Origin.X + min(d.childSz.W, r.Size.W)
	for x := r.Origin.X; x < endX; x += dash + gap {
		w := min(dash, endX-x)
		dst.FillRect(ggui.Rct(ggui.Pt(x, y), ggui.Sz(w, 1)), d.resolved)
	}
}

// hintedLabel renders a compact setting title with a subtle dashed underline
// whose full explanation appears on hover.
func hintedLabel(label, hint string) ggui.Widget {
	text := widget.Text(label).Size(12.5).Weight(ggui.WeightMedium).NoWrap()
	if hint == "" {
		return text
	}
	return ui.Tooltip(surface.Widget(&dashedUnderlined{child: text, color: skin.ExtraMuted}), hint)
}

func hintedLabelMuted(label, hint string) ggui.Widget {
	text := widget.Text(label).Size(12).Color(skin.Muted).NoWrap()
	if hint == "" {
		return text
	}
	return ui.Tooltip(surface.Widget(&dashedUnderlined{child: text, color: skin.ExtraMuted}), hint)
}

func mcpModeOptionLabel(mode string, isProfile bool) string {
	switch mode {
	case "":
		if isProfile {
			return T("Inherit")
		}
		return T("Global")
	case agentspec.MCPModeTools:
		return T("Tools")
	case agentspec.MCPModeHybrid:
		return T("Hybrid")
	case agentspec.MCPModeCode:
		return T("Code")
	default:
		return mode
	}
}

func mcpModeSection(m *model, id int, target string, isProfile bool) ggui.Widget {
	options := []string{"", agentspec.MCPModeTools, agentspec.MCPModeHybrid, agentspec.MCPModeCode}
	bind := m.agentField(id, func(d *agentDraft) *string { return &d.MCPMode })
	if v := signal.Peek(bind); v != "" && !slices.Contains(options, v) {
		options = append(options, v)
	}
	choose := ui.ToggleGroup(bind).Options(options).Format(func(s string) string {
		return mcpModeOptionLabel(s, isProfile)
	}).Name(Tf("%s MCP mode", target))
	hint := T("Choose how Mako provides its built-in MCP tools to this agent's sessions. Global follows the global setting; Tools exposes discrete MCP tools; Hybrid exposes both tools and Code Mode; Code exposes only Code Mode (search_mako_api + run_mako_script).")
	if isProfile {
		hint = T("Choose how Mako provides its built-in MCP tools to this profile's sessions. Inherit follows the agent setting; Tools exposes discrete MCP tools; Hybrid exposes both tools and Code Mode; Code exposes only Code Mode (search_mako_api + run_mako_script).")
	}
	return widget.Box(widget.Row(
		widget.Shrinkable(hintedLabel(T("Mako tools"), hint)),
		widget.Spacer(),
		choose,
	).Gap(10).Align(widget.AlignCenter)).
		Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(10, 12)
}

func executionSwitches(m *model, id int, target string, isProfile bool) ggui.Widget {
	agentDesc := T("Let AI models discover and spawn this agent's default configuration via MCP.")
	metaDesc := T("Let meta prompts execute this agent's default configuration via mako.ask or mako.spawn.")
	if isProfile {
		agentDesc = T("Let AI models discover and spawn this profile via MCP.")
		metaDesc = T("Let meta prompts execute this profile via mako.ask or mako.spawn.")
	}
	agentItem := widget.Row(
		hintedLabelMuted(T("Agents / Models"), agentDesc),
		ui.Switch(m.agentBoolField(id, func(d *agentDraft) *bool { return &d.AllowAgent }), "").
			Name(Tf("%s allow agent spawning", target)),
	).Gap(8).Align(widget.AlignCenter)
	metaItem := widget.Row(
		hintedLabelMuted(T("Meta Prompts"), metaDesc),
		ui.Switch(m.agentBoolField(id, func(d *agentDraft) *bool { return &d.AllowMetaPrompt }), "").
			Name(Tf("%s allow meta prompts", target)),
	).Gap(8).Align(widget.AlignCenter)
	return widget.Box(widget.Row(
		widget.Text(T("Allow execution")).Size(12.5).Weight(ggui.WeightMedium).NoWrap(),
		widget.Spacer(),
		agentItem,
		widget.Box(vline()).Height(16),
		metaItem,
	).Gap(12).Align(widget.AlignCenter)).
		Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(10, 12)
}

// mcpServerIDs are the MCP servers this node has: the built-in mako server,
// installed extensions' servers, and those configured with a command, sorted.
func (m *model) mcpServerIDs() []string {
	ids := []string{"mako"}
	for _, e := range signal.Get(m.ext.Installed) {
		ids = append(ids, e.ContextServerIDs()...)
	}
	for id, s := range signal.Get(m.ext.MCPServers) {
		if s.Command != nil && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// profileServers chooses the MCP servers a profile's sessions get: every
// one enabled, or those ticked. It shows only when there are servers.
func profileServers(m *model, id int, name string) ggui.Widget {
	draft := func() agentDraft {
		for _, r := range signal.Peek(m.settings.AgentDraft) {
			if r.ID == id {
				return r
			}
		}
		return agentDraft{}
	}
	update := func(f func(*agentDraft)) {
		rows := slices.Clone(signal.Peek(m.settings.AgentDraft))
		for i := range rows {
			if rows[i].ID == id {
				f(&rows[i])
			}
		}
		signal.Set(m.settings.AgentDraft, rows)
	}
	return ggui.Reactive(func() ggui.Widget {
		signal.Get(m.settings.AgentDraft)
		d := draft()
		ids := m.mcpServerIDs()
		picked := lines(d.Servers)
		for _, p := range picked { // one since removed stays, to untick
			if !slices.Contains(ids, p) {
				ids = append(ids, p)
			}
		}
		if len(ids) == 0 {
			return widget.EmptyBox()
		}
		pick := ggui.Bind(func(read ggui.Read) bool { return draft().PickServers }, func(turn ggui.UI, v bool) {
			update(func(d *agentDraft) {
				d.PickServers = v
				if v && d.Servers == "" { // start from what it gets now
					var on []string
					servers := signal.Peek(m.ext.MCPServers)
					for _, s := range m.mcpServerIDs() {
						if servers[s].On() {
							on = append(on, s)
						}
					}
					d.Servers = strings.Join(on, "\n")
				}
			})
		})
		hint := T("Every MCP server enabled for this node.")
		if d.PickServers {
			hint = T("Only the servers ticked, even one turned off for the node.")
		}
		rows := []ggui.Widget{widget.Row(
			widget.Expanded(ui.Tooltip(widget.Text(T("Choose its MCP servers")).Size(12).Color(skin.Muted), hint)),
			ui.Switch(pick, "").Name(Tf("%s chooses its MCP servers", name)),
		).Gap(8).Align(widget.AlignCenter)}
		if d.PickServers {
			boxes := make([]ggui.Widget, 0, len(ids))
			for _, s := range ids {
				on := ggui.Bind(func(read ggui.Read) bool { return slices.Contains(lines(draft().Servers), s) }, func(turn ggui.UI, v bool) {
					update(func(d *agentDraft) {
						cur := slices.DeleteFunc(lines(d.Servers), func(x string) bool { return x == s })
						if v {
							cur = append(cur, s)
							slices.Sort(cur)
						}
						d.Servers = strings.Join(cur, "\n")
					})
				})
				boxes = append(boxes, ui.Checkbox(on, s))
			}
			rows = append(rows, widget.Column(boxes...).Gap(8).Stretch())
		}
		return widget.Column(rows...).Gap(8).Stretch()
	})
}

func equalCatalogMaps(a, b map[string][]*protocol.AgentModel) bool {
	return maps.EqualFunc(a, b, func(xs, ys []*protocol.AgentModel) bool {
		return slices.EqualFunc(xs, ys, func(x, y *protocol.AgentModel) bool { return proto.Equal(x, y) })
	})
}

func (m *model) isConfiguredACP(agentName string) bool {
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if !r.IsProfile && r.Agent == agentName {
			return r.Protocol == agentspec.ProtocolACP
		}
	}
	return agentspec.IsACP(agentName, m.cfg.Agents)
}

func (m *model) ensureAgentCatalog(agentName string) {
	if agentName == "" {
		return
	}
	if len(signal.Peek(m.settings.AgentCatalogs)[agentName]) > 0 {
		return
	}
	if m.settings.catalogAskedFor(agentName) {
		return
	}
	isACP := m.isConfiguredACP(agentName)
	if isACP {
		// Wait until a newly drafted ACP agent is saved in config before marking
		// catalogAsked, otherwise the daemon returns empty before save and the
		// saved agent would never be queried afterwards.
		if !agentspec.IsACP(agentName, m.cfg.Agents) {
			return
		}
	} else {
		entry, ok := registry.Lookup(agentName)
		if !ok {
			return
		}
		if _, hasCat := entry.Driver.(agent.ModelCatalog); !hasCat {
			if _, hasModels := entry.Driver.(agent.Models); !hasModels {
				return
			}
		}
	}
	m.settings.markCatalogAsked(agentName)
	m.loadAgentCatalog(agentName, false)
}

func (m *model) loadAgentCatalog(agentName string, refresh bool) {
	if agentName == "" {
		return
	}
	reqGen := m.settings.catalogGenFor(agentName)
	m.settings.markCatalogAsked(agentName)
	if refresh {
		m.setCatalogLoading(agentName, true)
	}
	linked := m.link != nil && m.link.isLinked()
	cfgAgents := maps.Clone(m.cfg.Agents)
	isACP := m.isConfiguredACP(agentName)
	isolate := signal.Peek(m.settings.IsolateHome)
	signal.Async(func() ([]*protocol.AgentModel, error) {
		// Longer than the daemon's 15s ACP catalog probe timeout so slow CLIs
		// (npx/uvx first run) finish cleanly without racing the GUI deadline.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if linked {
			c, err := m.link.client(ctx)
			if err == nil {
				res, err := c.ListAgentModels(ctx, &protocol.ListAgentModels{Agent: agentName, Refresh: refresh})
				if err == nil {
					return res.GetModels(), nil
				}
				if isACP {
					return nil, err
				}
			} else if isACP {
				return nil, err
			}
		}
		return localAgentCatalog(ctx, agentName, isolate, cfgAgents, refresh)
	}, func(models []*protocol.AgentModel, err error) {
		if m.settings.catalogGenFor(agentName) != reqGen {
			return
		}
		if refresh {
			m.setCatalogLoading(agentName, false)
		}
		if err != nil {
			if refresh {
				m.toaster.Push(ui.Toast(Tf("Could not load %s models", agentName), err.Error()).Destructive())
			}
			return
		}
		signal.Update(m.settings.AgentCatalogs, func(prev map[string][]*protocol.AgentModel) map[string][]*protocol.AgentModel {
			next := maps.Clone(prev)
			if next == nil {
				next = map[string][]*protocol.AgentModel{}
			}
			next[agentName] = models
			return next
		})
	})
}

func (m *model) setCatalogLoading(agentName string, loading bool) {
	signal.Update(m.settings.AgentCatalogLoading, func(prev map[string]bool) map[string]bool {
		next := maps.Clone(prev)
		if next == nil {
			next = map[string]bool{}
		}
		if loading {
			next[agentName] = true
		} else {
			delete(next, agentName)
		}
		return next
	})
}

var (
	localAgentCatalogMu   sync.RWMutex
	localAgentCatalogHook func(ctx context.Context, agentName string, isolate bool, configured map[string]agentspec.Agent, refresh bool) ([]*protocol.AgentModel, error)
)

func setLocalAgentCatalogHook(fn func(ctx context.Context, agentName string, isolate bool, configured map[string]agentspec.Agent, refresh bool) ([]*protocol.AgentModel, error)) func(ctx context.Context, agentName string, isolate bool, configured map[string]agentspec.Agent, refresh bool) ([]*protocol.AgentModel, error) {
	localAgentCatalogMu.Lock()
	prev := localAgentCatalogHook
	localAgentCatalogHook = fn
	localAgentCatalogMu.Unlock()
	return prev
}

// loadLocalACPCatalog reads the on-disk ACP model catalog for agentName from
// dir using the same shared acp.CatalogCacheKey and TTLs as the daemon.
// Fails closed whenever launch resolution fails or keys do not match.
func loadLocalACPCatalog(dir, agentName string, isolate bool, configured map[string]agentspec.Agent) ([]*protocol.AgentModel, bool) {
	if dir == "" || agentName == "" {
		return nil, false
	}
	launch, err := agentspec.ResolveWith(agentName, "", nil, nil, agentspec.ResolveOptions{}, configured)
	if err != nil || !launch.IsACP() {
		return nil, false
	}
	cacheKey := acp.CatalogCacheKey(acp.CatalogKeyInput{
		Command:     launch.Command,
		ACP:         launch.ACP,
		Sandbox:     launch.Sandbox,
		Env:         launch.Env,
		IsolateHome: isolate,
	})
	cached, ok := acp.LoadCatalogWithEmptyTTL(dir, agentName, cacheKey, acp.CatalogCacheTTL, acp.CatalogEmptyCacheTTL)
	if !ok {
		return nil, false
	}
	out := make([]*protocol.AgentModel, len(cached))
	for i, info := range cached {
		out[i] = &protocol.AgentModel{
			Id:       info.ID,
			Name:     info.Name,
			Efforts:  slices.Clone(info.Efforts),
			Overflow: info.Overflow,
		}
	}
	return out, true
}

func localAgentCatalog(ctx context.Context, agentName string, isolate bool, configured map[string]agentspec.Agent, refresh bool) ([]*protocol.AgentModel, error) {
	localAgentCatalogMu.RLock()
	hook := localAgentCatalogHook
	localAgentCatalogMu.RUnlock()
	if hook != nil {
		return hook(ctx, agentName, isolate, configured, refresh)
	}
	if agentspec.IsACP(agentName, configured) {
		if refresh {
			return nil, errors.New(T("connect to the local daemon to refresh ACP models"))
		}
		if !testing.Testing() || os.Getenv("MAKO_HOME") != "" {
			if dir, err := config.Dir(); err == nil && dir != "" {
				if out, ok := loadLocalACPCatalog(dir, agentName, isolate, configured); ok {
					return out, nil
				}
			}
		}
		return nil, nil
	}
	entry, ok := registry.Lookup(agentName)
	if !ok {
		return nil, nil
	}
	if !testing.Testing() {
		if cat, ok := entry.Driver.(agent.ModelCatalog); ok {
			got, err := cat.Catalog(ctx, agentspec.CatalogRequestForAgent(agentName, isolate, configured, agent.CatalogModeOf(refresh)))
			if err != nil {
				return nil, err
			}
			out := make([]*protocol.AgentModel, len(got))
			for i, info := range got {
				out[i] = &protocol.AgentModel{
					Id:       info.ID,
					Name:     info.Name,
					Efforts:  slices.Clone(info.Efforts),
					Overflow: info.Overflow,
				}
			}
			return out, nil
		}
	}
	if known, ok := entry.Driver.(agent.Models); ok {
		efforts := known.Efforts()
		var out []*protocol.AgentModel
		for _, id := range known.Models() {
			out = append(out, &protocol.AgentModel{Id: id, Name: id, Efforts: slices.Clone(efforts)})
		}
		return out, nil
	}
	return nil, nil
}

// permissionOptionLabel formats a startup permission value for the Permission
// dropdown (including YOLO).
func permissionOptionLabel(mode string, isProfile bool) string {
	switch mode {
	case "":
		if isProfile {
			return T("Inherit from agent")
		}
		return T("The agent's default")
	case agentspec.PermissionDefault:
		return T("The agent's default")
	case "manual":
		return T("Ask first")
	case agentspec.PermissionYOLO:
		return T("YOLO")
	default:
		return modeLabel(mode)
	}
}

func boolOptionString(v *bool) string {
	if v == nil {
		return ""
	}
	if *v {
		return "on"
	}
	return "off"
}

func parseBoolOption(s string) *bool {
	switch strings.TrimSpace(s) {
	case "on":
		v := true
		return &v
	case "off":
		v := false
		return &v
	default:
		return nil
	}
}

func fastOptionLabel(mode string, isProfile bool) string {
	switch mode {
	case "":
		if isProfile {
			return T("Inherit from agent")
		}
		return T("The agent's default")
	case "on":
		return T("On")
	case "off":
		return T("Off")
	default:
		return mode
	}
}

// isDraftACP reports whether the base agent row for agentName is configured
// with Protocol == "acp". Reactive.
func (m *model) isDraftACP(agentName string) bool {
	for _, r := range signal.Get(m.settings.AgentDraft) {
		if !r.IsProfile && r.Agent == agentName {
			return r.Protocol == agentspec.ProtocolACP
		}
	}
	return false
}

// draftACPCatalogIdentityChanged reports whether the unsaved draft row for
// agentName differs from saved config in any attribute that determines the ACP
// model catalog cache key (protocol, command, sandbox, env, or ACP transport /
// endpoint / version / auth_method).
func draftACPCatalogIdentityChanged(agentName string, rows []agentDraft, saved map[string]agentspec.Agent) bool {
	var baseRow agentDraft
	for _, r := range rows {
		if !r.IsProfile && r.Agent == agentName {
			baseRow = r
			break
		}
	}
	if baseRow.ID == 0 {
		return false
	}
	draftSpec, err := draftToAgentSpec(baseRow)
	if err != nil || !draftSpec.IsACP() {
		return true
	}
	savedSpec, ok := agentspec.Lookup(agentName, saved)
	if !ok || !savedSpec.IsACP() {
		return true
	}
	draftKey := acp.CatalogCacheKey(acp.CatalogKeyInput{
		Command: draftSpec.Command,
		ACP:     draftSpec.ACP,
		Sandbox: draftSpec.Sandbox,
		Env:     draftSpec.Env,
	})
	savedKey := acp.CatalogCacheKey(acp.CatalogKeyInput{
		Command: savedSpec.Command,
		ACP:     savedSpec.ACP,
		Sandbox: savedSpec.Sandbox,
		Env:     savedSpec.Env,
	})
	return draftKey != savedKey
}

// modelEffortPermissionRow lays out Model, Effort, and Permission (including
// YOLO) in a single aligned horizontal row.
func modelEffortPermissionRow(m *model, rowDraft agentDraft, target string, mono ggui.TextStyle, isProfile bool) ggui.Widget {
	entry, _ := registry.Lookup(rowDraft.Agent)
	modelFlag, okModel := entry.Driver.(agent.ModelFlag)
	driverModel := okModel && modelFlag.ModelArgs("x") != nil
	effortFlag, okEffort := entry.Driver.(agent.EffortFlag)
	driverEffort := okEffort && effortFlag.EffortArgs("high") != nil
	permFlag, okPerm := entry.Driver.(agent.PermissionFlag)
	var permModes []string
	if okPerm {
		permModes = permFlag.PermissionModes()
	}
	_, driverYolo := entry.Driver.(agent.YoloFlag)
	_, hasCatalog := entry.Driver.(agent.ModelCatalog)

	defaultLabel := T("The agent's default")
	if isProfile {
		defaultLabel = T("Inherit from agent")
	}

	// Uniform label header height so all three selectors align on the exact same Y.
	fieldCol := func(labelWidget, ctrl ggui.Widget) ggui.Widget {
		return widget.Column(
			widget.Box(labelWidget).Height(20),
			ctrl,
		).Gap(4).Stretch()
	}

	return ggui.Reactive(func() ggui.Widget {
		isACP := m.isDraftACP(rowDraft.Agent)
		hasModel := driverModel || isACP
		hasEffort := driverEffort || isACP
		hasYolo := driverYolo || isACP
		hasPerm := len(permModes) > 0 || hasYolo
		if !hasModel && !hasEffort && !hasPerm {
			return widget.EmptyBox()
		}
		catalog := signal.Get(m.settings.AgentCatalogs)[rowDraft.Agent]
		loading := signal.Get(m.settings.AgentCatalogLoading)[rowDraft.Agent]
		draftRows := signal.Get(m.settings.AgentDraft)
		row := m.agentRow(rowDraft.ID)
		if row.ID == 0 {
			return widget.EmptyBox()
		}
		var savedAgents map[string]agentspec.Agent
		if m.cfg != nil {
			savedAgents = m.cfg.Agents
		}
		draftRepointed := isACP && draftACPCatalogIdentityChanged(rowDraft.Agent, draftRows, savedAgents)
		models := catalog
		if draftRepointed {
			models = nil
		}
		if len(models) == 0 && !isACP {
			if known, ok := entry.Driver.(agent.Models); ok {
				efforts := known.Efforts()
				for _, id := range known.Models() {
					models = append(models, &protocol.AgentModel{Id: id, Name: id, Efforts: efforts})
				}
			}
		}

		var cols []ggui.Widget

		if hasModel {
			hint := T("The model its sessions start on, over the agent's default and any its flags name.")
			var modelCtrl ggui.Widget
			if len(models) == 0 {
				modelBind := m.agentField(rowDraft.ID, func(d *agentDraft) *string { return &d.Model })
				modelCtrl = ui.TextField(modelBind).Style(mono).Placeholder(defaultLabel).Name(Tf("%s model", target))
			} else {
				options := []string{""}
				labels := map[string]string{"": defaultLabel}
				var overflow []string
				for _, am := range models {
					id := am.GetId()
					if id == "" {
						continue
					}
					label := id
					if am.GetName() != "" && am.GetName() != id {
						label = am.GetName()
					}
					labels[id] = label
					if am.GetOverflow() {
						overflow = append(overflow, id)
					} else if !slices.Contains(options, id) {
						options = append(options, id)
					}
				}
				for _, id := range overflow {
					if !slices.Contains(options, id) {
						options = append(options, id)
					}
				}
				if row.Model != "" && !slices.Contains(options, row.Model) {
					options = append(options, row.Model)
					labels[row.Model] = row.Model
				}
				modelBind := ggui.Bind(func(read ggui.Read) string {
					return m.agentRow(rowDraft.ID).Model
				}, func(turn ggui.UI, v string) {
					rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
					for i := range rows {
						if rows[i].ID == rowDraft.ID {
							rows[i].Model = v
							if v != "" {
								if found := findAgentModel(models, v); found != nil {
									if len(found.GetEfforts()) == 0 || (rows[i].Effort != "" && !slices.Contains(found.GetEfforts(), rows[i].Effort)) {
										rows[i].Effort = ""
									}
								}
							}
						}
					}
					turn.Set(m.settings.AgentDraft, rows)
				})
				modelCtrl = ui.Select(modelBind).Options(options).Format(func(s string) string {
					if l, ok := labels[s]; ok {
						return l
					}
					return s
				}).Name(Tf("%s model", target))
			}

			labelItems := []ggui.Widget{
				ui.Tooltip(widget.Text(T("Model")).Size(12).Color(skin.Muted), hint),
				widget.Spacer(),
			}
			if hasCatalog || isACP {
				refreshBtn := ui.Tooltip(ui.ButtonWith(icon("refresh-cw").Size(12).Color(skin.Muted), func(turn ggui.UI) {
					var curSaved map[string]agentspec.Agent
					if m.cfg != nil {
						curSaved = m.cfg.Agents
					}
					if isACP && draftACPCatalogIdentityChanged(rowDraft.Agent, turn.Peek(m.settings.AgentDraft), curSaved) {
						m.toaster.Push(ui.Toast(T("Save changes first"), T("Save changes first to refresh models for the new endpoint.")))
						return
					}
					m.loadAgentCatalog(rowDraft.Agent, true)
				}).Ghost().Pad(2, 4).Radius(5).BindDisabled(ggui.Const(loading)).Name(Tf("Refresh %s models", rowDraft.Agent)), T("Refresh models"))
				labelItems = append(labelItems, refreshBtn)
			}
			modelCol := fieldCol(widget.Row(labelItems...).Gap(4).Align(widget.AlignCenter), modelCtrl)
			if !hasEffort && !hasPerm {
				cols = append(cols, widget.Box(modelCol).MaxWidth(280))
			} else {
				cols = append(cols, widget.Expanded(modelCol))
			}
		}

		effortModel := row.Model
		if isProfile && effortModel == "" {
			for _, r := range signal.Get(m.settings.AgentDraft) {
				if !r.IsProfile && r.Agent == rowDraft.Agent {
					effortModel = r.Model
					break
				}
			}
		}
		isAgyOrchestrator := !isACP && rowDraft.Agent == "agy" && agy.IsOrchestratorModel(effortModel)

		if hasEffort && !isAgyOrchestrator {
			effortHint := T("The reasoning effort its sessions start with, over the agent's default.")
			effortLabel := widget.Row(ui.Tooltip(widget.Text(T("Effort")).Size(12).Color(skin.Muted), effortHint)).Align(widget.AlignCenter)
			var effortDriver agent.Driver
			if !isACP {
				effortDriver = entry.Driver
			}
			efforts := effortChoices(models, effortModel, effortDriver)
			if isACP && len(efforts) == 0 {
				effortBind := m.agentField(rowDraft.ID, func(d *agentDraft) *string { return &d.Effort })
				effortCtrl := ui.TextField(effortBind).Style(mono).Placeholder(defaultLabel).Name(Tf("%s effort", target))
				cols = append(cols, widget.Box(fieldCol(effortLabel, effortCtrl)).Width(132))
			} else if len(efforts) > 0 || row.Effort != "" {
				options := append([]string{""}, efforts...)
				if row.Effort != "" && !slices.Contains(options, row.Effort) {
					options = append(options, row.Effort)
				}
				effortBind := m.agentField(rowDraft.ID, func(d *agentDraft) *string { return &d.Effort })
				effortCtrl := ui.Select(effortBind).Options(options).Format(func(s string) string {
					if s == "" {
						return defaultLabel
					}
					return capitalized(s)
				}).Name(Tf("%s effort", target))
				cols = append(cols, widget.Box(fieldCol(effortLabel, effortCtrl)).Width(132))
			}
		}

		if hasPerm {
			options := []string{""}
			if isProfile {
				options = append(options, agentspec.PermissionDefault)
			}
			for _, pm := range permModes {
				if !slices.Contains(options, pm) {
					options = append(options, pm)
				}
			}
			if hasYolo {
				options = append(options, agentspec.PermissionYOLO)
			}
			if row.Permission != "" && !slices.Contains(options, row.Permission) {
				options = append(options, row.Permission)
			}
			permHint := T("Startup permission mode for sessions, including YOLO to bypass all confirmations.")
			permBind := m.agentField(rowDraft.ID, func(d *agentDraft) *string { return &d.Permission })
			permCtrl := ui.Select(permBind).Options(options).Format(func(s string) string {
				return permissionOptionLabel(s, isProfile)
			}).Name(Tf("%s permission", target))
			permLabel := widget.Row(ui.Tooltip(widget.Text(T("Permission")).Size(12).Color(skin.Muted), permHint)).Align(widget.AlignCenter)
			cols = append(cols, widget.Box(fieldCol(permLabel, permCtrl)).Width(156))
		}

		if len(cols) == 0 {
			return widget.EmptyBox()
		}
		topRow := widget.Row(cols...).Gap(10).Align(widget.AlignStart)
		if isAgyOrchestrator {
			return widget.Column(
				topRow,
				agyOrchestratorSettingsSection(m, rowDraft, target, models, isProfile),
			).Gap(10).Stretch()
		}
		return topRow
	})
}

func findAgentModel(models []*protocol.AgentModel, id string) *protocol.AgentModel {
	for _, am := range models {
		if am.GetId() == id {
			return am
		}
	}
	return nil
}

func effortChoices(models []*protocol.AgentModel, selectedModel string, driver agent.Driver) []string {
	if selectedModel != "" {
		if found := findAgentModel(models, selectedModel); found != nil {
			return slices.Clone(found.GetEfforts())
		}
		if norm, ok := driver.(agent.ModelEffortNormalizer); ok {
			for _, probe := range []string{"low", "high"} {
				if base, _ := norm.NormalizeModelEffort(selectedModel, probe); base != "" && base != selectedModel {
					if found := findAgentModel(models, base); found != nil {
						return slices.Clone(found.GetEfforts())
					}
					break
				}
			}
		}
	}
	var out []string
	// Collect efforts from main models first, then overflow models.
	for _, pass := range []bool{false, true} {
		for _, am := range models {
			if am.GetOverflow() != pass {
				continue
			}
			for _, e := range am.GetEfforts() {
				if e != "" && !slices.Contains(out, e) {
					out = append(out, e)
				}
			}
		}
	}
	if len(out) > 0 {
		return out
	}
	if known, ok := driver.(agent.Models); ok {
		return slices.Clone(known.Efforts())
	}
	if driver == nil {
		return nil
	}
	return []string{"low", "medium", "high", "xhigh", "max"}
}
