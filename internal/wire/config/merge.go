package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/pkg/fsutil"
)

// Sentinel errors for dedicated mesh safety guards during 3-way merge.
var (
	ErrMeshBrokenSinceRead = errors.New("p2p.mesh in config.json no longer reads since Settings read it: revert to see it, then edit it again")
	ErrMeshUnreadNetID     = errors.New("p2p.mesh in config.json has no network ID that reads: give it one, or fix the file")
)

// ProfileRenameConflictError reports that renaming a profile collided with an
// entry of the target name added independently on disk.
type ProfileRenameConflictError struct {
	Agent string
	From  string
	To    string
}

func (e *ProfileRenameConflictError) Error() string {
	return fmt.Sprintf("%s:%s cannot be renamed to %s: %s:%s already exists in config.json", e.Agent, e.From, e.To, e.Agent, e.To)
}

// AgentRenameConflictError reports that renaming a custom agent collided with
// an agent of the target name added independently on disk.
type AgentRenameConflictError struct {
	From string
	To   string
}

func (e *AgentRenameConflictError) Error() string {
	return fmt.Sprintf("agent %s cannot be renamed to %s: %s already exists in config.json", e.From, e.To, e.To)
}

// Rename records an explicit key rename observed by an editor (From -> To).
type Rename struct {
	From string
	To   string
}

// P2PMergeOptions carries editor context required by PR #65's dedicated mesh
// safety invariants.
type P2PMergeOptions struct {
	MeshEdited       bool
	NetIDEdited      bool
	NetIDCleared     bool
	HeldOverABreak   bool
	ValidateFiles    bool
	AdmissionEdited  bool
	FloodfillsEdited bool
}

// AgentsMergeOptions carries explicit agent and profile renames observed in the
// Agents editor.
type AgentsMergeOptions struct {
	AgentRenames   []Rename
	ProfileRenames map[string][]Rename // keyed by target agent name
}

// AgentsMergeResult holds the merged agents map, the subset of agent keys that
// changed relative to disk, and secret consumer key renames.
type AgentsMergeResult struct {
	Agents          map[string]agentspec.Agent
	DirtyAgents     map[string]bool
	ConsumerRenames map[string]string
}

// MergeScalar performs a 3-way scalar merge using eq for semantic equivalence.
func MergeScalar[T any](path string, base, ours, theirs T, eq func(T, T) bool, rep *MergeReport) T {
	if eq(ours, base) {
		return theirs
	}
	if eq(ours, theirs) {
		return theirs
	}
	if rep != nil && path != "" && !eq(theirs, base) {
		rep.Overrode = appendUnique(rep.Overrode, path)
	}
	return ours
}

func appendUnique(list []string, item string) []string {
	if item == "" || slices.Contains(list, item) {
		return list
	}
	return append(list, item)
}

// Domain equivalence helpers --------------------------------------------------

func eqBool(a, b bool) bool { return a == b }

func eqTrim(a, b string) bool {
	return strings.TrimSpace(a) == strings.TrimSpace(b)
}

func eqInt(a, b int) bool { return a == b }

func sameBoolPtr3(a, b *bool) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// SameOrderedStrings reports whether two string slices hold the same trimmed,
// non-empty entries in order.
func SameOrderedStrings(a, b []string) bool {
	return slices.Equal(trimNonEmpty(a), trimNonEmpty(b))
}

func trimNonEmpty(in []string) []string {
	var out []string
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// SameArgs reports whether two argv slices are identical (treating nil and []
// as equal).
func SameArgs(a, b []string) bool {
	return slices.Equal(a, b)
}

// SameEnv reports whether two environment maps hold identical key-value pairs.
func SameEnv(a, b map[string]string) bool {
	return maps.Equal(a, b)
}

// SameDiscovery reports whether two Discovery configurations are equivalent.
func SameDiscovery(a, b Discovery) bool {
	return a.MDNS == b.MDNS &&
		a.Tailscale == b.Tailscale &&
		SameOrderedStrings(a.TailnetHosts, b.TailnetHosts)
}

// SameShell reports whether two Shell configurations are equivalent.
func SameShell(a, b agentspec.Shell) bool {
	return SameArgs(a.Command, b.Command) &&
		SameArgs(a.Args, b.Args) &&
		SameEnv(a.Env, b.Env)
}

// DefaultHandoffBudgetTokens is the default mid-session handoff budget when 0.
const DefaultHandoffBudgetTokens = 16000

func normHandoffBudget(tokens int) int {
	if tokens <= 0 {
		return DefaultHandoffBudgetTokens
	}
	return tokens
}

// SameHandoff reports whether two Handoff configurations share the same
// effective token budget.
func SameHandoff(a, b Handoff) bool {
	return normHandoffBudget(a.BudgetTokens) == normHandoffBudget(b.BudgetTokens)
}

// SameLimits reports whether two Limits configurations specify identical caps.
func SameLimits(a, b Limits) bool {
	return max(a.MaxSessions, 0) == max(b.MaxSessions, 0) &&
		max(a.MaxDetachedLogBytes, 0) == max(b.MaxDetachedLogBytes, 0)
}

// RouterHashCanonical normalizes an I2P router hash to one line of I2P base64,
// or returns entry trimmed when it does not parse as a router hash.
func RouterHashCanonical(entry string) string {
	if h, err := ParseRouterHash(entry); err == nil {
		return EncodeRouterHash(h)
	}
	return strings.TrimSpace(entry)
}

// RouterHashLines canonicalizes each router hash entry onto one line.
func RouterHashLines(entries []string) []string {
	if len(entries) == 0 {
		return nil
	}
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = RouterHashCanonical(e)
	}
	return out
}

// MeshAllowlistShown reports whether the Allowlist switch shows admission as on.
// Unrecognized admission strings fail closed as allowlist.
func MeshAllowlistShown(admission string) bool {
	switch strings.ToLower(strings.TrimSpace(admission)) {
	case "", MeshAdmissionOpen:
		return false
	default:
		return true
	}
}

