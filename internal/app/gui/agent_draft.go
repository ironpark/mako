package gui

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/app/gui/signal"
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
	AllowAgent             string // allow models/agents to spawn via MCP: "", "on", or "off" (agent: default on; profile: inherit)
	AllowMetaPrompt        string // allow meta prompts to run: "", "on", or "off" (agent: default on; profile: inherit)
	ClaudeCommitSignature  string // claude: "", "on", or "off" (agent: default off; profile: inherit)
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
	Avatar                  agentspec.Avatar // zero for Appearance's (agent) or inherit (profile)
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
	a.Avatar = r.Avatar.Normalized()
	if r.Enabled != "" {
		on := r.Enabled == "on"
		a.Enabled = &on
	}
	a.AllowAgent = parseBoolOption(r.AllowAgent)
	a.AllowMetaPrompt = parseBoolOption(r.AllowMetaPrompt)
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
			AllowAgent: boolOptionString(a.AllowAgent), AllowMetaPrompt: boolOptionString(a.AllowMetaPrompt),
			ClaudeCommitSignature:   boolOptionString(a.Claude.CommitSignature),
			ClaudeAgentsMDFallback:  boolOptionString(a.Claude.AgentsMDFallback),
			ClaudeAutoMemory:        boolOptionString(a.Claude.AutoMemory),
			AgyOrchestratorPlanner:  strings.TrimSpace(a.Agy.OrchestratorPlanner),
			AgyOrchestratorExecutor: strings.TrimSpace(a.Agy.OrchestratorExecutor),
			Sandbox:                 strings.TrimSpace(a.Sandbox),
			MCPMode:                 normDraftMCPMode(a.MCPMode),
			Avatar:                  a.Avatar.Normalized(),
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
		if supportsOMPProtocol(name) && d.Protocol == agentspec.ProtocolPTY && a.ACP == nil {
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
				AllowAgent: boolOptionString(p.AllowAgent), AllowMetaPrompt: boolOptionString(p.AllowMetaPrompt),
				ClaudeCommitSignature:   boolOptionString(p.Claude.CommitSignature),
				ClaudeAgentsMDFallback:  boolOptionString(p.Claude.AgentsMDFallback),
				ClaudeAutoMemory:        boolOptionString(p.Claude.AutoMemory),
				AgyOrchestratorPlanner:  strings.TrimSpace(p.Agy.OrchestratorPlanner),
				AgyOrchestratorExecutor: strings.TrimSpace(p.Agy.OrchestratorExecutor),
				Sandbox:                 strings.TrimSpace(p.Sandbox),
				MCPMode:                 normDraftMCPMode(p.MCPMode),
				Avatar:                  p.Avatar.Normalized(),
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
			Sandbox:         strings.TrimSpace(r.Sandbox),
			MCPMode:         normDraftMCPMode(r.MCPMode),
			Avatar:          r.Avatar.Normalized(),
			AllowAgent:      parseBoolOption(r.AllowAgent),
			AllowMetaPrompt: parseBoolOption(r.AllowMetaPrompt),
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

// Bind by stable row ID so deleting another profile cannot redirect edits.
func agentField[T comparable](m *model, id int, field func(*agentDraft) *T) ggui.Binding[T] {
	return ggui.Bind(func(read ggui.Read) T {
		for _, row := range read.Get(m.settings.AgentDraft) {
			if row.ID == id {
				return *field(&row)
			}
		}
		var zero T
		return zero
	}, func(turn ggui.UI, v T) {
		rows := turn.Peek(m.settings.AgentDraft)
		for i := range rows {
			if rows[i].ID == id {
				if *field(&rows[i]) != v {
					next := slices.Clone(rows)
					*field(&next[i]) = v
					turn.Set(m.settings.AgentDraft, next)
				}
				return
			}
		}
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
// not clash, and returns its row's ID.
func (m *model) addProfile(agent string) int {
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
	row := agentDraft{ID: m.nextAgentID(), Agent: agent, OrigAgent: agent, Profile: name, IsProfile: true}
	signal.Set(m.settings.AgentDraft, slices.Insert(rows, at, row))
	return row.ID
}

// addAgent adds an agent the node can launch by name, and returns its row's
// ID.
func (m *model) addAgent(name string) (int, error) {
	name = strings.TrimSpace(name)
	if !agentspec.ValidName(name) {
		return 0, errors.New(T("an agent's name has no spaces or colons"))
	}
	rows := signal.Peek(m.settings.AgentDraft)
	if slices.ContainsFunc(rows, func(r agentDraft) bool { return strings.TrimSpace(r.Agent) == name }) {
		return 0, fmt.Errorf(T("there is already an agent named %s"), name)
	}
	id := m.nextAgentID()
	signal.Set(m.settings.AgentDraft, append(slices.Clone(rows), agentDraft{ID: id, Agent: name, Command: name}))
	return id, nil
}

// addACPPreset quick-adds a built-in ACP CLI preset (command, protocol,
// version preference, and OS-effective sandbox) to the draft, and returns
// its row's ID.
func (m *model) addACPPreset(presetID string) (int, error) {
	preset, ok := agentspec.LookupACPPreset(presetID)
	if !ok {
		return 0, fmt.Errorf(T("unknown ACP preset %s"), presetID)
	}
	rows := signal.Peek(m.settings.AgentDraft)
	if slices.ContainsFunc(rows, func(r agentDraft) bool { return strings.TrimSpace(r.Agent) == preset.ID }) {
		return 0, fmt.Errorf(T("there is already an agent named %s"), preset.ID)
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
	}
	signal.Set(m.settings.AgentDraft, append(slices.Clone(rows), draft))
	return draft.ID, nil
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

func claudeSettingsFromDraft(r agentDraft) agentspec.ClaudeSettings {
	return agentspec.ClaudeSettings{
		CommitSignature:  parseBoolOption(r.ClaudeCommitSignature),
		AgentsMDFallback: parseBoolOption(r.ClaudeAgentsMDFallback),
		AutoMemory:       parseBoolOption(r.ClaudeAutoMemory),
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
