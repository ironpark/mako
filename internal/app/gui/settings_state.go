package gui

import (
	"context"
	"maps"
	"slices"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/sys/browserext"
	"github.com/ironpark/mako/internal/sys/browserprofile"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// settingsState owns the UI-goroutine-only Settings page: which page and
// section show, the host and agent drafts over the configuration they were
// read from, the mesh edits held over a broken p2p.mesh, the configuration
// mirrors Settings edits outside the drafts, the agents' model catalogs,
// the local daemon's control state and log lines, and the daemon's access
// list with the requests the window has toasted.
//
// Thread ownership: every field and method on settingsState MUST be accessed
// on the UI goroutine only. Workers capture what they need before they start
// and hand results back through model.post / fetch / ggui.Async. The log
// tail shared with the poll goroutine lives in daemonLogState
// (daemon_log_state.go), so no mutex-guarded state is mixed in here.
type settingsState struct {
	// Page navigation.
	Page    *ggui.StateValue[string] // "workspace" or "settings"
	Section *ggui.StateValue[string] // the settings page shown
	// Query is what the settings are searched for; Target is the setting a
	// result led to, marked on its page and scrolled to.
	Query  *ggui.StateValue[string]
	Target *ggui.StateValue[settingsMark]

	// Host and agent drafts, over formBase, the configuration they were read
	// from; HostNote is the last save's or read's outcome, and HostSaves
	// counts each time the configuration was saved or read again by a sync.
	Host       *ggui.StateValue[hostDraft]
	AgentDraft *ggui.StateValue[[]agentDraft]
	formBase   hostFormBase
	HostNote   *ggui.StateValue[string]
	HostSaves  *ggui.StateValue[int]
	saving     bool // the drafts are being written; see saveHostMerged
	// Avatars are the avatars the configuration last read or saved gives
	// each target that has one (agentAvatars).
	Avatars *ggui.StateValue[map[string]agentspec.Avatar]

	// meshEditsOverABreak is set when a sync read a mesh that no longer
	// reads while the page held edits of one that did: they are not to be
	// saved over it until a revert shows what the file holds. meshHeld is the
	// page's mesh fields as that sync left them, meshHeldFrom the mesh fields
	// it read: a field of meshHeld that differs from it is held.
	meshEditsOverABreak bool
	meshHeld            hostDraft
	meshHeldFrom        hostDraft

	// Configuration mirrors edited outside the drafts. WorkspaceSync,
	// PluginSync, and AgentSync control whether this node shares workspace,
	// plugin config, and agent config with mutually trusted peers.
	WorkspaceSync *ggui.StateValue[bool]
	PluginSync    *ggui.StateValue[bool]
	AgentSync     *ggui.StateValue[bool]
	// AgentLinks are the pairs of projects whose agents may message each other.
	AgentLinks *ggui.StateValue[[][2]string]
	// AgentStarts are those of which the agents of the first may start agents
	// in the second.
	AgentStarts    *ggui.StateValue[[][2]string]
	IsolateHome    *ggui.StateValue[bool]
	AgentMCPMode   *ggui.StateValue[string]
	AdaptiveTitles *ggui.StateValue[bool]
	FollowUp       *ggui.StateValue[string]
	HandoffBudget  *ggui.StateValue[int]
	ProjectDirs    *ggui.StateValue[[]string]
	SSHHosts       *ggui.StateValue[[]config.SSHHost]
	SSH            *sshHostAsk       // the SSH host dialog; see sshhosts.go
	HomeMigrate    *homeMigrateState // moving agents' homes; see home_migrate.go

	// Agents' model catalogs, those loading, those asked for since the
	// configuration last changed, per-agent/global invalidation generations
	// (discarding stale async responses), and a dedicated config snapshot
	// decoupled from formBase so immediate saves (such as IsolateHome toggles)
	// invalidate catalogs accurately without touching formBase.
	AgentCatalogs       *ggui.StateValue[map[string][]*protocol.AgentModel]
	AgentCatalogLoading *ggui.StateValue[map[string]bool]
	catalogAsked        map[string]bool
	catalogAllGen       uint64
	catalogGen          map[string]uint64
	catalogSnapReady    bool
	catalogIsolate      bool
	catalogAgents       map[string]agentspec.Agent

	// The local daemon's control: its state, the log lines shown, the
	// generation that discards answers of a daemon left, and whether a probe
	// of it is under way (see daemonlink.go).
	DaemonState   *ggui.StateValue[daemonState]
	DaemonLog     *ggui.StateValue[[]string]
	daemonGen     int
	daemonProbing bool

	// Access is who the daemon lets in and the requests waiting; nil while
	// unknown, or with the mesh off. AccessNote is the last access change's
	// outcome, AccessKey a key being let in, as typed, and asked the requests
	// told of, by their toasts.
	Access     *ggui.StateValue[*protocol.AccessInfo]
	AccessNote *ggui.StateValue[string]
	AccessKey  *ggui.StateValue[string]
	asked      map[string]toastID

	// Diagnostics holds the latest DoctorReport, check/SSH options, and the
	// most recently exported redacted diagnostic bundle path.
	Doctor           *ggui.StateValue[*protocol.DoctorReport]
	DoctorLoading    *ggui.StateValue[bool]
	DoctorErr        *ggui.StateValue[string]
	DoctorIncludeSSH *ggui.StateValue[bool]
	BundleAnonymize  *ggui.StateValue[bool]
	BundleExporting  *ggui.StateValue[bool]
	BundlePath       *ggui.StateValue[string]
	BundleErr        *ggui.StateValue[string]
	doctorSeq        uint64
	doctorCancel     context.CancelFunc
	bundleSeq        uint64

	// Agent instructions snapshot shared across Settings ▸ Agents ▸ Every agent,
	// individual agent/profile Instructions folds, and Settings ▸ Agents ▸ Instructions.
	Instructions             *ggui.StateValue[[]*protocol.InstructionInfo]
	InstructionDeliveries    *ggui.StateValue[[]*protocol.InstructionAgentDelivery]
	InstructionsLoaded       *ggui.StateValue[bool]
	InstructionsLoading      *ggui.StateValue[bool]
	InstructionsErr          *ggui.StateValue[string]
	InstructionSelect        *ggui.StateValue[string] // filename to focus when jumping to Instructions tab
	InstructionsSeq          *ggui.StateValue[uint64] // bumped on every applied snapshot
	instructionsSeqVal       uint64
	instructionsGen          uint64
	instructionsLoadedLinked bool
	instructionsWaiters      []func(*protocol.Instructions, error)

	// Browser login profile discovery and cookie sync status.
	BrowserProfiles       *ggui.StateValue[[]browserprofile.Profile]
	BrowserProfilesLoaded *ggui.StateValue[bool]
	BrowserProfileSyncing *ggui.StateValue[bool]
	BrowserProfileStatus  *ggui.StateValue[string]
	BrowserProfileErr     *ggui.StateValue[string]

	// Browser WebExtension runtime state and external browser discovery.
	BrowserLoadedExts     *ggui.StateValue[[]loadedBrowserExt]
	BrowserDiscoveredExts *ggui.StateValue[[]browserext.DiscoveredExtension]
	BrowserExtsScanned    *ggui.StateValue[bool]
	BrowserExtsScanning   *ggui.StateValue[bool]
	BrowserExtSyncing     *ggui.StateValue[bool]
	BrowserExtStatus      *ggui.StateValue[string]
	BrowserExtErr         *ggui.StateValue[string]
}

func newSettingsState(cfg *config.Config) *settingsState {
	return &settingsState{
		Page:                  ggui.State("workspace"),
		Section:               ggui.State("general"),
		Query:                 ggui.State(""),
		Target:                ggui.State(settingsMark{}),
		Host:                  ggui.State(draftFrom(cfg)),
		AgentDraft:            ggui.State(draftAgents(cfg.Agents)).WithEqual(slices.Equal),
		formBase:              newHostFormBase(cfg, nil),
		HostNote:              ggui.State(""),
		HostSaves:             ggui.State(0),
		Avatars:               newAvatars(cfg),
		WorkspaceSync:         ggui.State(workspaceSyncs(cfg)),
		PluginSync:            ggui.State(cfg.Workspace.PluginsEnabled()),
		AgentSync:             ggui.State(cfg.Workspace.AgentsEnabled()),
		AgentLinks:            ggui.State[[][2]string](nil),
		AgentStarts:           ggui.State[[][2]string](nil),
		IsolateHome:           ggui.State(cfg.IsolateHome),
		AdaptiveTitles:        ggui.State(cfg.AdaptiveTitles),
		FollowUp:              ggui.State(followUpOf(cfg)),
		AgentMCPMode:          ggui.State(agentspec.EffectiveMCPMode(cfg.AgentMCPMode, "", "")),
		HandoffBudget:         ggui.State(transcript.NormalizeHandoffBudget(cfg.Handoff.BudgetTokens)),
		ProjectDirs:           ggui.State(config.NormalizeProjectDirs(cfg.ProjectDirs)).WithEqual(slices.Equal),
		SSHHosts:              ggui.State(config.NormalizeSSHHosts(cfg.SSHHosts)).WithEqual(equalSSHHosts),
		SSH:                   newSSHHostAsk(),
		HomeMigrate:           newHomeMigrateState(),
		AgentCatalogs:         ggui.State(map[string][]*protocol.AgentModel{}).WithEqual(equalCatalogMaps),
		AgentCatalogLoading:   ggui.State(map[string]bool{}).WithEqual(maps.Equal),
		catalogAsked:          map[string]bool{},
		catalogGen:            map[string]uint64{},
		catalogSnapReady:      cfg != nil,
		catalogIsolate:        cfg != nil && cfg.IsolateHome,
		catalogAgents:         cloneConfigAgents(cfg),
		DaemonState:           ggui.State(daemonState{}),
		DaemonLog:             ggui.State([]string(nil)).WithEqual(slices.Equal),
		Access:                ggui.State((*protocol.AccessInfo)(nil)).WithEqual(func(a, b *protocol.AccessInfo) bool { return proto.Equal(a, b) }),
		AccessNote:            ggui.State(""),
		AccessKey:             ggui.State(""),
		asked:                 map[string]toastID{},
		Doctor:                ggui.State((*protocol.DoctorReport)(nil)).WithEqual(func(a, b *protocol.DoctorReport) bool { return proto.Equal(a, b) }),
		DoctorLoading:         ggui.State(false),
		DoctorErr:             ggui.State(""),
		DoctorIncludeSSH:      ggui.State(false),
		BundleAnonymize:       ggui.State(false),
		BundleExporting:       ggui.State(false),
		BundlePath:            ggui.State(""),
		BundleErr:             ggui.State(""),
		Instructions:          ggui.State([]*protocol.InstructionInfo(nil)).WithEqual(equalInstructionInfos),
		InstructionDeliveries: ggui.State([]*protocol.InstructionAgentDelivery(nil)).WithEqual(equalInstructionDeliveries),
		InstructionsLoaded:    ggui.State(false),
		InstructionsLoading:   ggui.State(false),
		InstructionsErr:       ggui.State(""),
		InstructionSelect:     ggui.State(""),
		InstructionsSeq:       ggui.State(uint64(0)),
		BrowserProfiles:       ggui.State([]browserprofile.Profile(nil)).WithEqual(slices.Equal),
		BrowserProfilesLoaded: ggui.State(false),
		BrowserProfileSyncing: ggui.State(false),
		BrowserProfileStatus:  ggui.State(""),
		BrowserProfileErr:     ggui.State(""),
		BrowserLoadedExts:     ggui.State([]loadedBrowserExt(nil)),
		BrowserDiscoveredExts: ggui.State([]browserext.DiscoveredExtension(nil)),
		BrowserExtsScanned:    ggui.State(false),
		BrowserExtsScanning:   ggui.State(false),
		BrowserExtSyncing:     ggui.State(false),
		BrowserExtStatus:      ggui.State(""),
		BrowserExtErr:         ggui.State(""),
	}
}

// Page navigation ------------------------------------------------------------

// enter shows the settings page, at section when one is named, its drafts
// put back to the configuration they were read from and its note cleared.
func (s *settingsState) enter(section string) {
	if section != "" {
		signal.Set(s.Section, canonicalSettingsSection(section))
	}
	signal.Set(s.Query, "")
	signal.Set(s.Target, settingsMark{})
	s.resetDraftsToBase()
	signal.Set(s.HostNote, "")
	signal.Set(s.Page, "settings")
}

// show shows section, at the setting titled title when it is not "", which
// is then marked and scrolled to.
func (s *settingsState) show(section, title string) {
	signal.Set(s.Query, "")
	signal.Set(s.Target, settingsMark{Section: section, Title: title, Seq: signal.Peek(s.Target).Seq + 1})
	signal.Set(s.Section, section)
}

// leaveSettings shows the workspace page when another page shows.
func (s *settingsState) leaveSettings() {
	if signal.Peek(s.Page) != "workspace" {
		signal.Set(s.Page, "workspace")
	}
}

// onWorkspace reports, without subscribing, whether the workspace page shows.
func (s *settingsState) onWorkspace() bool { return signal.Peek(s.Page) == "workspace" }

// showingSection reports, without subscribing, whether the settings page
// shows the section id.
func (s *settingsState) showingSection(id string) bool {
	return signal.Peek(s.Page) == "settings" && canonicalSettingsSection(signal.Peek(s.Section)) == id
}

// Configuration base and drafts ----------------------------------------------

// base is the configuration the drafts were read from.
func (s *settingsState) base() *config.Config { return &s.formBase.Config }

// readBase takes cfg, with the sections doc could not read marked, as the
// configuration the drafts are read from; doc may be nil.
func (s *settingsState) readBase(cfg *config.Config, doc *config.Document) {
	s.formBase = newHostFormBase(cfg, doc)
	s.reconcileCatalogs(cfg)
	s.reconcileAvatars(cfg)
}

// resetDraftsToBase puts the drafts back to the configuration they were
// read from: no mesh edits are held over a break any more, the page showing
// the mesh as read.
func (s *settingsState) resetDraftsToBase() {
	signal.Set(s.Host, draftFrom(&s.formBase.Config))
	signal.Set(s.AgentDraft, draftAgents(s.formBase.Config.Agents))
	s.releaseMeshHold()
}

// commitSaved takes cfg, just saved with the sections sectionErr names
// unreadable on disk, as the drafts' base and the drafts themselves. Changed
// agents' in-memory catalogs are invalidated and asked for again.
func (s *settingsState) commitSaved(cfg *config.Config, sectionErr map[string]error) {
	s.formBase = hostFormBase{Config: *cfg.Clone(), SectionErr: maps.Clone(sectionErr)}
	s.reconcileCatalogs(cfg)
	s.reconcileAvatars(cfg)
	clear(s.catalogAsked)
	s.releaseMeshHold()
	s.bumpSaves()
	signal.Set(s.Host, draftFrom(cfg))
	signal.Set(s.AgentDraft, draftAgents(cfg.Agents))
}

// rebaseOnto takes base, read again by a sync, as the drafts' base, with the
// drafts rebased onto it.
func (s *settingsState) rebaseOnto(base hostFormBase, host hostDraft, agents []agentDraft) {
	s.formBase = base
	s.reconcileCatalogs(&base.Config)
	s.reconcileAvatars(&base.Config)
	signal.Set(s.Host, host)
	signal.Set(s.AgentDraft, agents)
	s.bumpSaves()
}

// bumpSaves counts a save of the configuration, or a read of it again.
func (s *settingsState) bumpSaves() { signal.Set(s.HostSaves, signal.Peek(s.HostSaves)+1) }

// dirty reports whether the drafts hold anything to save, or revert.
func (s *settingsState) dirty(host hostDraft, agents []agentDraft) bool {
	read := draftFrom(&s.formBase.Config)
	return hostAsRead(host, read) != read || !sameAgentsAgainstBase(agents, draftAgents(s.formBase.Config.Agents))
}

// syncFromConfig sets the mirrors Settings edits outside the drafts to cfg.
func (s *settingsState) syncFromConfig(cfg *config.Config) {
	signal.Set(s.WorkspaceSync, workspaceSyncs(cfg))
	signal.Set(s.PluginSync, cfg.Workspace.PluginsEnabled())
	signal.Set(s.AgentSync, cfg.Workspace.AgentsEnabled())
	signal.Set(s.IsolateHome, cfg.IsolateHome)
	signal.Set(s.AdaptiveTitles, cfg.AdaptiveTitles)
	signal.Set(s.FollowUp, followUpOf(cfg))
	signal.Set(s.AgentMCPMode, agentspec.EffectiveMCPMode(cfg.AgentMCPMode, "", ""))
	signal.Set(s.HandoffBudget, transcript.NormalizeHandoffBudget(cfg.Handoff.BudgetTokens))
	signal.Set(s.ProjectDirs, config.NormalizeProjectDirs(cfg.ProjectDirs))
	signal.Set(s.SSHHosts, config.NormalizeSSHHosts(cfg.SSHHosts))
}

// Mesh edits held over a break ----------------------------------------------

// holdMeshEdits holds the page's mesh fields held, edited over from, the
// mesh a sync read before p2p.mesh broke.
func (s *settingsState) holdMeshEdits(held, from hostDraft) {
	s.meshEditsOverABreak, s.meshHeld, s.meshHeldFrom = true, held, from
}

// releaseMeshHold lets go of any mesh edits held over a break.
func (s *settingsState) releaseMeshHold() { s.meshEditsOverABreak = false }

// meshHeldOverABreak reports whether page, the drafted host, still holds the
// mesh edits held over a break.
func (s *settingsState) meshHeldOverABreak(page hostDraft) bool {
	return s.meshEditsOverABreak && stillHeld(hostAsRead(page, s.meshHeldFrom).meshPart(), s.meshHeld, s.meshHeldFrom)
}

// Model catalogs -------------------------------------------------------------

type catalogGenToken struct {
	all   uint64
	agent uint64
}

func cloneConfigAgents(cfg *config.Config) map[string]agentspec.Agent {
	if cfg == nil {
		return nil
	}
	return cfg.Clone().Agents
}

// catalogAskedFor reports whether agent's model catalog was asked for since
// the configuration was last saved or changed.
func (s *settingsState) catalogAskedFor(agent string) bool { return s.catalogAsked[agent] }

// markCatalogAsked notes that agent's model catalog was asked for.
func (s *settingsState) markCatalogAsked(agent string) { s.catalogAsked[agent] = true }

// catalogGenFor returns the current generation token for agent so in-flight
// catalog loads can discard stale responses after a config change.
func (s *settingsState) catalogGenFor(agent string) catalogGenToken {
	return catalogGenToken{all: s.catalogAllGen, agent: s.catalogGen[agent]}
}

// reconcileCatalogs invalidates cached in-memory model catalogs and bumps
// generation tokens whenever nextCfg changes IsolateHome or an agent's own
// configuration relative to the dedicated catalog snapshot (never formBase).
func (s *settingsState) reconcileCatalogs(nextCfg *config.Config) {
	if nextCfg == nil {
		return
	}
	nextIsolate := nextCfg.IsolateHome
	nextAgents := cloneConfigAgents(nextCfg)
	if !s.catalogSnapReady {
		s.catalogSnapReady = true
		s.catalogIsolate = nextIsolate
		s.catalogAgents = nextAgents
		return
	}

	if s.catalogIsolate != nextIsolate {
		s.catalogAllGen++
		clear(s.catalogAsked)
		if len(signal.Peek(s.AgentCatalogs)) > 0 {
			signal.Set(s.AgentCatalogs, map[string][]*protocol.AgentModel{})
		}
		if len(signal.Peek(s.AgentCatalogLoading)) > 0 {
			signal.Set(s.AgentCatalogLoading, map[string]bool{})
		}
		s.catalogIsolate = nextIsolate
		s.catalogAgents = nextAgents
		return
	}

	names := map[string]bool{}
	for name := range s.catalogAgents {
		names[name] = true
	}
	for name := range nextAgents {
		names[name] = true
	}
	for name := range signal.Peek(s.AgentCatalogs) {
		names[name] = true
	}
	for name := range s.catalogAsked {
		names[name] = true
	}

	var changed []string
	for name := range names {
		prevSpec, prevOK := agentspec.Lookup(name, s.catalogAgents)
		nextSpec, nextOK := agentspec.Lookup(name, nextAgents)
		if prevOK != nextOK || (prevOK && !config.SameAgentOwnFields(name, prevSpec, nextSpec)) {
			changed = append(changed, name)
		}
	}
	if len(changed) > 0 {
		for _, name := range changed {
			delete(s.catalogAsked, name)
			s.catalogGen[name]++
		}
		signal.Update(s.AgentCatalogs, func(prev map[string][]*protocol.AgentModel) map[string][]*protocol.AgentModel {
			if len(prev) == 0 {
				return prev
			}
			next := maps.Clone(prev)
			for _, name := range changed {
				delete(next, name)
			}
			return next
		})
		signal.Update(s.AgentCatalogLoading, func(prev map[string]bool) map[string]bool {
			if len(prev) == 0 {
				return prev
			}
			next := maps.Clone(prev)
			for _, name := range changed {
				delete(next, name)
			}
			return next
		})
	}

	s.catalogIsolate = nextIsolate
	s.catalogAgents = nextAgents
}

// Local daemon control -------------------------------------------------------

// setDaemonState changes the daemon's control state through fn, on a copy.
func (s *settingsState) setDaemonState(fn func(*daemonState)) {
	st := signal.Peek(s.DaemonState)
	fn(&st)
	signal.Set(s.DaemonState, st)
}

// nextDaemonGen starts a new daemon generation, which discards the answers
// of the work begun for an earlier one, and returns it.
func (s *settingsState) nextDaemonGen() int {
	s.daemonGen++
	return s.daemonGen
}

// daemonGenNow is the current daemon generation.
func (s *settingsState) daemonGenNow() int { return s.daemonGen }

// beginDaemonProbe reports whether a probe of the daemon may start, noting
// that one is under way if so.
func (s *settingsState) beginDaemonProbe() bool {
	if s.daemonProbing {
		return false
	}
	s.daemonProbing = true
	return true
}

// endDaemonProbe notes that the probe under way is done.
func (s *settingsState) endDaemonProbe() { s.daemonProbing = false }

// nextDoctorReq cancels any superseded in-flight doctor check request and
// returns a new request sequence token. UI goroutine only.
func (s *settingsState) nextDoctorReq() (uint64, context.Context) {
	if s.doctorCancel != nil {
		s.doctorCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.doctorCancel = cancel
	s.doctorSeq++
	return s.doctorSeq, ctx
}

func (s *settingsState) doctorReqNow() uint64 { return s.doctorSeq }

func (s *settingsState) nextBundleReq() uint64 {
	s.bundleSeq++
	return s.bundleSeq
}

func (s *settingsState) bundleReqNow() uint64 { return s.bundleSeq }

// Access requests ------------------------------------------------------------

// askedToast is the toast that told of access request id, if one does.
func (s *settingsState) askedToast(id string) (toastID, bool) {
	toast, ok := s.asked[id]
	return toast, ok
}

// replaceAskedToasts keeps waiting as the toasts of the requests told of,
// returning those of the requests no longer waiting, for dismissal.
func (s *settingsState) replaceAskedToasts(waiting map[string]toastID) (stale []toastID) {
	for id, toast := range s.asked {
		if _, ok := waiting[id]; !ok {
			stale = append(stale, toast)
		}
	}
	s.asked = waiting
	return stale
}