// SameMeshWritten reports whether two Mesh values serialize identically inside
// a p2p block (distinguishing duplicate mesh keys from a JSON array).
func SameMeshWritten(a, b Mesh) bool {
	ja, errA := json.Marshal(P2P{Mesh: a})
	jb, errB := json.Marshal(P2P{Mesh: b})
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

// SameP2P reports whether two P2P configurations start the daemon's IVNP alike.
func SameP2P(a, b P2P) bool {
	list := func(s []string, each func(string) string) []string {
		var out []string
		for _, v := range s {
			out = append(out, each(v))
		}
		return out
	}
	norm := func(p P2P) P2P {
		lan, i2p := p.LANEnabled(), p.I2PFallbackEnabled()
		p.LAN, p.I2PFallback = &lan, &i2p
		p.Listen = strings.TrimSpace(p.Listen)
		p.Participation, p.Relay = p.EffectiveParticipation(), false
		m := p.Mesh.Clone()
		if !MeshAllowlistShown(m.Admission) || strings.EqualFold(strings.TrimSpace(m.Admission), MeshAdmissionAllowlist) {
			m.Admission = m.AdmissionPolicy()
		}
		m.Advertise = strings.TrimSpace(m.Advertise)
		m.Floodfills = list(m.Floodfills, OneLineFloodfill)
		m.ReseedCerts = list(m.ReseedCerts, strings.TrimSpace)
		m.AllowRouters = RouterHashLines(m.AllowRouters)
		if len(m.ReseedURLs) == 0 {
			m.ReseedURLs = nil
		}
		p.Mesh = m
		return p
	}
	return reflect.DeepEqual(norm(a), norm(b))
}

// SameProjectDirs reports whether two project directory lists resolve to the
// same ordered normalized paths.
func SameProjectDirs(a, b []string) bool {
	na, nb := NormalizeProjectDirs(a), NormalizeProjectDirs(b)
	if len(na) != len(nb) {
		return false
	}
	for i := range na {
		if projectDirKey(na[i]) != projectDirKey(nb[i]) {
			return false
		}
	}
	return true
}

func projectDirKey(p string) string {
	return filepath.Clean(fsutil.ExpandHome(strings.TrimSpace(p)))
}

// SameSSHHost reports whether two SSHHost entries have equivalent settings.
func SameSSHHost(a, b SSHHost) bool {
	na := normalizeOneSSHHost(a)
	nb := normalizeOneSSHHost(b)
	return na.Equal(nb)
}

func normalizeOneSSHHost(h SSHHost) SSHHost {
	h = h.Clone()
	h.ID = strings.TrimSpace(h.ID)
	h.Name = strings.TrimSpace(h.Name)
	h.Host = strings.TrimSpace(h.Host)
	h.User = strings.TrimSpace(h.User)
	h.IdentityFile = strings.TrimSpace(h.IdentityFile)
	h.ProxyJump = strings.TrimSpace(h.ProxyJump)
	h.DefaultDir = strings.TrimSpace(h.DefaultDir)
	h.RemoteBinary = strings.TrimSpace(h.RemoteBinary)
	h.Mode = h.EffectiveMode()
	if h.Name == "" {
		h.Name = h.Host
	}
	return h
}

// SameMCPServer reports whether two MCP server entries have equivalent
// enabled state, execution trust flag, command, and settings.
func SameMCPServer(a, b mcp.Server) bool {
	if a.On() != b.On() {
		return false
	}
	if a.AllowExtensionExec != b.AllowExtensionExec {
		return false
	}
	if !mcp.SameSettings(a.Settings, b.Settings) {
		return false
	}
	return sameMCPCommand(a.Command, b.Command)
}

func sameMCPCommand(a, b *mcp.Command) bool {
	if a == nil || b == nil {
		return (a == nil || strings.TrimSpace(a.Path) == "") &&
			(b == nil || strings.TrimSpace(b.Path) == "")
	}
	return strings.TrimSpace(a.Path) == strings.TrimSpace(b.Path) &&
		SameArgs(a.Args, b.Args) &&
		SameEnv(a.Env, b.Env)
}

// Agent & Profile canonicalization --------------------------------------------

func effectiveAgentCommand(name string, a agentspec.Agent) []string {
	if len(a.Command) == 0 && !a.IsRemoteACP() {
		if def, ok := agentspec.Builtin[name]; ok {
			return def
		}
	}
	return a.Command
}

func canonicalAgentArgsPerm(name string, a agentspec.Agent) ([]string, string) {
	args, lifted := agentspec.LiftYoloArgs(name, a.Args)
	perm := strings.TrimSpace(a.Permission)
	if perm == agentspec.PermissionDefault {
		perm = ""
	}
	if perm == "" && (a.Yolo || lifted) {
		perm = agentspec.PermissionYOLO
	}
	return args, perm
}

func canonicalProfileArgsPerm(agentName string, p agentspec.Profile) ([]string, string) {
	args, lifted := agentspec.LiftYoloArgs(agentName, p.Args)
	perm := strings.TrimSpace(p.Permission)
	if perm == "" {
		if p.Yolo != nil {
			if *p.Yolo {
				perm = agentspec.PermissionYOLO
			} else {
				perm = agentspec.PermissionDefault
			}
		} else if lifted {
			perm = agentspec.PermissionYOLO
		}
	}
	return args, perm
}

func normAgentSandbox(s string) string {
	s = strings.TrimSpace(s)
	if s == agentspec.SandboxOff {
		return ""
	}
	return s
}

func normAgentProtocol(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == agentspec.ProtocolPTY {
		return ""
	}
	return s
}

func normACPTransport(s string) string {
	t := strings.ToLower(strings.TrimSpace(s))
	switch t {
	case "", agentspec.ACPTransportStdio:
		return ""
	case "websocket":
		return agentspec.ACPTransportWS
	default:
		return t
	}
}

func normACP(protocol string, acp *agentspec.ACPSettings) agentspec.ACPSettings {
	if normAgentProtocol(protocol) != agentspec.ProtocolACP || acp == nil {
		return agentspec.ACPSettings{}
	}
	ver := strings.ToLower(strings.TrimSpace(acp.Version))
	if ver == agentspec.ACPVersionAuto {
		ver = ""
	}
	switch ver {
	case "1":
		ver = agentspec.ACPVersion1
	case "2":
		ver = agentspec.ACPVersion2
	}
	return agentspec.ACPSettings{
		Version:       ver,
		Transport:     normACPTransport(acp.Transport),
		Endpoint:      strings.TrimSpace(acp.Endpoint),
		AllowFS:       acp.AllowFS,
		AllowTerminal: acp.AllowTerminal,
		AuthMethod:    strings.TrimSpace(acp.AuthMethod),
	}
}

func acpSettingsPtr(s agentspec.ACPSettings) *agentspec.ACPSettings {
	if s == (agentspec.ACPSettings{}) {
		return nil
	}
	return &s
}

// SameAgentOwnFields reports whether two Agent definitions have identical
// base-agent settings (excluding Profiles).
func SameAgentOwnFields(name string, a, b agentspec.Agent) bool {
	if !SameArgs(effectiveAgentCommand(name, a), effectiveAgentCommand(name, b)) {
		return false
	}
	aArgs, aPerm := canonicalAgentArgsPerm(name, a)
	bArgs, bPerm := canonicalAgentArgsPerm(name, b)
	if !SameArgs(aArgs, bArgs) || aPerm != bPerm {
		return false
	}
	if !SameEnv(a.Env, b.Env) {
		return false
	}
	if !eqTrim(a.Model, b.Model) || !eqTrim(a.Effort, b.Effort) {
		return false
	}
	if !sameBoolPtr3(a.Fast, b.Fast) || !sameBoolPtr3(a.Enabled, b.Enabled) {
		return false
	}
	if a.AgentAllowed() != b.AgentAllowed() || a.MetaPromptAllowed() != b.MetaPromptAllowed() {
		return false
	}
	if a.Claude.CommitSignatureEnabled() != b.Claude.CommitSignatureEnabled() ||
		a.Claude.AgentsMDFallbackEnabled() != b.Claude.AgentsMDFallbackEnabled() ||
		a.Claude.AutoMemoryEnabled() != b.Claude.AutoMemoryEnabled() {
		return false
	}
	if !eqTrim(a.Agy.OrchestratorPlanner, b.Agy.OrchestratorPlanner) ||
		!eqTrim(a.Agy.OrchestratorExecutor, b.Agy.OrchestratorExecutor) {
		return false
	}
	if a.Avatar.Normalized() != b.Avatar.Normalized() {
		return false
	}
	if normAgentSandbox(a.Sandbox) != normAgentSandbox(b.Sandbox) {
		return false
	}
	if normMCPMode(a.MCPMode) != normMCPMode(b.MCPMode) {
		return false
	}
	if normAgentProtocol(a.Protocol) != normAgentProtocol(b.Protocol) {
		return false
	}
	return normACP(a.Protocol, a.ACP) == normACP(b.Protocol, b.ACP)
}

// SameAgent reports whether two Agent definitions (including their Profiles in
// order) are semantically identical.
func SameAgent(name string, a, b agentspec.Agent) bool {
	if !SameAgentOwnFields(name, a, b) {
		return false
	}
	if len(a.Profiles) != len(b.Profiles) {
		return false
	}
	for i := range a.Profiles {
		if a.Profiles[i].Name != b.Profiles[i].Name || !SameProfile(name, a.Profiles[i], b.Profiles[i]) {
			return false
		}
	}
	return true
}

// SameProfile reports whether two Profile definitions under agentName have
// equivalent settings (ignoring Name so renames can compare bodies cleanly).
func SameProfile(agentName string, a, b agentspec.Profile) bool {
	if a.Description != b.Description || a.ReplaceArgs != b.ReplaceArgs {
		return false
	}
	aArgs, aPerm := canonicalProfileArgsPerm(agentName, a)
	bArgs, bPerm := canonicalProfileArgsPerm(agentName, b)
	if !SameArgs(aArgs, bArgs) || aPerm != bPerm {
		return false
	}
	if !SameEnv(a.Env, b.Env) {
		return false
	}
	if !eqTrim(a.Model, b.Model) || !eqTrim(a.Effort, b.Effort) {
		return false
	}
	if !sameBoolPtr3(a.Fast, b.Fast) {
		return false
	}
	if !sameBoolPtr3(a.AllowAgent, b.AllowAgent) || !sameBoolPtr3(a.AllowMetaPrompt, b.AllowMetaPrompt) {
		return false
	}
	if !sameBoolPtr3(a.Claude.CommitSignature, b.Claude.CommitSignature) ||
		!sameBoolPtr3(a.Claude.AgentsMDFallback, b.Claude.AgentsMDFallback) ||
		!sameBoolPtr3(a.Claude.AutoMemory, b.Claude.AutoMemory) {
		return false
	}
	if !eqTrim(a.Agy.OrchestratorPlanner, b.Agy.OrchestratorPlanner) ||
		!eqTrim(a.Agy.OrchestratorExecutor, b.Agy.OrchestratorExecutor) {
		return false
	}
	if a.Avatar.Normalized() != b.Avatar.Normalized() {
		return false
	}
	// On Profile, "" (inherit from agent) and "off" (explicitly disable) differ!
	if strings.TrimSpace(a.Sandbox) != strings.TrimSpace(b.Sandbox) {
		return false
	}
	if normMCPMode(a.MCPMode) != normMCPMode(b.MCPMode) {
		return false
	}
	return sameProfileContextServers(a.ContextServers, b.ContextServers)
}

func sameProfileContextServers(a, b *[]string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	sa := trimNonEmpty(*a)
	sb := trimNonEmpty(*b)
	slices.Sort(sa)
	slices.Sort(sb)
	sa = slices.Compact(sa)
	sb = slices.Compact(sb)
	return slices.Equal(sa, sb)
}

// Collection & Section 3-Way Mergers ------------------------------------------

// MergeEnv merges environment maps key by key using Symmetric Edit-Wins on
// delete vs modification conflicts.
func MergeEnv(prefix string, base, ours, theirs map[string]string, rep *MergeReport) map[string]string {
	keys := map[string]bool{}
	for k := range base {
		keys[k] = true
	}
	for k := range ours {
		keys[k] = true
	}
	for k := range theirs {
		keys[k] = true
	}
	var out map[string]string
	set := func(k, v string) {
		if out == nil {
			out = map[string]string{}
		}
		out[k] = v
	}
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		bVal, inB := base[k]
		oVal, inO := ours[k]
		tVal, inT := theirs[k]
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}

		switch {
		case inO == inB && (!inO || oVal == bVal):
			// Page did not touch k.
			if inT {
				set(k, tVal)
			}
		case inO == inT && (!inO || oVal == tVal):
			// Page and disk converged.
			if inT {
				set(k, tVal)
			}
		case inB && !inO:
			// Deleted on page.
			if inT && tVal != bVal {
				// Modified on disk while deleted on page -> Keep disk edit.
				set(k, tVal)
				if rep != nil {
					rep.Kept = appendUnique(rep.Kept, path)
				}
			}
		case inB && inO && !inT:
			// Edited on page while deleted on disk -> Revive page edit.
			set(k, oVal)
			if rep != nil {
				rep.Revived = appendUnique(rep.Revived, path)
			}
		default:
			// Added or modified on page (and possibly on disk too).
			if inT && (!inB || tVal != bVal) && rep != nil {
				rep.Overrode = appendUnique(rep.Overrode, path)
			}
			set(k, oVal)
		}
	}
	return out
}

