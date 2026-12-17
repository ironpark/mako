package sessionstore

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
	"google.golang.org/protobuf/proto"
)

// Store encapsulates all node-local session state behind typed aspect APIs.
//
// Strict lock order:
//
//	Lease -> homeGate -> (PromotionLedger.mu OR Store.commitMu) -> Store.mu
//
// Store.mu is a pure in-memory RWMutex NEVER held across disk, network, or
// process I/O.
type Store struct {
	commitMu sync.Mutex
	mu       sync.RWMutex

	records map[string]*Record
	runs    map[string]*Run
	leases  map[string]*leaseSlot
	homes   map[string]*homeGate

	homeTokenSeq uint64
	shuttingDown bool

	path   string
	nodeID string
	log    *slog.Logger

	journalGen     uint64
	journalWritten uint64

	// writeFn atomically writes path; defaults to fsutil.Write when nil.
	writeFn func(path string, data []byte) error
}

// New creates an empty in-memory Store. Call Load to bind a directory and load
// or migrate sessions.v2.json.
func New(nodeID string, log *slog.Logger) *Store {
	if log == nil {
		log = slog.Default()
	}
	return &Store{
		records: map[string]*Record{},
		runs:    map[string]*Run{},
		leases:  map[string]*leaseSlot{},
		homes:   map[string]*homeGate{},
		nodeID:  nodeID,
		log:     log,
	}
}

// SetWriteFunc overrides the atomic disk write function (for FaultyFS & tests).
func (s *Store) SetWriteFunc(fn func(path string, data []byte) error) {
	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	s.mu.Lock()
	s.writeFn = fn
	s.mu.Unlock()
}

// BindPath sets the persistence file path and node ID without loading from disk
// (primarily for unit tests constructing standalone daemons).
func (s *Store) BindPath(path, nodeID string) {
	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	s.mu.Lock()
	s.path = path
	if nodeID != "" {
		s.nodeID = nodeID
	}
	s.mu.Unlock()
}

func (s *Store) writeFile(path string, data []byte) error {
	if s.writeFn != nil {
		return s.writeFn(path, data)
	}
	return fsutil.Write(path, data)
}

func (s *Store) logger() *slog.Logger {
	if s.log != nil {
		return s.log
	}
	return slog.Default()
}

type runBaseSnap struct {
	run            *Run
	persist        RunPersist
	stagedGen      uint64
	stagedConv     *Conversation
	stagedHint     HintSlot
	stagedProvider *ProviderState
	stagedNames    AgentNames
}

type runUpdate struct {
	run        *Run
	persist    RunPersist
	commitLive bool
	sess       *session.Session
	baseGen    uint64
}

// Tx represents a copy-on-write mutation transaction executed inside Store.Commit.
// All reads and writes operate on isolated clones; nothing becomes visible in
// Store until disk persistence succeeds (Invariant I4).
type Tx struct {
	store *Store

	baseRecords map[string]*Record
	nextRecords map[string]*Record

	touchedRecords    map[string]bool
	deletedRecords    map[string]bool
	metaTouched       map[string]bool
	checkpointTouched map[string]bool
	providerTouched   map[string]bool
	restoreTouched    map[string]bool

	baseRuns     map[string]runBaseSnap
	nextPersists map[string]RunPersist
	newRuns      map[string]*Run
	updatedRuns  map[string]runUpdate
	deletedRuns  map[string]bool

	dirty bool
}

func (tx *Tx) mutRecord(id string) *Record {
	if rec, ok := tx.nextRecords[id]; ok {
		if !tx.touchedRecords[id] {
			rec = rec.Clone()
			tx.nextRecords[id] = rec
			tx.touchedRecords[id] = true
		}
		return rec
	}
	return nil
}

// Record returns a deep copy of the session's Record as currently visible in tx.
func (tx *Tx) Record(id string) (*Record, bool) {
	rec, ok := tx.nextRecords[id]
	if !ok || rec == nil {
		return nil, false
	}
	return rec.Clone(), true
}

// Run returns the *Run handle for id if one exists in tx.
func (tx *Tx) Run(id string) (*Run, bool) {
	if tx.deletedRuns[id] {
		return nil, false
	}
	if r, ok := tx.newRuns[id]; ok {
		return r, true
	}
	if base, ok := tx.baseRuns[id]; ok {
		return base.run, true
	}
	return nil, false
}

// RunPersist returns a deep copy of the RunPersist for id as visible in tx.
func (tx *Tx) RunPersist(id string) (RunPersist, bool) {
	rp, ok := tx.nextPersists[id]
	if !ok {
		return RunPersist{}, false
	}
	return rp.Clone(), true
}

func (tx *Tx) checkLease(l *Lease) error {
	if l == nil || l.store != tx.store || l.id == "" {
		return errors.New("sessionstore: missing or invalid lease")
	}
	tx.store.mu.RLock()
	active := tx.store.isLeaseActiveLocked(l)
	tx.store.mu.RUnlock()
	if !active {
		return fmt.Errorf("sessionstore: lease for %q is no longer active", l.id)
	}
	return nil
}

func (tx *Tx) checkHomeExclusive(g *HomeExclusiveGate) error {
	if g == nil || g.store != tx.store {
		return errors.New("sessionstore: missing or invalid home exclusive gate")
	}
	tx.store.mu.RLock()
	active := tx.store.isHomeExclusiveActiveLocked(g)
	tx.store.mu.RUnlock()
	if !active {
		return errors.New("sessionstore: home exclusive gate is no longer active")
	}
	return nil
}

