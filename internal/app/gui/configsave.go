package gui

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/pkg/fsutil"
)

// hostFormBase holds the 3-way merge baseline for the shared Save bar (Host,
// P2P, Shell, and Agents), decoupled from m.cfg so immediate saves of other
// sections never corrupt in-progress draft baselines.
type hostFormBase struct {
	Config     config.Config
	SectionErr map[string]error
}

func newHostFormBase(cfg *config.Config, doc *config.Document) hostFormBase {
	var cloned config.Config
	if cfg != nil {
		cloned = *cfg.Clone()
	}
	var secErr map[string]error
	if doc != nil {
		secErr = doc.SectionErrors()
	}
	return hostFormBase{
		Config:     cloned,
		SectionErr: secErr,
	}
}

type userSaveError struct {
	msg string
}

func (e *userSaveError) Error() string { return e.msg }

func expandCleanPath(p string) string {
	return filepath.Clean(fsutil.ExpandHome(strings.TrimSpace(p)))
}

// hostAsRead normalizes page's fields onto read's spelling wherever both parse
// to the same semantic value, so cosmetic differences (whitespace, 042 vs 42,
// argument or env quoting, comment/blank lines, router hash base64 encoding)
// never count as edits.
func hostAsRead(page, read hostDraft) hostDraft {
	for _, f := range []struct{ page, read *string }{
		{&page.Name, &read.Name},
		{&page.SSHKey, &read.SSHKey},
		{&page.Listen, &read.Listen},
		{&page.MeshNetID, &read.MeshNetID},
		{&page.MeshAdvertise, &read.MeshAdvertise},
	} {
		if strings.TrimSpace(*f.page) == strings.TrimSpace(*f.read) {
			*f.page = *f.read
		}
	}
	if a, err := strconv.ParseUint(strings.TrimSpace(page.MeshNetID), 10, 32); err == nil {
		if b, err := strconv.ParseUint(strings.TrimSpace(read.MeshNetID), 10, 32); err == nil && a == b {
			page.MeshNetID = read.MeshNetID
		}
	}
	if slices.Equal(lowerLines(page.TailnetHosts), lowerLines(read.TailnetHosts)) {
		page.TailnetHosts = read.TailnetHosts
	}
	for _, f := range []struct{ page, read *string }{
		{&page.Peers, &read.Peers},
		{&page.MeshFloodfills, &read.MeshFloodfills},
		{&page.MeshReseedURLs, &read.MeshReseedURLs},
		{&page.MeshReseedCerts, &read.MeshReseedCerts},
	} {
		if slices.Equal(lines(*f.page), lines(*f.read)) {
			*f.page = *f.read
		}
	}
	if slices.Equal(routerHashLines(lines(page.MeshAllowed)), routerHashLines(lines(read.MeshAllowed))) {
		page.MeshAllowed = read.MeshAllowed
	}
	for _, f := range []struct{ page, read *string }{
		{&page.ShellCommand, &read.ShellCommand},
		{&page.ShellArgs, &read.ShellArgs},
	} {
		a, errA := agentspec.SplitArgs(*f.page)
		b, errB := agentspec.SplitArgs(*f.read)
		if errA == nil && errB == nil && slices.Equal(a, b) {
			*f.page = *f.read
		}
	}
	if envA, errA := agentspec.ParseEnv(page.ShellEnv); errA == nil {
		if envB, errB := agentspec.ParseEnv(read.ShellEnv); errB == nil && maps.Equal(envA, envB) {
			page.ShellEnv = read.ShellEnv
		}
	}
	return page
}

func lowerLines(s string) []string {
	raw := lines(s)
	out := make([]string, len(raw))
	for i, v := range raw {
		out[i] = strings.ToLower(v)
	}
	return out
}