// MergeOrderedSet merges string slices as an ordered set keyed by keyFn
// (keeping theirs's spelling/order for surviving entries and appending newly
// added ours entries at the end).
func MergeOrderedSet(base, ours, theirs []string, keyFn func(string) string) []string {
	if keyFn == nil {
		keyFn = strings.TrimSpace
	}
	baseSet := map[string]bool{}
	for _, s := range trimNonEmpty(base) {
		baseSet[keyFn(s)] = true
	}
	oursList := trimNonEmpty(ours)
	oursSet := map[string]bool{}
	for _, s := range oursList {
		oursSet[keyFn(s)] = true
	}
	theirsList := trimNonEmpty(theirs)

	seen := map[string]bool{}
	var out []string
	// Keep theirs entries unless removed by ours (in base but not in ours).
	for _, s := range theirsList {
		k := keyFn(s)
		if k == "" || seen[k] {
			continue
		}
		if baseSet[k] && !oursSet[k] {
			continue
		}
		seen[k] = true
		out = append(out, s)
	}
	// Append entries newly added in ours (in ours, not in base, not yet in out).
	for _, s := range oursList {
		k := keyFn(s)
		if k == "" || seen[k] || baseSet[k] {
			continue
		}
		seen[k] = true
		out = append(out, s)
	}
	return out
}

// MergeProjectDirs merges project storage folders by expanded clean path while
// preserving ~/ display shorthand and promoting a newly selected default folder
// (index 0) to the front.
func MergeProjectDirs(base, ours, theirs []string, rep *MergeReport) []string {
	nb := NormalizeProjectDirs(base)
	no := NormalizeProjectDirs(ours)
	nt := NormalizeProjectDirs(theirs)
	if SameProjectDirs(no, nb) {
		return nt
	}
	merged := MergeOrderedSet(nb, no, nt, projectDirKey)

	// Check whether ours explicitly changed the default directory (index 0).
	baseDef := ""
	if len(nb) > 0 {
		baseDef = projectDirKey(nb[0])
	}
	oursDef := ""
	if len(no) > 0 {
		oursDef = projectDirKey(no[0])
	}
	if oursDef != "" && oursDef != baseDef {
		idx := slices.IndexFunc(merged, func(d string) bool { return projectDirKey(d) == oursDef })
		if idx > 0 {
			chosen := merged[idx]
			merged = append([]string{chosen}, slices.Delete(merged, idx, idx+1)...)
		} else if idx < 0 {
			// Chosen default had been deleted on disk while promoted on page -> revive at index 0.
			merged = append([]string{no[0]}, merged...)
			if rep != nil {
				rep.Revived = appendUnique(rep.Revived, "project_dirs."+no[0])
			}
		}
	}
	return NormalizeProjectDirs(merged)
}

// MergeDiscovery merges Discovery three ways.
func MergeDiscovery(base, ours, theirs Discovery, rep *MergeReport) Discovery {
	return Discovery{
		MDNS:         MergeScalar("discovery.mdns", base.MDNS, ours.MDNS, theirs.MDNS, eqBool, rep),
		Tailscale:    MergeScalar("discovery.tailscale", base.Tailscale, ours.Tailscale, theirs.Tailscale, eqBool, rep),
		TailnetHosts: MergeOrderedSet(base.TailnetHosts, ours.TailnetHosts, theirs.TailnetHosts, strings.ToLower),
	}
}

// MergeAutoNameSessions merges AutoNameSessions three ways.
func MergeAutoNameSessions(base, ours, theirs bool, rep *MergeReport) bool {
	return MergeScalar("auto_name_sessions", base, ours, theirs, eqBool, rep)
}

// MergeFollowUp merges FollowUp three ways.
func MergeFollowUp(base, ours, theirs string, rep *MergeReport) string {
	same := func(a, b string) bool {
		a, _ = ParseFollowUp(a)
		b, _ = ParseFollowUp(b)
		return a == b
	}
	return MergeScalar("follow_up", base, ours, theirs, same, rep)
}

// MergeAdaptiveTitles merges AdaptiveTitles three ways.
func MergeAdaptiveTitles(base, ours, theirs bool, rep *MergeReport) bool {
	return MergeScalar("adaptive_titles", base, ours, theirs, eqBool, rep)
}

func normMCPMode(raw string) string {
	norm, err := agentspec.NormalizeMCPMode(raw)
	if err != nil {
		return strings.ToLower(strings.TrimSpace(raw))
	}
	return norm
}

func eqMCPMode(a, b string) bool { return normMCPMode(a) == normMCPMode(b) }

// MergeAgentMCPMode merges AgentMCPMode three ways.
func MergeAgentMCPMode(base, ours, theirs string, rep *MergeReport) string {
	return normMCPMode(MergeScalar("agent_mcp_mode", base, ours, theirs, eqMCPMode, rep))
}

// MergeShell merges Shell command, flags, and environment variables.
func MergeShell(base, ours, theirs agentspec.Shell, rep *MergeReport) agentspec.Shell {
	return agentspec.Shell{
		Command: slices.Clone(MergeScalar("shell.command", base.Command, ours.Command, theirs.Command, SameArgs, rep)),
		Args:    slices.Clone(MergeScalar("shell.args", base.Args, ours.Args, theirs.Args, SameArgs, rep)),
		Env:     MergeEnv("shell.env", base.Env, ours.Env, theirs.Env, rep),
	}
}