// BeginRun starts a new PhaseStarting Run for lease.SessionID().
// Invariant I1: BeginRun NEVER mutates Record.
func (tx *Tx) BeginRun(lease *Lease, launch Definition, place Place, exec ExecState) (*Run, error) {
	if err := tx.checkLease(lease); err != nil {
		return nil, err
	}
	id := lease.SessionID()
	if _, exists := tx.nextPersists[id]; exists {
		return nil, fmt.Errorf("sessionstore: session %q already has an active run", id)
	}
	// Monotonically ratchet sandbox against any existing committed Record.
	if existing := tx.nextRecords[id]; existing != nil {
		launch.Sandbox = MonotonicSandbox(existing.Def.Sandbox, launch.Sandbox)
	}
	rp := RunPersist{
		SessionID: id,
		Phase:     PhaseStarting,
		Launch:    launch.Clone(),
		Place:     place.Clone(),
		Exec:      exec.Clone(),
	}
	r := &Run{
		store:     tx.store,
		sessionID: id,
		persist:   rp.Clone(),
	}
	delete(tx.deletedRuns, id)
	tx.newRuns[id] = r
	tx.nextPersists[id] = rp
	tx.dirty = true
	return r, nil
}

// CommitRunOpts supplies the committed values for transitioning a PhaseStarting
// Run into PhaseLive and updating/creating its Record.
type CommitRunOpts struct {
	Def             Definition
	InitialMeta     Meta
	Place           Place
	Conv            Conversation
	ReplaceSegments bool
	Provider        ProviderState
	AppliedHint     *resume.Hint
	Restored        bool
	WorkDir         string
	Exec            ExecState
	StartedAt       *time.Time
	Session         *session.Session
	ClearForceFresh bool
}

