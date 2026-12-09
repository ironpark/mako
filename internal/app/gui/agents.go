package gui

import (
	"context"
	"errors"
	"fmt"
	"maps"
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
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/app/gui/skin"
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
	// Protocol selects how Mako communicates with the agent: "" (PTY) or "acp".
	Protocol string
	// ACPVersion, ACPAllowFS, ACPAllowTerminal, and ACPAuthMethod configure
	// ACP agents when Protocol is "acp".
	ACPVersion       string
	ACPAllowFS       bool
	ACPAllowTerminal bool
	ACPAuthMethod    string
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
			ClaudeCommitSignature:  a.Claude.CommitSignature,
			ClaudeAgentsMDFallback: boolOptionString(a.Claude.AgentsMDFallback),
			ClaudeAutoMemory:       boolOptionString(a.Claude.AutoMemory),
			Sandbox:                strings.TrimSpace(a.Sandbox),
			Protocol:               strings.ToLower(strings.TrimSpace(a.Protocol)),
		}
		if a.ACP != nil {
			d.ACPVersion = strings.ToLower(strings.TrimSpace(a.ACP.Version))
			if d.ACPVersion == agentspec.ACPVersionAuto {
				d.ACPVersion = ""
			}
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
				ClaudeCommitSignature:  p.Claude.CommitSignature,
				ClaudeAgentsMDFallback: boolOptionString(p.Claude.AgentsMDFallback),
				ClaudeAutoMemory:       boolOptionString(p.Claude.AutoMemory),
				Sandbox:                strings.TrimSpace(p.Sandbox),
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
		command, err := agentspec.SplitArgs(r.Command)
		if err != nil {
			return nil, opts, fmt.Errorf(T("%s, command: %v"), agentName, err)
		}
		if _, builtin := agentspec.Builtin[agentName]; len(command) == 0 && !builtin {
			return nil, opts, fmt.Errorf(T("%s needs a command"), agentName)
		}
		args, err := agentspec.SplitArgs(r.Args)
		if err != nil {
			return nil, opts, fmt.Errorf(T("%s, flags: %v"), agentName, err)
		}
		env, err := parseEnvLocalized(r.Env)
		if err != nil {
			return nil, opts, fmt.Errorf(T("%s, environment: %v"), agentName, err)
		}
		args, lifted := agentspec.LiftYoloArgs(agentName, args)
		perm := strings.TrimSpace(r.Permission)
		if perm == agentspec.PermissionDefault {
			perm = ""
		}
		if perm == "" && lifted {
			perm = agentspec.PermissionYOLO
		}
		a := agentspec.Agent{
			Command:    command,
			Args:       args,
			Env:        env,
			Model:      strings.TrimSpace(r.Model),
			Effort:     strings.TrimSpace(r.Effort),
			Fast:       parseBoolOption(r.Fast),
			Permission: perm,
			Yolo:       perm == agentspec.PermissionYOLO,
			Claude:     claudeSettingsFromDraft(r),
			Sandbox:    strings.TrimSpace(r.Sandbox),
			Protocol:   strings.ToLower(strings.TrimSpace(r.Protocol)),
		}
		if a.IsACP() {
			ver := strings.ToLower(strings.TrimSpace(r.ACPVersion))
			if ver == agentspec.ACPVersionAuto {
				ver = ""
			}
			authMethod := strings.TrimSpace(r.ACPAuthMethod)
			if ver != "" || r.ACPAllowFS || r.ACPAllowTerminal || authMethod != "" {
				a.ACP = &agentspec.ACPSettings{
					Version:       ver,
					AllowFS:       r.ACPAllowFS,
					AllowTerminal: r.ACPAllowTerminal,
					AuthMethod:    authMethod,
				}
			}
		}
		if err := a.ValidateProtocol(); err != nil {
			return nil, opts, fmt.Errorf(T("%s, protocol: %v"), agentName, err)
		}
		if a.Sandbox == agentspec.SandboxOff {
			a.Sandbox = ""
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
			Sandbox:     strings.TrimSpace(r.Sandbox),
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
	return ggui.Bind(func() string {
		for _, r := range m.settings.AgentDraft.Get() {
			if r.ID == id {
				return *f(&r)
			}
		}
		return ""
	}, func(v string) {
		rows := slices.Clone(ggui.Peek(m.settings.AgentDraft))
		for i := range rows {
			if rows[i].ID == id {
				*f(&rows[i]) = v
			}
		}
		m.settings.AgentDraft.Set(rows)
	})
}

func (m *model) agentBoolField(id int, f func(*agentDraft) *bool) ggui.Binding[bool] {
	return ggui.Bind(func() bool {
		for _, r := range m.settings.AgentDraft.Get() {
			if r.ID == id {
				return *f(&r)
			}
		}
		return false
	}, func(v bool) {
		rows := slices.Clone(ggui.Peek(m.settings.AgentDraft))
		for i := range rows {
			if rows[i].ID == id {
				*f(&rows[i]) = v
			}
		}
		m.settings.AgentDraft.Set(rows)
	})
}

func (d *agentDraft) setOmpProtocol(mode string) error {
	command, err := agentspec.SplitArgs(d.Command)
	if err != nil {
		return err
	}
	wantACP := mode == agentspec.ProtocolACP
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
	for _, r := range ggui.Peek(m.settings.AgentDraft) {
		id = max(id, r.ID)
	}
	return id + 1
}

// addProfile adds a profile to agent after its last one, named so it does
// not clash.
func (m *model) addProfile(agent string) {
	rows := slices.Clone(ggui.Peek(m.settings.AgentDraft))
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
	m.settings.AgentDraft.Set(slices.Insert(rows, at, row))
}

// addAgent adds an agent the node can launch by name.
func (m *model) addAgent(name string) error {
	name = strings.TrimSpace(name)
	if !agentspec.ValidName(name) {
		return errors.New(T("an agent's name has no spaces or colons"))
	}
	rows := ggui.Peek(m.settings.AgentDraft)
	if slices.ContainsFunc(rows, func(r agentDraft) bool { return strings.TrimSpace(r.Agent) == name }) {
		return fmt.Errorf(T("there is already an agent named %s"), name)
	}
	m.settings.AgentDraft.Set(append(slices.Clone(rows), agentDraft{ID: m.nextAgentID(), Agent: name, Command: name, AllowAgent: true, AllowMetaPrompt: true}))
	return nil
}

// removeAgentRow drops a profile, or an agent with its profiles.
func (m *model) removeAgentRow(id int) {
	rows := ggui.Peek(m.settings.AgentDraft)
	i := slices.IndexFunc(rows, func(r agentDraft) bool { return r.ID == id })
	if i < 0 {
		return
	}
	gone := rows[i]
	m.settings.AgentDraft.Set(slices.DeleteFunc(slices.Clone(rows), func(r agentDraft) bool {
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
	shown := ggui.Derived(func() string {
		rows := m.settings.AgentDraft.Get()
		o := open.Get()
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
	shape := ggui.Derived(func() string {
		var b strings.Builder
		for _, r := range m.settings.AgentDraft.Get() {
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
		n := strings.TrimSpace(ggui.Peek(name))
		if err := m.addAgent(n); err != nil {
			note.Set(err.Error())
			return
		}
		name.Set("")
		note.Set("")
		open.Set(n)
	}
	addAgent := func(compact bool) ggui.Widget {
		return card(
			addField(T("Add an agent"), T("Any program that runs in a terminal, by a name sessions start it with."),
				"name", T("New agent name"), name, note, add, compact),
		)
	}

	agents := ggui.Keyed(shape, func(string) ggui.Widget {
		groups := agentDraftGroups(ggui.Peek(m.settings.AgentDraft))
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
			return widget.Column(append(out, addAgent(!inline))...).Gap(pick[float64](inline, pageGap, 20)).Stretch()
		}
		detail := ggui.Keyed(shown, func(name string) ggui.Widget {
			for _, g := range groups {
				if g.agent.Agent == name {
					return agentDetailWithState(m, g.agent, g.profiles, advancedOpen)
				}
			}
			return widget.Box()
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
		ui.Switch(ggui.Bind(m.settings.AgentSync.Get, m.setAgentSync), "").Name(T("Sync agents across nodes")).
			BindDisabled(ggui.Not(m.settings.WorkspaceSync)),
	))
}

func builtinMCPCard(m *model) ggui.Widget {
	on := ggui.Bind(func() bool {
		return m.ext.MCPServers.Get()["mako"].On()
	}, func(v bool) {
		m.setMCPServerEnabled("mako", v)
	})
	return card(row(
		T("Built-in Mako MCP"),
		T("Give supported agents built-in tools to spawn teammates, exchange messages, show UI blocks and propose layouts. Changes apply immediately to running sessions unless a profile overrides MCP servers."),
		ui.Switch(on, "").Name(T("Built-in Mako MCP")),
	))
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
			parts = append(parts, "ACP")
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
			widget.Expanded(listItem(widget.Row(label...).Gap(10).Align(widget.AlignCenter), chosen, func() { open.Set(name) }, Tf("%s settings", name))),
			offered,
		).Gap(10).Align(widget.AlignCenter)).Pad(4, 8)
	}
	isOpen := ggui.Map(open, func(o string) bool { return o == name })
	head := widget.Row(
		widget.Expanded(ui.ButtonWith(widget.Row(append(label, chevron(isOpen, 13, skin.ExtraMuted))...).Gap(10).Align(widget.AlignCenter),
			func() { open.Set(pick(ggui.Peek(open) == name, "", name)) }).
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
			headItems = append(headItems, ui.Button(T("Remove agent"), func() { m.removeAgentRow(id) }).Ghost().Name(Tf("Remove %s", a.Agent)))
		}
		baseCard = detailCard(widget.Row(headItems...).Gap(10).Align(widget.AlignCenter), baseBody)
	} else {
		if !builtin {
			id := a.ID
			baseBody = widget.Column(
				baseBody,
				widget.Row(widget.Spacer(), ui.Button(T("Remove agent"), func() { m.removeAgentRow(id) }).Ghost().Name(Tf("Remove %s", a.Agent))),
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
			func() { m.addProfile(a.Agent) }).Outline().Pad(5, 10).Radius(7).Name(Tf("Add %s profile", a.Agent)),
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
	signInNote := ggui.Derived(func() string {
		for _, ag := range m.sessions.conn().Self.GetAgents() {
			if ag.GetName() == agentName {
				return ag.GetSignInNote()
			}
		}
		return ""
	})
	children = append(children, ggui.View(signInNote, func(note string) ggui.Widget {
		if note == "" {
			return widget.Box()
		}
		return widget.Box(widget.Row(
			icon("info").Size(14).Color(skin.Muted),
			widget.Expanded(widget.Column(
				widget.Text(T("Sign-in store")).Size(12).Weight(ggui.WeightMedium),
				muted(widget.Text(note).Size(11.5).Selectable()),
			).Gap(2).Stretch()),
		).Gap(8).Align(widget.AlignStart)).Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(8, 10)
	}))
	if rowCtrl := modelEffortPermissionRow(m, a, a.Agent, mono, false); rowCtrl != nil {
		children = append(children, rowCtrl)
	}
	children = append(children,
		fastModeSection(m, a.ID, a.Agent, a.Agent, false),
		claudeSettingsSection(m, a.ID, a.Agent, a.Agent, false),
	)
	if agentName == "omp" || showCommand || a.Protocol == agentspec.ProtocolACP {
		children = append(children, acpProtocolSection(m, a.ID, a.Agent, mono))
	}
	children = append(children,
		sandboxSection(m, a.ID, a.Agent, false),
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
	for _, r := range m.settings.AgentDraft.Get() {
		if r.ID == id {
			return r
		}
	}
	return agentDraft{}
}

// profileCount is how many profiles the draft gives agent. Reactive.
func (m *model) profileCount(agent string) int {
	n := 0
	for _, r := range m.settings.AgentDraft.Get() {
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
	installed := ggui.Derived(func() bool { return draftInstalled(m.agentRow(id)) })
	on := ggui.Bind(func() bool {
		switch m.agentRow(id).Enabled {
		case "on":
			return true
		case "off":
			return false
		}
		return installed.Get()
	}, func(v bool) {
		rows := slices.Clone(ggui.Peek(m.settings.AgentDraft))
		for i := range rows {
			if rows[i].ID == id {
				rows[i].Enabled = pick(v, "on", "off")
			}
		}
		m.settings.AgentDraft.Set(rows)
	})
	hint := T("Offered to start sessions with, in the new session dialog and beside the +.")
	return ui.Tooltip(ui.Switch(on, "").Name(Tf("Offer %s", name)), hint)
}

// agentReady reports whether the row r goes in the card of agents that
// can start: a profile goes with its agent.
func agentReady(r agentDraft) bool { return r.IsProfile || draftInstalled(r) }

// draftInstalled reports whether the program of the agent row d, as its
// command now reads, is installed.
func draftInstalled(d agentDraft) bool {
	command, err := agentspec.SplitArgs(d.Command)
	if err != nil {
		return false
	}
	if len(command) == 0 {
		command = slices.Clone(agentspec.Builtin[d.Agent])
	}
	return agentspec.Agent{Command: command}.Installed()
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
		ui.ButtonWith(icon("trash-2").Size(14), func() { m.removeAgentRow(id) }).Ghost().Pad(6).Radius(6).
			Name(Tf("Remove %s", target)),
	).Gap(8).Align(widget.AlignCenter)

	body := []ggui.Widget{
		compactField(T("Description"), T("Describe its specialties and when to choose it. Agents use this to select a profile when delegating work."),
			ui.TextField(m.agentField(id, func(d *agentDraft) *string { return &d.Description })).
				Multiline().Lines(2).Placeholder(T("For example: Reviews Go concurrency, cancellation and race conditions.")).
				Name(Tf("%s description", target))),
	}
	if rowCtrl := modelEffortPermissionRow(m, p, target, mono, true); rowCtrl != nil {
		body = append(body, rowCtrl)
	}
	body = append(body,
		fastModeSection(m, id, p.Agent, target, true),
		claudeSettingsSection(m, id, p.Agent, target, true),
		sandboxSection(m, id, target, true),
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
			next := maps.Clone(ggui.Peek(openMap))
			if next == nil {
				next = map[int]bool{}
			}
			next[id] = !next[id]
			openMap.Set(next)
		}
	} else {
		local := ggui.State(false)
		isOpen = local
		toggle = func() { local.Set(!ggui.Peek(local)) }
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
			return widget.Box()
		}
		return widget.Text(strings.Join(parts, " · ")).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()
	})

	head := ui.ButtonWith(widget.Row(
		icon("sliders-horizontal").Size(13).Color(skin.Muted),
		widget.Text(T("Advanced")).Size(12.5).Weight(ggui.WeightMedium).NoWrap(),
		widget.Expanded(summary),
		chevron(isOpen, 13, skin.ExtraMuted),
	).Gap(8).Align(widget.AlignCenter), toggle).Ghost().Pad(9, 12).Radius(8).Name(Tf("%s advanced options", target))

	body := reveal(isOpen, func() ggui.Widget {
		var fields []ggui.Widget
		if showCommand {
			fields = append(fields, compactField(T("Command"), T("The program and any arguments it always needs."),
				ui.TextField(m.agentField(id, func(d *agentDraft) *string { return &d.Command })).
					Style(mono).Name(Tf("%s command", target))))
		}

		flagsInput := ui.TextField(m.agentField(id, func(d *agentDraft) *string { return &d.Args })).
			Style(mono).Placeholder("--flag value").Name(Tf("%s flags", target))
		if isProfile {
			flagsMode := ggui.Bind(func() string {
				if m.agentRow(id).ReplaceArgs {
					return "overwrite"
				}
				return "append"
			}, func(v string) {
				rows := slices.Clone(ggui.Peek(m.settings.AgentDraft))
				for i := range rows {
					if rows[i].ID == id {
						rows[i].ReplaceArgs = v == "overwrite"
					}
				}
				m.settings.AgentDraft.Set(rows)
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
		caps := draftAgentLaunchCaps(m.sessions.conn(), m.sessions.nodes(), m.settings.AgentDraft.Get(), agentName)
		if caps&protocol.CapLaunchFastFlag == 0 {
			return widget.Box()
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
		caps := draftAgentLaunchCaps(m.sessions.conn(), m.sessions.nodes(), m.settings.AgentDraft.Get(), agentName)
		hasCommitSig := caps&protocol.CapCommitSignature != 0
		hasAgentsMD := caps&protocol.CapAgentsMDFallback != 0
		hasAutoMemory := caps&protocol.CapAutoMemory != 0
		if !hasCommitSig && !hasAgentsMD && !hasAutoMemory {
			return widget.Box()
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
				bind := ggui.Bind(func() bool {
					return m.agentRow(id).ClaudeAgentsMDFallback != "off"
				}, func(v bool) {
					rows := slices.Clone(ggui.Peek(m.settings.AgentDraft))
					for i := range rows {
						if rows[i].ID == id {
							rows[i].ClaudeAgentsMDFallback = pick(v, "", "off")
						}
					}
					m.settings.AgentDraft.Set(rows)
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
				bind := ggui.Bind(func() bool {
					return m.agentRow(id).ClaudeAutoMemory != "off"
				}, func(v bool) {
					rows := slices.Clone(ggui.Peek(m.settings.AgentDraft))
					for i := range rows {
						if rows[i].ID == id {
							rows[i].ClaudeAutoMemory = pick(v, "", "off")
						}
					}
					m.settings.AgentDraft.Set(rows)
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
		mode := ggui.Bind(func() string {
			return m.agentRow(id).Protocol
		}, func(mode string) {
			rows := ggui.Peek(m.settings.AgentDraft)
			for i, row := range rows {
				if row.ID != id {
					continue
				}
				if err := row.setOmpProtocol(mode); err != nil {
					m.settings.HostNote.Set(Tf("%s, command: %v", target, err))
					return
				}
				next := slices.Clone(rows)
				next[i] = row
				m.settings.AgentDraft.Set(next)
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
			widget.Expanded(widget.Column(
				widget.Text(label).Size(12.5).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Applies to new OMP sessions. Existing sessions keep their protocol.")).Size(11.5)),
			).Gap(2).Stretch()),
			widget.Box(protoSelect).Width(200),
		).Gap(10).Align(widget.AlignCenter)
	} else {
		protoBind := m.agentField(id, func(d *agentDraft) *string { return &d.Protocol })
		protoSelect := ui.Select(protoBind).Options([]string{agentspec.ProtocolPTY, agentspec.ProtocolACP}).Format(func(v string) string {
			if v == agentspec.ProtocolACP {
				return T("ACP (Agent Client Protocol)")
			}
			return T("Terminal (PTY)")
		}).Name(Tf("%s protocol", target))

		head = widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("Protocol")).Size(12.5).Weight(ggui.WeightMedium),
				muted(widget.Text(T("How Mako talks to this agent: interactive terminal (PTY) or structured Agent Client Protocol (ACP) over stdio.")).Size(11.5)),
			).Gap(2).Stretch()),
			widget.Box(protoSelect).Width(200),
		).Gap(10).Align(widget.AlignCenter)
	}

	acpDetails := ggui.Reactive(func() ggui.Widget {
		if m.agentRow(id).Protocol != agentspec.ProtocolACP {
			return widget.Box()
		}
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
	if v := ggui.Peek(bind); v != "" && !slices.Contains(options, v) {
		options = append(options, v)
	}
	choose := ui.Select(bind).Options(options).Format(func(s string) string {
		return sandboxOptionLabel(s, isProfile)
	}).Name(Tf("%s sandbox", target))
	return widget.Box(widget.Row(
		widget.Expanded(widget.Column(
			widget.Text(T("Workspace sandbox")).Size(12.5).Weight(ggui.WeightMedium),
			muted(widget.Text(T("Run sessions in an OS sandbox that lets them write to their project but not to Mako's settings, git hooks, or agent settings, which would run code outside it. The agent keeps its own settings and sign-in for sandboxed sessions. With the SSH agent, sessions can also sign in to SSH hosts and push to git remotes over SSH, where what they run is outside the sandbox. A session keeps the sandbox it started in. macOS only: elsewhere, sandboxed sessions do not start.")).Size(11.5)),
		).Gap(2).Stretch()),
		widget.Box(choose).Width(156),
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
	agentSwitch := widget.Row(
		widget.Expanded(widget.Column(
			widget.Text(T("Allow agent spawning")).Size(12.5).Weight(ggui.WeightMedium),
			muted(widget.Text(agentDesc).Size(11.5)),
		).Gap(2).Stretch()),
		ui.Switch(m.agentBoolField(id, func(d *agentDraft) *bool { return &d.AllowAgent }), "").
			Name(Tf("%s allow agent spawning", target)),
	).Gap(10).Align(widget.AlignCenter)
	metaPromptSwitch := widget.Row(
		widget.Expanded(widget.Column(
			widget.Text(T("Allow Meta Prompts")).Size(12.5).Weight(ggui.WeightMedium),
			muted(widget.Text(metaDesc).Size(11.5)),
		).Gap(2).Stretch()),
		ui.Switch(m.agentBoolField(id, func(d *agentDraft) *bool { return &d.AllowMetaPrompt }), "").
			Name(Tf("%s allow meta prompts", target)),
	).Gap(10).Align(widget.AlignCenter)
	return widget.Box(widget.Column(agentSwitch, hline(), metaPromptSwitch).Gap(8).Stretch()).
		Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(10, 12)
}

// mcpServerIDs are the MCP servers this node has: the built-in mako server,
// installed extensions' servers, and those configured with a command, sorted.
func (m *model) mcpServerIDs() []string {
	ids := []string{"mako"}
	for _, e := range m.ext.Installed.Get() {
		ids = append(ids, e.ContextServerIDs()...)
	}
	for id, s := range m.ext.MCPServers.Get() {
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
		for _, r := range ggui.Peek(m.settings.AgentDraft) {
			if r.ID == id {
				return r
			}
		}
		return agentDraft{}
	}
	update := func(f func(*agentDraft)) {
		rows := slices.Clone(ggui.Peek(m.settings.AgentDraft))
		for i := range rows {
			if rows[i].ID == id {
				f(&rows[i])
			}
		}
		m.settings.AgentDraft.Set(rows)
	}
	return ggui.Reactive(func() ggui.Widget {
		m.settings.AgentDraft.Get()
		d := draft()
		ids := m.mcpServerIDs()
		picked := lines(d.Servers)
		for _, p := range picked { // one since removed stays, to untick
			if !slices.Contains(ids, p) {
				ids = append(ids, p)
			}
		}
		if len(ids) == 0 {
			return widget.Box()
		}
		pick := ggui.Bind(func() bool { return draft().PickServers }, func(v bool) {
			update(func(d *agentDraft) {
				d.PickServers = v
				if v && d.Servers == "" { // start from what it gets now
					var on []string
					servers := ggui.Peek(m.ext.MCPServers)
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
				on := ggui.Bind(func() bool { return slices.Contains(lines(draft().Servers), s) }, func(v bool) {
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
	for _, r := range ggui.Peek(m.settings.AgentDraft) {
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
	if len(ggui.Peek(m.settings.AgentCatalogs)[agentName]) > 0 {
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
	m.settings.markCatalogAsked(agentName)
	if refresh {
		m.setCatalogLoading(agentName, true)
	}
	linked := m.link != nil && m.link.isLinked()
	cfgAgents := maps.Clone(m.cfg.Agents)
	isACP := m.isConfiguredACP(agentName)
	isolate := ggui.Peek(m.settings.IsolateHome)
	ggui.Async(func() ([]*protocol.AgentModel, error) {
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
		if refresh {
			m.setCatalogLoading(agentName, false)
		}
		if err != nil {
			if refresh {
				m.toaster.Push(ui.Toast(Tf("Could not load %s models", agentName), err.Error()).Destructive())
			}
			return
		}
		m.settings.AgentCatalogs.Update(func(prev map[string][]*protocol.AgentModel) map[string][]*protocol.AgentModel {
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
	m.settings.AgentCatalogLoading.Update(func(prev map[string]bool) map[string]bool {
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

func localAgentCatalog(ctx context.Context, agentName string, isolate bool, configured map[string]agentspec.Agent, refresh bool) ([]*protocol.AgentModel, error) {
	localAgentCatalogMu.RLock()
	hook := localAgentCatalogHook
	localAgentCatalogMu.RUnlock()
	if hook != nil {
		return hook(ctx, agentName, isolate, configured, refresh)
	}
	if agentspec.IsACP(agentName, configured) {
		if !testing.Testing() {
			if dir, err := config.Dir(); err == nil && dir != "" {
				if cached, ok := acp.LoadCatalog(dir, agentName, "", 24*time.Hour); ok {
					out := make([]*protocol.AgentModel, len(cached))
					for i, info := range cached {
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
	for _, r := range m.settings.AgentDraft.Get() {
		if !r.IsProfile && r.Agent == agentName {
			return r.Protocol == agentspec.ProtocolACP
		}
	}
	return false
}

// modelEffortPermissionRow lays out Model, Effort, and Permission (including
// YOLO) in a single aligned horizontal row.
func modelEffortPermissionRow(m *model, rowDraft agentDraft, target string, mono ggui.TextStyle, isProfile bool) ggui.Widget {
	entry, hasDriver := registry.Lookup(rowDraft.Agent)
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

	// Static check for non-ACP built-in agents that expose none of these controls.
	if hasDriver && !driverModel && !driverEffort && len(permModes) == 0 && !driverYolo && rowDraft.Protocol != agentspec.ProtocolACP {
		return nil
	}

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
			return widget.Box()
		}
		catalog := m.settings.AgentCatalogs.Get()[rowDraft.Agent]
		loading := m.settings.AgentCatalogLoading.Get()[rowDraft.Agent]
		row := m.agentRow(rowDraft.ID)
		if row.ID == 0 {
			return widget.Box()
		}
		models := catalog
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
				modelBind := ggui.Bind(func() string {
					return m.agentRow(rowDraft.ID).Model
				}, func(v string) {
					rows := slices.Clone(ggui.Peek(m.settings.AgentDraft))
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
					m.settings.AgentDraft.Set(rows)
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
				refreshBtn := ui.Tooltip(ui.ButtonWith(icon("refresh-cw").Size(12).Color(skin.Muted), func() {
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

		if hasEffort {
			effortHint := T("The reasoning effort its sessions start with, over the agent's default.")
			effortLabel := widget.Row(ui.Tooltip(widget.Text(T("Effort")).Size(12).Color(skin.Muted), effortHint)).Align(widget.AlignCenter)
			effortModel := row.Model
			if isProfile && effortModel == "" {
				for _, r := range m.settings.AgentDraft.Get() {
					if !r.IsProfile && r.Agent == rowDraft.Agent {
						effortModel = r.Model
						break
					}
				}
			}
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
			return widget.Box()
		}
		return widget.Row(cols...).Gap(10).Align(widget.AlignStart)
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