// MergeP2P merges P2P and P2P.Mesh three ways while enforcing PR #65's
// dedicated mesh fail-closed and cross-validation rules.
func MergeP2P(base, ours, theirs P2P, opts P2PMergeOptions, rep *MergeReport) (P2P, error) {
	brokenSinceRead := theirs.Mesh.DecodeError() != nil && !SameMeshWritten(theirs.Mesh, base.Mesh)
	if opts.MeshEdited && !opts.NetIDCleared && theirs.Mesh.DecodeError() != nil && (brokenSinceRead || opts.HeldOverABreak) {
		return P2P{}, ErrMeshBrokenSinceRead
	}

	var out P2P
	out.Disabled = MergeScalar("p2p.disabled", base.Disabled, ours.Disabled, theirs.Disabled, eqBool, rep)
	out.Listen = strings.TrimSpace(MergeScalar("p2p.listen", base.Listen, ours.Listen, theirs.Listen, eqTrim, rep))
	if _, _, err := (P2P{Listen: out.Listen}).HostPort(); err != nil {
		return P2P{}, err
	}

	lanBool := MergeScalar("p2p.lan", base.LANEnabled(), ours.LANEnabled(), theirs.LANEnabled(), eqBool, rep)
	if ours.LANEnabled() == base.LANEnabled() {
		out.LAN = cloneBoolPtr(theirs.LAN)
	} else {
		out.LAN = &lanBool
	}

	i2pBool := MergeScalar("p2p.i2p_fallback", base.I2PFallbackEnabled(), ours.I2PFallbackEnabled(), theirs.I2PFallbackEnabled(), eqBool, rep)
	if ours.I2PFallbackEnabled() == base.I2PFallbackEnabled() {
		out.I2PFallback = cloneBoolPtr(theirs.I2PFallback)
	} else {
		out.I2PFallback = &i2pBool
	}

	out.RelayedOnly = MergeScalar("p2p.relayed_only", base.RelayedOnly, ours.RelayedOnly, theirs.RelayedOnly, eqBool, rep)
	if ours.EffectiveParticipation() == base.EffectiveParticipation() {
		out.Participation = theirs.Participation
		out.Relay = theirs.Relay
	} else if ours.EffectiveParticipation() == theirs.EffectiveParticipation() {
		out.Participation = theirs.Participation
		out.Relay = theirs.Relay
	} else {
		if rep != nil && theirs.EffectiveParticipation() != base.EffectiveParticipation() {
			rep.Overrode = appendUnique(rep.Overrode, "p2p.participation")
		}
		out.Participation = ours.EffectiveParticipation()
		out.Relay = false
	}
	out.Relays = slices.Clone(theirs.Relays)

	if !opts.MeshEdited {
		out.Mesh = theirs.Mesh.Clone()
		if !out.Disabled && theirs.Mesh.DecodeError() == nil {
			if err := (P2P{Listen: out.Listen, Mesh: out.Mesh}).ValidateMesh(); err != nil {
				was := P2P{Listen: theirs.Listen, Mesh: theirs.Mesh}
				if out.Listen != theirs.Listen && was.ValidateMesh() == nil {
					return P2P{}, fmt.Errorf("the dedicated mesh: %w", err)
				}
			}
		}
		return out, nil
	}

	// Mesh was edited on the page: merge its 8 fields individually.
	var m Mesh
	if opts.NetIDEdited {
		if rep != nil && theirs.Mesh.NetID != base.Mesh.NetID && ours.Mesh.NetID != theirs.Mesh.NetID {
			rep.Overrode = appendUnique(rep.Overrode, "p2p.mesh.net_id")
		}
		m.NetID = ours.Mesh.NetID
	} else {
		m.NetID = theirs.Mesh.NetID
	}

	m.Advertise = strings.TrimSpace(MergeScalar("p2p.mesh.advertise", base.Mesh.Advertise, ours.Mesh.Advertise, theirs.Mesh.Advertise, eqTrim, rep))

	eqFloodfills := func(a, b []string) bool {
		ca, cb := make([]string, len(a)), make([]string, len(b))
		for i, v := range a {
			ca[i] = OneLineFloodfill(v)
		}
		for i, v := range b {
			cb[i] = OneLineFloodfill(v)
		}
		return slices.Equal(ca, cb)
	}
	if !opts.FloodfillsEdited && eqFloodfills(ours.Mesh.Floodfills, base.Mesh.Floodfills) {
		m.Floodfills = slices.Clone(theirs.Mesh.Floodfills)
	} else {
		m.Floodfills = slices.Clone(MergeScalar("p2p.mesh.floodfills", base.Mesh.Floodfills, ours.Mesh.Floodfills, theirs.Mesh.Floodfills, eqFloodfills, rep))
	}

	m.ReseedURLs = slices.Clone(MergeScalar("p2p.mesh.reseed_urls", base.Mesh.ReseedURLs, ours.Mesh.ReseedURLs, theirs.Mesh.ReseedURLs, SameOrderedStrings, rep))
	m.ReseedCerts = slices.Clone(MergeScalar("p2p.mesh.reseed_certs", base.Mesh.ReseedCerts, ours.Mesh.ReseedCerts, theirs.Mesh.ReseedCerts, SameOrderedStrings, rep))

	eqAllowed := func(a, b []string) bool {
		return slices.Equal(RouterHashLines(a), RouterHashLines(b))
	}
	m.AllowRouters = slices.Clone(MergeScalar("p2p.mesh.allow_routers", base.Mesh.AllowRouters, ours.Mesh.AllowRouters, theirs.Mesh.AllowRouters, eqAllowed, rep))

	if !opts.AdmissionEdited && MeshAllowlistShown(ours.Mesh.Admission) == MeshAllowlistShown(base.Mesh.Admission) {
		if MeshAllowlistShown(theirs.Mesh.Admission) {
			m.Admission = MeshAdmissionAllowlist
		}
	} else {
		allow := MergeScalar("p2p.mesh.admission", MeshAllowlistShown(base.Mesh.Admission), MeshAllowlistShown(ours.Mesh.Admission), MeshAllowlistShown(theirs.Mesh.Admission), eqBool, rep)
		if allow {
			m.Admission = MeshAdmissionAllowlist
		}
	}

	m.Exclusive = MergeScalar("p2p.mesh.exclusive", base.Mesh.Exclusive, ours.Mesh.Exclusive, theirs.Mesh.Exclusive, eqBool, rep)
	if !m.Exclusive && theirs.Mesh.SaysNotExclusive() {
		m.SayNotExclusive()
	}

	if theirs.Mesh.DecodeError() != nil && !m.Enabled() && !opts.NetIDEdited {
		return P2P{}, ErrMeshUnreadNetID
	}
	if err := (P2P{Listen: out.Listen, Mesh: m}).ValidateMesh(); err != nil {
		return P2P{}, fmt.Errorf("the dedicated mesh: %w", err)
	}
	if checked := m.WithoutRelativeFiles(); m.Enabled() && opts.ValidateFiles && (P2P{Listen: out.Listen, Mesh: checked}).ValidateMesh() == nil {
		if _, _, err := checked.LoadFloodfills(); err != nil {
			return P2P{}, fmt.Errorf("the dedicated mesh: %w", err)
		}
		if len(checked.ReseedURLs) > 0 {
			if _, err := checked.LoadReseedCerts(); err != nil {
				return P2P{}, fmt.Errorf("the dedicated mesh: %w", err)
			}
		}
	}
	out.Mesh = m
	return out, nil
}

// MergeAgents merges the configured Agents map (built-in overrides + custom
// agents + per-agent profiles) three ways.
func MergeAgents(base, ours, theirs map[string]agentspec.Agent, opts AgentsMergeOptions, rep *MergeReport) (AgentsMergeResult, error) {
	res := AgentsMergeResult{
		Agents:          map[string]agentspec.Agent{},
		DirtyAgents:     map[string]bool{},
		ConsumerRenames: map[string]string{},
	}

	renameFromByTo := map[string]string{}
	renameToByFrom := map[string]string{}
	for _, r := range opts.AgentRenames {
		if r.From != "" && r.To != "" && r.From != r.To {
			renameFromByTo[r.To] = r.From
			renameToByFrom[r.From] = r.To
		}
	}

	allNames := map[string]bool{}
	for k := range agentspec.Builtin {
		allNames[k] = true
	}
	for k := range base {
		allNames[k] = true
	}
	for k := range ours {
		allNames[k] = true
	}
	for k := range theirs {
		allNames[k] = true
	}

	for _, name := range slices.Sorted(maps.Keys(allNames)) {
		if name == agentspec.ShellName {
			continue
		}
		if to, renamedOut := renameToByFrom[name]; renamedOut && to != name {
			// Handled under its target name `to`.
			res.DirtyAgents[name] = true
			continue
		}

		origName := name
		isRename := false
		if from, ok := renameFromByTo[name]; ok {
			origName = from
			isRename = true
			if _, collision := theirs[name]; collision {
				if _, wasInBase := base[name]; !wasInBase {
					return res, &AgentRenameConflictError{From: from, To: name}
				}
			}
		}

		_, isBuiltin := agentspec.Builtin[name]
		bAgent, inB := lookupForMerge(origName, base)
		oAgent, inO := lookupForMerge(name, ours)
		tAgent, inT := lookupForMerge(origName, theirs)
		_, explicitInTheirs := theirs[origName]

		if isBuiltin {
			merged, profRenames, err := mergeSingleAgent(name, bAgent, oAgent, tAgent, opts.ProfileRenames[name], rep)
			if err != nil {
				return res, err
			}
			for afterP, beforeP := range profRenames {
				res.ConsumerRenames[AgentSecretKey(name, afterP)] = AgentSecretKey(name, beforeP)
			}
			if SameAgent(name, merged, tAgent) {
				if explicitInTheirs {
					res.Agents[name] = cloneAgentSpec(theirs[name])
				}
				continue
			}
			res.DirtyAgents[name] = true
			if !isDefaultBuiltinAgent(name, merged) || explicitInTheirs {
				res.Agents[name] = merged
			}
			continue
		}

		// Custom agent lifecycle (add, edit, rename, delete vs edit).
		switch {
		case !inO && !inB:
			// Added on disk only -> keep untouched.
			if inT {
				res.Agents[name] = cloneAgentSpec(tAgent)
			}

		case !inO && inB:
			// Deleted on page.
			if inT && !SameAgent(origName, tAgent, bAgent) {
				// Modified on disk (including child profile edits/additions) -> Keep!
				res.Agents[origName] = cloneAgentSpec(tAgent)
				if rep != nil {
					rep.Kept = appendUnique(rep.Kept, "agents."+origName)
				}
			} else if inT {
				res.DirtyAgents[origName] = true
			}

		case inO && inB && !inT:
			// Deleted on disk.
			if isRename || !SameAgent(name, oAgent, bAgent) {
				res.Agents[name] = cloneAgentSpec(oAgent)
				res.DirtyAgents[name] = true
				if rep != nil {
					rep.Revived = appendUnique(rep.Revived, "agents."+name)
				}
			}

		case inO && !inB && !inT:
			// Newly added on page.
			res.Agents[name] = cloneAgentSpec(oAgent)
			res.DirtyAgents[name] = true

		default:
			// Present on both page and disk (either edited from base, renamed, or added on both sides).
			baseForMerge := bAgent
			if !inB {
				baseForMerge = agentspec.Agent{}
			}
			merged, profRenames, err := mergeSingleAgent(name, baseForMerge, oAgent, tAgent, opts.ProfileRenames[name], rep)
			if err != nil {
				return res, err
			}
			if isRename {
				res.ConsumerRenames[AgentSecretKey(name, "")] = AgentSecretKey(origName, "")
				for _, p := range merged.Profiles {
					origP := p.Name
					if bp, ok := profRenames[p.Name]; ok {
						origP = bp
					}
					res.ConsumerRenames[AgentSecretKey(name, p.Name)] = AgentSecretKey(origName, origP)
				}
				res.Agents[name] = merged
				res.DirtyAgents[name] = true
				res.DirtyAgents[origName] = true
				continue
			}
			for afterP, beforeP := range profRenames {
				res.ConsumerRenames[AgentSecretKey(name, afterP)] = AgentSecretKey(name, beforeP)
			}
			res.Agents[name] = merged
			if !SameAgent(name, merged, tAgent) {
				res.DirtyAgents[name] = true
			}
		}
	}

	if len(res.Agents) == 0 {
		res.Agents = nil
	}
	return res, nil
}

func lookupForMerge(name string, m map[string]agentspec.Agent) (agentspec.Agent, bool) {
	if a, ok := m[name]; ok {
		if !a.Launchable() {
			if def, builtin := agentspec.Builtin[name]; builtin {
				a.Command = slices.Clone(def)
			}
		}
		return a, true
	}
	if def, builtin := agentspec.Builtin[name]; builtin {
		return agentspec.Agent{Command: slices.Clone(def)}, true
	}
	return agentspec.Agent{}, false
}

func isDefaultBuiltinAgent(name string, a agentspec.Agent) bool {
	def, ok := agentspec.Builtin[name]
	if !ok {
		return false
	}
	return SameAgent(name, a, agentspec.Agent{Command: def})
}

