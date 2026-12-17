package sessionstore

import (
	"github.com/ironpark/mako/internal/agent/resume"
)

// execAllowsBootstrapLocked reports whether r's current Exec (if any) permits
// session-local bootstrap/live callbacks. A ScopeProbe negotiation attempt is
// strictly barred from mutating staged or committed session state (Invariant I8).
func execAllowsBootstrapLocked(r *Run) bool {
	if r.exec == nil {
		return true
	}
	return !r.exec.ended.Load() && ExecScope(r.exec.scope.Load()) >= ScopeBootstrap
}

// RunSetHint routes a sanitized OSC 7577 resume hint (or explicit nil clear)
// through the dual-phase Run sink:
//   - If runs[id] != r: returns false (stale run no-op).
//   - If Phase == PhaseStarting: writes r.stagedHint = HintSlot{Set: true, Hint: hint}.
//   - If Phase == PhaseLive: updates Record.Restore.Hint and stages a coalesced
//     journal update (caller may debounce via Flush).
//
// Returns (accepted, changed).
func (s *Store) RunSetHint(r *Run, hint *resume.Hint) (accepted bool, changed bool) {
	if r == nil {
		return false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runs[r.sessionID] != r || !execAllowsBootstrapLocked(r) {
		return false, false
	}
	switch r.persist.Phase {
	case PhaseStarting:
		if r.stagedHint.Set && r.stagedHint.Hint.Equal(hint) {
			return true, false
		}
		r.stagedHint = HintSlot{Set: true, Hint: hint.Clone()}
		r.stagedGen++
		return true, true
	case PhaseLive:
		cur, ok := s.records[r.sessionID]
		if !ok {
			return false, false
		}
		if cur.Restore.Hint.Equal(hint) {
			return true, false
		}
		next := cur.Clone()
		next.Restore.Hint = hint.Clone()
		next.Restore.Rev++
		s.records[r.sessionID] = next
		s.journalGen++
		return true, true
	default:
		return false, false
	}
}

// RunReportProvider routes provider state updates (Codex initial fast=true and
// controls, OMP goal/fast/size, ACP models/modes) through the dual-phase Run sink:
//   - If runs[id] != r: returns false (stale run no-op).
//   - If Phase == PhaseStarting: merges into r.stagedProvider.
//   - If Phase == PhaseLive: updates Record.Provider and flushes via coalesced Update.
func (s *Store) RunReportProvider(r *Run, upd ProviderUpdate) bool {
	if r == nil {
		return false
	}
	var flushGen uint64
	s.mu.Lock()
	if s.runs[r.sessionID] != r || !execAllowsBootstrapLocked(r) {
		s.mu.Unlock()
		return false
	}
	switch r.persist.Phase {
	case PhaseStarting:
		if r.stagedProvider == nil {
			r.stagedProvider = &ProviderState{}
		}
		if r.stagedProvider.applyUpdate(upd) {
			r.stagedGen++
		}
		s.mu.Unlock()
		return true
	case PhaseLive:
		cur, ok := s.records[r.sessionID]
		if !ok {
			s.mu.Unlock()
			return false
		}
		next := cur.Clone()
		if next.Provider.applyUpdate(upd) {
			next.Provider.Rev++
			s.records[r.sessionID] = next
			s.journalGen++
			flushGen = s.journalGen
		}
		s.mu.Unlock()
		if flushGen > 0 {
			if err := s.flushJournal(flushGen); err != nil {
				s.logger().Warn("sessions: provider state not saved", "session", r.sessionID, "err", err)
			}
		}
		return true
	default:
		s.mu.Unlock()
		return false
	}
}

// RunBindConversation routes conversation binding through the dual-phase Run sink:
//   - If runs[id] != r: returns (false, nil).
//   - If Phase == PhaseStarting: stages into r.stagedConv (zero Record mutation;
//     discarded automatically on AbortRun).
//   - If Phase == PhaseLive: durably commits Record.Conv via COW Store.Commit.
func (s *Store) RunBindConversation(r *Run, upd ConversationUpdate) (bool, error) {
	if r == nil {
		return false, nil
	}
	s.mu.Lock()
	if s.runs[r.sessionID] != r || !execAllowsBootstrapLocked(r) {
		s.mu.Unlock()
		return false, nil
	}
	if r.persist.Phase == PhaseStarting {
		if r.stagedConv == nil {
			r.stagedConv = &Conversation{}
		}
		if upd.ConversationID != nil {
			r.stagedConv.ConversationID = *upd.ConversationID
		}
		if upd.TranscriptPath != nil {
			r.stagedConv.TranscriptPath = *upd.TranscriptPath
		}
		if upd.ACPSessionID != nil {
			r.stagedConv.ACPSessionID = *upd.ACPSessionID
		}
		if upd.OMPTranscriptExpected != nil {
			r.stagedConv.OMPTranscriptExpected = *upd.OMPTranscriptExpected
		}
		if upd.ImportedExternal != nil {
			r.stagedConv.ImportedExternal = *upd.ImportedExternal
		}
		if upd.ExternalHydrated != nil {
			r.stagedConv.ExternalHydrated = *upd.ExternalHydrated
		}
		r.stagedGen++
		s.mu.Unlock()
		return true, nil
	}
	phase := r.persist.Phase
	s.mu.Unlock()
	if phase != PhaseLive {
		return false, nil
	}

	accepted := false
	err := s.Commit(func(tx *Tx) error {
		curRun, ok := tx.Run(r.sessionID)
		if !ok || curRun != r {
			return nil
		}
		rp, ok := tx.RunPersist(r.sessionID)
		if !ok || rp.Phase != PhaseLive {
			return nil
		}
		rec := tx.mutRecord(r.sessionID)
		if rec == nil {
			return nil
		}
		accepted = true
		changed := false
		if upd.ConversationID != nil && rec.Conv.ConversationID != *upd.ConversationID {
			rec.Conv.ConversationID = *upd.ConversationID
			changed = true
		}
		if upd.TranscriptPath != nil && rec.Conv.TranscriptPath != *upd.TranscriptPath {
			rec.Conv.TranscriptPath = *upd.TranscriptPath
			changed = true
		}
		if upd.ACPSessionID != nil && rec.Conv.ACPSessionID != *upd.ACPSessionID {
			rec.Conv.ACPSessionID = *upd.ACPSessionID
			changed = true
		}
		if upd.OMPTranscriptExpected != nil && rec.Conv.OMPTranscriptExpected != *upd.OMPTranscriptExpected {
			rec.Conv.OMPTranscriptExpected = *upd.OMPTranscriptExpected
			changed = true
		}
		if upd.ImportedExternal != nil && rec.Conv.ImportedExternal != *upd.ImportedExternal {
			rec.Conv.ImportedExternal = *upd.ImportedExternal
			changed = true
		}
		if upd.ExternalHydrated != nil && rec.Conv.ExternalHydrated != *upd.ExternalHydrated {
			rec.Conv.ExternalHydrated = *upd.ExternalHydrated
			changed = true
		}
		if changed {
			rec.Rev++
			tx.dirty = true
		}
		return nil
	})
	return accepted, err
}

// RunSetAgentTitle routes agent-reported auto_title / title updates through
// the dual-phase Run sink:
//   - If runs[id] != r: returns false.
//   - If Phase == PhaseStarting: stages into r.stagedNames.
//   - If Phase == PhaseLive: updates Record.Meta via COW Commit (serialized with
//     SetName, CommitMeta, and SetTitles under commitMu).
func (s *Store) RunSetAgentTitle(r *Run, autoTitle, title string) bool {
	if r == nil {
		return false
	}
	s.mu.Lock()
	if s.runs[r.sessionID] != r || !execAllowsBootstrapLocked(r) {
		s.mu.Unlock()
		return false
	}
	if r.persist.Phase == PhaseStarting {
		changed := false
		if autoTitle != "" && (!r.stagedNames.AutoTitleSet || r.stagedNames.AutoTitle != autoTitle) {
			r.stagedNames.AutoTitleSet = true
			r.stagedNames.AutoTitle = autoTitle
			changed = true
		}
		if title != "" && (!r.stagedNames.TitleSet || r.stagedNames.Title != title) {
			r.stagedNames.TitleSet = true
			r.stagedNames.Title = title
			changed = true
		}
		if changed {
			r.stagedGen++
		}
		s.mu.Unlock()
		return true
	}
	phase := r.persist.Phase
	s.mu.Unlock()
	if phase != PhaseLive {
		return false
	}

	accepted := false
	if err := s.Commit(func(tx *Tx) error {
		curRun, ok := tx.Run(r.sessionID)
		if !ok || curRun != r {
			return nil
		}
		s.mu.RLock()
		allowed := s.runs[r.sessionID] == r && execAllowsBootstrapLocked(r)
		s.mu.RUnlock()
		if !allowed {
			return nil
		}
		rp, ok := tx.RunPersist(r.sessionID)
		if !ok || rp.Phase != PhaseLive {
			return nil
		}
		cur, ok := tx.nextRecords[r.sessionID]
		if !ok || cur == nil {
			return nil
		}
		accepted = true
		changed := (autoTitle != "" && cur.Meta.AutoTitle != autoTitle) ||
			(title != "" && cur.Meta.Title != title)
		if !changed {
			return nil
		}
		rec := tx.mutRecord(r.sessionID)
		if autoTitle != "" {
			rec.Meta.AutoTitle = autoTitle
		}
		if title != "" {
			rec.Meta.Title = title
		}
		rec.Meta.Rev++
		rec.Rev++
		tx.metaTouched[r.sessionID] = true
		tx.dirty = true
		return nil
	}); err != nil {
		s.logger().Warn("sessions: agent title not saved", "session", r.sessionID, "err", err)
		return false
	}
	return accepted
}

// RunSetExec durably updates r's persisted ExecState via COW Commit.
// Returns (false, nil) if r is no longer the active Run for its session.
func (s *Store) RunSetExec(r *Run, fn func(*ExecState)) (bool, error) {
	return s.RunSetPhaseAndExec(r, "", fn)
}

// RunSetPhaseAndExec durably updates r's persisted RunPhase and ExecState via
// COW Commit. Returns (false, nil) if r is no longer the active Run.
func (s *Store) RunSetPhaseAndExec(r *Run, phase RunPhase, fn func(*ExecState)) (bool, error) {
	if r == nil || (phase == "" && fn == nil) {
		return false, nil
	}
	var accepted bool
	err := s.Commit(func(tx *Tx) error {
		var err error
		accepted, err = tx.RunSetPhaseAndExec(r, phase, fn)
		return err
	})
	if err != nil {
		return false, err
	}
	return accepted, nil
}

// RunAckHandoff clears Record.Outbox.PendingHandoff (if equal to expected) and
// Outbox.ForceFresh via COW Commit when r is the active PhaseLive Run.
func (s *Store) RunAckHandoff(r *Run, expected string) bool {
	if r == nil {
		return false
	}
	accepted := false
	if err := s.Commit(func(tx *Tx) error {
		curRun, ok := tx.Run(r.sessionID)
		if !ok || curRun != r {
			return nil
		}
		s.mu.RLock()
		allowed := s.runs[r.sessionID] == r && execAllowsBootstrapLocked(r)
		s.mu.RUnlock()
		if !allowed {
			return nil
		}
		rp, ok := tx.RunPersist(r.sessionID)
		if !ok || rp.Phase != PhaseLive {
			return nil
		}
		cur, ok := tx.nextRecords[r.sessionID]
		if !ok || cur == nil {
			return nil
		}
		accepted = true
		if cur.Outbox.PendingHandoff == expected && (cur.Outbox.PendingHandoff != "" || cur.Outbox.ForceFresh) {
			rec := tx.mutRecord(r.sessionID)
			rec.Outbox.PendingHandoff = ""
			rec.Outbox.ForceFresh = false
			rec.Rev++
			tx.dirty = true
		}
		return nil
	}); err != nil {
		s.logger().Warn("sessions: handoff ack not saved", "session", r.sessionID, "err", err)
		return false
	}
	return accepted
}

// SetName durably updates Record.Meta.Name via COW Commit (independent of Lease).
func (s *Store) SetName(id, name string) (*Record, error) {
	var out *Record
	err := s.Commit(func(tx *Tx) error {
		var err error
		out, err = tx.SetName(id, name)
		return err
	})
	return out, err
}

// CommitMeta conditionally and durably updates Record.Meta via COW Commit,
// serializing under commitMu with SetName so auto/agent naming and manual user
// renames never race.
func (s *Store) CommitMeta(id string, fn func(*Meta) bool) (*Record, bool, error) {
	var out *Record
	var changed bool
	err := s.Commit(func(tx *Tx) error {
		var err error
		out, changed, err = tx.UpdateMeta(id, fn)
		return err
	})
	return out, changed, err
}

// SetTitles updates Record.Meta via COW Commit (independent of Lease),
// serializing under commitMu with SetName and CommitMeta so concurrent renames
// and title updates never lose updates. fn receives a mutable copy of Meta and
// returns true if it changed Meta.
func (s *Store) SetTitles(id string, fn func(*Meta) bool) bool {
	var changed bool
	err := s.Commit(func(tx *Tx) error {
		if _, ok := tx.nextRecords[id]; !ok {
			return nil
		}
		var err error
		_, changed, err = tx.UpdateMeta(id, fn)
		return err
	})
	if err != nil {
		s.logger().Warn("sessions: titles not saved", "session", id, "err", err)
		return false
	}
	return changed
}

// SetCheckpoint updates Record.Checkpoint if cp.Seq is >= the currently stored
// Checkpoint.Seq (monotonic sequence guard; independent of Lease).
func (s *Store) SetCheckpoint(id string, cp TurnCheckpoint) bool {
	changed := false
	s.Update(func(records map[string]*Record) bool {
		cur, ok := records[id]
		if !ok {
			return false
		}
		if cur.Checkpoint != nil && cur.Checkpoint.Seq > cp.Seq {
			return false
		}
		next := cur.Clone()
		c := cp
		next.Checkpoint = &c
		records[id] = next
		changed = true
		return true
	})
	return changed
}

// ShutdownSnapshot describes a live session's restore state captured at graceful
// daemon shutdown.
type ShutdownSnapshot struct {
	SessionID  string
	IsShell    bool
	Restored   bool
	Hint       *resume.Hint
	RestoreCfg bool
}

// CaptureShutdown updates Record.Restore for live sessions during graceful
// daemon shutdown (when not in --kill-sessions mode) via coalesced Update.
//
// Invariant I1: sessions without an active PhaseLive Run (including stopped
// sessions and in-flight PhaseStarting attempts) are skipped so shutdown
// capture can never mutate an uncommitted or at-rest Record.
func (s *Store) CaptureShutdown(snaps []ShutdownSnapshot) {
	if len(snaps) == 0 {
		return
	}
	s.Update(func(records map[string]*Record) bool {
		if s.shuttingDown {
			return false
		}
		anyChanged := false
		for _, snap := range snaps {
			r := s.runs[snap.SessionID]
			if r == nil || r.persist.Phase != PhaseLive {
				continue
			}
			cur, ok := records[snap.SessionID]
			if !ok {
				continue
			}
			next := cur.Clone()
			changed := false
			if !next.Restore.WasRunning {
				next.Restore.WasRunning = true
				changed = true
			}
			if snap.RestoreCfg && snap.IsShell {
				if snap.Hint != nil {
					if !next.Restore.Hint.Equal(snap.Hint) {
						next.Restore.Hint = snap.Hint.Clone()
						changed = true
					}
				} else if !snap.Restored && next.Restore.Hint != nil {
					next.Restore.Hint = nil
					changed = true
				}
			}
			if changed {
				next.Restore.Rev++
				records[snap.SessionID] = next
				anyChanged = true
			}
		}
		return anyChanged
	})
}