// canonicalAgentRow normalizes an agentDraft row to a canonical comparable
// value (stripping ID and Orig* markers) so cosmetic quoting/spacing/case
// differences compare equal while parse errors preserve raw text.
func canonicalAgentRow(r agentDraft) agentDraft {
	r.ID = 0
	r.OrigAgent = ""
	r.OrigProfile = ""
	r.Agent = strings.TrimSpace(r.Agent)
	r.Profile = strings.TrimSpace(r.Profile)
	r.Model = strings.TrimSpace(r.Model)
	r.Effort = strings.TrimSpace(r.Effort)
	r.Fast = strings.TrimSpace(r.Fast)
	r.Enabled = strings.TrimSpace(r.Enabled)
	r.Avatar = r.Avatar.Normalized()
	r.Sandbox = strings.TrimSpace(r.Sandbox)
	if !r.IsProfile && r.Sandbox == agentspec.SandboxOff {
		r.Sandbox = ""
	}
	if normMode, err := agentspec.NormalizeMCPMode(r.MCPMode); err == nil {
		r.MCPMode = normMode
	} else {
		r.MCPMode = strings.ToLower(strings.TrimSpace(r.MCPMode))
	}

	if !r.IsProfile {
		r.Protocol = strings.ToLower(strings.TrimSpace(r.Protocol))
		if r.Protocol == agentspec.ProtocolPTY {
			r.Protocol = ""
		}
		if r.Protocol == agentspec.ProtocolACP {
			r.ACPVersion = normDraftACPVersion(r.ACPVersion)
			r.ACPTransport = normDraftACPTransport(r.ACPTransport)
			r.ACPEndpoint = strings.TrimSpace(r.ACPEndpoint)
			r.ACPAuthMethod = strings.TrimSpace(r.ACPAuthMethod)
		} else {
			r.ACPVersion = ""
			r.ACPTransport = ""
			r.ACPEndpoint = ""
			r.ACPAllowFS = false
			r.ACPAllowTerminal = false
			r.ACPAuthMethod = ""
		}
		if spec, err := draftLaunchSpec(r); err == nil {
			r.Command = agentspec.JoinArgs(spec.Command)
		}
		if r.AllowAgent != "off" {
			r.AllowAgent = ""
		}
		if r.AllowMetaPrompt != "off" {
			r.AllowMetaPrompt = ""
		}
		if r.ClaudeCommitSignature != "on" {
			r.ClaudeCommitSignature = ""
		}
		if r.ClaudeAgentsMDFallback != "off" {
			r.ClaudeAgentsMDFallback = ""
		}
		if r.ClaudeAutoMemory != "off" {
			r.ClaudeAutoMemory = ""
		}
	} else {
		r.Command = ""
		r.Protocol = ""
		r.ACPVersion = ""
		r.ACPTransport = ""
		r.ACPEndpoint = ""
		r.ACPAllowFS = false
		r.ACPAllowTerminal = false
		r.ACPAuthMethod = ""
		r.ClaudeAgentsMDFallback = strings.TrimSpace(r.ClaudeAgentsMDFallback)
		r.ClaudeAutoMemory = strings.TrimSpace(r.ClaudeAutoMemory)
		if r.PickServers {
			srv := lines(r.Servers)
			slices.Sort(srv)
			srv = slices.Compact(srv)
			r.Servers = strings.Join(srv, "\n")
		} else {
			r.Servers = ""
		}
	}

	if args, err := agentspec.SplitArgs(r.Args); err == nil {
		cleaned, lifted := agentspec.LiftYoloArgs(r.Agent, args)
		r.Args = agentspec.JoinArgs(cleaned)
		perm := strings.TrimSpace(r.Permission)
		if !r.IsProfile && perm == agentspec.PermissionDefault {
			perm = ""
		}
		if perm == "" && lifted {
			perm = agentspec.PermissionYOLO
		}
		r.Permission = perm
	}
	if env, err := agentspec.ParseEnv(r.Env); err == nil {
		r.Env = agentspec.FormatEnv(env)
	}
	return r
}

func mergedStructFields[T any](draft, base, disk T) T {
	d, b, k := reflect.ValueOf(&draft).Elem(), reflect.ValueOf(base), reflect.ValueOf(disk)
	for i := range d.NumField() {
		if d.Field(i).CanSet() && d.Field(i).Equal(b.Field(i)) {
			d.Field(i).Set(k.Field(i))
		}
	}
	return draft
}