type profileSandboxPolicy int

const (
	profileSandboxNormal profileSandboxPolicy = iota
	profileSandboxClearKeepOurs
	profileSandboxClearOverrideTheirs
	profileSandboxClearSilent
)

func recordACPFieldDiffs(prefix string, base, other agentspec.ACPSettings, dst *[]string) {
	if dst == nil {
		return
	}
	if other.Version != base.Version {
		*dst = appendUnique(*dst, prefix+".acp.version")
	}
	if other.Transport != base.Transport {
		*dst = appendUnique(*dst, prefix+".acp.transport")
	}
	if other.Endpoint != base.Endpoint {
		*dst = appendUnique(*dst, prefix+".acp.endpoint")
	}
	if other.AllowFS != base.AllowFS {
		*dst = appendUnique(*dst, prefix+".acp.allow_fs")
	}
	if other.AllowTerminal != base.AllowTerminal {
		*dst = appendUnique(*dst, prefix+".acp.allow_terminal")
	}
	if other.AuthMethod != base.AuthMethod {
		*dst = appendUnique(*dst, prefix+".acp.auth_method")
	}
}

func mergeACPEndpointPair(prefix, bT, bE, oT, oE, tT, tE string, rep *MergeReport) (string, string) {
	if oT == bT && oE == bE {
		return tT, tE
	}
	if oT == tT && oE == tE {
		return tT, tE
	}
	if rep != nil {
		if tT != bT {
			rep.Overrode = appendUnique(rep.Overrode, prefix+".acp.transport")
		}
		if tE != bE {
			rep.Overrode = appendUnique(rep.Overrode, prefix+".acp.endpoint")
		}
	}
	return oT, oE
}

func mergeACPSettings(prefix string, bACP, oACP, tACP agentspec.ACPSettings, rep *MergeReport) *agentspec.ACPSettings {
	ver := MergeScalar(prefix+".acp.version", bACP.Version, oACP.Version, tACP.Version, eqTrim, rep)
	transport, endpoint := mergeACPEndpointPair(prefix, bACP.Transport, bACP.Endpoint, oACP.Transport, oACP.Endpoint, tACP.Transport, tACP.Endpoint, rep)
	allowFS := MergeScalar(prefix+".acp.allow_fs", bACP.AllowFS, oACP.AllowFS, tACP.AllowFS, eqBool, rep)
	allowTerm := MergeScalar(prefix+".acp.allow_terminal", bACP.AllowTerminal, oACP.AllowTerminal, tACP.AllowTerminal, eqBool, rep)
	auth := MergeScalar(prefix+".acp.auth_method", bACP.AuthMethod, oACP.AuthMethod, tACP.AuthMethod, eqTrim, rep)
	return acpSettingsPtr(agentspec.ACPSettings{
		Version:       ver,
		Transport:     transport,
		Endpoint:      endpoint,
		AllowFS:       allowFS,
		AllowTerminal: allowTerm,
		AuthMethod:    auth,
	})
}

// mergeAvatar merges an avatar whole: one side's bot in the other's colour is
// what neither picked.
func mergeAvatar(prefix string, base, ours, theirs agentspec.Avatar, rep *MergeReport) agentspec.Avatar {
	same := func(a, b agentspec.Avatar) bool { return a.Normalized() == b.Normalized() }
	return MergeScalar(prefix+".avatar", base, ours, theirs, same, rep).Normalized()
}

func restoreBuiltinIfUnlaunchable(name string, out *agentspec.Agent) {
	if !out.Launchable() {
		if def, builtin := agentspec.Builtin[name]; builtin {
			out.Command = slices.Clone(def)
		}
	}
}