// CommitRun atomically promotes a PhaseStarting Run to PhaseLive and creates or
// updates Record, merging all staged Run* callbacks (stagedHint, stagedProvider,
// stagedConv, stagedNames) without clobbering concurrent independent aspects
// (Meta, Checkpoint).
func (tx *Tx) CommitRun(lease *Lease, r *Run, opts CommitRunOpts) (*Record, error) {
	if err := tx.checkLease(lease); err != nil {
		return nil, err
	}
	if r == nil || r.sessionID != lease.SessionID() {
		return nil, errors.New("sessionstore: invalid run witness for CommitRun")
	}
	id := lease.SessionID()

	var baseSnap runBaseSnap
	var isNew bool
	if nr, ok := tx.newRuns[id]; ok && nr == r {
		isNew = true
		baseSnap = runBaseSnap{
			run:     r,
			persist: tx.nextPersists[id].Clone(),
		}
	} else if b, ok := tx.baseRuns[id]; ok && b.run == r && !tx.deletedRuns[id] {
		baseSnap = b
	} else {
		return nil, fmt.Errorf("sessionstore: run for %q is not active", id)
	}
	if tx.nextPersists[id].Phase != PhaseStarting {
		return nil, fmt.Errorf("sessionstore: cannot commit run in phase %q", tx.nextPersists[id].Phase)
	}

	prev := tx.nextRecords[id]
	var rec *Record
	if prev != nil {
		rec = prev.Clone()
	} else {
		rec = &Record{ID: id}
	}

	// Def: enforce monotonic Sandbox against previous committed Record.
	nextDef := opts.Def.Clone()
	if prev != nil {
		nextDef.Sandbox = MonotonicSandbox(prev.Def.Sandbox, nextDef.Sandbox)
		if nextDef.ParentID == "" {
			nextDef.ParentID = prev.Def.ParentID
		}
		if nextDef.ParentNodeID == "" {
			nextDef.ParentNodeID = prev.Def.ParentNodeID
		}
		if nextDef.PluginID == "" {
			nextDef.PluginID = prev.Def.PluginID
			nextDef.PluginInstallID = prev.Def.PluginInstallID
		}
		if nextDef.PinnedRepo == nil {
			nextDef.PinnedRepo = cloneStringPtr(prev.Def.PinnedRepo)
		}
		if nextDef.PinnedRemote == nil {
			nextDef.PinnedRemote = cloneStringPtr(prev.Def.PinnedRemote)
		}
	}
	rec.Def = nextDef

	// Meta: preserve existing user Name/AutoTitle/Title; apply initial meta for
	// fresh records and any agent titles staged before CommitRun.
	if prev == nil {
		if rec.Meta.Name == "" && !rec.Meta.UserNamed {
			rec.Meta.Name = opts.InitialMeta.Name
			rec.Meta.AutoNamed = opts.InitialMeta.AutoNamed
			rec.Meta.UserNamed = opts.InitialMeta.UserNamed
		}
		if rec.Meta.AutoTitle == "" {
			rec.Meta.AutoTitle = opts.InitialMeta.AutoTitle
		}
		if rec.Meta.Title == "" {
			rec.Meta.Title = opts.InitialMeta.Title
		}
	} else {
		if rec.Meta.AutoTitle == "" && opts.InitialMeta.AutoTitle != "" {
			rec.Meta.AutoTitle = opts.InitialMeta.AutoTitle
		}
		if rec.Meta.Title == "" && opts.InitialMeta.Title != "" {
			rec.Meta.Title = opts.InitialMeta.Title
		}
	}
	if baseSnap.stagedNames.AutoTitleSet && baseSnap.stagedNames.AutoTitle != "" {
		rec.Meta.AutoTitle = baseSnap.stagedNames.AutoTitle
	}
	if baseSnap.stagedNames.TitleSet && baseSnap.stagedNames.Title != "" {
		rec.Meta.Title = baseSnap.stagedNames.Title
	}

	// Place: preserve PromotionToken if worktree path is unchanged and opts left it empty.
	nextPlace := opts.Place.Clone()
	if prev != nil && nextPlace.PromotionToken == "" && prev.Place.PromotionToken != "" &&
		nextPlace.Worktree.GetPath() != "" && nextPlace.Worktree.GetPath() == prev.Place.Worktree.GetPath() {
		nextPlace.PromotionToken = prev.Place.PromotionToken
	}
	rec.Place = nextPlace

	// Conv: merge launch conv + any stagedConv (e.g., ACP provisional bind),
	// preserving archived Segments unless explicitly replaced.
	nextConv := opts.Conv.Clone()
	if !opts.ReplaceSegments && prev != nil && len(prev.Conv.Segments) > 0 && len(nextConv.Segments) == 0 {
		nextConv.Segments = slices.Clone(prev.Conv.Segments)
	}
	if baseSnap.stagedConv != nil {
		if baseSnap.stagedConv.ConversationID != "" {
			nextConv.ConversationID = baseSnap.stagedConv.ConversationID
		}
		if baseSnap.stagedConv.TranscriptPath != "" {
			nextConv.TranscriptPath = baseSnap.stagedConv.TranscriptPath
		}
		if baseSnap.stagedConv.ACPSessionID != "" {
			nextConv.ACPSessionID = baseSnap.stagedConv.ACPSessionID
		}
		if baseSnap.stagedConv.OMPTranscriptExpected {
			nextConv.OMPTranscriptExpected = true
		}
		if baseSnap.stagedConv.ImportedExternal {
			nextConv.ImportedExternal = true
		}
		if baseSnap.stagedConv.ExternalHydrated {
			nextConv.ExternalHydrated = true
		}
	}
	rec.Conv = nextConv

	// Provider: combine opts.Provider with any pre-commit stagedProvider.
	nextProv := opts.Provider.Clone()
	if baseSnap.stagedProvider != nil {
		sp := baseSnap.stagedProvider
		if sp.Controls != nil {
			nextProv.Controls = proto.CloneOf(sp.Controls)
		}
		if sp.Goal != nil {
			nextProv.Goal = proto.CloneOf(sp.Goal)
		}
		if sp.FastMode {
			nextProv.FastMode = true
		}
		if sp.Cols != 0 {
			nextProv.Cols = sp.Cols
		}
		if sp.Rows != 0 {
			nextProv.Rows = sp.Rows
		}
		if sp.Turns != 0 {
			nextProv.Turns = sp.Turns
		}
	}
	if prev != nil {
		nextProv.Rev = prev.Provider.Rev + 1
	} else {
		nextProv.Rev = 1
	}
	rec.Provider = nextProv

	// Restore: OSC 7577 early hint (stagedHint.Set) ALWAYS takes precedence over
	// applied launch hint (including explicit nil clear).
	nextRestore := RestorePolicy{
		WasRunning: true,
		Restored:   opts.Restored,
		WorkDir:    opts.WorkDir,
	}
	if baseSnap.stagedHint.Set {
		nextRestore.Hint = baseSnap.stagedHint.Hint.Clone()
	} else {
		nextRestore.Hint = opts.AppliedHint.Clone()
	}
	if prev != nil {
		nextRestore.Rev = prev.Restore.Rev + 1
	} else {
		nextRestore.Rev = 1
	}
	rec.Restore = nextRestore

	// Outbox: preserve PendingHandoff; clear ForceFresh on committed start.
	if opts.ClearForceFresh {
		rec.Outbox.ForceFresh = false
	}

	// Last: record StartedAt and clear previous exit code.
	if opts.StartedAt != nil {
		t := *opts.StartedAt
		rec.Last.StartedAt = &t
	} else if opts.Session != nil {
		if ts := opts.Session.Info().GetStartedAt(); ts != nil && ts.IsValid() {
			t := ts.AsTime()
			rec.Last.StartedAt = &t
		}
	}
	rec.Last.EndedAt = nil
	rec.Last.ExitCode = nil

	rec.Rev++

	tx.nextRecords[id] = rec
	tx.touchedRecords[id] = true
	delete(tx.deletedRecords, id)
	tx.providerTouched[id] = true
	tx.restoreTouched[id] = true

	nextRP := tx.nextPersists[id].Clone()
	nextRP.Phase = PhaseLive
	nextRP.Launch = rec.Def.Clone()
	nextRP.Place = rec.Place.Clone()
	nextRP.Exec = opts.Exec.Clone()
	tx.nextPersists[id] = nextRP
	if isNew {
		r.persist = nextRP.Clone()
		r.sess = opts.Session
	} else {
		tx.updatedRuns[id] = runUpdate{
			run:        r,
			persist:    nextRP,
			commitLive: true,
			sess:       opts.Session,
			baseGen:    baseSnap.stagedGen,
		}
	}
	tx.dirty = true
	return rec.Clone(), nil
}

// AbortRun cancels a PhaseStarting Run by deleting runs[id].
// Invariant I1: AbortRun NEVER touches Record.
func (tx *Tx) AbortRun(lease *Lease, r *Run) error {
	if lease != nil {
		if err := tx.checkLease(lease); err != nil {
			return err
		}
	}
	if r == nil {
		return nil
	}
	id := r.sessionID
	if lease != nil && lease.SessionID() != id {
		return errors.New("sessionstore: lease/run session mismatch in AbortRun")
	}
	if nr, ok := tx.newRuns[id]; ok && nr == r {
		delete(tx.newRuns, id)
		delete(tx.nextPersists, id)
		tx.dirty = true
		return nil
	}
	if b, ok := tx.baseRuns[id]; ok && b.run == r && !tx.deletedRuns[id] {
		if tx.nextPersists[id].Phase != PhaseStarting {
			return nil
		}
		delete(tx.nextPersists, id)
		delete(tx.updatedRuns, id)
		tx.deletedRuns[id] = true
		tx.dirty = true
	}
	return nil
}