// saveHostMerged checks the drafts and has the persister merge what they
// changed into config.json; hostSaved follows.
func (m *model) saveHostMerged() {
	if m.settings.saving {
		return // the save under way takes the page as it was; another follows it
	}
	baseCfg := m.settings.base().Clone()
	read := draftFrom(baseCfg)
	rawPage := signal.Peek(m.settings.Host)
	page := hostAsRead(rawPage, read)

	nameEdited := page.Name != read.Name
	sshKeyEdited := page.SSHKey != read.SSHKey
	discoveryEdited := page.MDNS != read.MDNS || page.Tailscale != read.Tailscale || page.TailnetHosts != read.TailnetHosts
	peersEdited := page.Peers != read.Peers
	p2pEdited := page.p2pPart() != read.p2pPart()
	meshEdited := page.meshPart() != read.meshPart()
	shellEdited := page.shellPart() != read.shellPart()

	// Validate edited Host/P2P/Shell inputs before touching disk.
	if strings.TrimSpace(page.Name) == "" {
		signal.Set(m.settings.HostNote, T("the node needs a name"))
		return
	}
	if p2pEdited {
		if _, _, err := (config.P2P{Listen: strings.TrimSpace(page.Listen)}).HostPort(); err != nil {
			signal.Set(m.settings.HostNote, Tf("the listen address is a host and a port, such as :%d", config.DefaultP2PPort))
			return
		}
	}
	var oursShell agentspec.Shell
	if shellEdited {
		var err error
		if oursShell.Command, err = agentspec.SplitArgs(page.ShellCommand); err != nil {
			signal.Set(m.settings.HostNote, Tf("the shell's program: %v", err))
			return
		}
		if oursShell.Args, err = agentspec.SplitArgs(page.ShellArgs); err != nil {
			signal.Set(m.settings.HostNote, Tf("the shell's flags: %v", err))
			return
		}
		if oursShell.Env, err = parseEnvLocalized(page.ShellEnv); err != nil {
			signal.Set(m.settings.HostNote, Tf("the shell's environment: %v", err))
			return
		}
	}

	agentRows := signal.Peek(m.settings.AgentDraft)
	baseAgentRows := draftAgents(baseCfg.Agents)
	agentsEdited := !sameAgentsAgainstBase(agentRows, baseAgentRows)
	var (
		oursAgents map[string]agentspec.Agent
		agentOpts  config.AgentsMergeOptions
	)
	if agentsEdited {
		var err error
		oursAgents, agentOpts, err = applyAgentsWithRenames(agentRows)
		if err != nil {
			signal.Set(m.settings.HostNote, err.Error())
			return
		}
		if err := validateAgentEndpointPolicies(baseCfg.Agents, oursAgents, agentOpts); err != nil {
			signal.Set(m.settings.HostNote, err.Error())
			return
		}
	}

	// The persister's goroutine reads what was taken off the page above,
	// never the page.
	heldOverABreak := m.settings.meshHeldOverABreak(rawPage)
	edit := func(doc *config.Document) (config.MergeReport, error) {
		var rep config.MergeReport

		if nameEdited {
			doc.Config.Name = strings.TrimSpace(config.MergeScalar("name", baseCfg.Name, strings.TrimSpace(page.Name), doc.Config.Name, func(a, b string) bool {
				return strings.TrimSpace(a) == strings.TrimSpace(b)
			}, &rep))
			doc.MarkSection("name")
		}
		if sshKeyEdited {
			doc.Config.SSHKey = strings.TrimSpace(config.MergeScalar("ssh_key", baseCfg.SSHKey, strings.TrimSpace(page.SSHKey), doc.Config.SSHKey, func(a, b string) bool {
				return strings.TrimSpace(a) == strings.TrimSpace(b)
			}, &rep))
			doc.MarkSection("ssh_key")
		}
		if discoveryEdited {
			oursDisc := config.Discovery{
				MDNS:         page.MDNS,
				Tailscale:    page.Tailscale,
				TailnetHosts: lines(page.TailnetHosts),
			}
			doc.Config.Discovery = config.MergeDiscovery(baseCfg.Discovery, oursDisc, doc.Config.Discovery, &rep)
			doc.MarkSection("discovery")
		}
		if peersEdited {
			doc.Config.Peers = config.MergeOrderedSet(baseCfg.Peers, lines(page.Peers), doc.Config.Peers, strings.TrimSpace)
			doc.MarkSection("peers")
		}

		// P2P + Dedicated Mesh: merge 3-ways and settle daemon-facing P2P
		// normalization when the p2p section on disk reads cleanly.
		if p2pEdited && doc.SectionError("p2p") != nil {
			doc.MarkSection("p2p")
		} else if doc.SectionError("p2p") == nil {
			diskP2P := doc.Config.P2P
			leaving := netIDEdited(page, read) && strings.TrimSpace(page.MeshNetID) == ""
			brokenSinceRead := diskP2P.Mesh.DecodeError() != nil && !sameMeshWritten(diskP2P.Mesh, baseCfg.P2P.Mesh)
			if meshEdited && !leaving && diskP2P.Mesh.DecodeError() != nil && (brokenSinceRead || heldOverABreak) {
				return rep, &userSaveError{msg: T("p2p.mesh in config.json no longer reads since Settings read it: revert to see it, then edit it again")}
			}

			diskHostDraft := draftFrom(&doc.Config)
			mergedDraft := page.withP2P(mergedStructFields(page, read, diskHostDraft))
			// Preserve Name so applyEdited's node-name check never fails when
			// doc.Config.Name was broken on disk (e.g. "name": 5).
			probe := doc.Config
			if strings.TrimSpace(probe.Name) == "" {
				probe.Name = strings.TrimSpace(page.Name)
			}
			mergedDraft.Name = probe.Name
			mergedDraft.ShellCommand, mergedDraft.ShellArgs, mergedDraft.ShellEnv = "", "", ""

			settled, aerr := mergedDraft.applyEdited(probe, meshEdited, netIDEdited(page, read))
			if aerr != nil {
				return rep, &userSaveError{msg: aerr.Error()}
			}
			if p2pEdited || !reflect.DeepEqual(settled.P2P, diskP2P) {
				recordP2POverrides(page, read, diskHostDraft, &rep)
				doc.Config.P2P = settled.P2P
				doc.MarkSection("p2p")
			}
		}

		if shellEdited {
			doc.Config.Shell = config.MergeShell(baseCfg.Shell, oursShell, doc.Config.Shell, &rep)
			doc.MarkSection("shell")
		}

		if agentsEdited {
			if doc.SectionError("agents") != nil {
				doc.MarkSection("agents")
			} else {
				mergedAgents, merr := config.MergeAgents(baseCfg.Agents, oursAgents, doc.Config.Agents, agentOpts, &rep)
				if merr != nil {
					if profConflict, ok := errors.AsType[*config.ProfileRenameConflictError](merr); ok {
						return rep, &userSaveError{msg: Tf("Cannot rename %s:%s to %s: %s:%s already exists in config.json", profConflict.Agent, profConflict.From, profConflict.To, profConflict.Agent, profConflict.To)}
					}
					if agentConflict, ok := errors.AsType[*config.AgentRenameConflictError](merr); ok {
						return rep, &userSaveError{msg: Tf("Cannot rename agent %s to %s: %s already exists in config.json", agentConflict.From, agentConflict.To, agentConflict.To)}
					}
					return rep, merr
				}
				doc.Config.Agents = mergedAgents.Agents
				for k := range mergedAgents.DirtyAgents {
					doc.MarkAgent(k)
				}
				for afterKey, beforeKey := range mergedAgents.ConsumerRenames {
					doc.RecordConsumerRename(afterKey, beforeKey)
				}
			}
		}

		return rep, nil
	}
	m.settings.saving = true
	reads := signal.Peek(m.settings.HostSaves)
	m.persist.do("", func() func() {
		res, err := config.Edit(config.EditOptions{Fallback: baseCfg, Base: baseCfg}, edit)
		return func() {
			m.settings.saving = false
			asSaved := signal.Peek(m.settings.HostSaves) == reads && signal.Peek(m.settings.Host) == rawPage &&
				slices.Equal(signal.Peek(m.settings.AgentDraft), agentRows)
			m.hostSaved(baseCfg, asSaved, res, err)
		}
	})
}