func mergeSingleAgent(
	name string,
	base, ours, theirs agentspec.Agent,
	profRenames []Rename,
	rep *MergeReport,
) (agentspec.Agent, map[string]string, error) {
	prefix := "agents." + name
	var out agentspec.Agent

	bArgs, bPerm := canonicalAgentArgsPerm(name, base)
	oArgs, oPerm := canonicalAgentArgsPerm(name, ours)
	tArgs, tPerm := canonicalAgentArgsPerm(name, theirs)
	out.Args = slices.Clone(MergeScalar(prefix+".args", bArgs, oArgs, tArgs, SameArgs, rep))
	mergedPerm := MergeScalar(prefix+".permission", bPerm, oPerm, tPerm, eqTrim, rep)
	if oPerm == bPerm && SameArgs(oArgs, bArgs) {
		out.Permission = theirs.Permission
		out.Yolo = theirs.Yolo
		out.Args = slices.Clone(theirs.Args)
	} else {
		out.Permission = mergedPerm
		out.Yolo = mergedPerm == agentspec.PermissionYOLO
	}

	out.Env = MergeEnv(prefix+".env", base.Env, ours.Env, theirs.Env, rep)
	out.Model = strings.TrimSpace(MergeScalar(prefix+".model", base.Model, ours.Model, theirs.Model, eqTrim, rep))
	out.Effort = strings.TrimSpace(MergeScalar(prefix+".effort", base.Effort, ours.Effort, theirs.Effort, eqTrim, rep))
	out.Fast = cloneBoolPtr(MergeScalar(prefix+".fast", base.Fast, ours.Fast, theirs.Fast, sameBoolPtr3, rep))
	out.Enabled = cloneBoolPtr(MergeScalar(prefix+".enabled", base.Enabled, ours.Enabled, theirs.Enabled, sameBoolPtr3, rep))
	out.Avatar = mergeAvatar(prefix, base.Avatar, ours.Avatar, theirs.Avatar, rep)

	allowAgent := MergeScalar(prefix+".allow_agent", base.AgentAllowed(), ours.AgentAllowed(), theirs.AgentAllowed(), eqBool, rep)
	if !allowAgent {
		off := false
		out.AllowAgent = &off
	} else if ours.AgentAllowed() == base.AgentAllowed() {
		out.AllowAgent = cloneBoolPtr(theirs.AllowAgent)
	}

	allowMeta := MergeScalar(prefix+".allow_meta_prompt", base.MetaPromptAllowed(), ours.MetaPromptAllowed(), theirs.MetaPromptAllowed(), eqBool, rep)
	if !allowMeta {
		off := false
		out.AllowMetaPrompt = &off
	} else if ours.MetaPromptAllowed() == base.MetaPromptAllowed() {
		out.AllowMetaPrompt = cloneBoolPtr(theirs.AllowMetaPrompt)
	}

	commitSig := MergeScalar(prefix+".claude.commit_signature", base.Claude.CommitSignatureEnabled(), ours.Claude.CommitSignatureEnabled(), theirs.Claude.CommitSignatureEnabled(), eqBool, rep)
	if commitSig {
		on := true
		out.Claude.CommitSignature = &on
	} else if ours.Claude.CommitSignatureEnabled() == base.Claude.CommitSignatureEnabled() {
		out.Claude.CommitSignature = cloneBoolPtr(theirs.Claude.CommitSignature)
	}
	agentsMD := MergeScalar(prefix+".claude.agents_md_fallback", base.Claude.AgentsMDFallbackEnabled(), ours.Claude.AgentsMDFallbackEnabled(), theirs.Claude.AgentsMDFallbackEnabled(), eqBool, rep)
	if !agentsMD {
		off := false
		out.Claude.AgentsMDFallback = &off
	} else if ours.Claude.AgentsMDFallbackEnabled() == base.Claude.AgentsMDFallbackEnabled() {
		out.Claude.AgentsMDFallback = cloneBoolPtr(theirs.Claude.AgentsMDFallback)
	}
	autoMem := MergeScalar(prefix+".claude.auto_memory", base.Claude.AutoMemoryEnabled(), ours.Claude.AutoMemoryEnabled(), theirs.Claude.AutoMemoryEnabled(), eqBool, rep)
	out.Claude.AutoMemory = nil
	if !autoMem {
		off := false
		out.Claude.AutoMemory = &off
	} else if ours.Claude.AutoMemoryEnabled() == base.Claude.AutoMemoryEnabled() {
		out.Claude.AutoMemory = cloneBoolPtr(theirs.Claude.AutoMemory)
	}
	out.Agy.OrchestratorPlanner = strings.TrimSpace(MergeScalar(prefix+".agy.orchestrator_planner", base.Agy.OrchestratorPlanner, ours.Agy.OrchestratorPlanner, theirs.Agy.OrchestratorPlanner, eqTrim, rep))
	out.Agy.OrchestratorExecutor = strings.TrimSpace(MergeScalar(prefix+".agy.orchestrator_executor", base.Agy.OrchestratorExecutor, ours.Agy.OrchestratorExecutor, theirs.Agy.OrchestratorExecutor, eqTrim, rep))
	out.MCPMode = normMCPMode(MergeScalar(prefix+".mcp_mode", base.MCPMode, ours.MCPMode, theirs.MCPMode, eqMCPMode, rep))

	// Atomic Launch Mode 3-way merge: Protocol + ACP.* + Command (+ clearing base
	// & profile Sandboxes whenever the merged agent is endpoint-only ACP).
	bRemote := base.IsRemoteACP()
	oRemote := ours.IsRemoteACP()
	tRemote := theirs.IsRemoteACP()
	bCmd := effectiveAgentCommand(name, base)
	oCmd := effectiveAgentCommand(name, ours)
	tCmd := effectiveAgentCommand(name, theirs)
	bACP := normACP(base.Protocol, base.ACP)
	oACP := normACP(ours.Protocol, ours.ACP)
	tACP := normACP(theirs.Protocol, theirs.ACP)
	eqAgentSandbox := func(a, b string) bool { return normAgentSandbox(a) == normAgentSandbox(b) }
	eqProto := func(a, b string) bool { return normAgentProtocol(a) == normAgentProtocol(b) }

	sbPolicy := profileSandboxNormal
	switch {
	case oRemote && tRemote:
		// Case E: both sides are endpoint-only ACP.
		out.Protocol = agentspec.ProtocolACP
		out.Command = nil
		out.Sandbox = ""
		out.ACP = mergeACPSettings(prefix, bACP, oACP, tACP, rep)
		sbPolicy = profileSandboxClearSilent

	case !oRemote && tRemote && !bRemote:
		// Cases B & C: theirs switched to endpoint-only while ours stayed non-remote
		// (editing command, sandbox, profile sandbox, etc.). Adopt theirs's
		// endpoint-only mode atomically; never synthesize a hybrid or !Confinable agent.
		out.Protocol = agentspec.ProtocolACP
		out.Command = nil
		out.Sandbox = ""
		out.ACP = acpSettingsPtr(tACP)
		sbPolicy = profileSandboxClearKeepOurs
		if rep != nil {
			if !SameArgs(oCmd, bCmd) {
				rep.Kept = appendUnique(rep.Kept, prefix+".command")
			}
			if !eqAgentSandbox(ours.Sandbox, base.Sandbox) && normAgentSandbox(ours.Sandbox) != "" {
				rep.Kept = appendUnique(rep.Kept, prefix+".sandbox")
			}
			if !eqProto(ours.Protocol, base.Protocol) {
				rep.Kept = appendUnique(rep.Kept, prefix+".protocol")
			}
			if ours.IsACP() {
				recordACPFieldDiffs(prefix, bACP, oACP, &rep.Kept)
			}
		}

	case bRemote && !oRemote && tRemote:
		// Case A: base was endpoint-only, ours switched to PTY/stdio (non-remote),
		// theirs stayed endpoint-only (possibly editing acp.*). Ours wins non-remote mode.
		out.Protocol = normAgentProtocol(ours.Protocol)
		out.Command = slices.Clone(ours.Command)
		if out.IsACP() {
			out.ACP = acpSettingsPtr(oACP)
		}
		restoreBuiltinIfUnlaunchable(name, &out)
		out.Sandbox = normAgentSandbox(ours.Sandbox)
		if rep != nil {
			recordACPFieldDiffs(prefix, bACP, tACP, &rep.Overrode)
		}

	case oRemote && !tRemote && (!bRemote || oACP != bACP):
		// Case D: ours switched to (or edited while in) endpoint-only ACP while
		// theirs is non-remote (editing command/sandbox or switching away).
		out.Protocol = agentspec.ProtocolACP
		out.Command = nil
		out.Sandbox = ""
		out.ACP = acpSettingsPtr(oACP)
		sbPolicy = profileSandboxClearOverrideTheirs
		if rep != nil {
			if !SameArgs(tCmd, bCmd) {
				rep.Overrode = appendUnique(rep.Overrode, prefix+".command")
			}
			if !eqAgentSandbox(theirs.Sandbox, base.Sandbox) && normAgentSandbox(theirs.Sandbox) != "" {
				rep.Overrode = appendUnique(rep.Overrode, prefix+".sandbox")
			}
			if !eqProto(theirs.Protocol, base.Protocol) {
				rep.Overrode = appendUnique(rep.Overrode, prefix+".protocol")
			}
			if theirs.IsACP() {
				recordACPFieldDiffs(prefix, bACP, tACP, &rep.Overrode)
			}
		}

	case bRemote && oRemote && !tRemote:
		// Base was endpoint-only, ours did not edit launch mode (oACP == bACP),
		// and theirs switched to non-remote. Adopt theirs's non-remote launch mode.
		out.Protocol = normAgentProtocol(theirs.Protocol)
		out.Command = slices.Clone(theirs.Command)
		if out.IsACP() {
			out.ACP = acpSettingsPtr(tACP)
		}
		restoreBuiltinIfUnlaunchable(name, &out)
		if eqAgentSandbox(ours.Sandbox, base.Sandbox) {
			out.Sandbox = theirs.Sandbox
		} else {
			out.Sandbox = normAgentSandbox(MergeScalar(prefix+".sandbox", base.Sandbox, ours.Sandbox, theirs.Sandbox, eqAgentSandbox, rep))
		}

	default:
		// Case F: neither side is endpoint-only.
		if SameArgs(oCmd, bCmd) {
			out.Command = slices.Clone(theirs.Command)
			if len(out.Command) == 0 && len(tCmd) > 0 {
				out.Command = slices.Clone(tCmd)
			}
		} else {
			out.Command = slices.Clone(MergeScalar(prefix+".command", bCmd, oCmd, tCmd, SameArgs, rep))
		}
		if eqAgentSandbox(ours.Sandbox, base.Sandbox) {
			out.Sandbox = theirs.Sandbox
		} else {
			out.Sandbox = normAgentSandbox(MergeScalar(prefix+".sandbox", base.Sandbox, ours.Sandbox, theirs.Sandbox, eqAgentSandbox, rep))
		}
		out.Protocol = normAgentProtocol(MergeScalar(prefix+".protocol", base.Protocol, ours.Protocol, theirs.Protocol, eqProto, rep))
		if out.IsACP() {
			out.ACP = mergeACPSettings(prefix, bACP, oACP, tACP, rep)
		} else if rep != nil && theirs.IsACP() && !eqProto(ours.Protocol, base.Protocol) {
			recordACPFieldDiffs(prefix, bACP, tACP, &rep.Overrode)
		}
		restoreBuiltinIfUnlaunchable(name, &out)
	}

	profs, renamedMap, err := mergeProfiles(name, base.Profiles, ours.Profiles, theirs.Profiles, profRenames, sbPolicy, rep)
	if err != nil {
		return out, nil, err
	}
	out.Profiles = profs
	return out, renamedMap, nil
}

func sanitizeStandaloneProfileSandbox(agentName string, p *agentspec.Profile, fromOurs bool, sbPolicy profileSandboxPolicy, rep *MergeReport) {
	if sbPolicy == profileSandboxNormal || normAgentSandbox(p.Sandbox) == "" {
		return
	}
	p.Sandbox = ""
	if rep == nil {
		return
	}
	path := "agents." + agentName + ".profiles." + p.Name + ".sandbox"
	if fromOurs && sbPolicy == profileSandboxClearKeepOurs {
		rep.Kept = appendUnique(rep.Kept, path)
	} else if !fromOurs && sbPolicy == profileSandboxClearOverrideTheirs {
		rep.Overrode = appendUnique(rep.Overrode, path)
	}
}

func mergeProfiles(
	agentName string,
	base, ours, theirs []agentspec.Profile,
	renames []Rename,
	sbPolicy profileSandboxPolicy,
	rep *MergeReport,
) ([]agentspec.Profile, map[string]string, error) {
	baseByName := make(map[string]agentspec.Profile, len(base))
	for _, p := range base {
		baseByName[p.Name] = p
	}
	oursByName := make(map[string]agentspec.Profile, len(ours))
	for _, p := range ours {
		oursByName[p.Name] = p
	}
	theirsByName := make(map[string]agentspec.Profile, len(theirs))
	for _, p := range theirs {
		theirsByName[p.Name] = p
	}

	fromByTo := map[string]string{}
	toByFrom := map[string]string{}
	for _, r := range renames {
		if r.From != "" && r.To != "" && r.From != r.To {
			fromByTo[r.To] = r.From
			toByFrom[r.From] = r.To
		}
	}

	// Detect target collision: renaming From -> To when theirs already has a
	// distinct To. One renamed away on the page is none, nor is one the page
	// deleted to free its name, unless it was edited on disk since.
	for to, from := range fromByTo {
		tp, theirsHasTo := theirsByName[to]
		if _, toWasRenamedAway := toByFrom[to]; !theirsHasTo || toWasRenamedAway {
			continue
		}
		if bp, wasInBase := baseByName[to]; !wasInBase || !SameProfile(agentName, tp, bp) {
			return nil, nil, &ProfileRenameConflictError{Agent: agentName, From: from, To: to}
		}
	}

	renamedOut := map[string]string{}
	placed := map[string]bool{}
	var out []agentspec.Profile

	// 1) Walk theirs in disk order so surviving and renamed profiles stay in place.
	for _, tp := range theirs {
		origName := tp.Name
		targetName := origName
		isRenamed := false
		if to, ok := toByFrom[origName]; ok {
			targetName = to
			isRenamed = true
		} else if _, reused := fromByTo[origName]; reused {
			continue // deleted on page; its name is another's now
		}

		bp, inB := baseByName[origName]
		op, inO := oursByName[targetName]

		switch {
		case !inO && !inB:
			// Newly added on disk -> keep!
			cp := cloneProfileSpec(tp)
			sanitizeStandaloneProfileSandbox(agentName, &cp, false, sbPolicy, rep)
			out = append(out, cp)
			placed[targetName] = true

		case !inO && inB:
			// Deleted on page.
			if !SameProfile(agentName, tp, bp) {
				// Edited on disk while deleted on page -> Keep disk edit!
				cp := cloneProfileSpec(tp)
				sanitizeStandaloneProfileSandbox(agentName, &cp, false, sbPolicy, rep)
				out = append(out, cp)
				placed[origName] = true
				if rep != nil {
					rep.Kept = appendUnique(rep.Kept, agentName+":"+origName)
				}
			}

		case inO:
			baseProf := bp
			if !inB {
				baseProf = agentspec.Profile{Name: origName}
			}
			merged := mergeSingleProfile(agentName, targetName, baseProf, op, tp, sbPolicy, rep)
			out = append(out, merged)
			placed[targetName] = true
			if isRenamed {
				renamedOut[targetName] = origName
			}
		}
	}

	// 2) Walk ours in page order for newly added profiles and profiles revived
	// after being deleted on disk.
	for _, op := range ours {
		if placed[op.Name] {
			continue
		}
		origName := op.Name
		isRenamed := false
		if from, ok := fromByTo[op.Name]; ok {
			origName = from
			isRenamed = true
		}
		bp, inB := baseByName[origName]
		if _, movedAway := toByFrom[op.Name]; !inB || (movedAway && !isRenamed) {
			// Newly added on page, perhaps under a name another was renamed from.
			cp := cloneProfileSpec(op)
			sanitizeStandaloneProfileSandbox(agentName, &cp, true, sbPolicy, rep)
			out = append(out, cp)
			placed[op.Name] = true
			continue
		}
		// Was in base, absent from theirs (deleted on disk).
		if isRenamed || !SameProfile(agentName, op, bp) {
			cp := cloneProfileSpec(op)
			cp.Name = op.Name
			sanitizeStandaloneProfileSandbox(agentName, &cp, true, sbPolicy, rep)
			out = append(out, cp)
			placed[op.Name] = true
			if rep != nil {
				rep.Revived = appendUnique(rep.Revived, agentName+":"+op.Name)
			}
		}
	}

	if len(out) == 0 {
		return nil, renamedOut, nil
	}
	return out, renamedOut, nil
}

