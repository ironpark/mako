// Package sessionstore encapsulates node-local session state behind a strict
// Record / Run separation, single-owner aspect APIs, a unified per-session
// transition Lease, per-agent homeGate, and non-blocking copy-on-write (COW)
// durable persistence (sessions.v2.json).
package sessionstore

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

var (
	protoMarshal   = protojson.MarshalOptions{UseProtoNames: true}
	protoUnmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}
)

// FormatVersion is the on-disk schema version for sessions.v2.json.
const FormatVersion = 2

// FieldOwnership declares the owning mutation API and required capability
// witness for each field on Record. Verified by TestRecordOwnershipTableComplete.
type FieldOwnership struct {
	Field         string
	Owner         string
	Witness       string
	MergeOnCommit bool
}

// OwnershipTable is the authoritative single-owner table for every field of Record.
var OwnershipTable = []FieldOwnership{
	{Field: "ID", Owner: "CommitRun, SeedRecord", Witness: "*Lease", MergeOnCommit: false},
	{Field: "Rev", Owner: "Store.Commit (monotonic)", Witness: "Store", MergeOnCommit: false},
	{Field: "Def", Owner: "CommitRun, CommitSwitch, Move(Request)", Witness: "*Lease", MergeOnCommit: false},
	{Field: "Meta", Owner: "SetName, CommitMeta, SetTitles, RunSetAgentTitle, CommitRun(stagedNames)", Witness: "Independent / *Run", MergeOnCommit: true},
	{Field: "Place", Owner: "CommitRun(initial), Move(Promote), CommitSwitch(Place)", Witness: "*Lease", MergeOnCommit: false},
	{Field: "Conv", Owner: "CommitRun, RunBindConversation, Move, CommitSwitch, RelocateHome", Witness: "*Lease / *Run / *HomeExclusiveGate", MergeOnCommit: false},
	{Field: "Provider", Owner: "CommitRun, RunReportProvider", Witness: "*Lease / *Run", MergeOnCommit: true},
	{Field: "Restore", Owner: "CommitRun, RunSetHint, EndRun, MarkStopping, CaptureShutdown", Witness: "*Lease / *Run / Shutdown", MergeOnCommit: true},
	{Field: "Outbox", Owner: "Move, CommitSwitch, RunAckHandoff, CommitRun", Witness: "*Lease / *Run", MergeOnCommit: false},
	{Field: "Checkpoint", Owner: "SetCheckpoint (Seq monotonic guard)", Witness: "Independent (SeqGuard)", MergeOnCommit: true},
	{Field: "Last", Owner: "CommitRun(StartedAt), EndRun(ExitCode, EndedAt)", Witness: "*Lease / *Run", MergeOnCommit: false},
}

// Record is the committed (at-rest / last-committed) durable state of a session.
// It NEVER persists protocol.SessionInfo or ephemeral runtime/UI fields
// (State, Busy, Idle, Status, StatusAt, Approval, Dialog, AuthError,
// ProgramStatus, Tasks, Caps). Reader.Info synthesizes protocol.SessionInfo
// from Record + Run + live *session.Session.
type Record struct {
	ID         string          `json:"id"`
	Rev        uint64          `json:"rev"`
	Def        Definition      `json:"def"`
	Meta       Meta            `json:"meta"`
	Place      Place           `json:"place"`
	Conv       Conversation    `json:"conv"`
	Provider   ProviderState   `json:"provider"`
	Restore    RestorePolicy   `json:"restore"`
	Outbox     Outbox          `json:"outbox"`
	Checkpoint *TurnCheckpoint `json:"checkpoint,omitempty"`
	Last       LastRun         `json:"last"`
}

// Clone returns a deep copy of r sharing no pointers, slices, or proto messages.
func (r *Record) Clone() *Record {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Def = r.Def.Clone()
	cp.Meta = r.Meta
	cp.Meta.FormerNames = slices.Clone(r.Meta.FormerNames)
	cp.Meta.PullRequests = slices.Clone(r.Meta.PullRequests)
	cp.Place = r.Place.Clone()
	cp.Conv = r.Conv.Clone()
	cp.Provider = r.Provider.Clone()
	cp.Restore = r.Restore.Clone()
	cp.Outbox = r.Outbox
	if r.Checkpoint != nil {
		c := *r.Checkpoint
		cp.Checkpoint = &c
	}
	cp.Last = r.Last.Clone()
	return &cp
}