// hostSaved takes in what a save of the drafts, read from baseCfg, wrote, or
// tells why it did not. asSaved is whether they are as they were then: what
// was edited or read since is kept, over the file as it is now.
func (m *model) hostSaved(baseCfg *config.Config, asSaved bool, res config.EditResult, err error) {
	if err != nil {
		if uerr, ok := errors.AsType[*userSaveError](err); ok {
			signal.Set(m.settings.HostNote, uerr.msg)
			return
		}
		signal.Set(m.settings.HostNote, Tf("Could not save: %v", err))
		return
	}

	compareBase := res.Before
	if compareBase == nil {
		compareBase = baseCfg
	}
	agentsOnly := startupSettingsUnchanged(res.Saved, compareBase)

	if asSaved {
		nextCfg := m.cfg.Clone()
		copyReadableFromSaved(nextCfg, res.Saved, res.SectionErrors)
		*m.cfg = *nextCfg
		m.settings.commitSaved(m.cfg, res.SectionErrors)
		m.sessions.setAgents(agentspec.Targets(m.cfg.Agents))
		m.syncNonFormSignalsFromCfg(m.cfg)
	} else {
		m.rebaseFromDisk()
	}
	if res.Changed && m.link != nil {
		m.link.pollNow()
	}

	baseNote := T("Saved. Restart makod for the daemon to use it.")
	if agentsOnly {
		baseNote = T("Saved. Sessions started from now on use it.")
	}
	signal.Set(m.settings.HostNote, formatMergeNote(baseNote, res.Report))
}

func recordP2POverrides(page, read, disk hostDraft, rep *config.MergeReport) {
	if rep == nil {
		return
	}
	check := func(path string, p, r, k any) {
		if p != r && k != r && p != k {
			if !slices.Contains(rep.Overrode, path) {
				rep.Overrode = append(rep.Overrode, path)
			}
		}
	}
	check("p2p.disabled", page.P2P, read.P2P, disk.P2P)
	check("p2p.listen", page.Listen, read.Listen, disk.Listen)
	check("p2p.lan", page.LAN, read.LAN, disk.LAN)
	check("p2p.i2p_fallback", page.I2PFallback, read.I2PFallback, disk.I2PFallback)
	check("p2p.relayed_only", page.RelayedOnly, read.RelayedOnly, disk.RelayedOnly)
	check("p2p.participation", page.Participation, read.Participation, disk.Participation)
	check("p2p.mesh.net_id", page.MeshNetID, read.MeshNetID, disk.MeshNetID)
	check("p2p.mesh.advertise", page.MeshAdvertise, read.MeshAdvertise, disk.MeshAdvertise)
	check("p2p.mesh.floodfills", page.MeshFloodfills, read.MeshFloodfills, disk.MeshFloodfills)
	check("p2p.mesh.reseed_urls", page.MeshReseedURLs, read.MeshReseedURLs, disk.MeshReseedURLs)
	check("p2p.mesh.reseed_certs", page.MeshReseedCerts, read.MeshReseedCerts, disk.MeshReseedCerts)
	check("p2p.mesh.admission", page.MeshAllowlist, read.MeshAllowlist, disk.MeshAllowlist)
	check("p2p.mesh.allow_routers", page.MeshAllowed, read.MeshAllowed, disk.MeshAllowed)
	check("p2p.mesh.exclusive", page.MeshExclusive, read.MeshExclusive, disk.MeshExclusive)
}

func startupSettingsUnchanged(after, before *config.Config) bool {
	if after == nil || before == nil {
		return false
	}
	return after.Name == before.Name &&
		after.Domain == before.Domain &&
		after.SSHKey == before.SSHKey &&
		config.SameOrderedStrings(after.Peers, before.Peers) &&
		config.SameDiscovery(after.Discovery, before.Discovery) &&
		sameP2P(after.P2P, before.P2P) &&
		before.P2P.Listen == after.P2P.Listen
}

