package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/skills"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// savedSession keeps launch inputs, not resolved commands containing temporary
// MCP paths. Profiles and extensions are resolved again when the user attaches.
// Its messages are shared by every copy of the entry: a change clones them.
type savedSession struct {
	endedOnTransportLoss bool   // this daemon has already published an end for the disconnected generation
	RunID                string `json:"run_id,omitempty"`
	CodexRunID           string `json:"codex_run_id,omitempty"`
	Intent               string `json:"intent,omitempty"`
	AgentPID             int    `json:"agent_pid,omitempty"`
	// StartID is the start of the session under way, while its Intent is
	// "starting" (publishStartLocked): the same through all it changes of
	// the entry (a rename, a core's run). It is this process's, unsaved: a
	// start boot finds was left by a daemon that is gone.
	StartID string `json:"-"`
	// Run is the run of the session this entry is of, as one acting for
	// the run binds to it (a meta prompt's host): a new one with each
	// start published, each start undone, and each end of a run (its
	// process's exit, a stop, a sleep); a start's commit keeps its own.
	// This process's, unsaved: no run a daemon gone made goes on.
	Run uint64 `json:"-"`

	Info           *protocol.SessionInfo
	Request        *protocol.OpenSession
	TranscriptPath string
	ACPSessionID   string
	// OMPTranscriptExpected prevents recreating a missing native session
	// after it has received a prompt or its transcript was observed.
	OMPTranscriptExpected bool
	ACP                   *corewire.ACPMeta
	ACPInit               json.RawMessage
	ParentID              string
	ParentNodeID          string
	PluginID              string
	PluginInstallID       uint64
	PinnedRepo            *string
	PinnedRemote          *string
	// Sandbox is the sandbox the session ran in, which it runs in again
	// whatever its agent's configuration says now: its agent's settings
	// and conversations are in its sandbox home, and those of what it
	// starts are in its sandbox too.
	Sandbox string
	// Segments records prior conversation segments before mid-session agent
	// switches or worktree promotions so Chat history and MCP on-demand turn
	// lookup stay continuous.
	Segments []transcriptSegment
	// PendingHandoff is a handoff/promotion notice queued for a session;
	// delivered once the session starts and cleared only after delivery.
	PendingHandoff string
	// ForceFresh suppresses legacy transcript.Recover on the next start of a
	// stopped session that was eagerly converted to handoff during promotion.
	ForceFresh bool
	// PendingPromotion records an in-flight mid-session worktree promotion so
	// a daemon crash mid-promotion can be swept cleanly on the next startup.
	PendingPromotion *pendingPromotion
	// TurnCheckpoint persists the latest turn checkpoint capture outcome
	// (including failures/no-worktree) so daemon restarts never fall back to an
	// older turn's checkpoint ref.
	TurnCheckpoint *savedTurnCheckpoint
	// ResumeHint persists the latest sanitized OSC 7577 or foreground-detected
	// program resume hint for this session across daemon restarts.
	ResumeHint *resume.Hint
	// WasRunning records whether the session was actively running before a
	// daemon restart (false for naturally exited or slept sessions).
	WasRunning bool
	// Restored records whether the live PTY root process was launched via a
	// trusted restore hint (preserved across core reattachment).
	Restored bool
	// WorkDir records the effective restored working directory when Restored is true.
	WorkDir string
	// ExternalRemote records whether the user's pre-rewrite launch command
	// explicitly targeted an external remote server (for example Codex
	// `--remote`), distinct from Mako's managed local app-server `--remote`.
	ExternalRemote bool
	// ExemptADBPorts records reserved borrowed-ADB loopback ports
	// ([adbLeasePortMin, adbLeasePortMax]) exempted in this live sandboxed
	// session's OS sandbox profile so daemon restarts/reattaches never hand
	// those ports to another session while this process is still alive.
	ExemptADBPorts []int
}

// dialsEndpoint reports whether the session reaches its agent at an ACP
// endpoint it dials with no core of its own: an agent mako did not start.
func (e savedSession) dialsEndpoint() bool {
	return e.ACP != nil && e.RunID == "" && e.ACP.Transport != "stdio"
}

// pendingPromotion tracks an in-progress mid-session worktree promotion across
// daemon restarts.
type pendingPromotion struct {
	Repo           string `json:"repo"`
	WorktreePath   string `json:"worktree_path"`
	Branch         string `json:"branch"`
	SnapshotPrefix string `json:"snapshot_prefix,omitempty"`
	Phase          string `json:"phase"` // "preparing", "persisted"
	// Base and Token know what the promotion made from what reuses its
	// names since (gitops.PromotionMark).
	Base  string `json:"base,omitempty"`
	Token string `json:"token,omitempty"`
}

// mark is the promotion p journals, as gitops rolls it back.
func (p pendingPromotion) mark() gitops.PromotionMark {
	return gitops.PromotionMark{Repo: p.Repo, WorktreePath: p.WorktreePath, Branch: p.Branch, SnapshotPrefix: p.SnapshotPrefix, Base: p.Base, Token: p.Token}
}

// pendingPromotionOf is the record of a promotion of mark m, in phase.
func pendingPromotionOf(m gitops.PromotionMark, phase string) *pendingPromotion {
	return &pendingPromotion{Repo: m.Repo, WorktreePath: m.WorktreePath, Branch: m.Branch, SnapshotPrefix: m.SnapshotPrefix, Phase: phase, Base: m.Base, Token: m.Token}
}

type savedTurnCheckpoint struct {
	Commit      string `json:"commit,omitempty"`
	WorktreeKey string `json:"worktree_key,omitempty"`
	CreatedAt   int64  `json:"created_at,omitempty"`
	Captured    bool   `json:"captured,omitempty"`
	Disabled    string `json:"disabled,omitempty"`
}

// savedJSON is a savedSession as sessions.json has it. The messages are in
// protojson with their proto names, as encoding/json wrote them before:
// times are RFC 3339 either way.
type savedJSON struct {
	RunID      string `json:"run_id,omitempty"`
	CodexRunID string `json:"codex_run_id,omitempty"`
	Intent     string `json:"intent,omitempty"`
	AgentPID   int    `json:"agent_pid,omitempty"`

	Info             json.RawMessage      `json:"info"`
	Request          json.RawMessage      `json:"request"`
	TranscriptPath   string               `json:"transcript_path,omitempty"`
	ACPSessionID     string               `json:"acp_session_id,omitempty"`
	ACP              *corewire.ACPMeta    `json:"acp,omitempty"`
	ACPInit          json.RawMessage      `json:"acp_init,omitempty"`
	ParentID         string               `json:"parent_session,omitempty"`
	ParentNodeID     string               `json:"parent_node,omitempty"`
	PluginID         string               `json:"plugin_id,omitempty"`
	PluginInstallID  uint64               `json:"plugin_install_id,omitempty"`
	PinnedRepo       *string              `json:"pinned_repo,omitempty"`
	PinnedRemote     *string              `json:"pinned_remote,omitempty"`
	Sandbox          string               `json:"sandbox,omitempty"`
	Segments         []transcriptSegment  `json:"segments,omitempty"`
	PendingHandoff   string               `json:"pending_handoff,omitempty"`
	ForceFresh       bool                 `json:"force_fresh,omitempty"`
	PendingPromotion *pendingPromotion    `json:"pending_promotion,omitempty"`
	TurnCheckpoint   *savedTurnCheckpoint `json:"turn_checkpoint,omitempty"`
	ResumeHint       *resume.Hint         `json:"resume_hint,omitempty"`
	WasRunning       bool                 `json:"was_running,omitempty"`

	OMPTranscriptExpected bool  `json:"omp_transcript_expected,omitempty"`
	ExternalRemote        bool  `json:"external_remote,omitempty"`
	ExemptADBPorts        []int `json:"exempt_adb_ports,omitempty"`
}

var (
	savedMarshal   = protojson.MarshalOptions{UseProtoNames: true}
	savedUnmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}
)

func (e savedSession) MarshalJSON() ([]byte, error) {
	info, err := savedMarshal.Marshal(e.Info)
	if err != nil {
		return nil, err
	}
	req, err := savedMarshal.Marshal(e.Request)
	if err != nil {
		return nil, err
	}
	return json.Marshal(savedJSON{
		RunID: e.RunID, CodexRunID: e.CodexRunID, Intent: e.Intent, AgentPID: e.AgentPID,
		Info: info, Request: req, TranscriptPath: e.TranscriptPath, ACPSessionID: e.ACPSessionID, ACP: e.ACP, ACPInit: e.ACPInit,
		OMPTranscriptExpected: e.OMPTranscriptExpected,
		ParentID:              e.ParentID, ParentNodeID: e.ParentNodeID, PluginID: e.PluginID, PluginInstallID: e.PluginInstallID,
		PinnedRepo: e.PinnedRepo, PinnedRemote: e.PinnedRemote,
		Sandbox: e.Sandbox, Segments: e.Segments,
		PendingHandoff: e.PendingHandoff, ForceFresh: e.ForceFresh, PendingPromotion: e.PendingPromotion,
		TurnCheckpoint: e.TurnCheckpoint,
		ResumeHint:     e.ResumeHint, WasRunning: e.WasRunning, ExternalRemote: e.ExternalRemote,
		ExemptADBPorts: normalizeExemptADBPorts(e.ExemptADBPorts),
	})
}