// EndRunOpts configures how EndRun updates Record.Last and Record.Restore.
type EndRunOpts struct {
	ExitCode      *int64
	EndedAt       *time.Time
	ClearRestore  bool
	SetWasRunning *bool
}

// EndRun terminates an active Run (deleting runs[id]) and updates Record.Last
// (and optionally Record.Restore). Either r or lease must be provided as witness.
func (tx *Tx) EndRun(id string, r *Run, lease *Lease, opts EndRunOpts) error {
	if lease != nil {
		if err := tx.checkLease(lease); err != nil {
			return err
		}
		if id == "" {
			id = lease.SessionID()
		} else if lease.SessionID() != id {
			return errors.New("sessionstore: lease session mismatch in EndRun")
		}
	}
	if r != nil {
		if id == "" {
			id = r.sessionID
		} else if r.sessionID != id {
			return errors.New("sessionstore: run session mismatch in EndRun")
		}
		// Verify r is still the current Run for id.
		cur, ok := tx.Run(id)
		if !ok || cur != r {
			return nil
		}
	} else if lease == nil {
		return errors.New("sessionstore: EndRun requires *Run or *Lease witness")
	}

	if _, ok := tx.nextPersists[id]; ok {
		delete(tx.newRuns, id)
		delete(tx.nextPersists, id)
		delete(tx.updatedRuns, id)
		tx.deletedRuns[id] = true
		tx.dirty = true
	}

	if rec := tx.mutRecord(id); rec != nil {
		changed := false
		if opts.ExitCode != nil {
			rec.Last.ExitCode = cloneInt64Ptr(opts.ExitCode)
			changed = true
		}
		if opts.EndedAt != nil {
			rec.Last.EndedAt = cloneTimePtr(opts.EndedAt)
			changed = true
		}
		if opts.ClearRestore {
			if rec.Restore.Clear() {
				tx.restoreTouched[id] = true
				changed = true
			}
		} else if opts.SetWasRunning != nil {
			if rec.Restore.WasRunning != *opts.SetWasRunning {
				rec.Restore.WasRunning = *opts.SetWasRunning
				rec.Restore.Rev++
				tx.restoreTouched[id] = true
				changed = true
			}
		}
		if changed {
			rec.Rev++
			tx.dirty = true
		}
	}
	return nil
}

// MarkStopping transitions an active Run to PhaseStopping (and optionally clears
// RestorePolicy, e.g., when explicitly putting a session to sleep).
func (tx *Tx) MarkStopping(lease *Lease, clearRestore bool) error {
	if err := tx.checkLease(lease); err != nil {
		return err
	}
	id := lease.SessionID()
	if rp, ok := tx.nextPersists[id]; ok {
		rp.Phase = PhaseStopping
		tx.nextPersists[id] = rp
		if nr, isNew := tx.newRuns[id]; isNew {
			nr.persist = rp.Clone()
		} else if b, ok := tx.baseRuns[id]; ok {
			tx.updatedRuns[id] = runUpdate{run: b.run, persist: rp}
		}
		tx.dirty = true
	}
	if clearRestore {
		if rec := tx.mutRecord(id); rec != nil {
			if rec.Restore.Clear() {
				rec.Rev++
				tx.restoreTouched[id] = true
				tx.dirty = true
			}
		}
	}
	return nil
}

// MarkClosing durably records PhaseClosing in runs[id] so daemon crash recovery
// finishes closing any surviving core and deleting the session record.
func (tx *Tx) MarkClosing(lease *Lease) error {
	if err := tx.checkLease(lease); err != nil {
		return err
	}
	id := lease.SessionID()
	if rp, ok := tx.nextPersists[id]; ok {
		rp.Phase = PhaseClosing
		tx.nextPersists[id] = rp
		if nr, isNew := tx.newRuns[id]; isNew {
			nr.persist = rp.Clone()
		} else if b, ok := tx.baseRuns[id]; ok {
			tx.updatedRuns[id] = runUpdate{run: b.run, persist: rp}
		}
		tx.dirty = true
		return nil
	}
	// Create a minimal closing RunPersist if Record exists without an active Run.
	if rec := tx.nextRecords[id]; rec != nil {
		rp := RunPersist{
			SessionID: id,
			Phase:     PhaseClosing,
			Launch:    rec.Def.Clone(),
			Place:     rec.Place.Clone(),
		}
		r := &Run{store: tx.store, sessionID: id, persist: rp.Clone()}
		delete(tx.deletedRuns, id)
		tx.newRuns[id] = r
		tx.nextPersists[id] = rp
		tx.dirty = true
	}
	return nil
}

// DeleteSession permanently deletes both Record and Run for lease.SessionID().
func (tx *Tx) DeleteSession(lease *Lease) error {
	if err := tx.checkLease(lease); err != nil {
		return err
	}
	id := lease.SessionID()
	if _, ok := tx.nextRecords[id]; ok {
		delete(tx.nextRecords, id)
		tx.touchedRecords[id] = true
		tx.deletedRecords[id] = true
		tx.dirty = true
	}
	if _, ok := tx.nextPersists[id]; ok {
		delete(tx.newRuns, id)
		delete(tx.nextPersists, id)
		delete(tx.updatedRuns, id)
		tx.deletedRuns[id] = true
		tx.dirty = true
	}
	return nil
}

// MoveOpts configures an atomic session relocation (Promote or Leftover adopt).
type MoveOpts struct {
	ExpectedProject string // optional CAS guard; if non-empty, verifies Place.Project == ExpectedProject
	Place           Place
	Request         *protocol.OpenSession
	Headless        *bool
	Protocol        *string
	Conv            *Conversation
	Outbox          *Outbox
	SeedIfMissing   *Record // fallback base if live session had no Record yet
}