// Definition holds the session's lead, frozen launch request, protocol mode,
// and monotonic sandbox mode. The lead is the user's to change (Tx.SetParent):
// once the session has a Record, no start or switch of it does.
type Definition struct {
	Request         *protocol.OpenSession `json:"request,omitempty"`
	NodeID          string                `json:"node_id,omitempty"`
	Agent           string                `json:"agent,omitempty"`
	Profile         string                `json:"profile,omitempty"`
	Protocol        string                `json:"protocol,omitempty"`
	Headless        bool                  `json:"headless,omitempty"`
	Sandbox         string                `json:"sandbox,omitempty"`
	ParentID        string                `json:"parent_id,omitempty"`
	ParentNodeID    string                `json:"parent_node_id,omitempty"`
	Joined          bool                  `json:"joined,omitempty"`     // the user put it in ParentID's team, which did not start it
	StartedBy       string                `json:"started_by,omitempty"` // who started it, once the user took it out of their team
	PluginID        string                `json:"plugin_id,omitempty"`
	PluginInstallID uint64                `json:"plugin_install_id,omitempty"`
	PinnedRepo      *string               `json:"pinned_repo,omitempty"`
	PinnedRemote    *string               `json:"pinned_remote,omitempty"`
	ExternalRemote  bool                  `json:"external_remote,omitempty"`
}

type definitionJSON struct {
	Request         json.RawMessage `json:"request,omitempty"`
	NodeID          string          `json:"node_id,omitempty"`
	Agent           string          `json:"agent,omitempty"`
	Profile         string          `json:"profile,omitempty"`
	Protocol        string          `json:"protocol,omitempty"`
	Headless        bool            `json:"headless,omitempty"`
	Sandbox         string          `json:"sandbox,omitempty"`
	ParentID        string          `json:"parent_id,omitempty"`
	ParentNodeID    string          `json:"parent_node_id,omitempty"`
	Joined          bool            `json:"joined,omitempty"`
	StartedBy       string          `json:"started_by,omitempty"`
	PluginID        string          `json:"plugin_id,omitempty"`
	PluginInstallID uint64          `json:"plugin_install_id,omitempty"`
	PinnedRepo      *string         `json:"pinned_repo,omitempty"`
	PinnedRemote    *string         `json:"pinned_remote,omitempty"`
	ExternalRemote  bool            `json:"external_remote,omitempty"`
}

func (d Definition) MarshalJSON() ([]byte, error) {
	var rawReq json.RawMessage
	if d.Request != nil {
		req := d.Request
		if len(req.GetEnv()) > 0 {
			req = stripRequestEnv(req)
		}
		b, err := protoMarshal.Marshal(req)
		if err != nil {
			return nil, fmt.Errorf("marshal definition.request: %w", err)
		}
		rawReq = b
	}
	return json.Marshal(definitionJSON{
		Request:         rawReq,
		NodeID:          d.NodeID,
		Agent:           d.Agent,
		Profile:         d.Profile,
		Protocol:        d.Protocol,
		Headless:        d.Headless,
		Sandbox:         d.Sandbox,
		ParentID:        d.ParentID,
		ParentNodeID:    d.ParentNodeID,
		Joined:          d.Joined,
		StartedBy:       d.StartedBy,
		PluginID:        d.PluginID,
		PluginInstallID: d.PluginInstallID,
		PinnedRepo:      d.PinnedRepo,
		PinnedRemote:    d.PinnedRemote,
		ExternalRemote:  d.ExternalRemote,
	})
}