func (e *savedSession) UnmarshalJSON(data []byte) error {
	var raw savedJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	e.Info, e.Request, e.TranscriptPath = &protocol.SessionInfo{}, &protocol.OpenSession{}, raw.TranscriptPath
	e.RunID, e.CodexRunID, e.Intent, e.AgentPID = raw.RunID, raw.CodexRunID, raw.Intent, raw.AgentPID
	e.ACPSessionID, e.ACP, e.ACPInit = raw.ACPSessionID, raw.ACP, raw.ACPInit
	e.OMPTranscriptExpected = raw.OMPTranscriptExpected
	e.ParentID = raw.ParentID
	e.ParentNodeID = raw.ParentNodeID
	e.PluginID, e.PluginInstallID = raw.PluginID, raw.PluginInstallID
	e.PinnedRepo = raw.PinnedRepo
	e.PinnedRemote = raw.PinnedRemote
	e.Sandbox = raw.Sandbox
	e.Segments = raw.Segments
	e.PendingHandoff = raw.PendingHandoff
	e.ForceFresh = raw.ForceFresh
	e.PendingPromotion = raw.PendingPromotion
	e.TurnCheckpoint = raw.TurnCheckpoint
	e.ResumeHint = raw.ResumeHint
	e.WasRunning = raw.WasRunning
	e.ExternalRemote = raw.ExternalRemote
	e.ExemptADBPorts = normalizeExemptADBPorts(raw.ExemptADBPorts)
	if len(raw.Info) > 0 {
		if err := savedUnmarshal.Unmarshal(raw.Info, e.Info); err != nil {
			return fmt.Errorf("info: %w", err)
		}
	}
	if len(raw.Request) > 0 {
		if err := savedUnmarshal.Unmarshal(raw.Request, e.Request); err != nil {
			return fmt.Errorf("request: %w", err)
		}
	}
	return nil
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func (d *Daemon) savedSession(id string) (savedSession, bool) {
	d.sessionMu.Lock()
	saved, ok := d.saved[id]
	d.sessionMu.Unlock()
	return saved, ok
}

func (e savedSession) hasACPEvidence() bool {
	return !e.isOMPRPC() && (e.Info.GetHeadless() || e.Info.GetCaps()&protocol.CapACP != 0 || e.Request.GetOmpAcp() || e.ACPSessionID != "" || acp.IsLogPath(e.TranscriptPath))
}

func (e savedSession) isOMPACPFor(info *protocol.SessionInfo) bool {
	if info == nil || info.GetAgent() != "omp" {
		return false
	}
	return info.GetHeadless() || e.hasACPEvidence()
}

func (e savedSession) isACPFor(info *protocol.SessionInfo, configured map[string]agentspec.Agent) bool {
	if info == nil || info.GetAgentProtocol() == agentspec.ProtocolOMPRPC || e.isOMPRPC() {
		return false
	}
	if info.GetAgent() == "omp" {
		origin := e
		origin.Info = info
		return origin.hasACPEvidence()
	}
	if info.GetCaps()&protocol.CapACP != 0 || info.GetHeadless() || e.hasACPEvidence() {
		return true
	}
	// Do not reclassify an existing saved PTY session (Headless == false and no
	// ACP evidence) into ACP just because the user later changed the agent's
	// default protocol to ACP.
	if e.Info != nil {
		return false
	}
	return agentspec.IsACP(info.GetAgent(), configured)
}

// The configured protocol is a default for new OMP sessions, not a property
// of an existing session. Keep the current profile, environment and flags.
func (e savedSession) launchAgents(req *protocol.OpenSession, configured map[string]agentspec.Agent) map[string]agentspec.Agent {
	if req.GetAgent() != "omp" || e.Info.GetAgent() != "omp" || req.GetOmpAcp() {
		return configured
	}
	mode := e.Info.GetAgentProtocol()
	if mode == agentspec.ProtocolPTY && e.hasACPEvidence() {
		mode = agentspec.ProtocolACP
	}
	return ompLaunchAgents(configured, mode)
}

func ompLaunchAgents(configured map[string]agentspec.Agent, mode string) map[string]agentspec.Agent {
	a, _ := agentspec.Lookup("omp", configured)
	configuredMode := strings.ToLower(strings.TrimSpace(a.Protocol))
	if configuredMode == mode {
		return configured
	}
	if mode == agentspec.ProtocolOMPRPC {
		a.Protocol, a.ACP = mode, nil
		if len(a.Command) == 0 {
			a.Command = slices.Clone(agentspec.Builtin["omp"])
		} else {
			a.Command = agentspec.WithOMPACPSubcommand(a.Command, false)
		}
		return map[string]agentspec.Agent{"omp": a}
	}
	if configuredMode == agentspec.ProtocolOMPRPC {
		if len(a.Command) > 0 {
			a.Command = append([]string{a.Command[0]}, stripFlagWithValue(a.Command[1:], "--mode")...)
		}
		a.Args = stripFlagWithValue(a.Args, "--mode")
		a.Profiles = slices.Clone(a.Profiles)
		for i := range a.Profiles {
			a.Profiles[i].Args = stripFlagWithValue(a.Profiles[i].Args, "--mode")
		}
	}
	if mode == agentspec.ProtocolACP {
		a.Protocol = agentspec.ProtocolACP
		a.ACP = &agentspec.ACPSettings{Version: agentspec.ACPVersion1}
		if len(a.Command) > 0 {
			a.Command = agentspec.WithOMPACPSubcommand(a.Command, true)
		}
	} else {
		a.Protocol, a.ACP = agentspec.ProtocolPTY, nil
		withoutACP := agentspec.WithOMPACPSubcommand(a.Command, false)
		switch {
		case len(withoutACP) < len(a.Command):
			a.Command = withoutACP
		case configuredMode == agentspec.ProtocolACP:
			// A manual ACP endpoint or adapter has no terminal argv to recover.
			a.Command = slices.Clone(agentspec.Builtin["omp"])
		}
	}
	return map[string]agentspec.Agent{"omp": a}
}

func (e savedSession) resolveLaunch(req *protocol.OpenSession, env map[string]string, configured map[string]agentspec.Agent) (agentspec.Launch, error) {
	return resolveOpenLaunch(req, env, e.launchAgents(req, configured))
}

// openOMPTreeFork resumes a native fork whose sidecar has already released its lease.
func (d *Daemon) openOMPTreeFork(ctx context.Context, source savedSession, conversationID, file string) (*session.Session, error) {
	req := proto.CloneOf(source.Request)
	req.NodeId, req.Name, req.ParentSessionId, req.Prompt = "", "", "", ""
	req.Devices = nil // The source keeps its device leases.
	req.Project = source.Info.GetProject()
	id := newSessionID()
	seed := savedSession{
		Info: &protocol.SessionInfo{
			Id: id, NodeId: d.config().NodeID, Agent: req.GetAgent(), Profile: req.GetProfile(),
			Project: req.GetProject(), ConversationId: conversationID, AgentProtocol: agentspec.ProtocolOMPRPC,
			State: protocol.StateStopped, Caps: ompRPCCaps,
		},
		Request: req, TranscriptPath: file, OMPTranscriptExpected: true,
		Sandbox: source.Sandbox, PinnedRepo: source.PinnedRepo, PinnedRemote: source.PinnedRemote,
	}
	if err := transcript.Verify(seed.Info, file); err != nil {
		return nil, fmt.Errorf("verify forked OMP conversation: %w", err)
	}
	return d.startSessionFrom(ctx, id, req, "", "", "", startFrom{prior: &seed})
}

// pinnedGit returns the git repository root and remote pinned when session id
// started, and whether the session has a pinned scope. An empty pinned remote
// is distinct from unpinned (legacy/synthetic SessionInfo) so editing
// .git/config mid-session cannot move a session into another repo: scope.
func (d *Daemon) pinnedGit(id string) (repo, remote string, pinned bool) {
	if id == "" {
		return "", "", false
	}
	d.sessionMu.Lock()
	saved, ok := d.saved[id]
	d.sessionMu.Unlock()
	if !ok || saved.PinnedRemote == nil {
		return "", "", false
	}
	if saved.PinnedRepo != nil {
		repo = *saved.PinnedRepo
	}
	return repo, *saved.PinnedRemote, true
}

type sessionFile struct {
	NodeID   string                  `json:"node_id"`
	Sessions map[string]savedSession `json:"sessions"`
}

// loadSessions restores metadata only. No agent process is started here.
func (d *Daemon) loadSessions(dir string) error {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	path := filepath.Join(dir, "sessions.json")
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	nodeID := d.config().NodeID
	saved := sessionFile{NodeID: nodeID}
	if err == nil {
		if err := json.Unmarshal(data, &saved); err != nil {
			return fmt.Errorf("read saved sessions: %w", err)
		}
		if saved.NodeID != nodeID {
			return fmt.Errorf("saved sessions belong to node %q", saved.NodeID)
		}
	}
	if saved.Sessions == nil {
		saved.Sessions = map[string]savedSession{}
	}
	for id, entry := range saved.Sessions {
		entryNode := nodeID
		if config.IsSSHNodeID(entry.Request.GetNodeId()) {
			entryNode = entry.Request.GetNodeId()
		}
		entry.Info.Id, entry.Info.NodeId = id, entryNode
		entry.Info.State, entry.Info.Busy = protocol.StateStopped, false
		entry.Info.Status, entry.Info.StatusAt, entry.Info.Approval, entry.Info.AuthError, entry.Info.ProgramStatus = "", nil, nil, nil, nil
		if !config.IsSSHNodeID(entryNode) {
			configured := d.agents()
			if entry.isOMPRPC() {
				entry.Info.Headless = true
				entry.Info.Caps = agentreg.Caps(entry.Info.GetAgent()) | ompRPCCaps
			} else if entry.hasACPEvidence() {
				if entry.Info.GetAgent() == "omp" {
					entry.Info.Headless = true
				}
				entry.Info.Caps = acp.Caps
			} else {
				entry.Info.Caps = agentreg.Caps(entry.Info.GetAgent())
			}
			entry.Info.Caps = (entry.Info.Caps &^ session.DynamicSessionCapMask) |
				d.computeDynamicSessionCaps(entry.Info, entry, false, configured)
		} else {
			entry.Info.Caps = (agentreg.Caps(entry.Info.GetAgent()) &^ (protocol.CapChat | protocol.CapHooks | protocol.CapSubAgents | session.DynamicSessionCapMask)) | protocol.CapDirectSSH
		}
		if entry.TurnCheckpoint != nil && entry.TurnCheckpoint.Captured {
			d.turns.restore(id, turnCheckpointRecord{
				commit:      entry.TurnCheckpoint.Commit,
				worktreeKey: entry.TurnCheckpoint.WorktreeKey,
				createdAt:   entry.TurnCheckpoint.CreatedAt,
				disabled:    entry.TurnCheckpoint.Disabled,
				captured:    true,
			})
		}
		saved.Sessions[id] = entry
	}
	d.saved, d.sessionPath = saved.Sessions, path
	return nil
}

// persistTurnCheckpoint saves session id's latest turn checkpoint outcome in
// sessions.json so daemon restarts do not resurrect a previous turn's ref.
func (d *Daemon) persistTurnCheckpoint(id string, rec turnCheckpointRecord) {
	if id == "" {
		return
	}
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	if cur, ok := d.turns.latest(id); !ok || cur.seq > rec.seq {
		return
	}
	entry, ok := d.saved[id]
	if !ok {
		return
	}
	entry.TurnCheckpoint = &savedTurnCheckpoint{
		Commit:      rec.commit,
		WorktreeKey: rec.worktreeKey,
		CreatedAt:   rec.createdAt,
		Captured:    rec.captured,
		Disabled:    rec.disabled,
	}
	d.saved[id] = entry
	d.journalSessionsLocked()
}

// saveSessionsLocked atomically replaces the node's private launch history
// now, under sessionMu, for a caller that undoes its change if it fails. A
// caller that need not should journalSessionsLocked instead, which writes
// it off the lock.
func (d *Daemon) saveSessionsLocked() error {
	if d.sessionPath == "" {
		return nil
	}
	return d.sessionMu.journal.commit(d.sessionPath, d.config().NodeID, d.saved)
}

// journalSessionsLocked has the node's private launch history written as
// d.saved has it now, once the caller releases sessionMu (sessionMutex). A
// write that fails is logged, and retried. A caller that must not act
// before its change is on disk checks flushSessions once it has released
// sessionMu.
func (d *Daemon) journalSessionsLocked() {
	if d.sessionPath == "" {
		return
	}
	d.sessionMu.journal.stage(d.sessionPath, d.config().NodeID, d.saved)
}

// savedEntry is what the daemon keeps of session id's launch.
func (d *Daemon) savedEntry(id string) (savedSession, bool) {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	entry, ok := d.saved[id]
	return entry, ok
}

func (d *Daemon) listSessions() []*protocol.SessionInfo {
	configured := d.agents()
	d.sessionMu.Lock()
	out := d.sessions.list()
	live := map[string]bool{}
	for _, info := range out {
		live[info.GetId()] = true
	}
	for id, entry := range d.saved {
		if !live[id] {
			cloned := proto.CloneOf(entry.Info)
			cloned.Caps = (cloned.GetCaps() &^ session.DynamicSessionCapMask) |
				d.computeDynamicSessionCaps(cloned, entry, false, configured)
			out = append(out, cloned) // the listing fills in its git
		}
	}
	// Each says the session that spawned it, which only the daemon keeps.
	for _, info := range out {
		saved := d.saved[info.GetId()]
		info.ParentSessionId = saved.ParentID
		info.ParentNodeId = saved.ParentNodeID
		if saved.StartID != "" {
			// Registered as its start runs (an ACP agent's, as it
			// initializes), but starting until the start commits.
			info.State = protocol.StateStarting
		}
	}
	d.sessionMu.Unlock()
	sortByStart(out)
	// The repositories are read from disk, outside the lock, once a project
	// in a while: the mesh's state is listed every second.
	for _, info := range out {
		d.withHead(info)
	}
	return out
}

// listSessionsForCaller returns this daemon's sessions visible to the caller,
// filtering out node-local SSH host ("ssh:*") sessions whenever fromPeer is true.
func (d *Daemon) listSessionsForCaller(fromPeer bool) []*protocol.SessionInfo {
	all := d.listSessions()
	if !fromPeer {
		return all
	}
	out := make([]*protocol.SessionInfo, 0, len(all))
	for _, info := range all {
		if !config.IsSSHNodeID(info.GetNodeId()) {
			out = append(out, info)
		}
	}
	return out
}

// withHead fills in info's git as its project's repository has it: its
// branch, the repository, its owner and remote, and its stamp. A
// front-end places a session by them, in its project's section.
func (d *Daemon) withHead(info *protocol.SessionInfo) *protocol.SessionInfo {
	if config.IsSSHNodeID(info.GetNodeId()) {
		if d.ssh != nil {
			h := d.ssh.gitHead(info.GetNodeId(), info.GetProject())
			info.Branch, info.Repo, info.Owner, info.Remote, info.GitStamp = h.branch, h.repo, h.owner, h.remote, h.stamp
		}
		return info
	}
	h := d.heads.of(info.GetProject())
	stamp := h.stamp
	if cp := d.turns.stampPart(info.GetId()); cp != "" {
		if stamp != "" {
			stamp += "+cp:" + cp
		} else {
			stamp = "cp:" + cp
		}
	}
	info.Branch, info.Repo, info.Owner, info.Remote, info.GitStamp = h.branch, h.repo, h.owner, h.remote, stamp
	wtPath := info.GetWorktree().GetPath()
	if wtPath == "" {
		wtPath = linkedWorktreeForPath(info.GetProject()).GetPath()
	}
	if wtPath != "" {
		info.WorktreeSetup = d.worktreeHooks.status(wtPath)
	}
	return info
}

// headsFor is how long a project's branch is taken as read.
const headsFor = 3 * time.Second

// heads keeps each project's branch, repository and its owner, and the
// stamp of its repository, as last read.
type heads struct {
	mu    sync.Mutex
	known map[string]projectHead
}

type projectHead struct {
	branch, repo, owner, remote string
	stamp                       string // gitops.Stamp's
	at                          time.Time
}

// of is project's branch, repository, its origin's owner and repository,
// and its repository's stamp, read again once headsFor has passed.
func (h *heads) of(project string) projectHead {
	h.mu.Lock()
	p, ok := h.known[project]
	h.mu.Unlock()
	if ok && time.Since(p.at) < headsFor {
		return p
	}
	p.branch, p.repo, p.owner, p.remote = gitops.Head(project)
	p.stamp = gitops.Stamp(project)
	p.at = time.Now()
	h.mu.Lock()
	if h.known == nil {
		h.known = map[string]projectHead{}
	}
	h.known[project] = p
	h.mu.Unlock()
	return p
}

func (h *heads) invalidate(projects ...string) {
	h.mu.Lock()
	for _, p := range projects {
		delete(h.known, p)
	}
	h.mu.Unlock()
}

func (d *Daemon) openSession(ctx context.Context, req *protocol.OpenSession) (*session.Session, error) {
	parent, name, rawPrompt := req.GetParentSessionId(), req.GetName(), req.GetPrompt()
	prompt := rawPrompt
	req = proto.CloneOf(req)
	req.ParentSessionId, req.Name, req.Prompt = "", "", ""
	if parent != "" {
		if _, ok := d.sessions.get(parent); !ok {
			return nil, fmt.Errorf("unknown session %q", parent)
		}
		if d.supportsAgentMCP(req.GetAgent(), req.GetProfile(), d.agents()) {
			// Told of its parent as an agent spawn_agent starts is.
			prompt = projectTaskPrompt(parent, prompt)
		} else if prompt != "" {
			prompt = fmt.Sprintf("[Mako project task: parent session %s.]\n\n%s", parent, prompt)
		}
	}
	if (len(req.GetArgs()) > 0 || req.Yolo != nil || req.GetModel() != "" || req.GetEffort() != "" || req.GetOmpAcp()) && (hopsOf(ctx) > 0 || peerOf(ctx) != "") {
		// Another node's arguments or flag-injecting overrides, which the
		// grant of the configured command does not cover (resolveLaunchSecrets).
		ctx = withPeerLaunchArgs(ctx)
	}
	// The launch that starts is the one checked before the text model is
	// asked for its branch's name.
	a, s, err := d.beginStart(ctx, newSessionID(), req, parent, "", "", startFrom{})
	if err != nil {
		return nil, err
	}
	if a != nil {
		defer a.abort() // however the model below leaves it
		// Generate optional worktree branch slug outside lockRepo and outside
		// WorktreeTimeout so slow/cold text models never block gitops.
		d.maybeGenerateBranchSlug(ctx, a.req, rawPrompt)
		if s, err = a.start(ctx); err != nil {
			return nil, err
		}
	}
	if name != "" {
		if _, err := d.renameSession(s.ID(), name); err != nil {
			return nil, fmt.Errorf("session %s started but could not be named: %w", s.ID(), err)
		}
	}
	d.maybeGenerateSessionTitle(ctx, s, name, rawPrompt)
	if prompt != "" {
		if err := d.sendInitialPrompt(s, parent, prompt); err != nil {
			return nil, fmt.Errorf("session %s started but initial prompt could not be sent: %w", s.ID(), err)
		}
	}
	return s, nil
}

func (d *Daemon) sendInitialPrompt(s *session.Session, parent, prompt string) error {
	if s.Info().GetAgentProtocol() == agentspec.ProtocolOMPRPC {
		b, err := d.requireOMPRPCBridge(s.ID())
		if err != nil {
			return err
		}
		if err := b.prompt(d.ctx, prompt); err != nil {
			d.log.Warn("initial OMP RPC prompt: not sent", "session", s.ID(), "err", err)
		}
		return nil
	}
	if b := d.acpBridge(s.ID()); b != nil {
		var perr error
		if parent == "" {
			perr = b.sendUserPrompt(d.ctx, prompt)
		} else {
			perr = b.sendPrompt(d.ctx, prompt)
		}
		if perr != nil {
			d.log.Warn("initial acp prompt: not sent", "session", s.ID(), "err", perr)
		}
		return nil
	}
	if s.IsHeadless() {
		_, err := d.requireACPBridge(s.ID())
		return err
	}
	go d.deliverInitialPrompt(s, prompt)
	return nil
}

const (
	initialPromptPoll       = 100 * time.Millisecond
	initialPromptIdleSettle = 400 * time.Millisecond
	initialPromptPasteQuiet = 800 * time.Millisecond
	initialPromptQuiet      = 1500 * time.Millisecond
	initialPromptShellQuiet = 400 * time.Millisecond
	initialPromptTimeout    = 2 * time.Minute
)

// deliverInitialPrompt waits until a newly started session is ready at its
// prompt, then types prompt and Enter into its terminal.
func (d *Daemon) deliverInitialPrompt(s *session.Session, prompt string) {
	var ctxDone <-chan struct{}
	if d.ctx != nil {
		ctxDone = d.ctx.Done()
	}
	deadline := time.NewTimer(initialPromptTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(initialPromptPoll)
	defer tick.Stop()
	for {
		if d.initialPromptReady(s, time.Now()) {
			if err := s.Send(prompt, []byte{'\r'}); err != nil {
				d.log.Warn("initial prompt: not typed", "session", s.ID(), "err", err)
			}
			return
		}
		select {
		case <-s.Done():
			return
		case <-ctxDone:
			return
		case <-deadline.C:
			d.log.Warn("initial prompt: timed out waiting for prompt", "session", s.ID())
			return
		case <-tick.C:
		}
	}
}

// initialPromptReady reports whether a newly started session is at its prompt
// and quiet enough to receive its first prompt.
func (d *Daemon) initialPromptReady(s *session.Session, now time.Time) bool {
	lastOut := s.LastOutput()
	if lastOut.IsZero() {
		return false
	}
	if s.Agent() == agentspec.ShellName {
		return now.Sub(lastOut) >= initialPromptShellQuiet
	}
	if at, since := s.AtPrompt(); at {
		return now.Sub(since) >= initialPromptIdleSettle && now.Sub(lastOut) >= initialPromptIdleSettle
	}
	if status := s.Info().GetStatus(); status == protocol.AgentWaiting || protocol.AtWork(status) {
		return false
	}
	if s.BracketedPaste() {
		return now.Sub(lastOut) >= initialPromptPasteQuiet
	}
	return now.Sub(lastOut) >= initialPromptQuiet
}

// projectTaskPrompt is prompt as an agent session parent spawned is
// given it: headed by who its parent is, and how to report.
func projectTaskPrompt(parent, prompt string) string {
	return projectTaskPromptFromNode(parent, "", prompt)
}

func projectTaskPromptFromNode(parent, parentNodeName, prompt string) string {
	who := parent
	if name := typable(parentNodeName); name != "" {
		who = fmt.Sprintf("%s (on %s)", parent, name)
	}
	return fmt.Sprintf("[Mako project task: parent session %s. Use the mako MCP tools to coordinate and send_message to report results to the parent.]\n\n%s", who, prompt)
}

func (d *Daemon) attachSession(ctx context.Context, id string) (*session.Session, error) {
	return d.attachScopedSession(ctx, "", id)
}

func (d *Daemon) attachScopedSession(ctx context.Context, targetNodeID, id string) (*session.Session, error) {
	release, err := d.switchGuard.acquireWait(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()
	// A session whose start is under way is the one it starts, or none.
	if err := d.lockAfterStart(ctx, id); err != nil {
		return nil, err
	}
	s, live := d.sessions.get(id)
	saved, ok := d.saved[id]
	d.sessionMu.Unlock()
	switch {
	case live:
		if !d.sessionMatchesTarget(targetNodeID, s.Info().GetNodeId()) {
			return nil, fmt.Errorf("unknown session %q", id)
		}
		return s, nil
	case !ok:
		return nil, fmt.Errorf("unknown session %q", id)
	}
	savedNodeID := saved.Request.GetNodeId()
	if saved.Info != nil && saved.Info.GetNodeId() != "" {
		savedNodeID = saved.Info.GetNodeId()
	}
	if !d.sessionMatchesTarget(targetNodeID, savedNodeID) {
		return nil, fmt.Errorf("unknown session %q", id)
	}
	if nodeID := saved.Request.GetNodeId(); config.IsSSHNodeID(nodeID) {
		if !d.isDirectSSH(nodeID) {
			return nil, fmt.Errorf("SSH host %q is no longer available in direct SSH mode", nodeID)
		}
		return d.startDirectSSHSession(ctx, id, saved.Request, saved.ParentID)
	}
	return d.resumeStart(ctx, id)
}

func resolveOpenLaunch(req *protocol.OpenSession, env map[string]string, configured map[string]agentspec.Agent) (agentspec.Launch, error) {
	return agentspec.ResolveWith(req.GetAgent(), req.GetProfile(), req.GetArgs(), env, agentspec.ResolveOptions{
		Model:   req.GetModel(),
		Effort:  req.GetEffort(),
		Yolo:    req.Yolo,
		WorkDir: req.GetProject(),
		OmpAcp:  req.GetOmpAcp(),
	}, configured)
}

// startSession resolves the launch, and the conversation it continues,
// without holding the session lock: that can mean reading the agent's logs
// or asking its binary for help. Activation itself is serialized, so
// simultaneous windows cannot launch a restored session twice; the later one
// gets the session the first started. Failed starts retain the saved entry.
func (d *Daemon) startSession(ctx context.Context, id string, req *protocol.OpenSession) (_ *session.Session, err error) {
	return d.startSessionAs(ctx, id, req, "")
}

func (d *Daemon) startSessionAs(ctx context.Context, id string, req *protocol.OpenSession, parent string) (_ *session.Session, err error) {
	return d.startSessionWithParent(ctx, id, req, parent, "")
}

func (d *Daemon) startSessionWithParent(ctx context.Context, id string, req *protocol.OpenSession, parent, parentNode string) (_ *session.Session, err error) {
	return d.startSessionWithOwner(ctx, id, req, parent, parentNode, "")
}

// owner is the spawning installation, independent of the visible session parent.
func (d *Daemon) startSessionWithOwner(ctx context.Context, id string, req *protocol.OpenSession, parent, parentNode, owner string) (*session.Session, error) {
	return d.startSessionFrom(ctx, id, req, parent, parentNode, owner, startFrom{})
}

func (d *Daemon) startSessionFrom(ctx context.Context, id string, req *protocol.OpenSession, parent, parentNode, owner string, from startFrom) (*session.Session, error) {
	a, s, err := d.beginStart(ctx, id, req, parent, parentNode, owner, from)
	if a == nil {
		return s, err
	}
	defer a.abort()
	return a.start(ctx)
}

// resumeStart starts session id again, from what is saved of it when its
// start is claimed: refused, as unknown, once it is no longer saved.
func (d *Daemon) resumeStart(ctx context.Context, id string) (*session.Session, error) {
	return d.startSessionFrom(ctx, id, nil, "", "", "", startFrom{resume: true})
}

// startFrom is what a start of a session starts from besides its request.
type startFrom struct {
	// prior, if set, is the saved session the start resumes in place of
	// the one saved under its ID, which it is never saved as but by the
	// start: one the start's caller fills in once it has done what it does
	// for the start (a rewind's forked conversation), or that it makes
	// once the launch is resolved (a switch's, or a branch's). It resolves
	// the launch as the session it comes from does.
	prior *savedSession
	// floor is the sandbox the session runs in at least: a rewind's or
	// a branch's of the session it comes from, a plugin's of its folder.
	floor string
	// resume says the start resumes the session saved under its ID, with
	// the request saved with it as its claim finds it (the request given
	// is not used): one closed meanwhile, or whose start failed, is not
	// started, as unknown.
	resume bool
	// replacing says the start replaces the session live under its ID,
	// which its caller stops between beginStart and start (a switch of
	// its agent): it is claimed, and its launch checked, while that runs.
	replacing bool
}

// A startAttempt is one start of a session, from its claim (claimStart) to
// its end: the launch it makes, resolved once from one configuration with
// the devices lent to it, and checked. What is done for the start (a branch
// named, a worktree made, a conversation forked, the agent run) is done for
// that launch, after every refusal of it; a caller that does something of
// its own for the start does it between beginStart and start, and defers
// abort, which ends an attempt however its caller leaves it.
type startAttempt struct {
	d                         *Daemon
	id                        string
	req                       *protocol.OpenSession
	parent, parentNode, owner string
	// prior is startFrom's, which the caller may set, or fill in, until
	// the attempt starts.
	prior      *savedSession
	configured map[string]agentspec.Agent
	isolate    bool // the configuration's isolated homes
	env        map[string]string
	launch     agentspec.Launch
	// holder holds the devices lent to the attempt, until the session it
	// starts does: one it replaces holds its own until it stops.
	holder string
	ended  bool
}

// beginStart claims the start of session id and pins its launch. It returns
// the session a concurrent start started instead, if one did.
func (d *Daemon) beginStart(ctx context.Context, id string, req *protocol.OpenSession, parent, parentNode, owner string, from startFrom) (_ *startAttempt, _ *session.Session, err error) {
	// The one start of the session under way, from before anything is done
	// for it: a second waits, and gets the session the first started, or
	// starts once the first has undone what it did.
	if s, err := d.claimStart(ctx, id, from.replacing); s != nil || err != nil {
		return nil, s, err
	}
	a := &startAttempt{d: d, id: id, parent: parent, parentNode: parentNode, owner: owner, prior: from.prior}
	// However it is left (a refusal, a panic), an attempt not begun gives
	// back what it took: its claim, and the devices lent to it.
	begun := false
	defer func() {
		if !begun {
			a.end(false)
		}
	}()
	f := d.followed()
	configured := agentspec.WithShell(f.agents, f.shell)
	// A session runs in the sandbox it started in, whatever its agent's
	// configuration says now: its agent's settings and conversation are
	// in the home of that sandbox, or of none. One that a session in the
	// sandbox starts, or that rewinds one, runs in it too.
	d.sessionMu.Lock()
	prior, resumed := d.saved[id]
	if from.resume {
		if !resumed {
			d.sessionMu.Unlock()
			return nil, nil, fmt.Errorf("unknown session %q", id)
		}
		req = prior.Request
	}
	if _, live := d.sessions.get(id); from.replacing && !live && !resumed {
		// The session replaced is gone (a start of it, waited for, failed):
		// what the caller read of it is of no session.
		d.sessionMu.Unlock()
		return nil, nil, fmt.Errorf("unknown session %q", id)
	}
	if from.prior != nil {
		prior, resumed = *from.prior, true
	}
	inherited := agentspec.InheritedSandbox(d.saved[cmp.Or(prior.ParentID, parent)].Sandbox, from.floor)
	d.sessionMu.Unlock()
	if isAutoRestoring(ctx) && !resumed {
		return nil, nil, fmt.Errorf("session %q was removed before auto-restore", id)
	}
	if resumed && from.prior == nil && !from.replacing && prior.Intent != "" {
		// No other start of it is under way (this one holds its claim):
		// the intent is one boot left unresolved.
		return nil, nil, d.unresolvedIntentError(id, prior.Intent)
	}
	// The request may be a saved entry's, which this must not change.
	req = proto.CloneOf(req)
	project := strings.TrimSpace(req.GetProject())
	if project == "" {
		project, err = os.UserHomeDir()
		if err != nil {
			return nil, nil, err
		}
	} else {
		project = fsutil.ExpandHome(project)
		if !filepath.IsAbs(project) {
			if home, herr := os.UserHomeDir(); herr == nil && home != "" {
				project = filepath.Join(home, project)
			}
		}
		project, err = filepath.Abs(project)
		if err != nil {
			return nil, nil, err
		}
	}
	// Windows takes a folder in whatever case it is typed, which the
	// projects' paths, and the window's, are not in.
	if real, err := filepath.EvalSymlinks(project); runtime.GOOS == "windows" && err == nil && strings.EqualFold(real, project) {
		project = real
	}
	req.Project = project
	// The devices are lent before the launch is resolved, which expands
	// what they set in its arguments as in its environment; a launch that
	// is refused gives them back (end). They are the attempt's until its
	// session starts, which a session it replaces does not give back.
	env := req.GetEnv()
	if len(req.GetDevices()) > 0 {
		a.holder = startHolder(id)
		lent, err := d.deviceEnv(ctx, id, a.holder, req.GetDevices())
		if err != nil {
			return nil, nil, err
		}
		env = maps.Clone(env)
		if env == nil {
			env = map[string]string{}
		}
		maps.Copy(env, lent) // the request's environment's last word
	}
	launch, err := prior.resolveLaunch(req, env, configured)
	if err != nil {
		return nil, nil, err
	}
	if resumed {
		if isSwitching(ctx) {
			launch.Sandbox = ratchetSwitchSandbox(prior.Sandbox, launch.Sandbox)
		} else {
			launch.Sandbox = prior.Sandbox
		}
	}
	launch.Sandbox = agentspec.InheritedSandbox(inherited, launch.Sandbox)
	// What is refused for the launch this start makes is refused before
	// anything else is done for it: a branch named, a home or worktree made.
	if err := d.checkLaunch(ctx, agentspec.Target(req.GetAgent(), req.GetProfile()), launch); err != nil {
		return nil, nil, err
	}
	if launch.Sandbox != "" {
		if err := d.checkSandbox(id, req.GetAgent(), &launch, sandboxRoots(project, d.projectDirs(project))); err != nil {
			return nil, nil, err
		}
	}
	a.req, a.configured, a.isolate, a.env, a.launch = req, configured, f.isolateHome, env, launch
	begun = true
	return a, nil, nil
}

// startHolder is who holds the devices lent to a start of session id until
// the session does: none other, nor the session it replaces.
func startHolder(id string) string { return "start " + id + " " + newSessionID() }

// end ends the attempt, letting the next start of its session go on: one
// that did not start gives back the devices lent to it.
func (a *startAttempt) end(started bool) {
	if a.ended {
		return
	}
	a.ended = true
	if !started && a.holder != "" {
		a.d.releaseSession(a.holder)
	}
	a.d.endStart(a.id)
}

// abort ends an attempt its caller does not start: a no-op once it ended.
func (a *startAttempt) abort() { a.end(false) }

// start makes the attempt's launch, and ends the attempt.
func (a *startAttempt) start(ctx context.Context) (_ *session.Session, err error) {
	started := false
	defer func() { a.end(started) }()
	if a.holder != "" {
		// The session holds its devices from here (a session it replaced
		// has stopped), until it ends or fails to start.
		a.d.transferLeases(a.holder, a.id)
		a.holder = a.id
	}
	s, err := a.d.startPinned(ctx, a)
	started = err == nil
	return s, err
}

func (d *Daemon) startPinned(ctx context.Context, a *startAttempt) (_ *session.Session, err error) {
	id, req, parent, parentNode, owner := a.id, a.req, a.parent, a.parentNode, a.owner
	env, configured, launch, project := a.env, a.configured, a.launch, a.req.GetProject()
	sandboxHome, err := d.withSandboxHome(req.GetAgent(), &launch, a.isolate)
	if err != nil {
		return nil, err
	}
	// A session of its own worktree gets it made once, when it first
	// starts; the saved request then names it. If startSessionWithParent
	// fails before the session starts, roll back the freshly created
	// worktree so failed launches (e.g. timed-out routines) do not leak.
	var createdWorktree *protocol.Worktree
	var pendingSetup *gitops.PendingSetup
	startedOK := false
	if w := req.GetWorktree(); w != nil && w.GetPath() == "" {
		wtCtx, cancel := context.WithTimeout(ctx, gitops.WorktreeTimeout)
		// It starts at the start or base the request names, or the
		// repository's base_ref, or the project's HEAD. The repository's
		// setup_cmd runs only while the user trusts its file as it reads;
		// the worktree says it was skipped otherwise.
		// Never run or schedule unconfined setup_cmd for sandboxed launches
		// (both PTY and ACP).
		var trusted gitops.HookTrust
		if launch.Sandbox == "" && d.repoTrust != nil {
			trusted = d.repoTrust.Trusted
		}
		made, err := gitops.AddWorktree(wtCtx, project, gitops.NewWorktree{
			Branch:     w.GetBranch(),
			Suggest:    w.GetSuggest(),
			Start:      cmp.Or(w.GetStart(), w.GetBase()),
			Base:       w.GetBase(),
			Trusted:    trusted,
			SetupAsync: w.SetupAsync,
		})
		cancel()
		if err != nil {
			return nil, err
		}
		w.Repo, w.Path, w.Branch, w.SkippedHooks = made.Repo, made.Path, made.Branch, made.SkippedHooks
		w.Base = made.Base
		if w.GetStart() == "" && made.Start != w.GetBase() {
			w.Start = made.Start // as origin/main, of base main
		}
		req.Project = w.GetPath()
		launch.Dir = req.Project
		pendingSetup = made.PendingSetup
		createdWorktree = proto.CloneOf(w)
		defer func() {
			if !startedOK && createdWorktree != nil {
				// Cancel any queued/running async hooks first, then roll back
				// the worktree; never run unsandboxed teardown_cmd for a
				// sandboxed session.
				rmCtx, rmCancel := context.WithTimeout(context.Background(), gitops.RemoveWorktreeTimeout)
				defer rmCancel()
				_ = d.worktreeHooks.cancelAndWait(rmCtx, createdWorktree.GetPath())
				var trusted gitops.HookTrust
				if launch.Sandbox == "" && d.repoTrust != nil {
					trusted = d.repoTrust.Trusted
				}
				if _, rmErr := gitops.RemoveWorktree(rmCtx, createdWorktree, gitops.RemoveWorktreeOptions{Trusted: trusted}); rmErr != nil {
					d.log.Warn("failed to roll back worktree after session start error", "path", createdWorktree.GetPath(), "err", rmErr)
				} else {
					d.worktreeHooks.forgetStatus(createdWorktree.GetPath())
				}
			}
		}()
	}
	// For any sandboxed launch (worktree or project-only, PTY or ACP):
	// 1. Durably persist canonical checkout taint BEFORE launching the sandboxed
	//    process (fail closed on I/O error).
	// 2. Cancel and drain any queued/running unconfined hooks on that worktree
	//    so an unconfined setup_cmd/session_close_cmd never runs concurrently
	//    with sandboxed agent write access.
	if launch.Sandbox != "" {
		if err := d.persistSandboxedCheckout(req.GetWorktree().GetPath(), req.GetProject()); err != nil {
			return nil, err
		}
		if wtRoot := cmp.Or(req.GetWorktree().GetPath(), linkedWorktreeForPath(req.GetProject()).GetPath()); wtRoot != "" {
			if err := d.worktreeHooks.cancelAndWait(ctx, wtRoot); err != nil {
				return nil, fmt.Errorf("waiting for worktree hooks before sandboxed launch: %w", err)
			}
		}
	}

	// Normalize effective cwd flags on resolved driver commands (including
	// profile-supplied flags) when running inside a worktree so stale -C/--cd/
	// --cwd flags never override the worktree directory.
	if req.GetWorktree().GetPath() != "" && len(launch.Command) > 1 {
		switch req.GetAgent() {
		case "codex":
			launch.Command = append([]string{launch.Command[0]}, stripFlagWithValue(launch.Command[1:], "-C", "--cd")...)
		case "pi", "omp":
			launch.Command = append([]string{launch.Command[0]}, stripFlagWithValue(launch.Command[1:], "--cwd", "-C")...)
		}
	}

	// A project that gives its folders gives them to an agent started in
	// one: worked out at each start, so a resumed session has its
	// project's folders as they are now.
	extraDirs := d.projectDirs(req.GetProject())
	if !launch.IsACP() {
		launch.Command = withProjectDirs(req.GetAgent(), launch.Command, extraDirs)
	}

	d.sessionMu.Lock()
	// previous is the session the start resumes: the one saved under its
	// ID, or one its caller gave (prior), never saved but by the start.
	saved, hadSaved := d.saved[id]
	previous, existed := saved, hadSaved
	if a.prior != nil {
		previous, existed = *a.prior, true
	}
	pluginID, installID, _ := plugin.ParseParentInstall(owner)
	var pinnedRepo, pinnedRemote *string
	var parentProject string
	var parentPinnedRepo, parentPinnedRemote *string
	if existed {
		parent = previous.ParentID
		parentNode = previous.ParentNodeID
		pluginID, installID = previous.PluginID, previous.PluginInstallID
		pinnedRepo = cloneStringPtr(previous.PinnedRepo)
		pinnedRemote = cloneStringPtr(previous.PinnedRemote)
	} else if parent != "" && parentNode == "" {
		if parentSaved, ok := d.saved[parent]; ok && parentSaved.PinnedRemote != nil {
			parentProject = parentSaved.Info.GetProject()
			parentPinnedRepo = cloneStringPtr(parentSaved.PinnedRepo)
			parentPinnedRemote = cloneStringPtr(parentSaved.PinnedRemote)
		}
	}
	var claimed map[string]bool // only an older saved session recovers one
	if existed && previous.Info.GetConversationId() == "" {
		claimed = d.claimedLocked(id)
	}
	d.sessionMu.Unlock()

	if pinnedRemote == nil && parentPinnedRemote != nil && parentProject != "" && cleanPath(parentProject) == cleanPath(req.GetProject()) {
		pinnedRepo = parentPinnedRepo
		pinnedRemote = parentPinnedRemote
	}
	if pinnedRepo == nil || pinnedRemote == nil {
		_, repo, _, remote := gitops.Head(req.GetProject())
		if pinnedRepo == nil {
			pinnedRepo = &repo
		}
		if pinnedRemote == nil {
			pinnedRemote = &remote
		}
	}

	// The configuration's secret references are read here, as the process
	// is about to start, and not where a launch is only checked; the
	// request's own variables keep what they say. Reuse the same configured
	// snapshot that resolved the launch to avoid TOCTOU with config reloads.
	launchHasSecrets := hasConfiguredSecretRefs(req.GetAgent(), req.GetProfile(), env, configured)
	if err := d.resolveLaunchSecretsWith(ctx, req.GetAgent(), req.GetProfile(), env, configured, &launch); err != nil {
		return nil, err
	}

	d.setSessionEnv(id, parent, parentNode, req, &launch)
	if d.hookCommand != "" {
		// What the session's hooks, status line and clipboard tools prove
		// to the hook socket they are its own with; without it they are
		// refused, and the daemon watches the agent's files alone.
		if err := d.giveHookToken(id); err != nil {
			if _, isPreTool := agentreg.As[agent.PreToolHooks](req.GetAgent()); isPreTool {
				if gateErr := d.checkPreToolGateFailure(req.GetAgent(), req.GetProject(), fmt.Sprintf("failed to write hook token (%v)", err)); gateErr != nil {
					return nil, gateErr
				}
			}
			d.log.Warn("hooks: no token for the session", "id", id, "err", err)
		}
	}

	if existed && previous.ForceFresh {
		ctx = switching(ctx)
	}
	if err := d.filterAutoRestoreAgentLaunch(ctx, id, req, &launch, previous); err != nil {
		return nil, err
	}
	if launch.IsACP() {
		s, err := d.startACPSession(ctx, id, req, &launch, previous, existed, parent, parentNode, pluginID, installID, pinnedRepo, pinnedRemote, extraDirs, sandboxHome)
		if err != nil {
			return nil, err
		}
		startedOK = true
		if pendingSetup != nil && launch.Sandbox == "" {
			d.worktreeHooks.startSetup(d, *pendingSetup)
		}
		if previous.PendingHandoff != "" {
			if d.deliverSessionNotice(d.ctx, s, previous.PendingHandoff) {
				d.clearPendingHandoff(id, previous.PendingHandoff)
			}
		}
		return s, nil
	}

	isOMPRPC := launch.Protocol == agentspec.ProtocolOMPRPC
	var conversationID, transcriptPath string
	var rpcTarget ompRPCResumeTarget
	if isOMPRPC {
		fresh := isSwitching(ctx)
		rpcTarget, err = prepareOMPRPCLaunch(&launch, previous, existed && !fresh, fresh)
	} else {
		conversationID, transcriptPath, err = d.conversationFor(ctx, req, &launch, previous, existed, claimed)
	}
	if err != nil {
		return nil, err
	}

	// The session's MCP servers are resolved, and its agent probed for
	// live replies, without the session lock, which every other start and
	// every listing waits on: they can take most of a minute. The attempt's
	// claim has a second start of the session wait.
	if launch.Shown == nil {
		launch.Shown = slices.Clone(launch.Command)
	}
	var cleanup func()
	var rpcMCPDir string
	if isOMPRPC {
		rpcMCPDir, cleanup, err = d.withOMPRPCMCP(ctx, &launch, id, parent)
		if err != nil {
			return nil, fmt.Errorf("prepare OMP RPC MCP: %w", err)
		}
	} else {
		cleanup, err = d.withContextServers(ctx, &launch, id, parent)
		if err != nil {
			return nil, err
		}
	}
	if parentNode != "" {
		d.projectAgents.setParentNode(id, parentNode)
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return nil, err
	}
	d.withLive(ctx, &launch.Launch, req.GetAgent(), id)

	if err := skills.EnsureAgentSkills(req.GetAgent(), launch.Env); err != nil {
		d.log.Warn("failed to sync mako built-in skills", "agent", req.GetAgent(), "err", err)
	}
	d.trustLaunchDirs(req.GetAgent(), req.GetProject(), extraDirs, &launch.Launch)
	var box *sandbox.Spec
	if launch.Sandbox != "" {
		spec, removeTemp, err := d.newSandbox(id, req.GetAgent(), launch.Sandbox, sandboxRoots(req.GetProject(), extraDirs), sandboxHome, &launch.Launch)
		if err != nil {
			cleanup()
			return nil, err
		}
		box = spec
		if rpcMCPDir != "" {
			box.Readable = append(box.Readable, rpcMCPDir)
		}
		prevCleanup := cleanup
		cleanup = func() {
			prevCleanup()
			removeTemp()
		}
		if req.GetAgent() == "codex" && len(launch.Command) > 0 && isNative("codex", launch.Command[0]) {
			launch.Command = appserver.WithoutOwnSandboxTopLevel(launch.Command)
			removeCodexSock, err := d.withCodexSocket(box)
			if err != nil {
				cleanup()
				return nil, err
			}
			prevCleanup := cleanup
			cleanup = func() {
				prevCleanup()
				removeCodexSock()
			}
		}
	}
	spec := session.Spec{ID: id, NodeID: d.config().NodeID, Agent: req.GetAgent(), Profile: req.GetProfile(),
		Project: req.GetProject(), Cols: uint16(req.GetCols()), Rows: uint16(req.GetRows()), Worktree: req.GetWorktree(), OnChange: d.pokeStatus}
	var opts codexCoreOptions
	d.sessionMu.Lock()
	saved, stillSaved := d.saved[id]
	if a.prior == nil {
		previous = saved
	}
	if (a.prior == nil && stillSaved != hadSaved) ||
		(existed && previous.Info.GetConversationId() == "" && !isSwitching(ctx) && d.claimedLocked(id)[conversationID]) {
		d.sessionMu.Unlock()
		cleanup()
		return nil, fmt.Errorf("session or conversation changed while %q was starting", id)
	}
	if d.saved == nil {
		d.saved = make(map[string]savedSession)
	}
	entry := previous
	entry.Info = &protocol.SessionInfo{Id: id, NodeId: spec.NodeID, Project: spec.Project, Agent: spec.Agent, Profile: spec.Profile, Worktree: spec.Worktree,
		Name: previous.Info.GetName(), AutoTitle: previous.Info.GetAutoTitle(), Title: previous.Info.GetTitle(), ConversationId: conversationID, State: protocol.StateStarting}
	entry.Request, entry.TranscriptPath = req, transcriptPath
	entry.ParentID, entry.ParentNodeID = parent, parentNode
	entry.PluginID, entry.PluginInstallID = pluginID, installID
	entry.PinnedRepo, entry.PinnedRemote, entry.Sandbox = pinnedRepo, pinnedRemote, launch.Sandbox
	if launch.Sandbox != "" {
		entry.ExemptADBPorts = normalizeExemptADBPorts(d.sessionBorrowedADBPorts(id))
	} else {
		entry.ExemptADBPorts = nil
	}
	entry.ForceFresh = false
	// Capture pre-rewrite external --remote provenance before
	// prepareCodexAppServerWithCore injects Mako's managed --remote flag.
	if req.GetAgent() == "codex" {
		entry.ExternalRemote = appserver.HasExternalRemoteFlag(launch.Command)
	} else {
		entry.ExternalRemote = false
	}
	if isOMPRPC {
		entry.ACPSessionID, entry.ACP, entry.ACPInit = "", nil, nil
		entry.Intent, entry.RunID, entry.CodexRunID, entry.AgentPID = "", "", "", 0
		spec.AgentProtocol, spec.Caps = agentspec.ProtocolOMPRPC, ompRPCCaps
	} else if d.coreBinary != "" {
		entry.Intent, entry.RunID = "starting", newSessionID()
		if req.GetAgent() == "codex" {
			entry.CodexRunID = newSessionID()
			opts = codexCoreOptions{CoreBinary: d.coreBinary, BuildHash: d.coreBuildHash, CodexRunID: entry.CodexRunID, WriteAheadRunID: d.codexWriteAhead(id)}
		}
		spec.RunID = entry.RunID
	}
	// Journaled before a core spawns (see flushSessions below), and, core
	// or none, before the session runs anything that looks it up.
	unpublish := d.publishStartLocked(id, &entry)
	d.sessionMu.Unlock()
	// However the start is left before it commits (a failure, a panic),
	// what it published is undone.
	committed := false
	defer func() {
		if !committed {
			unpublish()
		}
	}()
	if spec.RunID != "" {
		// The launch record must be on disk before a core can exist that
		// recovery would not know of.
		if err := d.flushSessions(); err != nil {
			cleanup()
			return nil, fmt.Errorf("journal launch of session %q: %w", id, err)
		}
		run, err := d.runDir()
		if err != nil {
			cleanup()
			return nil, err
		}
		spec.Spawner = d.sessionSpawner(run)
	}
	var codexBridge *codexBridge
	if req.GetAgent() == "codex" {
		var stopCodex func()
		codexBridge, stopCodex = d.prepareCodexAppServerWithCore(ctx, id, req.GetProject(), &launch, box, &conversationID, &transcriptPath, opts)
		prevCleanup := cleanup
		cleanup = func() {
			stopCodex()
			prevCleanup()
		}
		// A native launch can fall back to a standalone TUI. Record which
		// controllers recovery should expect before the TUI publishes metadata.
		if spec.RunID != "" {
			d.sessionMu.Lock()
			entry = d.saved[id]
			if codexBridge == nil {
				entry.CodexRunID = ""
			}
			entry.Info = proto.CloneOf(entry.Info)
			entry.Info.ConversationId, entry.TranscriptPath = conversationID, transcriptPath
			d.journalSessionLocked(id, entry)
			d.sessionMu.Unlock()
			if err = d.flushSessions(); err != nil {
				cleanup()
				return nil, err
			}
		}
	}
	resumeWorkDir, appliedHint := d.applyResumeHint(ctx, id, req, &launch, previous, existed, launchHasSecrets, box, sandboxRoots(req.GetProject(), extraDirs))
	if box != nil {
		wrapped, err := d.workspaceSandbox().Command(*box, launch.Command)
		if err != nil {
			cleanup()
			return nil, err
		}
		launch.Command = wrapped
	}

	spec.Command, spec.Shown, spec.Env = launch.Command, launch.Shown, launch.Env
	spec.WorkDir = resumeWorkDir
	spec.OnResumeHint = func(h *resume.Hint) { d.persistResumeHint(id, h) }
	spec.LifecycleEventWanted, spec.OnLifecycleEvent = d.pluginLifecycleWanted, d.pluginLifecycleEvent
	spec.UsageAccount, spec.OnUsageReport = d.sessionUsage(req.GetAgent(), launch.Env, launch.Sandbox)
	spec.InitialResumeHint = appliedHint.Clone()
	spec.Restored = appliedHint != nil
	var s *session.Session
	var rpcBridge *ompRPCBridge
	var rpcPeer *agentPeer
	var ompTranscriptExpected bool
	if isOMPRPC {
		s, rpcBridge, rpcPeer, err = d.startOMPRPCSession(ctx, spec, rpcTarget)
		if err == nil {
			conversationID, transcriptPath = rpcBridge.sessionID, rpcBridge.sessionFile
			ompTranscriptExpected = rpcTarget.file != ""
			if stat, err := os.Stat(transcriptPath); err == nil && stat.Mode().IsRegular() && stat.Size() > 0 {
				ompTranscriptExpected = true
			}
			prevCleanup := cleanup
			cleanup = func() {
				d.removeOMPRPCBridge(id, rpcBridge)
				_ = rpcBridge.Close()
				prevCleanup()
			}
		}
	} else {
		s, err = session.Start(spec)
	}
	if err != nil {
		cleanup()
		return nil, err
	}
	s.SetConversation(conversationID, transcriptPath)

	d.sessionMu.Lock()
	// The entry as the start left it, with what changed while it ran: a
	// name given, a core's run journaled.
	cur, ok := d.saved[id]
	if !ok || cur.StartID != entry.StartID {
		d.sessionMu.Unlock()
		_ = s.Close()
		cleanup()
		return nil, fmt.Errorf("session %q changed during spawn", id)
	}
	// The live session is named as the session is now; an OMP RPC agent's
	// own names, given as it started, are its start's, which it commits.
	var ownNames agentNames
	if rpcBridge != nil {
		ownNames = agentNames{autoTitle: s.AutoTitle(), title: s.Info().GetTitle()}
	}
	s.SetName(cur.Info.GetName())
	s.SetAutoTitle(cmp.Or(ownNames.autoTitle, cur.Info.GetAutoTitle()))
	s.SetTitle(cmp.Or(ownNames.title, cur.Info.GetTitle()))
	// It commits its run as the live session has it: its state, its
	// provider's (a goal, fast mode, controls), its size, its run's IDs,
	// and the restore state it starts with.
	live := cur.clone()
	live.Info = s.Info()
	live.Info.Command = nil
	live.Intent, live.TranscriptPath = "", transcriptPath
	if spec.RunID != "" {
		live.Intent, live.AgentPID = "live", s.PID()
	}
	if isOMPRPC {
		live.OMPTranscriptExpected = ompTranscriptExpected
	}
	live = restoreState{wasRunning: true, restored: appliedHint != nil, hint: appliedHint, workDir: resumeWorkDir}.onto(live)
	// Should its write fail, the "starting" record on disk has recovery
	// find the session's core.
	entry, _ = d.commitStartLocked(id, entry.StartID, live, ownNames)
	if rpcBridge != nil {
		if d.ompRPCBridges == nil {
			d.ompRPCBridges = make(map[string]*ompRPCBridge)
		}
		d.ompRPCBridges[id] = rpcBridge
	} else if codexBridge != nil {
		d.attachCodexBridge(s, codexBridge)
	} else if fmr, ok := agentreg.As[agent.FastModeReader](req.GetAgent()); ok {
		if fast, ok := fmr.InitialFastMode(launch.Launch); ok {
			s.ReportFastMode(fast)
			s.Report(&protocol.Usage{FastMode: new(fast)})
		}
	}
	cleanupDone := d.wireLiveSessionLocked(s, entry)
	startedOK, committed = true, true
	d.sessionMu.Unlock()

	// Strictly OUTSIDE d.sessionMu: post-start notifications, worktree hooks,
	// and lifecycle hooks may call back into plugin/session readers that take
	// d.sessionMu.
	d.pluginSessionStarted(s)
	d.log.Info("session started", "id", id, "agent", req.GetAgent(), "project", req.GetProject())
	d.postWireLiveSession(s, entry, cleanup, cleanupDone)
	if rpcPeer != nil {
		go d.deliverAgentMessages(rpcPeer)
	}
	if pendingSetup != nil && launch.Sandbox == "" {
		d.worktreeHooks.startSetup(d, *pendingSetup)
	}
	if pendingHandoff := entry.PendingHandoff; pendingHandoff != "" {
		if d.deliverSessionNotice(d.ctx, s, pendingHandoff) {
			d.clearPendingHandoff(id, pendingHandoff)
		}
	}
	if startsSession(ctx, existed) && launch.Sandbox == "" {
		d.sessionStartHooks(s)
	}
	return s, nil
}

func (d *Daemon) wireLiveSessionLocked(s *session.Session, entry savedSession) chan struct{} {
	d.sessions.add(s)
	if peer := d.projectAgents.activate(s); peer != nil {
		go d.deliverAgentMessages(peer)
	}
	d.trackConversation(s)
	if parent := entry.ParentID; parent != "" && entry.ParentNodeID == "" {
		d.reportProjectAgent(s, parent)
		go d.followProjectAgent(s, parent)
	}
	return d.registerSessionCleanup(s)
}

func (d *Daemon) postWireLiveSession(s *session.Session, entry savedSession, cleanup func(), cleanupDone chan struct{}) {
	d.refreshSessionDynamicCaps(s)
	d.seedDynamicModels(s)
	id, req := s.ID(), entry.Request
	if wtRoot := cmp.Or(req.GetWorktree().GetPath(), linkedWorktreeForPath(req.GetProject()).GetPath()); wtRoot != "" {
		d.worktreeHooks.noteOccupied(wtRoot)
	}
	go func() {
		defer d.finishSessionCleanup(s, cleanupDone)
		<-s.Done()
		if s.Detached() {
			return
		}
		if s.TransportLost() {
			// Controller transport dropped without confirming child exit: keep
			// the live journal intent intact, but remove the exited Session from
			// the live registry so subsequent Close/--kill-sessions uses the
			// unattached-core close path instead of skipping closeUnattachedCores.
			d.sessionMu.Lock()
			removed := d.sessions.removeIf(id, s)
			if current, ok := d.saved[id]; removed && ok {
				current.endedOnTransportLoss = true
				current.Run = d.newRunLocked() // its run is over here, for all that acted for it
				d.saved[id] = current
			}
			d.sessionMu.Unlock()
			if removed {
				d.publishPluginSession(plugin.TopicSessionEnded, s.Info)
			}
			return
		}
		// Its run is over, for all that acted for it, before it is told
		// it ended.
		d.sessionMu.Lock()
		d.endRunLocked(s)
		d.sessionMu.Unlock()
		d.pluginSessionExited(s)
		if entry.Sandbox == "" && s.EndUntold() {
			d.sessionEndHooks(s)
		}
		d.live.resetSuggestion(id)
		cleanup()
		d.releaseSession(id)
		d.sessionMu.Lock()
		if registered, _ := d.sessions.get(id); registered == s {
			if current, ok := d.saved[id]; ok {
				changed := false
				if !d.exitingForShutdown.Load() {
					var cleared bool
					current, cleared = current.clearRestoreState()
					changed = changed || cleared
				}
				if len(current.ExemptADBPorts) > 0 {
					current.ExemptADBPorts = nil
					changed = true
				}
				if current.Intent == "live" || current.Intent == "starting" {
					current = current.stopped(s.Info().ExitCode)
					changed = true
				}
				if changed {
					d.journalSessionLocked(id, current)
				}
			}
		}
		d.sessionMu.Unlock()
	}()
}

func (d *Daemon) setSessionEnv(id, parent, parentNode string, req *protocol.OpenSession, launch *agentspec.Launch) {
	// Populate standard Mako session environment variables for all agent runs.
	mode := "main"
	if parent != "" {
		mode = "subagent"
	}
	launch.SetEnv("AGENT_MAKO_SESSION", id)
	launch.SetEnv("AGENT_MAKO_PROJECT", req.GetProject())
	launch.SetEnv("AGENT_MAKO_MODE", mode)
	if nodeID := d.config().NodeID; nodeID != "" {
		launch.SetEnv("AGENT_MAKO_NODE", nodeID)
	}
	if req.GetProfile() != "" {
		launch.SetEnv("AGENT_MAKO_PROFILE", req.GetProfile())
	}
	if parent != "" {
		launch.SetEnv("AGENT_MAKO_PARENT", parent)
	}
	if parentNode != "" {
		launch.SetEnv("AGENT_MAKO_PARENT_NODE", parentNode)
	}
	if !launch.IsACP() && d.clipTools != "" {
		launch.SetEnv("PATH", d.clipTools+string(os.PathListSeparator)+cmp.Or(launch.Env["PATH"], os.Getenv("PATH")))
	}
}

func (d *Daemon) clearPendingHandoff(id, expected string) {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	if cur, ok := d.saved[id]; ok && cur.PendingHandoff == expected {
		cur.PendingHandoff = ""
		cur.ForceFresh = false
		d.saved[id] = cur
		d.journalSessionsLocked()
	}
}

// claimStart makes this the one start of session id under way. It waits
// out another's first: what that start has saved, or registered, of the
// session is not yet the session (a start under way is the session's one
// word on whether it is). It returns the session another start started,
// nil when this one is to start it, once the exit cleanup (temp files,
// MCP peer, devices) of one exited or slept has finished. One replacing
// the live session (startFrom.replacing) does not get it.
func (d *Daemon) claimStart(ctx context.Context, id string, replacing bool) (*session.Session, error) {
	for {
		d.sessionMu.Lock()
		if d.shuttingDown {
			d.sessionMu.Unlock()
			return nil, errors.New("daemon is shutting down")
		}
		wait := d.starting[id]
		s, live := d.sessions.get(id)
		switch {
		case wait != nil:
		case live && !replacing:
			d.sessionMu.Unlock()
			return s, nil
		case !live:
			wait = d.pendingSessionCleanup(id)
		}
		if wait == nil {
			if d.starting == nil {
				d.starting = map[string]chan struct{}{}
			}
			d.starting[id] = make(chan struct{})
			d.sessionMu.Unlock()
			return nil, nil
		}
		d.sessionMu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// endStart ends the start claimStart claimed, letting the next go on.
// The caller must not hold sessionMu.
func (d *Daemon) endStart(id string) {
	d.sessionMu.Lock()
	close(d.starting[id])
	delete(d.starting, id)
	d.sessionMu.Unlock()
}

// conversationFor binds a native agent's command to the conversation the
// session should resume, returning the ID and log path to persist. claimed
// is the conversations other sessions hold.
func (d *Daemon) conversationFor(ctx context.Context, req *protocol.OpenSession, launch *agentspec.Launch, previous savedSession, existed bool, claimed map[string]bool) (string, string, error) {
	conversationID, transcriptPath := previous.Info.GetConversationId(), previous.TranscriptPath
	var entry agentreg.Entry
	ok := len(launch.Command) > 0
	if ok {
		entry, ok = agentreg.Native(req.GetAgent(), launch.Command[0])
	}
	driver := entry.Driver
	native, launches := driver.(agent.Launcher)
	_, logs := driver.(agent.Logs)
	ok = ok && launches && logs
	if existed && conversationID != "" && !ok {
		return "", "", fmt.Errorf("cannot resume %s through a custom wrapper; configure the native %s command", conversationID, req.GetAgent())
	}
	if !ok {
		if _, isPreTool := agentreg.As[agent.PreToolHooks](req.GetAgent()); isPreTool {
			if err := d.checkPreToolGateFailure(req.GetAgent(), req.GetProject(), "custom wrapper bypasses native hook installation"); err != nil {
				return "", "", err
			}
		}
		if isSwitching(ctx) {
			return "", "", nil
		}
		return conversationID, transcriptPath, nil
	}
	// The launch has not started: the daemon's environment with its overrides.
	env := transcript.Env(os.Environ(), launch.Env)
	if isSwitching(ctx) {
		// On a switching/handoff start, strip stale conversation pickers
		// (--resume/--continue/--session-id) and old positional prompts so a
		// fresh conversation always starts cleanly.
		if fl, hasFresh := driver.(agent.FreshLauncher); hasFresh {
			launch.Command = fl.Fresh(launch.Command)
		}
		conversationID, transcriptPath = "", ""
	}
	if conversationID == "" {
		conversationID = native.ArgumentID(launch.Command)
	}
	if existed && conversationID == "" && !isSwitching(ctx) {
		var err error
		conversationID, transcriptPath, err = transcript.Recover(ctx, previous.Info, env, claimed)
		if err != nil {
			return "", "", err
		}
	}
	if existed && conversationID != "" && !isSwitching(ctx) {
		// Resolve profile paths again, but keep the original native identity.
		lookup := proto.CloneOf(previous.Info)
		lookup.ConversationId = conversationID
		if transcriptPath == "" {
			var err error
			transcriptPath, err = transcript.Locate(ctx, lookup, env)
			if err != nil {
				return "", "", err
			}
		}
		if transcriptPath != "" {
			if err := transcript.Verify(lookup, transcriptPath); err != nil {
				return "", "", fmt.Errorf("cannot resume saved conversation: %w", err)
			}
			launch.Command = native.Resume(launch.Command, conversationID)
		} else if command, ok := native.Pin(launch.Command, conversationID); ok {
			// A newly opened window may not have written its first turn yet.
			launch.Command = command
		} else {
			return "", "", fmt.Errorf("saved conversation %s is unavailable; refusing to start a new conversation", conversationID)
		}
	} else if conversationID == "" && !native.Picks(launch.Command) {
		id := conversationUUID()
		if command, ok := native.Pin(launch.Command, id); ok {
			conversationID, launch.Command = id, command
		}
	}
	if flag := native.Isolate(); flag != "" {
		launch.Command = d.withOptionalFlag(ctx, launch.Command, launch.Env, flag)
	}
	launch.Shown = slices.Clone(launch.Command)
	if err := d.attachHooksWithPreToolGate(ctx, req.GetAgent(), req.GetProject(), &launch.Launch, driver, true); err != nil {
		return "", "", err
	}
	return conversationID, transcriptPath, nil
}

func (d *Daemon) renameSession(id, name string) (*protocol.SessionInfo, error) {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	entry, ok := d.saved[id]
	s, live := d.sessions.get(id)
	if !ok && !live {
		return nil, fmt.Errorf("unknown session %q", id)
	}
	if ok {
		previous := entry
		entry.Info = proto.CloneOf(entry.Info)
		entry.Info.Name = name
		d.saved[id] = entry
		if err := d.saveSessionsLocked(); err != nil {
			d.saved[id] = previous
			return nil, err
		}
	}
	if live {
		s.SetName(name)
		return s.Info(), nil
	}
	return entry.Info, nil
}

// lockAfterStart returns holding sessionMu once the current launch commits or
// rolls back. A close must never delete a record between intent and spawn.
func (d *Daemon) lockAfterStart(ctx context.Context, id string) error {
	for {
		d.sessionMu.Lock()
		wait := d.starting[id]
		if wait == nil {
			return nil
		}
		d.sessionMu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (d *Daemon) closeSession(id string) error {
	release, err := d.switchGuard.acquireWait(d.ctx, id)
	if err != nil {
		return err
	}
	defer release()
	if err := d.lockAfterStart(d.ctx, id); err != nil {
		return err
	}
	entry, ok := d.saved[id]
	s, live := d.sessions.get(id)
	if !ok && !live {
		d.sessionMu.Unlock()
		return fmt.Errorf("unknown session %q", id)
	}
	root := entry.Info.GetProject()
	closeWT := proto.CloneOf(entry.Info.GetWorktree())
	if closeWT == nil || closeWT.GetPath() == "" {
		closeWT = proto.CloneOf(entry.Request.GetWorktree())
	}
	if live {
		info := s.Info()
		root = info.GetProject()
		if w := info.GetWorktree(); w != nil && w.GetPath() != "" {
			closeWT = proto.CloneOf(w)
		}
	}
	// Resolve registered linked worktree for project-only sessions whose
	// Worktree descriptor is nil so closing the final project-only occupant
	// still fires session_close_cmd.
	if closeWT == nil || closeWT.GetPath() == "" {
		closeWT = linkedWorktreeForPath(root)
	}
	wtRepo := closeWT.GetRepo()
	wtPath := closeWT.GetPath()
	// Fail closed: persist sandbox taint BEFORE deleting the last durable
	// saved record so a crash or I/O failure never loses sandbox taint.
	if entry.Sandbox != "" {
		if err := d.noteSandboxedWorktreeLocked(cmp.Or(wtPath, root)); err != nil {
			d.sessionMu.Unlock()
			return fmt.Errorf("close session: persist sandbox taint: %w", err)
		}
		if root != "" && canonicalWorktreePath(root) != canonicalWorktreePath(wtPath) {
			if err := d.noteSandboxedWorktreeLocked(root); err != nil {
				d.sessionMu.Unlock()
				return fmt.Errorf("close session: persist sandbox taint: %w", err)
			}
		}
	}
	if ok {
		closing := entry
		closing.Intent = "closing"
		d.journalSessionLocked(id, closing) // on disk before CLOSE: see flushSessions below
	}
	// Keep an explicit user close from being reported to a parent as an
	// unexpected agent exit while the closing record is still on disk.
	if live {
		endClose := d.beginSwitchClose(id, protocol.TimeOf(s.Info().GetStartedAt()).UnixNano())
		defer endClose()
	}
	d.sessionMu.Unlock()
	if ok {
		// The close is journaled before CLOSE is issued, so a restart
		// finishes it.
		if err := d.flushSessions(); err != nil {
			d.sessionMu.Lock()
			d.unjournalRunLocked(id, func(cur savedSession) bool { return cur.Intent == "closing" }, runIDsOf(entry))
			d.sessionMu.Unlock()
			return err
		}
	}
	if live {
		_ = s.Close()
		d.waitSessionCleanup(s)
		if s.TransportLost() && (entry.RunID != "" || entry.CodexRunID != "") {
			if err := d.closeUnattachedCores(id, entry); err != nil {
				return err
			}
		}
	} else if entry.RunID != "" || entry.CodexRunID != "" {
		if err := d.closeUnattachedCores(id, entry); err != nil {
			return err
		}
	}
	d.sessionMu.Lock()
	delete(d.saved, id)
	// Should the write fail, the "closing" record left on disk has the
	// next start finish the close.
	d.journalSessionsLocked()
	if live {
		d.sessions.remove(id)
	}
	runSessionClose := false
	var occGen uint64
	if closeWT != nil && closeWT.GetPath() != "" && closeWT.GetRepo() != "" {
		if !d.hasSessionInWorktreeLocked(closeWT.GetPath()) && !d.worktreeSandboxedLocked(closeWT.GetPath()) {
			runSessionClose = true
			occGen = d.worktreeHooks.occupancyGen(closeWT.GetPath())
		}
	}
	d.sessionMu.Unlock()
	if !live && ok && !entry.endedOnTransportLoss {
		d.publishPluginSession(plugin.TopicSessionEnded, func() *protocol.SessionInfo {
			info := proto.CloneOf(entry.Info)
			if info == nil {
				info = &protocol.SessionInfo{}
			}
			info.Id, info.State, info.Status = id, protocol.StateExited, ""
			info.Busy, info.Idle, info.StatusAt, info.Approval = false, false, nil, nil
			return info
		})
	}
	if entry.Sandbox != "" && d.plugins != nil {
		d.plugins.RefreshBackgroundSandboxFloors()
	}

	d.dropCheckpoints(id, root, wtRepo)
	d.invalidatePriorSegments(id)
	d.forgetSwitchClose(id)
	d.live.forget(id)
	d.sideForks.forget(id)
	d.removeLiveToken(id)
	d.removeHookToken(id)
	d.releaseMCPLease(id)
	d.projectAgents.removeTokenFile(id)
	d.loggedCommands.forget(id)
	d.forgetHost(id)
	if err := d.projectAgents.messages.remove(id); err != nil {
		d.log.Warn("agent inbox could not be removed", "session", id, "err", err)
	}
	if runSessionClose {
		closedSess := s
		waitSessionEnd := func(ctx context.Context) error {
			if closedSess != nil {
				done := d.pendingSessionCleanup(id)
				if done != nil {
					select {
					case <-done:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
			}
			return d.hookRuns.waitSession(ctx, id)
		}
		d.worktreeHooks.startSessionClose(d, closeWT, id, occGen, waitSessionEnd)
	}
	return nil
}

// sleepSession stops the program of session id while its agent rests,
// keeping the session, stopped, to resume its conversation when it is next
// attached. It refuses a session that is not resting (restless).
func (d *Daemon) sleepSession(id string) (*protocol.SessionInfo, error) {
	release, err := d.switchGuard.acquireWait(d.ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx := d.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if s, live := d.sessions.get(id); live {
		if info := s.Info(); info.GetState() == protocol.StateRunning && info.GetAgentProtocol() == agentspec.ProtocolOMPRPC {
			if err := d.checkOMPRPCSettled(ctx, id); err != nil {
				return nil, fmt.Errorf("session %q is not resting: %w", id, err)
			}
		}
	}
	configured := d.agents()
	// A session whose start is under way is not yet running.
	if err := d.lockAfterStart(ctx, id); err != nil {
		return nil, err
	}
	s, live := d.sessions.get(id)
	entry, kept := d.saved[id]
	if !live || !kept {
		d.sessionMu.Unlock()
		return nil, fmt.Errorf("session %q is not running", id)
	}
	info := s.Info()
	if why := restless(s, info, d.childAtWorkLocked(id), resumable(info) || d.acpSessionResumable(id)); why != "" {
		d.sessionMu.Unlock()
		return nil, fmt.Errorf("session %q is not resting: %s", id, why)
	}
	next := entry
	next.Intent = "stopping"
	next.Info = proto.CloneOf(info)
	next.Info.Command = nil // as a start saves it: no ephemeral paths or secrets
	next.Info.State, next.Info.Busy, next.Info.Idle, next.Info.ExitCode = protocol.StateStopped, false, false, nil
	next.Info.Tasks, next.Info.Dialog, next.Info.AuthError, next.Info.ProgramStatus = nil, nil, nil, nil
	next.Info.Caps = (next.Info.GetCaps() &^ session.DynamicSessionCapMask) |
		d.computeDynamicSessionCaps(next.Info, next, false, configured)
	next, _ = next.clearRestoreState()
	next.Run = d.newRunLocked()
	d.saved[id] = next
	if err := d.saveSessionsLocked(); err != nil {
		d.saved[id] = entry
		d.sessionMu.Unlock()
		return nil, err
	}
	d.sessions.remove(id)
	d.sessionMu.Unlock()

	_ = s.Close()
	d.waitSessionCleanup(s)
	if err := d.finishStopping(id); err != nil {
		return nil, err
	}
	d.endSessionSecrets(id)
	d.live.forget(id)
	d.publishPluginSession(plugin.TopicSessionSlept, func() *protocol.SessionInfo { return proto.CloneOf(next.Info) })
	d.log.Info("session asleep", "id", id, "agent", info.GetAgent())
	return proto.CloneOf(next.Info), nil
}

// resumeSession restarts an exited or stopped session in place, keeping its
// session ID, saved launch inputs, worktree, sandbox, and native conversation
// when available. A session that is already live and has not exited is
// returned unchanged.
func (d *Daemon) resumeSession(ctx context.Context, id string) (*session.Session, error) {
	release, err := d.switchGuard.acquireWait(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()
	// A session whose start is under way is the one it starts, or none.
	if err := d.lockAfterStart(ctx, id); err != nil {
		return nil, err
	}
	s, live := d.sessions.get(id)
	d.sessionMu.Unlock()
	var info *protocol.SessionInfo
	if live {
		info = s.Info()
		if info.GetState() != protocol.StateExited {
			return s, nil
		}
		// Let the exited generation finish its journal and lifecycle
		// notifications before removing it. switchGuard serializes resumes.
		d.waitSessionCleanup(s)
	}
	d.sessionMu.Lock()
	entry, kept := d.saved[id]
	transitionedToStopped := false
	if live {
		if !kept {
			d.sessionMu.Unlock()
			return nil, fmt.Errorf("session %q has no saved launch to resume", id)
		}
		next := entry.stopped(nil)
		next.Info = proto.CloneOf(info)
		next.Info.Command = nil // as a start saves it: no ephemeral paths or secrets
		next.Info.Name = cmp.Or(info.GetName(), entry.Info.GetName())
		next.Info.AutoTitle = cmp.Or(info.GetAutoTitle(), entry.Info.GetAutoTitle())
		next.Info.Title = cmp.Or(info.GetTitle(), entry.Info.GetTitle())
		next.Info.ConversationId = cmp.Or(info.GetConversationId(), entry.Info.GetConversationId())
		next.Info.State, next.Info.Busy, next.Info.Idle, next.Info.ExitCode = protocol.StateStopped, false, false, nil
		next.Info.Status, next.Info.StatusAt, next.Info.Approval = "", nil, nil
		next.Info.Tasks, next.Info.Dialog, next.Info.AuthError, next.Info.ProgramStatus = nil, nil, nil, nil
		if tp := s.TranscriptPath(); tp != "" {
			next.TranscriptPath = tp
		}
		d.saved[id] = next
		if err := d.saveSessionsLocked(); err != nil {
			d.saved[id] = entry
			d.sessionMu.Unlock()
			return nil, err
		}
		d.sessions.remove(id)
		d.sessionMu.Unlock()
		_ = s.Close()
		d.endSessionSecrets(id)
		d.live.forget(id)
		entry = next
		transitionedToStopped = true
	} else {
		d.sessionMu.Unlock()
		if !kept {
			return nil, fmt.Errorf("unknown session %q", id)
		}
	}
	var resumed *session.Session
	err = nil
	if nodeID := entry.Request.GetNodeId(); config.IsSSHNodeID(nodeID) {
		if !d.isDirectSSH(nodeID) {
			err = fmt.Errorf("SSH host %q is no longer available in direct SSH mode", nodeID)
		} else {
			resumed, err = d.startDirectSSHSession(ctx, id, entry.Request, entry.ParentID)
		}
	} else {
		resumed, err = d.resumeStart(ctx, id)
	}
	if err != nil {
		if transitionedToStopped {
			d.pokeStatus()
		}
		return nil, err
	}
	d.pokeStatus()
	return resumed, nil
}

// restless says why a session's agent is not resting, "" when it is: it
// must have a conversation to resume, sit at its prompt with nobody
// attached, and have nothing at work or asked of the user. child says
// whether a session it started is at work.
func restless(s *session.Session, info *protocol.SessionInfo, child, canResume bool) string {
	switch {
	case info.GetState() != protocol.StateRunning:
		return "not running"
	case info.GetConversationId() == "" || !canResume:
		return "no conversation to resume"
	case protocol.AtWork(info.GetStatus()) || info.GetBusy():
		return "at work"
	case info.GetApproval() != nil || info.GetDialog() != nil || info.GetStatus() == protocol.AgentWaiting:
		return "waiting on the user"
	case slices.ContainsFunc(info.GetTasks(), (*protocol.BackgroundTask).GetRunning):
		return "a background task runs"
	case s.SubagentsWorking():
		return "a subagent works"
	case child:
		return "a session it started works"
	case s.Watched():
		return "attached"
	}
	return ""
}

// childAtWorkLocked reports whether a session that session id started
// runs and is at work. The caller holds sessionMu.
func (d *Daemon) childAtWorkLocked(id string) bool {
	for child, entry := range d.saved {
		if entry.ParentID != id {
			continue
		}
		if s, ok := d.sessions.get(child); ok {
			if info := s.Info(); info.GetState() == protocol.StateRunning && (protocol.AtWork(info.GetStatus()) || info.GetBusy()) {
				return true
			}
		}
	}
	return false
}

// resumable reports whether session info's agent resumes a conversation
// when it starts again: one mako drives natively, run as its own program,
// not through a wrapper of the user's.
func resumable(info *protocol.SessionInfo) bool {
	if info.GetAgentProtocol() == agentspec.ProtocolOMPRPC {
		return true
	}
	if info.GetHeadless() || len(info.GetCommand()) == 0 {
		return false
	}
	entry, ok := agentreg.Native(info.GetAgent(), info.GetCommand()[0])
	_, launches := entry.Driver.(agent.Launcher)
	_, logs := entry.Driver.(agent.Logs)
	return ok && launches && logs
}

// storeSessionLocked changes memory and the durable journal together.
func (d *Daemon) storeSessionLocked(id string, entry savedSession) error {
	old, existed := d.saved[id]
	d.saved[id] = entry
	if err := d.saveSessionsLocked(); err != nil {
		if existed {
			d.saved[id] = old
		} else {
			delete(d.saved, id)
		}
		return err
	}
	return nil
}

// publishStartLocked saves entry, of session id about to start, before
// anything of the session runs: its agent's hooks and MCP tools, and the
// sessions it starts, look up what it runs in (its sandbox above all) in
// the saved sessions, from the moment it can call back. It is saved as
// starting, and as this start's (StartID), which the start's commit
// (commitStartLocked), or the returned func, finds it by whatever else
// changes meanwhile (a rename, a checkpoint, a core's run), and as a run
// of its own (Run). Of a session saved, the fields other writers own
// (independentFields) are saved as they are, and so is its restore state,
// which a start has none of its own of before it commits; the func, for a
// start that failed, gives back the entry as it was before it, with
// others' fields as they are then, if it is still this start's. Of a
// session not saved, the entry is the start's alone, and the func deletes
// it. The caller holds sessionMu, and the start's claim, which it
// releases only once it has called the func, without sessionMu.
func (d *Daemon) publishStartLocked(id string, entry *savedSession) (unpublish func()) {
	if d.saved == nil {
		d.saved = make(map[string]savedSession)
	}
	base, existed := d.saved[id]
	base = base.clone()
	entry.Intent, entry.StartID = "starting", newSessionID()
	if existed {
		*entry = independentOf(base).onto(restoreStateOf(base).onto(*entry))
	}
	entry.Run = d.newRunLocked()
	d.journalSessionLocked(id, *entry)
	start := entry.StartID
	return func() {
		d.sessionMu.Lock()
		defer d.sessionMu.Unlock()
		cur, ok := d.saved[id]
		if !ok || cur.StartID != start {
			return
		}
		if existed {
			next := independentOf(cur).onto(base.clone())
			next.Run = d.newRunLocked()
			d.saved[id] = next
		} else {
			delete(d.saved, id)
		}
		d.journalSessionsLocked()
	}
}

// journalSessionLocked changes memory, and has the journal written once
// sessionMu is released (journalSessionsLocked).
func (d *Daemon) journalSessionLocked(id string, entry savedSession) {
	d.saved[id] = entry
	d.journalSessionsLocked()
}

func (entry savedSession) clearRestoreState() (savedSession, bool) {
	if !entry.WasRunning && entry.ResumeHint == nil && !entry.Restored && entry.WorkDir == "" {
		return entry, false
	}
	entry.WasRunning = false
	entry.ResumeHint = nil
	entry.Restored = false
	entry.WorkDir = ""
	return entry, true
}

func (entry savedSession) stopped(exitCode *int64) savedSession {
	entry.ACP, entry.ACPInit = nil, nil
	entry.Intent, entry.StartID, entry.RunID, entry.CodexRunID, entry.AgentPID = "", "", "", "", 0
	entry.ExemptADBPorts = nil
	entry.Info = proto.CloneOf(entry.Info)
	entry.Info.State, entry.Info.Busy, entry.Info.Idle, entry.Info.ExitCode = protocol.StateStopped, false, false, exitCode
	return entry
}

func (d *Daemon) finishStopping(id string) error {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	if entry, ok := d.saved[id]; ok && entry.Intent == "stopping" {
		return d.storeSessionLocked(id, entry.stopped(nil))
	}
	return nil
}

func (d *Daemon) codexWriteAhead(id string) func(string) error {
	return func(runID string) error {
		d.sessionMu.Lock()
		previous := d.saved[id]
		if previous.Intent != "starting" && previous.Intent != "live" {
			d.sessionMu.Unlock()
			return fmt.Errorf("session %q no longer starting or live", id)
		}
		entry := previous
		entry.CodexRunID, entry.Intent = runID, "starting"
		d.journalSessionLocked(id, entry)
		d.sessionMu.Unlock()
		if err := d.flushSessions(); err != nil {
			d.sessionMu.Lock()
			d.unjournalRunLocked(id, func(cur savedSession) bool { return cur.Intent == "starting" && cur.CodexRunID == runID }, runIDsOf(previous))
			d.sessionMu.Unlock()
			return err
		}
		return nil
	}
}

// Session.Restart chooses the next PTY generation internally. Wrap the spawn
// boundary so its ID is durable before the host can create a second process.
// P preserves the session package's private process type.
type journaledSpawn[P interface{ Close() error }] struct {
	d     *Daemon
	spawn func(context.Context, session.SpawnRequest) (P, error)
	pid   *int
}

func journalSpawn[P interface{ Close() error }](d *Daemon, spawn func(context.Context, session.SpawnRequest) (P, error)) journaledSpawn[P] {
	return journaledSpawn[P]{d: d, spawn: spawn}
}

func (d *Daemon) sessionSpawner(run string) session.Spawner {
	// Each Session serializes its own spawn and restart requests.
	var meta corewire.Metadata
	spawner := session.NewCoreSpawner(d.coreBinary, run, "session", func(m corewire.Metadata) { meta = m })
	j := journalSpawn(d, spawner.Spawn)
	j.pid = &meta.AgentPID
	return j
}

func (j journaledSpawn[P]) Spawn(ctx context.Context, req session.SpawnRequest) (P, error) {
	var zero P
	d := j.d
	d.sessionMu.Lock()
	entry := d.saved[req.SessionID]
	restart := entry.RunID != req.RunID
	if entry.Intent != "starting" && entry.Intent != "live" {
		d.sessionMu.Unlock()
		return zero, fmt.Errorf("session %q no longer starting or live", req.SessionID)
	}
	previous := entry
	if restart {
		entry.Intent, entry.RunID = "starting", req.RunID
		d.journalSessionLocked(req.SessionID, entry)
	}
	d.sessionMu.Unlock()
	if restart {
		// The next generation's run ID is on disk before its process exists.
		if err := d.flushSessions(); err != nil {
			d.sessionMu.Lock()
			d.unjournalRunLocked(req.SessionID, func(cur savedSession) bool { return cur.Intent == "starting" && cur.RunID == req.RunID }, runIDsOf(previous))
			d.sessionMu.Unlock()
			return zero, err
		}
	}
	proc, err := j.spawn(ctx, req)
	if err != nil || !restart {
		return proc, err
	}
	d.sessionMu.Lock()
	entry = d.saved[req.SessionID]
	if entry.RunID == req.RunID && entry.Intent == "starting" {
		entry.Intent = "live"
		if j.pid != nil {
			entry.AgentPID = *j.pid
		}
		d.journalSessionLocked(req.SessionID, entry)
	} else {
		err = fmt.Errorf("session %q changed during restart", req.SessionID)
	}
	d.sessionMu.Unlock()
	if err != nil {
		_ = proc.Close()
		return zero, err
	}
	return proc, nil
}