// Move atomically updates Place (including PromotionToken), Def.Request, Conv,
// and Outbox under a Promote Lease while preserving independent Meta & Checkpoint.
func (tx *Tx) Move(lease *Lease, opts MoveOpts) (*Record, error) {
	if err := tx.checkLease(lease); err != nil {
		return nil, err
	}
	id := lease.SessionID()
	rec := tx.mutRecord(id)
	if rec == nil {
		if opts.SeedIfMissing == nil {
			return nil, fmt.Errorf("sessionstore: unknown session %q", id)
		}
		rec = opts.SeedIfMissing.Clone()
		rec.ID = id
		tx.nextRecords[id] = rec
		tx.touchedRecords[id] = true
		delete(tx.deletedRecords, id)
	}
	if opts.ExpectedProject != "" && rec.Place.Project != "" && rec.Place.Project != opts.ExpectedProject {
		return nil, fmt.Errorf("sessionstore: session %q project changed concurrently (%q != %q)", id, rec.Place.Project, opts.ExpectedProject)
	}
	rec.Place = opts.Place.Clone()
	if opts.Request != nil {
		rec.Def.Request = stripRequestEnv(opts.Request)
	}
	if opts.Headless != nil {
		rec.Def.Headless = *opts.Headless
	}
	if opts.Protocol != nil {
		rec.Def.Protocol = *opts.Protocol
	}
	if opts.Conv != nil {
		rec.Conv = opts.Conv.Clone()
	}
	if opts.Outbox != nil {
		rec.Outbox = *opts.Outbox
	}
	rec.Rev++
	tx.dirty = true
	return rec.Clone(), nil
}

// SwitchOpts configures an atomic mid-session agent switch (CommitSwitch).
type SwitchOpts struct {
	Def           Definition
	Conv          Conversation
	Outbox        Outbox
	SeedIfMissing *Record
}

// CommitSwitch atomically updates Def (enforcing monotonic Sandbox), Conv, and
// Outbox under a Switch Lease while preserving independent Meta, Place, and Checkpoint.
func (tx *Tx) CommitSwitch(lease *Lease, opts SwitchOpts) (*Record, error) {
	if err := tx.checkLease(lease); err != nil {
		return nil, err
	}
	id := lease.SessionID()
	rec := tx.mutRecord(id)
	if rec == nil {
		if opts.SeedIfMissing == nil {
			return nil, fmt.Errorf("sessionstore: unknown session %q", id)
		}
		rec = opts.SeedIfMissing.Clone()
		rec.ID = id
		tx.nextRecords[id] = rec
		tx.touchedRecords[id] = true
		delete(tx.deletedRecords, id)
	}
	nextDef := opts.Def.Clone()
	nextDef.Sandbox = MonotonicSandbox(rec.Def.Sandbox, nextDef.Sandbox)
	if nextDef.ParentID == "" {
		nextDef.ParentID = rec.Def.ParentID
	}
	if nextDef.ParentNodeID == "" {
		nextDef.ParentNodeID = rec.Def.ParentNodeID
	}
	if nextDef.PluginID == "" {
		nextDef.PluginID = rec.Def.PluginID
		nextDef.PluginInstallID = rec.Def.PluginInstallID
	}
	if nextDef.PinnedRepo == nil {
		nextDef.PinnedRepo = cloneStringPtr(rec.Def.PinnedRepo)
	}
	if nextDef.PinnedRemote == nil {
		nextDef.PinnedRemote = cloneStringPtr(rec.Def.PinnedRemote)
	}
	if nextDef.NodeID == "" {
		nextDef.NodeID = rec.Def.NodeID
	}
	rec.Def = nextDef
	rec.Conv = opts.Conv.Clone()
	rec.Outbox = opts.Outbox
	rec.Rev++
	tx.dirty = true
	return rec.Clone(), nil
}

// SeedRecord creates an initial committed Record under lease (for example,
// when seeding a forked/branched/rewound session or in tests).
func (tx *Tx) SeedRecord(lease *Lease, rec Record) (*Record, error) {
	if err := tx.checkLease(lease); err != nil {
		return nil, err
	}
	id := cmp.Or(rec.ID, lease.SessionID())
	if id != lease.SessionID() {
		return nil, errors.New("sessionstore: lease/record session mismatch in SeedRecord")
	}
	cp := rec.Clone()
	cp.ID = id
	if cp.Rev == 0 {
		cp.Rev = 1
	}
	tx.nextRecords[id] = cp
	tx.touchedRecords[id] = true
	delete(tx.deletedRecords, id)
	tx.metaTouched[id] = true
	tx.providerTouched[id] = true
	tx.restoreTouched[id] = true
	tx.checkpointTouched[id] = true
	tx.dirty = true
	return cp.Clone(), nil
}

// SetName durably updates Record.Meta.Name (independent of any Lease).
func (tx *Tx) SetName(id, name string) (*Record, error) {
	rec := tx.mutRecord(id)
	if rec == nil {
		return nil, fmt.Errorf("unknown session %q", id)
	}
	rec.Meta.Name = name
	rec.Meta.AutoNamed = false
	rec.Meta.UserNamed = true
	rec.Meta.Rev++
	rec.Rev++
	tx.metaTouched[id] = true
	tx.dirty = true
	return rec.Clone(), nil
}