func (d *Definition) UnmarshalJSON(data []byte) error {
	var raw definitionJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var req *protocol.OpenSession
	if len(raw.Request) > 0 && string(bytes.TrimSpace(raw.Request)) != "null" {
		req = &protocol.OpenSession{}
		if err := protoUnmarshal.Unmarshal(raw.Request, req); err != nil {
			return fmt.Errorf("unmarshal definition.request: %w", err)
		}
		req.Env = nil
	}
	*d = Definition{
		Request:         req,
		NodeID:          raw.NodeID,
		Agent:           raw.Agent,
		Profile:         raw.Profile,
		Protocol:        raw.Protocol,
		Headless:        raw.Headless,
		Sandbox:         raw.Sandbox,
		ParentID:        raw.ParentID,
		ParentNodeID:    raw.ParentNodeID,
		Joined:          raw.Joined,
		StartedBy:       raw.StartedBy,
		PluginID:        raw.PluginID,
		PluginInstallID: raw.PluginInstallID,
		PinnedRepo:      cloneStringPtr(raw.PinnedRepo),
		PinnedRemote:    cloneStringPtr(raw.PinnedRemote),
		ExternalRemote:  raw.ExternalRemote,
	}
	return nil
}

// Starter is who started the session, whoever leads it now: a session or a
// plugin, "" for the user.
func (d Definition) Starter() string {
	if d.Joined || d.StartedBy != "" {
		return d.StartedBy
	}
	return d.ParentID
}

// LedBy puts the session under the lead parent of its node, "" for none. Who
// started it stays known.
func (d *Definition) LedBy(parent string) {
	starter := d.Starter()
	d.ParentID, d.ParentNodeID = parent, ""
	d.Joined = parent != "" && parent != starter
	d.StartedBy = ""
	if parent != starter {
		d.StartedBy = starter
	}
}

// Lead writes in info who leads the session.
func (d Definition) Lead(info *protocol.SessionInfo) {
	info.ParentSessionId, info.ParentNodeId, info.Joined = d.ParentID, d.ParentNodeID, d.Joined
}

// keepLead takes the lead prev has.
func (d *Definition) keepLead(prev Definition) {
	d.ParentID, d.ParentNodeID, d.Joined, d.StartedBy = prev.ParentID, prev.ParentNodeID, prev.Joined, prev.StartedBy
}

func (d Definition) Clone() Definition {
	d.Request = stripRequestEnv(d.Request)
	d.PinnedRepo = cloneStringPtr(d.PinnedRepo)
	d.PinnedRemote = cloneStringPtr(d.PinnedRemote)
	return d
}

// stripRequestEnv returns a deep copy of req with Env cleared so OpenSession.Env
// values are never retained in sessionstore Records/Runs or written to disk.
func stripRequestEnv(req *protocol.OpenSession) *protocol.OpenSession {
	if req == nil {
		return nil
	}
	cp := proto.CloneOf(req)
	cp.Env = nil
	return cp
}

// Meta holds user-facing display names and titles. Owned independently of
// lifecycle Leases so renames and auto-titles never race with starts.
type Meta struct {
	Name      string `json:"name,omitempty"`
	AutoNamed bool   `json:"auto_named,omitempty"`
	UserNamed bool   `json:"user_named,omitempty"`
	AutoTitle string `json:"auto_title,omitempty"`
	Title     string `json:"title,omitempty"`
	Rev       uint64 `json:"rev,omitempty"`
	// FormerNames are the names the session had before Name, latest last.
	FormerNames []string `json:"former_names,omitempty"`
	// PullRequests and CanClose are what the agent told of its work (work.go).
	PullRequests []PullRequest `json:"pull_requests,omitempty"`
	CanClose     bool          `json:"can_close,omitempty"`
	// StepsLeft is whether its last report was of a job not finished, or was
	// not taken.
	StepsLeft bool `json:"steps_left,omitempty"`
	// InTurn is whether a turn began that neither ended nor told of its work,
	// as one cut short by a crash. It is kept only with pull requests: with
	// none, CanClose tells.
	InTurn bool `json:"in_turn,omitempty"`
	// Told counts the reports that named pull requests, and the first one of
	// any: 0 is an agent that never told of its work. It only ever grows.
	Told int `json:"told,omitempty"`
}