func (m *model) revertHostFromDisk() {
	path, err := config.Path()
	var readErr error
	if err != nil {
		readErr = err
	} else {
		doc, derr := config.ReadDocument(path)
		if derr != nil {
			readErr = fmt.Errorf("parse %s: %w", path, derr)
		} else if doc.Exists {
			m.applyLoadedDocument(doc)
			for _, sec := range []string{"name", "ssh_key", "discovery", "peers", "p2p", "shell", "agents"} {
				if serr := doc.SectionError(sec); serr != nil {
					readErr = fmt.Errorf("%s: %w", sec, serr)
					break
				}
			}
		} else {
			m.settings.readBase(m.cfg, nil)
		}
	}
	m.settings.resetDraftsToBase()
	signal.Set(m.settings.HostNote, "")
	if readErr != nil {
		signal.Set(m.settings.HostNote, Tf("Could not read config.json: %v", readErr))
	}
	m.settings.bumpSaves()
}

// applyLoadedDocument updates m.cfg, m.formBase, and auxiliary signals from a
// freshly decoded Document, preserving previous in-memory values for any
// section that failed to decode on disk.
func (m *model) applyLoadedDocument(doc *config.Document) {
	merged := m.cfg.Clone()
	copyReadableSections(merged, doc)
	*m.cfg = *merged
	m.settings.readBase(merged, doc)
	m.syncNonFormSignalsFromCfg(merged)
	m.sessions.setAgents(agentspec.Targets(merged.Agents))
}

func copyReadableSections(dst *config.Config, doc *config.Document) {
	copyReadableFromSaved(dst, &doc.Config, doc.SectionErrors())
}

func copyReadableFromSaved(dst, src *config.Config, secErr map[string]error) {
	ok := func(sec string) bool { return secErr[sec] == nil }
	cp := src.Clone()
	if ok("node_id") && cp.NodeID != "" {
		dst.NodeID = cp.NodeID
	}
	if ok("name") {
		dst.Name = cp.Name
	}
	if ok("domain") {
		dst.Domain = cp.Domain
	}
	if ok("peers") {
		dst.Peers = cp.Peers
	}
	if ok("discovery") {
		dst.Discovery = cp.Discovery
	}
	if ok("ssh_key") {
		dst.SSHKey = cp.SSHKey
	}
	if ok("p2p") {
		dst.P2P = cp.P2P
	}
	if ok("ahp") {
		dst.AHP = cp.AHP
	}
	if ok("agents") {
		dst.Agents = cp.Agents
	}
	if ok("isolate_home") {
		dst.IsolateHome = cp.IsolateHome
	}
	if ok("shell") {
		dst.Shell = cp.Shell
	}
	if ok("context_servers") {
		dst.ContextServers = cp.ContextServers
	}
	if ok("devices") {
		dst.Devices = cp.Devices
	}
	if ok("workspace") {
		dst.Workspace = cp.Workspace
	}
	if ok("decision") {
		dst.Decision = cp.Decision
	}
	if ok("text_model") {
		dst.TextModel = cp.TextModel
	}
	if ok("handoff") {
		dst.Handoff = cp.Handoff
	}
	if ok("project_dirs") {
		dst.ProjectDirs = cp.ProjectDirs
	}
	if ok("ssh_hosts") {
		dst.SSHHosts = cp.SSHHosts
	}
	if ok("restore") {
		dst.Restore = cp.Restore
	}
	if ok("auto_name_sessions") {
		dst.AutoNameSessions = cp.AutoNameSessions
	}
	if ok("adaptive_titles") {
		dst.AdaptiveTitles = cp.AdaptiveTitles
	}
	if ok("follow_up") {
		dst.FollowUp = cp.FollowUp
	}
	if ok("agent_mcp_mode") {
		dst.AgentMCPMode = cp.AgentMCPMode
	}
	if ok("pprof_addr") {
		dst.PprofAddr = cp.PprofAddr
	}
	if ok("limits") {
		dst.Limits = cp.Limits
	}
	if ok("js_runtime") {
		dst.JSRuntime = cp.JSRuntime
	}
}

func (m *model) syncNonFormSignalsFromCfg(cfg *config.Config) {
	m.settings.syncFromConfig(cfg)
	if m.ext != nil {
		signal.Set(m.ext.MCPServers, maps.Clone(cfg.ContextServers))
	}
}

