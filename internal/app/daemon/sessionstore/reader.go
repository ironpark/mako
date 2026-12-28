package sessionstore

import (
	"cmp"
	"slices"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// RestoreTicket captures a candidate session for autoRestoreSessions along with
// its committed Rev so boot restore re-verifies Rev inside TryAcquireLease
// (closing #187-1).
type RestoreTicket struct {
	SessionID   string
	ExpectedRev uint64
}

// Reader provides a read-only view of Store without exposing internal maps.
type Reader struct {
	s *Store
}

// Reader returns a read-only view of Store.
func (s *Store) Reader() Reader { return Reader{s: s} }

// Path returns the bound sessions.v2.json path.
func (s *Store) Path() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.path
}

// NodeID returns the node ID bound to Store.
func (s *Store) NodeID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.nodeID
}

// Get returns a read-only COW snapshot of the committed Record for id.
// Callers must call Clone before mutating the returned Record.
func (s *Store) Get(id string) (*Record, bool) {
	return s.Reader().Get(id)
}

func (r Reader) Get(id string) (*Record, bool) {
	r.s.mu.RLock()
	rec, ok := r.s.records[id]
	r.s.mu.RUnlock()
	if !ok || rec == nil {
		return nil, false
	}
	return rec, true
}

// HasRecord reports whether a committed Record exists for id.
func (s *Store) HasRecord(id string) bool {
	return s.Reader().HasRecord(id)
}

func (r Reader) HasRecord(id string) bool {
	r.s.mu.RLock()
	defer r.s.mu.RUnlock()
	_, ok := r.s.records[id]
	return ok
}

// NodeIDs returns the committed Record's Def.NodeID and Def.Request.NodeId
// without deep-cloning the full Record.
func (s *Store) NodeIDs(id string) (nodeID, reqNodeID string, kept bool) {
	return s.Reader().NodeIDs(id)
}

func (r Reader) NodeIDs(id string) (nodeID, reqNodeID string, kept bool) {
	r.s.mu.RLock()
	defer r.s.mu.RUnlock()
	rec, ok := r.s.records[id]
	if !ok || rec == nil {
		return "", "", false
	}
	return rec.Def.NodeID, rec.Def.Request.GetNodeId(), true
}

// RunNodeIDs returns the active/in-flight Run's Launch.NodeID and
// Launch.Request.NodeId without cloning the full RunPersist snapshot.
func (s *Store) RunNodeIDs(id string) (nodeID, reqNodeID string, ok bool) {
	return s.Reader().RunNodeIDs(id)
}

func (r Reader) RunNodeIDs(id string) (nodeID, reqNodeID string, ok bool) {
	r.s.mu.RLock()
	defer r.s.mu.RUnlock()
	run, exists := r.s.runs[id]
	if !exists || run == nil {
		return "", "", false
	}
	return run.persist.Launch.NodeID, run.persist.Launch.Request.GetNodeId(), true
}

// RecordCount returns the number of committed Records.
func (s *Store) RecordCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.records)
}

// Run returns the current *Run handle for id (if any).
func (s *Store) Run(id string) (*Run, bool) {
	return s.Reader().Run(id)
}

func (r Reader) Run(id string) (*Run, bool) {
	r.s.mu.RLock()
	defer r.s.mu.RUnlock()
	run, ok := r.s.runs[id]
	return run, ok && run != nil
}

// HasRun reports whether id currently has an active or in-flight Run.
func (s *Store) HasRun(id string) bool {
	return s.Reader().HasRun(id)
}

func (r Reader) HasRun(id string) bool {
	r.s.mu.RLock()
	defer r.s.mu.RUnlock()
	return r.s.runs[id] != nil
}

// RunPersist returns a deep copy of the RunPersist for id, if any.
func (s *Store) RunPersist(id string) (RunPersist, bool) {
	return s.Reader().RunPersist(id)
}

func (r Reader) RunPersist(id string) (RunPersist, bool) {
	r.s.mu.RLock()
	defer r.s.mu.RUnlock()
	run, ok := r.s.runs[id]
	if !ok || run == nil {
		return RunPersist{}, false
	}
	return run.persist.Clone(), true
}

// ClosingOrGone distinguishes a permanent close from a managed stop (sleep
// or agent switch) when a child finishes starting after its parent's run ends.
func (s *Store) ClosingOrGone(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	lease := s.leases[id]
	return s.records[id] == nil || (lease != nil && lease.kind == LeaseClose)
}