// maxFormerNames bounds Meta.FormerNames, dropping the oldest.
const maxFormerNames = 16

// IsZero reports whether m says nothing of its session.
func (m Meta) IsZero() bool {
	return m.Name == "" && !m.AutoNamed && !m.UserNamed && m.AutoTitle == "" && m.Title == "" && m.Rev == 0 && len(m.FormerNames) == 0 && len(m.PullRequests) == 0 && !m.CanClose && !m.StepsLeft && !m.InTurn && m.Told == 0
}

// noteRename keeps prev among m's former names when m has another name now.
// The list is copied, as clones of the record share it.
func (m *Meta) noteRename(prev string) {
	if prev == "" || prev == m.Name {
		return
	}
	names := make([]string, 0, len(m.FormerNames)+1)
	for _, name := range m.FormerNames {
		if name != prev && name != m.Name {
			names = append(names, name)
		}
	}
	names = append(names, prev)
	m.FormerNames = names[max(0, len(names)-maxFormerNames):]
}

// Place records the session's current project directory, optional additional
// workspace directories, worktree descriptor, and deterministic PromotionToken
// linking to promotions.json.
type Place struct {
	Project        string             `json:"project,omitempty"`
	ExtraDirs      []string           `json:"extra_dirs,omitempty"`
	Worktree       *protocol.Worktree `json:"worktree,omitempty"`
	PromotionToken string             `json:"promotion_token,omitempty"`
}

type placeJSON struct {
	Project        string          `json:"project,omitempty"`
	ExtraDirs      []string        `json:"extra_dirs,omitempty"`
	Worktree       json.RawMessage `json:"worktree,omitempty"`
	PromotionToken string          `json:"promotion_token,omitempty"`
}

func (p Place) MarshalJSON() ([]byte, error) {
	var rawWT json.RawMessage
	if p.Worktree != nil {
		b, err := protoMarshal.Marshal(p.Worktree)
		if err != nil {
			return nil, fmt.Errorf("marshal place.worktree: %w", err)
		}
		rawWT = b
	}
	return json.Marshal(placeJSON{
		Project:        p.Project,
		ExtraDirs:      p.ExtraDirs,
		Worktree:       rawWT,
		PromotionToken: p.PromotionToken,
	})
}

func (p *Place) UnmarshalJSON(data []byte) error {
	var raw placeJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var wt *protocol.Worktree
	if len(raw.Worktree) > 0 && string(bytes.TrimSpace(raw.Worktree)) != "null" {
		wt = &protocol.Worktree{}
		if err := protoUnmarshal.Unmarshal(raw.Worktree, wt); err != nil {
			return fmt.Errorf("unmarshal place.worktree: %w", err)
		}
	}
	*p = Place{
		Project:        raw.Project,
		ExtraDirs:      slices.Clone(raw.ExtraDirs),
		Worktree:       wt,
		PromotionToken: raw.PromotionToken,
	}
	return nil
}

func (p Place) Clone() Place {
	p.ExtraDirs = slices.Clone(p.ExtraDirs)
	p.Worktree = proto.CloneOf(p.Worktree)
	return p
}

// TranscriptSegment records a prior agent's conversation inside a session
// before a mid-session agent switch or worktree promotion.
type TranscriptSegment struct {
	Agent            string    `json:"agent"`
	AgentProtocol    string    `json:"agent_protocol,omitempty"`
	Profile          string    `json:"profile,omitempty"`
	Model            string    `json:"model,omitempty"`
	Project          string    `json:"project,omitempty"`
	Sandbox          string    `json:"sandbox,omitempty"`
	SandboxKnown     bool      `json:"sandbox_known,omitempty"`
	ConversationID   string    `json:"conversation_id,omitempty"`
	TranscriptPath   string    `json:"transcript_path,omitempty"`
	ACPSessionID     string    `json:"acp_session_id,omitempty"`
	OMPLeaf          string    `json:"omp_leaf,omitempty"`
	OMPLeafKnown     bool      `json:"omp_leaf_known,omitempty"`
	SwitchedAt       time.Time `json:"switched_at"`
	TurnCount        int       `json:"turn_count,omitempty"`
	HandoffTokens    int       `json:"handoff_tokens,omitempty"`
	HandoffBudget    int       `json:"handoff_budget,omitempty"`
	HandoffToAgent   string    `json:"handoff_to_agent,omitempty"`
	HandoffToProfile string    `json:"handoff_to_profile,omitempty"`
	HandoffToModel   string    `json:"handoff_to_model,omitempty"`
	HandoffToProject string    `json:"handoff_to_project,omitempty"` // the folder the session moved to, if it did
}