// rebaseFromDisk rebases unsaved Settings drafts onto the latest config.json on
// disk without clobbering in-progress edits or incomplete text fields.
func (m *model) rebaseFromDisk() {
	path, err := config.Path()
	if err != nil {
		return
	}
	doc, err := config.ReadDocument(path)
	if err != nil || !doc.Exists {
		return
	}

	nextLive := m.cfg.Clone()
	copyReadableSections(nextLive, doc)

	oldBase := m.settings.base().Clone()
	newBase := nextLive.Clone()
	// Keep previous base values for sections that failed to decode on disk.
	for sec := range doc.SectionErrors() {
		restoreSectionFromBase(newBase, oldBase, sec)
	}

	rawDraft := signal.Peek(m.settings.Host)
	was := draftFrom(oldBase)
	now := draftFrom(newBase)
	normDraft := hostAsRead(rawDraft, was)
	hostWasDirty := normDraft != was

	// Update PR #65 meshEditsOverABreak state machine.
	if doc.SectionError("p2p") == nil {
		mergedP2PDraft := hostAsRead(normDraft.withP2P(mergedStructFields(normDraft, was, now)), now)
		switch {
		case newBase.P2P.Mesh.DecodeError() == nil:
			m.settings.releaseMeshHold()
		case sameMeshWritten(newBase.P2P.Mesh, oldBase.P2P.Mesh):
			// Same break read again: leave held state as is.
		case hostWasDirty && mergedP2PDraft.meshPart() != now.meshPart():
			m.settings.holdMeshEdits(mergedP2PDraft.meshPart(), now.meshPart())
		default:
			m.settings.releaseMeshHold()
		}
	}

	var rebaseRep config.MergeReport
	rebasedHost := rebaseHostDraftFields(rawDraft, oldBase, newBase, doc, &rebaseRep)
	rebasedAgents := rebaseAgentDraftRows(signal.Peek(m.settings.AgentDraft), oldBase, newBase, doc, &rebaseRep)

	*m.cfg = *nextLive
	m.settings.rebaseOnto(hostFormBase{Config: *newBase, SectionErr: doc.SectionErrors()}, rebasedHost, rebasedAgents)
	m.sessions.setAgents(agentspec.Targets(nextLive.Agents))
	m.syncNonFormSignalsFromCfg(nextLive)
	m.rebaseMCPTexts(nextLive.ContextServers)
	if !rebaseRep.Empty() {
		signal.Set(m.settings.HostNote, formatMergeNote("", rebaseRep))
	}
	m.invalidateSessionMetaPrompts()
}

func restoreSectionFromBase(dst, oldBase *config.Config, sec string) {
	switch sec {
	case "name":
		dst.Name = oldBase.Name
	case "ssh_key":
		dst.SSHKey = oldBase.SSHKey
	case "discovery":
		dst.Discovery = oldBase.Clone().Discovery
	case "peers":
		dst.Peers = slices.Clone(oldBase.Peers)
	case "p2p":
		dst.P2P = oldBase.Clone().P2P
	case "shell":
		dst.Shell = oldBase.Clone().Shell
	case "agents":
		dst.Agents = oldBase.Clone().Agents
	}
}