// UpdateMeta conditionally mutates Record.Meta inside a serialized Store.Commit
// transaction (independent of any Lease). If fn returns false, the transaction
// leaves Record untouched without performing disk I/O.
func (tx *Tx) UpdateMeta(id string, fn func(*Meta) bool) (*Record, bool, error) {
	cur, ok := tx.nextRecords[id]
	if !ok || cur == nil {
		return nil, false, fmt.Errorf("unknown session %q", id)
	}
	meta := cur.Meta
	if !fn(&meta) {
		return cur.Clone(), false, nil
	}
	rec := tx.mutRecord(id)
	meta.Rev = rec.Meta.Rev + 1
	rec.Meta = meta
	rec.Rev++
	tx.metaTouched[id] = true
	tx.dirty = true
	return rec.Clone(), true, nil
}

// RelocateHome durably updates Conv.TranscriptPath for sessions owned by agents
// exclusively locked under gate.
func (tx *Tx) RelocateHome(gate *HomeExclusiveGate, updates map[string]string) error {
	if err := tx.checkHomeExclusive(gate); err != nil {
		return err
	}
	for id, newPath := range updates {
		if newPath == "" {
			continue
		}
		rec := tx.mutRecord(id)
		if rec == nil || rec.Conv.TranscriptPath == newPath {
			continue
		}
		if !gate.Covers(rec.Def.Agent) {
			return fmt.Errorf("sessionstore: agent %q of session %q is not covered by homeGate", rec.Def.Agent, id)
		}
		rec.Conv.TranscriptPath = newPath
		rec.Rev++
		tx.dirty = true
	}
	return nil
}

// RunSetExec durably updates r's RunPersist.Exec if r is still the active Run.
func (tx *Tx) RunSetExec(r *Run, fn func(*ExecState)) (bool, error) {
	return tx.RunSetPhaseAndExec(r, "", fn)
}

// RunSetPhaseAndExec durably updates r's RunPersist.Phase (when non-empty) and
// RunPersist.Exec (when fn != nil) if r is still the active Run.
func (tx *Tx) RunSetPhaseAndExec(r *Run, phase RunPhase, fn func(*ExecState)) (bool, error) {
	if r == nil || (phase == "" && fn == nil) {
		return false, nil
	}
	id := r.sessionID
	cur, ok := tx.Run(id)
	if !ok || cur != r {
		return false, nil
	}
	rp := tx.nextPersists[id].Clone()
	if phase != "" {
		rp.Phase = phase
	}
	if fn != nil {
		fn(&rp.Exec)
	}
	rp.Exec.ExemptADBPorts = normalizePorts(rp.Exec.ExemptADBPorts)
	tx.nextPersists[id] = rp
	if nr, isNew := tx.newRuns[id]; isNew && nr == r {
		nr.persist = rp.Clone()
	} else {
		tx.updatedRuns[id] = runUpdate{run: r, persist: rp}
	}
	tx.dirty = true
	return true, nil
}

// RunSetExitCode durably persists Record.Last.ExitCode while a boot reattach
// controller is still alive before REAP.
func (tx *Tx) RunSetExitCode(id string, exitCode int64) error {
	rec := tx.mutRecord(id)
	if rec == nil {
		return nil
	}
	rec.Last.ExitCode = &exitCode
	rec.Rev++
	tx.dirty = true
	return nil
}