// Conversation holds the session's committed conversation identity, transcript
// location, external import hydration state, and archived prior segments.
type Conversation struct {
	ConversationID        string              `json:"conversation_id,omitempty"`
	TranscriptPath        string              `json:"transcript_path,omitempty"`
	ACPSessionID          string              `json:"acp_session_id,omitempty"`
	OMPTranscriptExpected bool                `json:"omp_transcript_expected,omitempty"`
	ImportedExternal      bool                `json:"imported_external,omitempty"`
	ExternalHydrated      bool                `json:"external_hydrated,omitempty"`
	Segments              []TranscriptSegment `json:"segments,omitempty"`
	LastMessage           *time.Time          `json:"last_message,omitempty"`
}

func (c Conversation) Clone() Conversation {
	c.Segments = slices.Clone(c.Segments)
	c.LastMessage = cloneTimePtr(c.LastMessage)
	return c
}

// ConversationUpdate specifies fields to update in RunBindConversation.
type ConversationUpdate struct {
	ConversationID        *string
	TranscriptPath        *string
	ACPSessionID          *string
	OMPTranscriptExpected *bool
	ImportedExternal      *bool
	ExternalHydrated      *bool
}

// ProviderState holds durable provider-reported state (ACP models/modes,
// Codex fast mode/controls/goal, OMP goal/fast/size).
type ProviderState struct {
	Controls *protocol.AgentControls `json:"controls,omitempty"`
	Goal     *protocol.GoalStatus    `json:"goal,omitempty"`
	FastMode bool                    `json:"fast_mode,omitempty"`
	Cols     uint32                  `json:"cols,omitempty"`
	Rows     uint32                  `json:"rows,omitempty"`
	Turns    uint64                  `json:"turns,omitempty"`
	Rev      uint64                  `json:"rev,omitempty"`
}

type providerStateJSON struct {
	Controls json.RawMessage `json:"controls,omitempty"`
	Goal     json.RawMessage `json:"goal,omitempty"`
	FastMode bool            `json:"fast_mode,omitempty"`
	Cols     uint32          `json:"cols,omitempty"`
	Rows     uint32          `json:"rows,omitempty"`
	Turns    uint64          `json:"turns,omitempty"`
	Rev      uint64          `json:"rev,omitempty"`
}

func (p ProviderState) MarshalJSON() ([]byte, error) {
	var rawControls, rawGoal json.RawMessage
	if p.Controls != nil {
		b, err := protoMarshal.Marshal(p.Controls)
		if err != nil {
			return nil, fmt.Errorf("marshal provider.controls: %w", err)
		}
		rawControls = b
	}
	if p.Goal != nil {
		b, err := protoMarshal.Marshal(p.Goal)
		if err != nil {
			return nil, fmt.Errorf("marshal provider.goal: %w", err)
		}
		rawGoal = b
	}
	return json.Marshal(providerStateJSON{
		Controls: rawControls,
		Goal:     rawGoal,
		FastMode: p.FastMode,
		Cols:     p.Cols,
		Rows:     p.Rows,
		Turns:    p.Turns,
		Rev:      p.Rev,
	})
}