func rebaseHostDraftFields(raw hostDraft, oldBase, newBase *config.Config, doc *config.Document, rep *config.MergeReport) hostDraft {
	was := draftFrom(oldBase)
	now := draftFrom(newBase)
	norm := hostAsRead(raw, was)
	out := raw

	rebaseText := func(curRaw, normVal, wasVal, nowVal string, sameWithNow func(string, string) bool) string {
		if wasVal == nowVal {
			return curRaw // disk unchanged -> preserve cursor/trailing spaces
		}
		if normVal == wasVal || sameWithNow(curRaw, nowVal) {
			return nowVal // unedited or converged with disk -> adopt disk
		}
		return curRaw // edited differently -> keep user's text
	}
	trimEq := func(a, b string) bool { return strings.TrimSpace(a) == strings.TrimSpace(b) }

	if doc.SectionError("name") == nil {
		if strings.TrimSpace(raw.Name) == "" {
			newBase.Name = oldBase.Name
		} else {
			out.Name = rebaseText(raw.Name, norm.Name, was.Name, now.Name, trimEq)
		}
	}
	if doc.SectionError("ssh_key") == nil {
		out.SSHKey = rebaseText(raw.SSHKey, norm.SSHKey, was.SSHKey, now.SSHKey, trimEq)
	}
	if doc.SectionError("discovery") == nil {
		if norm.MDNS == was.MDNS {
			out.MDNS = now.MDNS
		}
		if norm.Tailscale == was.Tailscale {
			out.Tailscale = now.Tailscale
		}
		if !slices.Equal(lowerLines(was.TailnetHosts), lowerLines(now.TailnetHosts)) {
			if norm.TailnetHosts == was.TailnetHosts || slices.Equal(lowerLines(raw.TailnetHosts), lowerLines(now.TailnetHosts)) {
				out.TailnetHosts = now.TailnetHosts
			} else {
				merged := config.MergeOrderedSet(lines(was.TailnetHosts), lines(raw.TailnetHosts), lines(now.TailnetHosts), strings.ToLower)
				out.TailnetHosts = strings.Join(merged, "\n")
			}
		}
	}
	if doc.SectionError("peers") == nil {
		if !slices.Equal(lines(was.Peers), lines(now.Peers)) {
			if norm.Peers == was.Peers || slices.Equal(lines(raw.Peers), lines(now.Peers)) {
				out.Peers = now.Peers
			} else {
				merged := config.MergeOrderedSet(lines(was.Peers), lines(raw.Peers), lines(now.Peers), strings.TrimSpace)
				out.Peers = strings.Join(merged, "\n")
			}
		}
	}
	if doc.SectionError("p2p") == nil {
		if _, _, err := (config.P2P{Listen: strings.TrimSpace(raw.Listen)}).HostPort(); err != nil {
			newBase.P2P.Listen = oldBase.P2P.Listen
		} else {
			out.Listen = rebaseText(raw.Listen, norm.Listen, was.Listen, now.Listen, trimEq)
		}
		if norm.P2P == was.P2P {
			out.P2P = now.P2P
		}
		if norm.LAN == was.LAN {
			out.LAN = now.LAN
		}
		if norm.I2PFallback == was.I2PFallback {
			out.I2PFallback = now.I2PFallback
		}
		if norm.RelayedOnly == was.RelayedOnly {
			out.RelayedOnly = now.RelayedOnly
		}
		if norm.Participation == was.Participation {
			out.Participation = now.Participation
		}
		netIDSame := func(a, b string) bool {
			if trimEq(a, b) {
				return true
			}
			na, errA := strconv.ParseUint(strings.TrimSpace(a), 10, 32)
			nb, errB := strconv.ParseUint(strings.TrimSpace(b), 10, 32)
			return errA == nil && errB == nil && na == nb
		}
		out.MeshNetID = rebaseText(raw.MeshNetID, norm.MeshNetID, was.MeshNetID, now.MeshNetID, netIDSame)
		out.MeshAdvertise = rebaseText(raw.MeshAdvertise, norm.MeshAdvertise, was.MeshAdvertise, now.MeshAdvertise, trimEq)
		linesEq := func(a, b string) bool { return slices.Equal(lines(a), lines(b)) }
		out.MeshFloodfills = rebaseText(raw.MeshFloodfills, norm.MeshFloodfills, was.MeshFloodfills, now.MeshFloodfills, linesEq)
		out.MeshReseedURLs = rebaseText(raw.MeshReseedURLs, norm.MeshReseedURLs, was.MeshReseedURLs, now.MeshReseedURLs, linesEq)
		out.MeshReseedCerts = rebaseText(raw.MeshReseedCerts, norm.MeshReseedCerts, was.MeshReseedCerts, now.MeshReseedCerts, linesEq)
		allowedEq := func(a, b string) bool {
			return slices.Equal(routerHashLines(lines(a)), routerHashLines(lines(b)))
		}
		out.MeshAllowed = rebaseText(raw.MeshAllowed, norm.MeshAllowed, was.MeshAllowed, now.MeshAllowed, allowedEq)
		if norm.MeshAllowlist == was.MeshAllowlist {
			out.MeshAllowlist = now.MeshAllowlist
		}
		if norm.MeshExclusive == was.MeshExclusive {
			out.MeshExclusive = now.MeshExclusive
		}
	}
	if doc.SectionError("shell") == nil {
		argsEq := func(a, b string) bool {
			sa, errA := agentspec.SplitArgs(a)
			sb, errB := agentspec.SplitArgs(b)
			return errA == nil && errB == nil && slices.Equal(sa, sb)
		}
		if _, err := agentspec.SplitArgs(raw.ShellCommand); err != nil {
			newBase.Shell.Command = slices.Clone(oldBase.Shell.Command)
		} else {
			out.ShellCommand = rebaseText(raw.ShellCommand, norm.ShellCommand, was.ShellCommand, now.ShellCommand, argsEq)
		}
		if _, err := agentspec.SplitArgs(raw.ShellArgs); err != nil {
			newBase.Shell.Args = slices.Clone(oldBase.Shell.Args)
		} else {
			out.ShellArgs = rebaseText(raw.ShellArgs, norm.ShellArgs, was.ShellArgs, now.ShellArgs, argsEq)
		}
		if oursEnv, err := agentspec.ParseEnv(raw.ShellEnv); err != nil {
			// Incomplete line typed (e.g. "NEW_KEY" without "=val"): pin base env!
			newBase.Shell.Env = maps.Clone(oldBase.Shell.Env)
		} else if !maps.Equal(oldBase.Shell.Env, newBase.Shell.Env) {
			if maps.Equal(oursEnv, oldBase.Shell.Env) || maps.Equal(oursEnv, newBase.Shell.Env) {
				out.ShellEnv = now.ShellEnv
			} else {
				mergedEnv := config.MergeEnv("shell.env", oldBase.Shell.Env, oursEnv, newBase.Shell.Env, rep)
				out.ShellEnv = agentspec.FormatEnv(mergedEnv)
			}
		}
	}
	return out
}