// Commit executes fn against a COW snapshot of Store under commitMu, persists
// sessions.v2.json atomically off Store.mu, and ONLY on disk success swaps the
// new pointers into memory while preserving any concurrent independent Update
// aspects (Meta, Checkpoint, Provider, Restore) with higher aspect revisions.
func (s *Store) Commit(fn func(*Tx) error) error {
	s.commitMu.Lock()

	s.mu.RLock()
	path := s.path
	nodeID := s.nodeID
	snapJournalGen := s.journalGen

	baseRecords := make(map[string]*Record, len(s.records))
	nextRecords := make(map[string]*Record, len(s.records))
	for id, rec := range s.records {
		baseRecords[id] = rec
		nextRecords[id] = rec
	}

	baseRuns := make(map[string]runBaseSnap, len(s.runs))
	nextPersists := make(map[string]RunPersist, len(s.runs))
	for id, r := range s.runs {
		snap := runBaseSnap{
			run:         r,
			persist:     r.persist.Clone(),
			stagedGen:   r.stagedGen,
			stagedHint:  r.stagedHint.Clone(),
			stagedNames: r.stagedNames,
		}
		if r.stagedConv != nil {
			c := r.stagedConv.Clone()
			snap.stagedConv = &c
		}
		if r.stagedProvider != nil {
			p := r.stagedProvider.Clone()
			snap.stagedProvider = &p
		}
		baseRuns[id] = snap
		nextPersists[id] = snap.persist.Clone()
	}
	s.mu.RUnlock()

	tx := &Tx{
		store:             s,
		baseRecords:       baseRecords,
		nextRecords:       nextRecords,
		touchedRecords:    map[string]bool{},
		deletedRecords:    map[string]bool{},
		metaTouched:       map[string]bool{},
		checkpointTouched: map[string]bool{},
		providerTouched:   map[string]bool{},
		restoreTouched:    map[string]bool{},
		baseRuns:          baseRuns,
		nextPersists:      nextPersists,
		newRuns:           map[string]*Run{},
		updatedRuns:       map[string]runUpdate{},
		deletedRuns:       map[string]bool{},
	}

	if err := fn(tx); err != nil {
		s.commitMu.Unlock()
		return err
	}
	if !tx.dirty {
		s.commitMu.Unlock()
		return nil
	}

	// Write COW snapshot to disk OUTSIDE Store.mu (Invariant I4).
	if path != "" {
		data, err := marshalFileV2(nodeID, tx.nextRecords, tx.nextPersists)
		if err != nil {
			s.commitMu.Unlock()
			return err
		}
		if err := s.writeFile(path, data); err != nil {
			s.commitMu.Unlock()
			return err
		}
	}

	// Disk write succeeded: swap pointers into memory under short Store.mu.Lock,
	// preserving any concurrent independent Update aspects with higher rev.
	var followupGen uint64
	var execCancels []context.CancelCauseFunc
	s.mu.Lock()
	for id := range tx.touchedRecords {
		if tx.deletedRecords[id] {
			delete(s.records, id)
			continue
		}
		nextRec := tx.nextRecords[id]
		cur := s.records[id]
		base := tx.baseRecords[id]
		if cur != nil {
			var baseMetaRev, baseProvRev, baseRestRev uint64
			var baseCP *TurnCheckpoint
			if base != nil {
				baseMetaRev = base.Meta.Rev
				baseCP = base.Checkpoint
				baseProvRev = base.Provider.Rev
				baseRestRev = base.Restore.Rev
			}
			// Preserve concurrent independent Meta updates (rename/title).
			if !tx.metaTouched[id] && cur.Meta.Rev > baseMetaRev {
				nextRec.Meta = cur.Meta
			}
			// Preserve concurrent independent Checkpoint updates (including equal-Seq
			// replacements and Seq==0 initial checkpoints).
			if !tx.checkpointTouched[id] && cur.Checkpoint != nil {
				if baseCP == nil || cur.Checkpoint.Seq > baseCP.Seq ||
					(cur.Checkpoint.Seq == baseCP.Seq && *cur.Checkpoint != *baseCP) {
					cp := *cur.Checkpoint
					nextRec.Checkpoint = &cp
				}
			}
			// Preserve concurrent live Provider updates when Tx did not own Provider.
			if !tx.providerTouched[id] && cur.Provider.Rev > baseProvRev {
				nextRec.Provider = cur.Provider.Clone()
			}
			// Preserve concurrent live Restore updates when Tx did not own Restore.
			if !tx.restoreTouched[id] && cur.Restore.Rev > baseRestRev {
				nextRec.Restore = cur.Restore.Clone()
			}
		}

		// Fold any late-arriving Run* staged callbacks that occurred while
		// CommitRun was flushing to disk (while Run was still PhaseStarting).
		if upd, ok := tx.updatedRuns[id]; ok && upd.commitLive && upd.run != nil && upd.run.stagedGen != upd.baseGen {
			r := upd.run
			if r.stagedHint.Set {
				nextRec.Restore.Hint = r.stagedHint.Hint.Clone()
				nextRec.Restore.Rev++
			}
			if r.stagedProvider != nil {
				sp := r.stagedProvider
				if sp.Controls != nil {
					nextRec.Provider.Controls = proto.CloneOf(sp.Controls)
				}
				if sp.Goal != nil {
					nextRec.Provider.Goal = proto.CloneOf(sp.Goal)
				}
				if sp.FastMode {
					nextRec.Provider.FastMode = true
				}
				if sp.Cols != 0 {
					nextRec.Provider.Cols = sp.Cols
				}
				if sp.Rows != 0 {
					nextRec.Provider.Rows = sp.Rows
				}
				if sp.Turns != 0 {
					nextRec.Provider.Turns = sp.Turns
				}
				nextRec.Provider.Rev++
			}
			if r.stagedConv != nil {
				if r.stagedConv.ConversationID != "" {
					nextRec.Conv.ConversationID = r.stagedConv.ConversationID
				}
				if r.stagedConv.TranscriptPath != "" {
					nextRec.Conv.TranscriptPath = r.stagedConv.TranscriptPath
				}
				if r.stagedConv.ACPSessionID != "" {
					nextRec.Conv.ACPSessionID = r.stagedConv.ACPSessionID
				}
				if r.stagedConv.OMPTranscriptExpected {
					nextRec.Conv.OMPTranscriptExpected = true
				}
				if r.stagedConv.ImportedExternal {
					nextRec.Conv.ImportedExternal = true
				}
				if r.stagedConv.ExternalHydrated {
					nextRec.Conv.ExternalHydrated = true
				}
			}
			if r.stagedNames.AutoTitleSet && r.stagedNames.AutoTitle != "" {
				nextRec.Meta.AutoTitle = r.stagedNames.AutoTitle
				nextRec.Meta.Rev++
			}
			if r.stagedNames.TitleSet && r.stagedNames.Title != "" {
				nextRec.Meta.Title = r.stagedNames.Title
				nextRec.Meta.Rev++
			}
			s.journalGen++
			followupGen = s.journalGen
		}

		s.records[id] = nextRec
	}

	for id := range tx.deletedRuns {
		if r := s.runs[id]; r != nil && r.exec != nil {
			r.exec.ended.Store(true)
			if r.exec.cancel != nil {
				execCancels = append(execCancels, r.exec.cancel)
			}
			r.exec = nil
		}
		delete(s.runs, id)
	}
	for id, upd := range tx.updatedRuns {
		if s.runs[id] == upd.run && upd.run != nil {
			upd.run.persist = upd.persist.Clone()
			if upd.commitLive {
				upd.run.sess = upd.sess
				upd.run.stagedConv = nil
				upd.run.stagedHint = HintSlot{}
				upd.run.stagedProvider = nil
				upd.run.stagedNames = AgentNames{}
				if e := upd.run.exec; e != nil && !e.ended.Load() && ExecScope(e.scope.Load()) == ScopeBootstrap {
					e.scope.Store(uint32(ScopeLive))
				}
			}
			if upd.persist.Phase == PhaseStopping || upd.persist.Phase == PhaseClosing {
				if e := upd.run.exec; e != nil {
					e.ended.Store(true)
					if e.cancel != nil {
						execCancels = append(execCancels, e.cancel)
					}
					upd.run.exec = nil
				}
			}
		}
	}
	for id, r := range tx.newRuns {
		s.runs[id] = r
	}

	if s.journalGen == snapJournalGen {
		s.journalWritten = snapJournalGen
	}
	s.mu.Unlock()
	s.commitMu.Unlock()

	for _, cancel := range execCancels {
		cancel(ErrExecEnded)
	}

	if followupGen > 0 {
		_ = s.flushJournal(followupGen)
	}
	return nil
}