func (p *ProviderState) UnmarshalJSON(data []byte) error {
	var raw providerStateJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var controls *protocol.AgentControls
	if len(raw.Controls) > 0 && string(bytes.TrimSpace(raw.Controls)) != "null" {
		controls = &protocol.AgentControls{}
		if err := protoUnmarshal.Unmarshal(raw.Controls, controls); err != nil {
			return fmt.Errorf("unmarshal provider.controls: %w", err)
		}
	}
	var goal *protocol.GoalStatus
	if len(raw.Goal) > 0 && string(bytes.TrimSpace(raw.Goal)) != "null" {
		goal = &protocol.GoalStatus{}
		if err := protoUnmarshal.Unmarshal(raw.Goal, goal); err != nil {
			return fmt.Errorf("unmarshal provider.goal: %w", err)
		}
	}
	*p = ProviderState{
		Controls: controls,
		Goal:     goal,
		FastMode: raw.FastMode,
		Cols:     raw.Cols,
		Rows:     raw.Rows,
		Turns:    raw.Turns,
		Rev:      raw.Rev,
	}
	return nil
}

func (p ProviderState) Clone() ProviderState {
	p.Controls = proto.CloneOf(p.Controls)
	p.Goal = proto.CloneOf(p.Goal)
	return p
}

// ProviderUpdate carries partial or full updates for RunReportProvider.
type ProviderUpdate struct {
	Controls    *protocol.AgentControls
	SetControls bool
	Goal        *protocol.GoalStatus
	SetGoal     bool
	FastMode    *bool
	Cols        *uint32
	Rows        *uint32
	Turns       *uint64
}

// merge folds next, the later report, into u and reports whether next set
// anything. An update rather than a ProviderState is what a starting run
// stages: only it tells a value reported as zero from one never reported.
func (u *ProviderUpdate) merge(next ProviderUpdate) bool {
	set := false
	if next.SetControls {
		u.Controls, u.SetControls = proto.CloneOf(next.Controls), true
		set = true
	}
	if next.SetGoal {
		u.Goal, u.SetGoal = proto.CloneOf(next.Goal), true
		set = true
	}
	if next.FastMode != nil {
		u.FastMode = new(*next.FastMode)
		set = true
	}
	if next.Cols != nil {
		u.Cols = new(*next.Cols)
		set = true
	}
	if next.Rows != nil {
		u.Rows = new(*next.Rows)
		set = true
	}
	if next.Turns != nil {
		u.Turns = new(*next.Turns)
		set = true
	}
	return set
}

func (p *ProviderState) applyUpdate(u ProviderUpdate) bool {
	changed := false
	if u.SetControls {
		if !proto.Equal(p.Controls, u.Controls) {
			p.Controls = proto.CloneOf(u.Controls)
			changed = true
		}
	}
	if u.SetGoal {
		if !proto.Equal(p.Goal, u.Goal) {
			p.Goal = proto.CloneOf(u.Goal)
			changed = true
		}
	}
	if u.FastMode != nil && p.FastMode != *u.FastMode {
		p.FastMode = *u.FastMode
		changed = true
	}
	if u.Cols != nil && p.Cols != *u.Cols {
		p.Cols = *u.Cols
		changed = true
	}
	if u.Rows != nil && p.Rows != *u.Rows {
		p.Rows = *u.Rows
		changed = true
	}
	if u.Turns != nil && p.Turns != *u.Turns {
		p.Turns = *u.Turns
		changed = true
	}
	return changed
}

// RestorePolicy persists auto-restore eligibility and trusted shell resume hints.
type RestorePolicy struct {
	WasRunning bool         `json:"was_running,omitempty"`
	Hint       *resume.Hint `json:"hint,omitempty"`
	Restored   bool         `json:"restored,omitempty"`
	WorkDir    string       `json:"work_dir,omitempty"`
	Rev        uint64       `json:"rev,omitempty"`
}

func (r RestorePolicy) Clone() RestorePolicy {
	r.Hint = r.Hint.Clone()
	return r
}

// Clear resets restore fields, returning true if anything changed.
func (r *RestorePolicy) Clear() bool {
	if !r.WasRunning && r.Hint == nil && !r.Restored && r.WorkDir == "" {
		return false
	}
	r.WasRunning = false
	r.Hint = nil
	r.Restored = false
	r.WorkDir = ""
	r.Rev++
	return true
}

