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
//   - Before CommitRun: writes r.stagedHint = HintSlot{Set: true, Hint: hint}.
//   - Once it has a Record (reportsToRecord): updates Record.Restore.Hint and
//     stages a coalesced journal update (caller may debounce via Flush).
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
	switch {
	case r.stagesReportsLocked():
		if r.stagedHint.Set && r.stagedHint.Hint.Equal(hint) {
			return true, false
		}
		r.stagedHint = HintSlot{Set: true, Hint: hint.Clone()}
		r.stagedGen++
		return true, true
	case r.reportsToRecord(r.persist.Phase):
		cur, ok := s.records[r.sessionID]
		if !ok {
			return false, false
		}
		if cur.Restore.Hint.Equal(hint) {
			return true, false
		}
		next := *cur
		next.Restore.Hint = hint.Clone()
		next.Restore.Rev++
		s.records[r.sessionID] = &next
		s.invalidateSortedRecordsLocked()
		s.journalGen++
		return true, true
	default:
		return false, false
	}
}

// RunReportProvider routes provider state updates (Codex initial fast=true and
// controls, OMP goal/fast/size, ACP models/modes) through the dual-phase Run sink:
//   - If runs[id] != r: returns false (stale run no-op).
//   - Before CommitRun: merges into r.stagedProvider.
//   - Once it has a Record (reportsToRecord): updates Record.Provider and
//     flushes via coalesced Update.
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
	switch {
	case r.stagesReportsLocked():
		if r.stagedProvider.merge(upd) {
			r.stagedGen++
		}
		s.mu.Unlock()
		return true
	case r.reportsToRecord(r.persist.Phase):
		cur, ok := s.records[r.sessionID]
		if !ok {
			s.mu.Unlock()
			return false
		}
		nextProv := cur.Provider
		if nextProv.applyUpdate(upd) {
			nextProv.Rev++
			next := *cur
			next.Provider = nextProv
			s.records[r.sessionID] = &next
			s.invalidateSortedRecordsLocked()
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
//   - Before CommitRun: stages into r.stagedConv (zero Record mutation;
//     discarded automatically on AbortRun).
//   - Once it has a Record (reportsToRecord): durably commits Record.Conv
//     via COW Store.Commit.
func (s *Store) RunBindConversation(r *Run, upd ConversationUpdate) (bool, error) {
	if r == nil {
		return false, nil
	}
	s.mu.Lock()
	if s.runs[r.sessionID] != r || !execAllowsBootstrapLocked(r) {
		s.mu.Unlock()
		return false, nil
	}
	if r.stagesReportsLocked() {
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
	records := r.reportsToRecord(r.persist.Phase)
	s.mu.Unlock()
	if !records {
		return false, nil
	}

	accepted := false
	err := s.Commit(func(tx *Tx) error {
		curRun, ok := tx.Run(r.sessionID)
		if !ok || curRun != r {
			return nil
		}
		phase, ok := tx.runPhase(r.sessionID)
		if !ok || !r.reportsToRecord(phase) {
			return nil
		}
		cur, ok := tx.nextRecords[r.sessionID]
		if !ok || cur == nil {
			return nil
		}
		accepted = true
		changed := (upd.ConversationID != nil && cur.Conv.ConversationID != *upd.ConversationID) ||
			(upd.TranscriptPath != nil && cur.Conv.TranscriptPath != *upd.TranscriptPath) ||
			(upd.ACPSessionID != nil && cur.Conv.ACPSessionID != *upd.ACPSessionID) ||
			(upd.OMPTranscriptExpected != nil && cur.Conv.OMPTranscriptExpected != *upd.OMPTranscriptExpected) ||
			(upd.ImportedExternal != nil && cur.Conv.ImportedExternal != *upd.ImportedExternal) ||
			(upd.ExternalHydrated != nil && cur.Conv.ExternalHydrated != *upd.ExternalHydrated)
		if !changed {
			return nil
		}
		rec := tx.mutRecord(r.sessionID)
		if upd.ConversationID != nil {
			rec.Conv.ConversationID = *upd.ConversationID
		}
		if upd.TranscriptPath != nil {
			rec.Conv.TranscriptPath = *upd.TranscriptPath
		}
		if upd.ACPSessionID != nil {
			rec.Conv.ACPSessionID = *upd.ACPSessionID
		}
		if upd.OMPTranscriptExpected != nil {
			rec.Conv.OMPTranscriptExpected = *upd.OMPTranscriptExpected
		}
		if upd.ImportedExternal != nil {
			rec.Conv.ImportedExternal = *upd.ImportedExternal
		}
		if upd.ExternalHydrated != nil {
			rec.Conv.ExternalHydrated = *upd.ExternalHydrated
		}
		rec.Rev++
		tx.dirty = true
		return nil
	})
	return accepted, err
}

// RunSetAgentTitle routes agent-reported auto_title / title updates through
// the dual-phase Run sink:
//   - If runs[id] != r: returns false.
//   - Before CommitRun: stages into r.stagedNames.
//   - Once it has a Record (reportsToRecord): updates Record.Meta via COW
//     Commit (serialized with SetName, CommitMeta, and SetTitles under commitMu).
func (s *Store) RunSetAgentTitle(r *Run, autoTitle, title string) bool {
	if r == nil {
		return false
	}
	s.mu.Lock()
	if s.runs[r.sessionID] != r || !execAllowsBootstrapLocked(r) {
		s.mu.Unlock()
		return false
	}
	if r.stagesReportsLocked() {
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
	records := r.reportsToRecord(r.persist.Phase)
	s.mu.Unlock()
	if !records {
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
		phase, ok := tx.runPhase(r.sessionID)
		if !ok || !r.reportsToRecord(phase) {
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
		markFlag(&tx.metaTouched, r.sessionID)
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
// Outbox.ForceFresh via COW Commit when r is the active Run and has a Record.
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
		phase, ok := tx.runPhase(r.sessionID)
		if !ok || !r.reportsToRecord(phase) {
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
	accepted := false
	s.updateCOW(func(records map[string]*Record) bool {
		cur, ok := records[id]
		if !ok {
			return false
		}
		if cur.Checkpoint != nil && cur.Checkpoint.Seq > cp.Seq {
			return false
		}
		accepted = true
		if cur.Checkpoint != nil && *cur.Checkpoint == cp && s.journalWritten >= s.journalGen {
			return false
		}
		next := *cur
		c := cp
		next.Checkpoint = &c
		records[id] = &next
		return true
	})
	return accepted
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
// Invariant I1: sessions without an active Run that has a Record (including
// stopped sessions and in-flight PhaseStarting attempts) are skipped so shutdown
// capture can never mutate an uncommitted or at-rest Record.
func (s *Store) CaptureShutdown(snaps []ShutdownSnapshot) {
	if len(snaps) == 0 {
		return
	}
	s.updateCOW(func(records map[string]*Record) bool {
		if s.shuttingDown {
			return false
		}
		anyChanged := false
		for _, snap := range snaps {
			r := s.runs[snap.SessionID]
			if r == nil || !r.reportsToRecord(r.persist.Phase) {
				continue
			}
			cur, ok := records[snap.SessionID]
			if !ok {
				continue
			}
			nextRestore := cur.Restore
			changed := false
			if !nextRestore.WasRunning {
				nextRestore.WasRunning = true
				changed = true
			}
			if snap.RestoreCfg && snap.IsShell {
				if snap.Hint != nil {
					if !nextRestore.Hint.Equal(snap.Hint) {
						nextRestore.Hint = snap.Hint.Clone()
						changed = true
					}
				} else if !snap.Restored && nextRestore.Hint != nil {
					nextRestore.Hint = nil
					changed = true
				}
			}
			if changed {
				nextRestore.Rev++
				next := *cur
				next.Restore = nextRestore
				records[snap.SessionID] = &next
				anyChanged = true
			}
		}
		return anyChanged
	})
}