// LocalChildren lists sessions owned by a parent on this node, including
// launches still in progress. Closing one waits on its launch lease.
func (s *Store) LocalChildren(parent string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var ids []string
	for id, rec := range s.records {
		if rec.Def.ParentID == parent && rec.Def.ParentNodeID == "" {
			ids = append(ids, id)
		}
	}
	for id, run := range s.runs {
		if s.records[id] == nil && run.persist.Launch.ParentID == parent && run.persist.Launch.ParentNodeID == "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// AllRecords returns read-only COW snapshots of all committed Records sorted by
// ID. Callers must call Clone before mutating any returned Record.
func (s *Store) AllRecords() []*Record {
	return s.Reader().AllRecords()
}

func (r Reader) AllRecords() []*Record {
	r.s.mu.RLock()
	if cached := r.s.sortedRecords.Load(); cached != nil {
		out := slices.Clone(*cached)
		r.s.mu.RUnlock()
		return out
	}
	out := make([]*Record, 0, len(r.s.records))
	for _, rec := range r.s.records {
		out = append(out, rec)
	}
	slices.SortFunc(out, func(a, b *Record) int { return cmp.Compare(a.ID, b.ID) })
	snap := slices.Clone(out)
	r.s.sortedRecords.Store(&snap)
	r.s.mu.RUnlock()
	return out
}

// AllRuns returns deep copies of all RunPersists sorted by SessionID.
func (s *Store) AllRuns() []RunPersist {
	return s.Reader().AllRuns()
}

func (r Reader) AllRuns() []RunPersist {
	r.s.mu.RLock()
	out := make([]RunPersist, 0, len(r.s.runs))
	for _, run := range r.s.runs {
		out = append(out, run.persist.Clone())
	}
	r.s.mu.RUnlock()
	slices.SortFunc(out, func(a, b RunPersist) int { return cmp.Compare(a.SessionID, b.SessionID) })
	return out
}

// Sandbox synthesizes the effective sandbox mode for id from active Run
// (Launch.Sandbox) first, then committed Record (Def.Sandbox).
// Empty id represents no session ("", true). Any non-empty id absent from both
// maps returns ("", false) so callers fail closed (Invariant I8).
func (s *Store) Sandbox(id string) (mode string, known bool) {
	return s.Reader().Sandbox(id)
}

func (r Reader) Sandbox(id string) (mode string, known bool) {
	if id == "" {
		return "", true
	}
	r.s.mu.RLock()
	defer r.s.mu.RUnlock()
	if run, ok := r.s.runs[id]; ok && run != nil {
		return run.persist.Launch.Sandbox, true
	}
	if rec, ok := r.s.records[id]; ok && rec != nil {
		return rec.Def.Sandbox, true
	}
	return "", false
}

// Info synthesizes protocol.SessionInfo from Record + Run + optional live
// *session.Session. Ephemeral UI fields (State, Busy, Idle, Status, StatusAt,
// Approval, Dialog, AuthError, ProgramStatus, Tasks, Caps) are NEVER persisted
// on Record; when live == nil, Info synthesizes StateStopped and empty status
// (Invariant I2).
func (s *Store) Info(id string, live *session.Session) (*protocol.SessionInfo, bool) {
	return s.Reader().Info(id, live)
}

func (r Reader) Info(id string, live *session.Session) (*protocol.SessionInfo, bool) {
	r.s.mu.RLock()
	rec := r.s.records[id]
	run := r.s.runs[id]
	nodeID := r.s.nodeID
	var runParentID, runParentNodeID string
	if run != nil {
		runParentID = run.persist.Launch.ParentID
		runParentNodeID = run.persist.Launch.ParentNodeID
		if live == nil && run.sess != nil {
			live = run.sess
		}
	}
	r.s.mu.RUnlock()

	if live != nil {
		info := proto.CloneOf(live.Info())
		if info == nil {
			info = &protocol.SessionInfo{Id: id}
		}
		if rec != nil {
			if info.ParentSessionId == "" {
				info.ParentSessionId = rec.Def.ParentID
			}
			if info.ParentNodeId == "" {
				info.ParentNodeId = rec.Def.ParentNodeID
			}
		} else if run != nil {
			if info.ParentSessionId == "" {
				info.ParentSessionId = runParentID
			}
			if info.ParentNodeId == "" {
				info.ParentNodeId = runParentNodeID
			}
		}
		return info, true
	}
	if rec == nil {
		return nil, false
	}
	return SynthesizeStoppedInfo(rec, nodeID), true
}

// SynthesizeStoppedInfo builds a stopped protocol.SessionInfo from a committed
// Record with zero ephemeral UI state (State=StateStopped, Status="", Busy=false,
// Idle=false, Approval=nil, Dialog=nil).
func SynthesizeStoppedInfo(rec *Record, defaultNodeID string) *protocol.SessionInfo {
	if rec == nil {
		return nil
	}
	info := &protocol.SessionInfo{
		Id:              rec.ID,
		NodeId:          cmp.Or(rec.Def.NodeID, defaultNodeID),
		Agent:           rec.Def.Agent,
		Profile:         rec.Def.Profile,
		AgentProtocol:   rec.Def.Protocol,
		Headless:        rec.Def.Headless,
		ParentSessionId: rec.Def.ParentID,
		ParentNodeId:    rec.Def.ParentNodeID,
		Name:            rec.Meta.Name,
		AutoTitle:       rec.Meta.AutoTitle,
		Title:           rec.Meta.Title,
		Project:         rec.Place.Project,
		Worktree:        proto.CloneOf(rec.Place.Worktree),
		ConversationId:  rec.Conv.ConversationID,
		Controls:        proto.CloneOf(rec.Provider.Controls),
		Goal:            proto.CloneOf(rec.Provider.Goal),
		FastMode:        rec.Provider.FastMode,
		Cols:            rec.Provider.Cols,
		Rows:            rec.Provider.Rows,
		Turns:           rec.Provider.Turns,
		State:           protocol.StateStopped,
		ExitCode:        cloneInt64Ptr(rec.Last.ExitCode),
	}
	if rec.Conv.LastMessage != nil && !rec.Conv.LastMessage.IsZero() {
		info.LastMessage = timestamppb.New(*rec.Conv.LastMessage)
	}
	if rec.Last.StartedAt != nil && !rec.Last.StartedAt.IsZero() {
		info.StartedAt = timestamppb.New(*rec.Last.StartedAt)
	}
	return info
}

// RestoreTickets returns (SessionID, ExpectedRev) tickets for all records
// marked WasRunning with a non-nil Request and no currently active Run.
func (s *Store) RestoreTickets() []RestoreTicket {
	return s.Reader().RestoreTickets()
}

func (r Reader) RestoreTickets() []RestoreTicket {
	r.s.mu.RLock()
	var out []RestoreTicket
	for id, rec := range r.s.records {
		if rec == nil || !rec.Restore.WasRunning || rec.Def.Request == nil {
			continue
		}
		if r.s.runs[id] != nil {
			continue
		}
		out = append(out, RestoreTicket{SessionID: id, ExpectedRev: rec.Rev})
	}
	r.s.mu.RUnlock()
	slices.SortFunc(out, func(a, b RestoreTicket) int { return cmp.Compare(a.SessionID, b.SessionID) })
	return out
}

// ClaimedConversations returns the set of ConversationIDs held by committed
// records other than excludeID.
func (s *Store) ClaimedConversations(excludeID string) map[string]bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	claimed := map[string]bool{}
	for id, rec := range s.records {
		if id != excludeID && rec != nil && rec.Conv.ConversationID != "" {
			claimed[rec.Conv.ConversationID] = true
		}
	}
	return claimed
}

// ReservedADBPorts returns the set of ADB ports currently exempted by active
// Runs other than excludeID.
func (s *Store) ReservedADBPorts(excludeID string) map[int]bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var reserved map[int]bool
	for id, run := range s.runs {
		if id == excludeID || run == nil || len(run.persist.Exec.ExemptADBPorts) == 0 {
			continue
		}
		if reserved == nil {
			reserved = make(map[int]bool, len(run.persist.Exec.ExemptADBPorts))
		}
		for _, port := range run.persist.Exec.ExemptADBPorts {
			reserved[port] = true
		}
	}
	return reserved
}

// ExemptADBPortsFor returns the normalized exempted ADB ports for id's active Run.
func (s *Store) ExemptADBPortsFor(id string) []int {
	if id == "" {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if run, ok := s.runs[id]; ok && run != nil {
		return normalizePorts(run.persist.Exec.ExemptADBPorts)
	}
	return nil
}