// Outbox holds one-shot handoff/promotion notices queued for next start.
type Outbox struct {
	PendingHandoff string `json:"pending_handoff,omitempty"`
	ForceFresh     bool   `json:"force_fresh,omitempty"`
}

// TurnCheckpoint persists the latest turn checkpoint capture outcome with a
// monotonic sequence guard.
type TurnCheckpoint struct {
	Commit      string `json:"commit,omitempty"`
	WorktreeKey string `json:"worktree_key,omitempty"`
	CreatedAt   int64  `json:"created_at,omitempty"`
	Captured    bool   `json:"captured,omitempty"`
	Disabled    string `json:"disabled,omitempty"`
	Seq         uint64 `json:"seq,omitempty"`
}

// LastRun records timing and exit code of the last committed/ended run.
type LastRun struct {
	StartedAt *time.Time `json:"started_at,omitempty"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	ExitCode  *int64     `json:"exit_code,omitempty"`
}

func (l LastRun) Clone() LastRun {
	l.StartedAt = cloneTimePtr(l.StartedAt)
	l.EndedAt = cloneTimePtr(l.EndedAt)
	l.ExitCode = cloneInt64Ptr(l.ExitCode)
	return l
}

// RunPhase is the durable lifecycle phase of an active Run in sessions.v2.json.
type RunPhase string

const (
	PhaseStarting RunPhase = "starting"
	PhaseLive     RunPhase = "live"
	PhaseStopping RunPhase = "stopping"
	PhaseClosing  RunPhase = "closing"
)

// ExecState holds durable process/controller identity for crash reattachment.
type ExecState struct {
	RunID          string            `json:"run_id,omitempty"`
	CodexRunID     string            `json:"codex_run_id,omitempty"`
	AgentPID       int               `json:"agent_pid,omitempty"`
	ACP            *corewire.ACPMeta `json:"acp,omitempty"`
	ACPInit        json.RawMessage   `json:"acp_init,omitempty"`
	ExemptADBPorts []int             `json:"exempt_adb_ports,omitempty"`
	CodexOverrides json.RawMessage   `json:"codex_overrides,omitempty"`
}

func (e ExecState) Clone() ExecState {
	if e.ACP != nil {
		cp := *e.ACP
		e.ACP = &cp
	}
	e.ACPInit = bytes.Clone(e.ACPInit)
	e.ExemptADBPorts = normalizePorts(e.ExemptADBPorts)
	e.CodexOverrides = bytes.Clone(e.CodexOverrides)
	return e
}

func execStateEqual(a, b ExecState) bool {
	if a.RunID != b.RunID || a.CodexRunID != b.CodexRunID || a.AgentPID != b.AgentPID {
		return false
	}
	if (a.ACP == nil) != (b.ACP == nil) {
		return false
	}
	if a.ACP != nil && *a.ACP != *b.ACP {
		return false
	}
	return bytes.Equal(a.ACPInit, b.ACPInit) &&
		slices.Equal(a.ExemptADBPorts, b.ExemptADBPorts) &&
		bytes.Equal(a.CodexOverrides, b.CodexOverrides)
}

// DialsEndpoint reports whether this run reaches its agent at an ACP endpoint
// it dials with no core of its own.
func (e ExecState) DialsEndpoint() bool {
	return e.ACP != nil && e.RunID == "" && e.ACP.Transport != "stdio"
}

// RunPersist is the on-disk representation of an active or in-flight Run in
// sessions.v2.json's "runs" map.
type RunPersist struct {
	SessionID string     `json:"session_id"`
	Phase     RunPhase   `json:"phase"`
	Launch    Definition `json:"launch"`
	Place     Place      `json:"place"`
	Exec      ExecState  `json:"exec"`
}

func (rp RunPersist) Clone() RunPersist {
	rp.Launch = rp.Launch.Clone()
	rp.Place = rp.Place.Clone()
	rp.Exec = rp.Exec.Clone()
	return rp
}

// HintSlot distinguishes an explicit nil clear (Set=true, Hint=nil) from no
// hint received during startup (Set=false).
type HintSlot struct {
	Set  bool
	Hint *resume.Hint
}

func (h HintSlot) Clone() HintSlot {
	return HintSlot{Set: h.Set, Hint: h.Hint.Clone()}
}

// AgentNames holds agent-reported titles staged before CommitRun.
type AgentNames struct {
	AutoTitleSet bool
	AutoTitle    string
	TitleSet     bool
	Title        string
}

// Run represents a single execution attempt (from BeginRun through EndRun or
// AbortRun). Its pointer identity serves as the capability witness for Run*
// runtime callbacks. All mutable fields are guarded by Store.mu.
type Run struct {
	store        *Store
	sessionID    string
	persist      RunPersist
	persistToken uint64
	// unpersisted marks an in-memory run installed by ReattachRun that has not
	// yet been written to sessions.v2.json.
	unpersisted bool

	// restarting is a restart in place under way: the run is PhaseStarting
	// again, but its Record is committed. It is written holding Store.commitMu
	// too.
	restarting bool

	// Isolated staging slots written only before the Record is committed
	// (see stagesReportsLocked).
	stagedGen      uint64
	stagedConv     *Conversation
	stagedHint     HintSlot
	stagedProvider ProviderUpdate
	stagedNames    AgentNames

	// Non-persisted runtime state.
	exec                 *Exec
	endedOnTransportLoss bool
	sess                 *session.Session
}

// stagesReportsLocked reports whether what the run's agent reports is staged
// for CommitRun, there being no Record of this run yet.
func (r *Run) stagesReportsLocked() bool {
	return r.persist.Phase == PhaseStarting && !r.restarting
}

// reportsToRecord reports whether, in phase, what the run's agent reports
// goes into its Record: once CommitRun wrote one, and so during a restart in
// place too. The caller holds Store.mu or Store.commitMu.
func (r *Run) reportsToRecord(phase RunPhase) bool {
	return phase == PhaseLive || (phase == PhaseStarting && r.restarting)
}

// SessionID returns the session ID this Run belongs to.
func (r *Run) SessionID() string {
	if r == nil {
		return ""
	}
	return r.sessionID
}

// Persist returns a deep copy of this Run's persisted state.
func (r *Run) Persist() RunPersist {
	if r == nil {
		return RunPersist{}
	}
	if r.store == nil {
		return r.persist.Clone()
	}
	r.store.mu.RLock()
	defer r.store.mu.RUnlock()
	return r.persist.Clone()
}

// Phase returns the Run's current lifecycle phase.
func (r *Run) Phase() RunPhase {
	if r == nil {
		return ""
	}
	if r.store == nil {
		return r.persist.Phase
	}
	r.store.mu.RLock()
	defer r.store.mu.RUnlock()
	return r.persist.Phase
}

// Exec returns a deep copy of this Run's ExecState.
func (r *Run) Exec() ExecState {
	return r.Persist().Exec
}

// Session returns the live *session.Session attached to this Run, if any.
func (r *Run) Session() *session.Session {
	if r == nil {
		return nil
	}
	if r.store == nil {
		return r.sess
	}
	r.store.mu.RLock()
	defer r.store.mu.RUnlock()
	return r.sess
}

// EndedOnTransportLoss reports whether an end event was already published for
// this disconnected run generation.
func (r *Run) EndedOnTransportLoss() bool {
	if r == nil {
		return false
	}
	if r.store == nil {
		return r.endedOnTransportLoss
	}
	r.store.mu.RLock()
	defer r.store.mu.RUnlock()
	return r.endedOnTransportLoss
}

// DialsEndpoint reports whether this Run dials an external ACP endpoint without
// a local core process.
func (r *Run) DialsEndpoint() bool {
	return r.Exec().DialsEndpoint()
}

// MonotonicSandbox computes the upper bound of two sandbox modes on the lattice
// "" < "workspace-ssh" < "workspace".
func MonotonicSandbox(prior, next string) string {
	return agentspec.InheritedSandbox(prior, next)
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

func cloneInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func normalizePorts(ports []int) []int {
	if len(ports) == 0 {
		return nil
	}
	out := slices.Clone(ports)
	slices.Sort(out)
	return slices.Compact(out)
}