func mergeSingleProfile(
	agentName, targetName string,
	base, ours, theirs agentspec.Profile,
	sbPolicy profileSandboxPolicy,
	rep *MergeReport,
) agentspec.Profile {
	prefix := "agents." + agentName + ".profiles." + targetName
	var out agentspec.Profile
	out.Name = targetName
	out.Description = MergeScalar(prefix+".description", base.Description, ours.Description, theirs.Description, func(a, b string) bool { return a == b }, rep)
	out.ReplaceArgs = MergeScalar(prefix+".replace_args", base.ReplaceArgs, ours.ReplaceArgs, theirs.ReplaceArgs, eqBool, rep)

	bArgs, bPerm := canonicalProfileArgsPerm(agentName, base)
	oArgs, oPerm := canonicalProfileArgsPerm(agentName, ours)
	tArgs, tPerm := canonicalProfileArgsPerm(agentName, theirs)
	if oPerm == bPerm && SameArgs(oArgs, bArgs) {
		out.Args = slices.Clone(theirs.Args)
		out.Permission = theirs.Permission
		out.Yolo = cloneBoolPtr(theirs.Yolo)
	} else {
		out.Args = slices.Clone(MergeScalar(prefix+".args", bArgs, oArgs, tArgs, SameArgs, rep))
		mergedPerm := MergeScalar(prefix+".permission", bPerm, oPerm, tPerm, eqTrim, rep)
		out.Permission = mergedPerm
		switch mergedPerm {
		case agentspec.PermissionYOLO:
			on := true
			out.Yolo = &on
		case "":
			out.Yolo = nil
		default:
			off := false
			out.Yolo = &off
		}
	}

	out.Env = MergeEnv(prefix+".env", base.Env, ours.Env, theirs.Env, rep)
	out.Model = strings.TrimSpace(MergeScalar(prefix+".model", base.Model, ours.Model, theirs.Model, eqTrim, rep))
	out.Effort = strings.TrimSpace(MergeScalar(prefix+".effort", base.Effort, ours.Effort, theirs.Effort, eqTrim, rep))
	out.Fast = cloneBoolPtr(MergeScalar(prefix+".fast", base.Fast, ours.Fast, theirs.Fast, sameBoolPtr3, rep))

	out.Avatar = mergeAvatar(prefix, base.Avatar, ours.Avatar, theirs.Avatar, rep)

	out.AllowAgent = cloneBoolPtr(MergeScalar(prefix+".allow_agent", base.AllowAgent, ours.AllowAgent, theirs.AllowAgent, sameBoolPtr3, rep))
	out.AllowMetaPrompt = cloneBoolPtr(MergeScalar(prefix+".allow_meta_prompt", base.AllowMetaPrompt, ours.AllowMetaPrompt, theirs.AllowMetaPrompt, sameBoolPtr3, rep))

	out.Claude.CommitSignature = cloneBoolPtr(MergeScalar(prefix+".claude.commit_signature", base.Claude.CommitSignature, ours.Claude.CommitSignature, theirs.Claude.CommitSignature, sameBoolPtr3, rep))
	out.Claude.AgentsMDFallback = cloneBoolPtr(MergeScalar(prefix+".claude.agents_md_fallback", base.Claude.AgentsMDFallback, ours.Claude.AgentsMDFallback, theirs.Claude.AgentsMDFallback, sameBoolPtr3, rep))
	out.Claude.AutoMemory = cloneBoolPtr(MergeScalar(prefix+".claude.auto_memory", base.Claude.AutoMemory, ours.Claude.AutoMemory, theirs.Claude.AutoMemory, sameBoolPtr3, rep))
	out.Agy.OrchestratorPlanner = strings.TrimSpace(MergeScalar(prefix+".agy.orchestrator_planner", base.Agy.OrchestratorPlanner, ours.Agy.OrchestratorPlanner, theirs.Agy.OrchestratorPlanner, eqTrim, rep))
	out.Agy.OrchestratorExecutor = strings.TrimSpace(MergeScalar(prefix+".agy.orchestrator_executor", base.Agy.OrchestratorExecutor, ours.Agy.OrchestratorExecutor, theirs.Agy.OrchestratorExecutor, eqTrim, rep))
	switch sbPolicy {
	case profileSandboxClearKeepOurs:
		if normAgentSandbox(ours.Sandbox) != "" && strings.TrimSpace(ours.Sandbox) != strings.TrimSpace(base.Sandbox) && rep != nil {
			rep.Kept = appendUnique(rep.Kept, prefix+".sandbox")
		}
		if strings.TrimSpace(theirs.Sandbox) == agentspec.SandboxOff {
			out.Sandbox = agentspec.SandboxOff
		} else {
			out.Sandbox = ""
		}
	case profileSandboxClearOverrideTheirs:
		if normAgentSandbox(theirs.Sandbox) != "" && strings.TrimSpace(theirs.Sandbox) != strings.TrimSpace(base.Sandbox) && rep != nil {
			rep.Overrode = appendUnique(rep.Overrode, prefix+".sandbox")
		}
		if strings.TrimSpace(ours.Sandbox) == agentspec.SandboxOff {
			out.Sandbox = agentspec.SandboxOff
		} else {
			out.Sandbox = ""
		}
	case profileSandboxClearSilent:
		sb := strings.TrimSpace(MergeScalar(prefix+".sandbox", base.Sandbox, ours.Sandbox, theirs.Sandbox, eqTrim, rep))
		if normAgentSandbox(sb) != "" {
			sb = ""
		}
		out.Sandbox = sb
	default:
		out.Sandbox = strings.TrimSpace(MergeScalar(prefix+".sandbox", base.Sandbox, ours.Sandbox, theirs.Sandbox, eqTrim, rep))
	}
	out.Agy.OrchestratorPlanner = strings.TrimSpace(MergeScalar(prefix+".agy.orchestrator_planner", base.Agy.OrchestratorPlanner, ours.Agy.OrchestratorPlanner, theirs.Agy.OrchestratorPlanner, eqTrim, rep))
	out.Agy.OrchestratorExecutor = strings.TrimSpace(MergeScalar(prefix+".agy.orchestrator_executor", base.Agy.OrchestratorExecutor, ours.Agy.OrchestratorExecutor, theirs.Agy.OrchestratorExecutor, eqTrim, rep))
	out.MCPMode = normMCPMode(MergeScalar(prefix+".mcp_mode", base.MCPMode, ours.MCPMode, theirs.MCPMode, eqMCPMode, rep))
	out.ContextServers = mergeProfileContextServers(prefix+".context_servers", base.ContextServers, ours.ContextServers, theirs.ContextServers, rep)
	return out
}

func mergeProfileContextServers(path string, base, ours, theirs *[]string, rep *MergeReport) *[]string {
	if sameProfileContextServers(ours, base) {
		if theirs == nil {
			return nil
		}
		s := slices.Clone(*theirs)
		return &s
	}
	if sameProfileContextServers(ours, theirs) {
		if theirs == nil {
			return nil
		}
		s := slices.Clone(*theirs)
		return &s
	}
	// If both ours and theirs are explicit selection lists, merge server IDs as a set!
	if ours != nil && theirs != nil {
		var baseSlice []string
		if base != nil {
			baseSlice = *base
		}
		merged := MergeOrderedSet(baseSlice, *ours, *theirs, strings.TrimSpace)
		if merged == nil {
			merged = []string{} // preserve explicit [] (none) vs nil (all)
		}
		return &merged
	}
	// Mode switch (nil <-> explicit list): ours wins, report override if theirs changed too.
	if rep != nil && !sameProfileContextServers(theirs, base) {
		rep.Overrode = appendUnique(rep.Overrode, path)
	}
	if ours == nil {
		return nil
	}
	s := trimNonEmpty(*ours)
	if s == nil {
		s = []string{}
	}
	return &s
}