func rebaseAgentDraftRows(curRows []agentDraft, oldBase, newBase *config.Config, doc *config.Document, rep *config.MergeReport) []agentDraft {
	if doc.SectionError("agents") != nil {
		return curRows
	}
	// If any row currently fails parsing (half-typed env/flags/name), preserve
	// curRows intact and pin newBase.Agents to oldBase.Agents so nothing is lost
	// when the user finishes typing and saves.
	oursAgents, opts, err := applyAgentsWithRenames(curRows)
	if err != nil {
		newBase.Agents = oldBase.Clone().Agents
		return curRows
	}
	// If nothing was edited in AgentDraft, adopt disk's agents cleanly while
	// preserving existing row IDs so expanded cards stay open.
	if sameAgentsAgainstBase(curRows, draftAgents(oldBase.Agents)) {
		return assignPreservedRowIDs(curRows, draftAgents(newBase.Agents))
	}

	merged, merr := config.MergeAgents(oldBase.Agents, oursAgents, newBase.Agents, opts, rep)
	if merr != nil {
		// On a rename collision during background sync, pin oldBase.Agents so the
		// conflict surfaces explicitly when Save is clicked.
		newBase.Agents = oldBase.Clone().Agents
		return curRows
	}
	targetRows := draftAgents(merged.Agents)
	// Restore OrigProfile/OrigAgent relative to newBase.Agents so any pending
	// rename on the page remains tracked against disk's profile name!
	renameFromByTo := map[string]map[string]string{}
	for agentName, list := range opts.ProfileRenames {
		m := map[string]string{}
		for _, r := range list {
			m[r.To] = r.From
		}
		renameFromByTo[agentName] = m
	}
	agentFromByTo := map[string]string{}
	for _, r := range opts.AgentRenames {
		agentFromByTo[r.To] = r.From
	}
	for i := range targetRows {
		r := &targetRows[i]
		if !r.IsProfile {
			if origA, ok := agentFromByTo[r.Agent]; ok {
				if _, onDisk := newBase.Agents[origA]; onDisk {
					r.OrigAgent = origA
				} else {
					r.OrigAgent = ""
				}
			} else if _, builtin := agentspec.Builtin[r.Agent]; !builtin {
				if _, onDisk := newBase.Agents[r.Agent]; !onDisk {
					r.OrigAgent = ""
				}
			}
			continue
		}
		origA := r.Agent
		if oa, ok := agentFromByTo[r.Agent]; ok {
			origA = oa
		}
		diskAgent, hasDiskAgent := newBase.Agents[origA]
		if origP, ok := renameFromByTo[r.Agent][r.Profile]; ok {
			if hasDiskAgent {
				if _, ok := diskAgent.Profile(origP); ok {
					r.OrigAgent = origA
					r.OrigProfile = origP
					continue
				}
			}
			r.OrigProfile = ""
			continue
		}
		if !hasDiskAgent {
			r.OrigProfile = ""
		} else if _, ok := diskAgent.Profile(r.Profile); !ok {
			r.OrigProfile = ""
		}
	}
	return assignPreservedRowIDs(curRows, targetRows)
}

func assignPreservedRowIDs(prev, next []agentDraft) []agentDraft {
	type rowKey struct {
		isProfile bool
		agent     string
		profile   string
	}
	idByKey := map[rowKey]int{}
	maxID := 0
	for _, r := range prev {
		maxID = max(maxID, r.ID)
		idByKey[rowKey{r.IsProfile, strings.TrimSpace(r.Agent), strings.TrimSpace(r.Profile)}] = r.ID
		if r.OrigAgent != "" || r.OrigProfile != "" {
			idByKey[rowKey{r.IsProfile, r.OrigAgent, r.OrigProfile}] = r.ID
		}
	}
	used := map[int]bool{}
	for i := range next {
		r := &next[i]
		if id, ok := idByKey[rowKey{r.IsProfile, r.Agent, r.Profile}]; ok && id > 0 && !used[id] {
			r.ID = id
			used[id] = true
			continue
		}
		if id, ok := idByKey[rowKey{r.IsProfile, r.OrigAgent, r.OrigProfile}]; ok && id > 0 && !used[id] {
			r.ID = id
			used[id] = true
			continue
		}
		maxID++
		r.ID = maxID
		used[maxID] = true
	}
	return next
}

func (m *model) rebaseMCPTexts(diskServers map[string]mcp.Server) {
	if m.ext == nil {
		return
	}
	for id, stateVal := range m.ext.mcpTexts {
		curText := signal.Peek(stateVal)
		diskRaw := diskServers[id].Settings
		oldBase := m.ext.mcpTextBase[id]
		oursRaw, err := mcp.ParseSettings(curText)
		if err != nil {
			// Incomplete JSONC in editor: keep user's text and pin mcpTextBase!
			continue
		}
		if mcp.SameSettings(oldBase, diskRaw) {
			m.ext.mcpTextBase[id] = bytes.Clone(diskRaw)
			continue
		}
		if mcp.SameSettings(oursRaw, oldBase) || mcp.SameSettings(oursRaw, diskRaw) {
			signal.Set(stateVal, settingsText(diskRaw))
			m.ext.mcpTextBase[id] = bytes.Clone(diskRaw)
			continue
		}
		merged, _ := mcp.MergeSettings(oldBase, oursRaw, diskRaw)
		signal.Set(stateVal, settingsText(merged))
		m.ext.mcpTextBase[id] = bytes.Clone(diskRaw)
	}
}

func formatMergeNote(baseNote string, rep config.MergeReport) string {
	if rep.Empty() {
		return baseNote
	}
	var parts []string
	if baseNote != "" {
		parts = append(parts, baseNote)
	}
	if len(rep.Kept) > 0 {
		parts = append(parts, Tf("Kept because config.json modified them meanwhile: %s.", strings.Join(rep.Kept, ", ")))
	}
	if len(rep.Revived) > 0 {
		parts = append(parts, Tf("Restored with your edits after removal in config.json: %s.", strings.Join(rep.Revived, ", ")))
	}
	return strings.Join(parts, " ")
}

func (m *model) notifyMergeReportToast(rep config.MergeReport) {
	if m.toaster == nil || (len(rep.Kept) == 0 && len(rep.Revived) == 0) {
		return
	}
	msg := formatMergeNote("", rep)
	if msg != "" {
		m.toaster.Push(ui.Toast(msg, ""))
	}
}