// Update runs fn under Store.mu.Lock for fast independent/live aspect updates,
// then coalesces and writes the latest generation to disk off Store.mu.
func (s *Store) Update(fn func(records map[string]*Record) bool) {
	gen := s.StageUpdate(fn)
	if gen == 0 {
		return
	}
	if err := s.flushJournal(gen); err != nil {
		s.logger().Warn("sessions: launch history not saved", "path", s.Path(), "err", err)
	}
}

// StageUpdate applies fn under Store.mu.Lock and marks the coalescing journal
// dirty without performing immediate disk I/O (caller flushes via Flush).
// Returns the staged generation number, or 0 if fn reported no change.
func (s *Store) StageUpdate(fn func(records map[string]*Record) bool) uint64 {
	s.mu.Lock()
	changed := fn(s.records)
	if !changed {
		s.mu.Unlock()
		return 0
	}
	s.journalGen++
	gen := s.journalGen
	s.mu.Unlock()
	return gen
}

// Flush durably writes every staged Update generation to disk, retrying any
// previously failed coalesced write. Must NOT be called while holding Store.mu.
func (s *Store) Flush() error {
	s.mu.RLock()
	target := s.journalGen
	s.mu.RUnlock()
	if target == 0 {
		return nil
	}
	return s.flushJournal(target)
}

// StagedGen returns the latest staged Update generation (for tests).
func (s *Store) StagedGen() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.journalGen
}

func (s *Store) flushJournal(target uint64) error {
	s.commitMu.Lock()
	defer s.commitMu.Unlock()

	s.mu.RLock()
	if s.journalWritten >= target || s.path == "" {
		s.mu.RUnlock()
		return nil
	}
	path := s.path
	nodeID := s.nodeID
	snapGen := s.journalGen
	recs := make(map[string]*Record, len(s.records))
	for id, rec := range s.records {
		recs[id] = rec.Clone()
	}
	runs := make(map[string]RunPersist, len(s.runs))
	for id, r := range s.runs {
		runs[id] = r.persist.Clone()
	}
	s.mu.RUnlock()

	data, err := marshalFileV2(nodeID, recs, runs)
	if err != nil {
		return err
	}
	if err := s.writeFile(path, data); err != nil {
		return err
	}

	s.mu.Lock()
	if snapGen > s.journalWritten {
		s.journalWritten = snapGen
	}
	s.mu.Unlock()
	return nil
}

func marshalFileV2(nodeID string, records map[string]*Record, runs map[string]RunPersist) ([]byte, error) {
	f := FileV2{
		Version: FormatVersion,
		NodeID:  nodeID,
		Records: records,
	}
	if len(runs) > 0 {
		f.Runs = runs
	}
	return json.MarshalIndent(f, "", "  ")
}

// ReattachRun installs a recovered Run (and optional live Session) into the
// in-memory runs map during boot reattachment.
func (s *Store) ReattachRun(id string, rp RunPersist, live *session.Session) *Run {
	cp := rp.Clone()
	cp.SessionID = id
	var cancel context.CancelCauseFunc
	s.mu.Lock()
	if r, ok := s.runs[id]; ok {
		r.persist = cp
		r.sess = live
		r.endedOnTransportLoss = false
		if (cp.Phase == PhaseStopping || cp.Phase == PhaseClosing) && r.exec != nil {
			r.exec.ended.Store(true)
			cancel = r.exec.cancel
			r.exec = nil
		}
		s.mu.Unlock()
		if cancel != nil {
			cancel(ErrExecEnded)
		}
		return r
	}
	r := &Run{
		store:     s,
		sessionID: id,
		persist:   cp,
		sess:      live,
	}
	s.runs[id] = r
	s.mu.Unlock()
	return r
}

// RunAttachSession attaches or detaches the live *session.Session handle on r
// if r is still the active Run for its session.
func (s *Store) RunAttachSession(r *Run, live *session.Session) bool {
	if r == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runs[r.sessionID] != r {
		return false
	}
	r.sess = live
	return true
}

// MarkTransportLost records that r's controller transport dropped without
// confirming child exit (preserving runs[id] for unattached-core close) and
// immediately retires any active *Exec on r (Invariant I7, D3).
func (s *Store) MarkTransportLost(id string, r *Run) bool {
	var cancel context.CancelCauseFunc
	s.mu.Lock()
	cur := s.runs[id]
	if cur == nil || (r != nil && cur != r) {
		s.mu.Unlock()
		return false
	}
	cur.endedOnTransportLoss = true
	cur.sess = nil
	if cur.exec != nil {
		cur.exec.ended.Store(true)
		cancel = cur.exec.cancel
		cur.exec = nil
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel(ErrExecEnded)
	}
	return true
}

// ClearTransportLost clears the transport-loss flag on the current Run for id.
func (s *Store) ClearTransportLost(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur := s.runs[id]; cur != nil {
		cur.endedOnTransportLoss = false
	}
}

// SnapshotClone returns a deep clone of all records and runs (useful for
// test assertions and fuzz oracles).
func (s *Store) SnapshotClone() (map[string]*Record, map[string]RunPersist) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	recs := make(map[string]*Record, len(s.records))
	for id, rec := range s.records {
		recs[id] = rec.Clone()
	}
	runs := make(map[string]RunPersist, len(s.runs))
	for id, r := range s.runs {
		runs[id] = r.persist.Clone()
	}
	return recs, runs
}