// MergeContextServers merges the global ContextServers map by server ID and
// per-field (Enabled, Settings, Command).
func MergeContextServers(base, ours, theirs map[string]mcp.Server, rep *MergeReport) (map[string]mcp.Server, map[string]bool) {
	ids := map[string]bool{}
	for id := range base {
		ids[id] = true
	}
	for id := range ours {
		ids[id] = true
	}
	for id := range theirs {
		ids[id] = true
	}
	var out map[string]mcp.Server
	dirty := map[string]bool{}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		b, inB := base[id]
		o, inO := ours[id]
		t, inT := theirs[id]
		merged, keep := MergeMCPServer(id, b, o, t, inB, inO, inT, rep)
		if keep {
			if out == nil {
				out = map[string]mcp.Server{}
			}
			out[id] = merged
		}
		if keep != inT || (keep && !SameMCPServer(merged, t)) {
			dirty[id] = true
		}
	}
	return out, dirty
}

// MergeMCPServer merges a single MCP server entry across base, ours, and theirs.
func MergeMCPServer(id string, base, ours, theirs mcp.Server, hasBase, hasOurs, hasTheirs bool, rep *MergeReport) (mcp.Server, bool) {
	prefix := "context_servers." + id
	if !hasOurs && hasBase {
		// Deleted/reset to defaults on page.
		if hasTheirs && !SameMCPServer(theirs, base) {
			if rep != nil {
				rep.Kept = appendUnique(rep.Kept, prefix)
			}
			return cloneMCPServer(theirs), true
		}
		return mcp.Server{}, false
	}
	if hasOurs && hasBase && !hasTheirs && !SameMCPServer(ours, base) {
		if rep != nil {
			rep.Revived = appendUnique(rep.Revived, prefix)
		}
		return cloneMCPServer(ours), !isDefaultMCPServer(ours)
	}
	if !hasOurs && !hasBase {
		if !hasTheirs || isDefaultMCPServer(theirs) {
			return mcp.Server{}, false
		}
		return cloneMCPServer(theirs), true
	}

	var out mcp.Server
	enabled := MergeScalar(prefix+".enabled", base.On(), ours.On(), theirs.On(), eqBool, rep)
	if !enabled {
		off := false
		out.Enabled = &off
	} else if ours.On() == base.On() {
		out.Enabled = cloneBoolPtr(theirs.Enabled)
	}

	settings, ov := mcp.MergeSettings(base.Settings, ours.Settings, theirs.Settings)
	out.Settings = settings
	if rep != nil {
		for _, sub := range ov {
			p := prefix + ".settings"
			if sub != "" {
				p += "." + sub
			}
			rep.Overrode = appendUnique(rep.Overrode, p)
		}
	}

	out.Command = mergeMCPCommand(prefix+".command", base.Command, ours.Command, theirs.Command, rep)
	out.AllowExtensionExec = MergeScalar(prefix+".allow_extension_exec", base.AllowExtensionExec, ours.AllowExtensionExec, theirs.AllowExtensionExec, eqBool, rep)
	if isDefaultMCPServer(out) {
		return mcp.Server{}, false
	}
	return out, true
}

func isDefaultMCPServer(s mcp.Server) bool {
	return s.On() && s.Enabled == nil && len(bytes.TrimSpace(s.Settings)) == 0 && s.Command == nil && !s.AllowExtensionExec
}

func mergeMCPCommand(prefix string, base, ours, theirs *mcp.Command, rep *MergeReport) *mcp.Command {
	if sameMCPCommand(ours, base) {
		if theirs == nil {
			return nil
		}
		cp := *theirs
		cp.Args = slices.Clone(theirs.Args)
		cp.Env = maps.Clone(theirs.Env)
		return &cp
	}
	if sameMCPCommand(ours, theirs) {
		if theirs == nil {
			return nil
		}
		cp := *theirs
		cp.Args = slices.Clone(theirs.Args)
		cp.Env = maps.Clone(theirs.Env)
		return &cp
	}
	if ours == nil || strings.TrimSpace(ours.Path) == "" {
		if theirs != nil && !sameMCPCommand(theirs, base) {
			if rep != nil {
				rep.Kept = appendUnique(rep.Kept, prefix)
			}
			cp := *theirs
			cp.Args = slices.Clone(theirs.Args)
			cp.Env = maps.Clone(theirs.Env)
			return &cp
		}
		return nil
	}
	var bCmd, tCmd mcp.Command
	if base != nil {
		bCmd = *base
	}
	if theirs != nil {
		tCmd = *theirs
	}
	return &mcp.Command{
		Path: strings.TrimSpace(MergeScalar(prefix+".path", bCmd.Path, ours.Path, tCmd.Path, eqTrim, rep)),
		Args: slices.Clone(MergeScalar(prefix+".args", bCmd.Args, ours.Args, tCmd.Args, SameArgs, rep)),
		Env:  MergeEnv(prefix+".env", bCmd.Env, ours.Env, tCmd.Env, rep),
	}
}

// MergeSSHHosts merges SSHHost slices keyed by ID (using Symmetric Edit-Wins on
// delete vs modification conflicts).
func MergeSSHHosts(base, ours, theirs []SSHHost, rep *MergeReport) []SSHHost {
	nb := NormalizeSSHHosts(base)
	no := NormalizeSSHHosts(ours)
	nt := NormalizeSSHHosts(theirs)

	baseByID := make(map[string]SSHHost, len(nb))
	for _, h := range nb {
		baseByID[h.ID] = h
	}
	oursByID := make(map[string]SSHHost, len(no))
	for _, h := range no {
		oursByID[h.ID] = h
	}

	placed := map[string]bool{}
	var out []SSHHost
	for _, th := range nt {
		bh, inB := baseByID[th.ID]
		oh, inO := oursByID[th.ID]
		switch {
		case !inO && !inB:
			out = append(out, th.Clone())
			placed[th.ID] = true
		case !inO && inB:
			if !SameSSHHost(th, bh) {
				out = append(out, th.Clone())
				placed[th.ID] = true
				if rep != nil {
					rep.Kept = appendUnique(rep.Kept, "ssh_hosts."+th.DisplayName())
				}
			}
		case inO:
			baseHost := bh
			if !inB {
				baseHost = SSHHost{ID: th.ID}
			}
			out = append(out, MergeSSHHostFields(baseHost, oh, th, rep))
			placed[th.ID] = true
		}
	}

	for _, oh := range no {
		if placed[oh.ID] {
			continue
		}
		bh, inB := baseByID[oh.ID]
		if !inB {
			out = append(out, oh.Clone())
			placed[oh.ID] = true
			continue
		}
		if !SameSSHHost(oh, bh) {
			out = append(out, oh.Clone())
			placed[oh.ID] = true
			if rep != nil {
				rep.Revived = appendUnique(rep.Revived, "ssh_hosts."+oh.DisplayName())
			}
		}
	}
	return NormalizeSSHHosts(out)
}

// MergeSSHHostFields merges the 11 configurable fields of one SSHHost.
func MergeSSHHostFields(base, ours, theirs SSHHost, rep *MergeReport) SSHHost {
	prefix := "ssh_hosts." + theirs.ID
	if theirs.ID == "" {
		prefix = "ssh_hosts." + ours.ID
	}
	id := theirs.ID
	if id == "" {
		id = ours.ID
	}
	eqMode := func(a, b string) bool {
		return (SSHHost{Mode: a}).EffectiveMode() == (SSHHost{Mode: b}).EffectiveMode()
	}
	mode := MergeScalar(prefix+".mode", base.Mode, ours.Mode, theirs.Mode, eqMode, rep)
	normMode := strings.ToLower(strings.TrimSpace(mode))
	if normMode == SSHModeAuto {
		normMode = ""
	}
	return SSHHost{
		ID:           id,
		Name:         strings.TrimSpace(MergeScalar(prefix+".name", base.Name, ours.Name, theirs.Name, eqTrim, rep)),
		Host:         strings.TrimSpace(MergeScalar(prefix+".host", base.Host, ours.Host, theirs.Host, eqTrim, rep)),
		User:         strings.TrimSpace(MergeScalar(prefix+".user", base.User, ours.User, theirs.User, eqTrim, rep)),
		Port:         MergeScalar(prefix+".port", base.Port, ours.Port, theirs.Port, eqInt, rep),
		IdentityFile: strings.TrimSpace(MergeScalar(prefix+".identity_file", base.IdentityFile, ours.IdentityFile, theirs.IdentityFile, eqTrim, rep)),
		ProxyJump:    strings.TrimSpace(MergeScalar(prefix+".proxy_jump", base.ProxyJump, ours.ProxyJump, theirs.ProxyJump, eqTrim, rep)),
		DefaultDir:   strings.TrimSpace(MergeScalar(prefix+".default_dir", base.DefaultDir, ours.DefaultDir, theirs.DefaultDir, eqTrim, rep)),
		Mode:         normMode,
		RemoteBinary: strings.TrimSpace(MergeScalar(prefix+".remote_binary", base.RemoteBinary, ours.RemoteBinary, theirs.RemoteBinary, eqTrim, rep)),
		ExtraArgs:    slices.Clone(MergeScalar(prefix+".extra_args", base.ExtraArgs, ours.ExtraArgs, theirs.ExtraArgs, SameArgs, rep)),
		Disabled:     MergeScalar(prefix+".disabled", base.Disabled, ours.Disabled, theirs.Disabled, eqBool, rep),
	}
}
