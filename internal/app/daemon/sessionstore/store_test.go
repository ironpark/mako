package sessionstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }
func u32Ptr(v uint32) *uint32 { return &v }
func u64Ptr(v uint64) *uint64 { return &v }
func i64Ptr(v int64) *int64   { return &v }

func newTempStore(t *testing.T, nodeID string) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	s := New(nodeID, testLogger())
	res, err := s.Load(dir, nodeID)
	if err != nil {
		t.Fatalf("Load empty dir: %v", err)
	}
	if res.Migrated {
		t.Fatalf("expected Migrated=false for empty dir")
	}
	return s, dir
}

func assertNoEphemeralUI(t *testing.T, info *protocol.SessionInfo) {
	t.Helper()
	if info == nil {
		t.Fatal("expected non-nil SessionInfo")
	}
	if info.State != protocol.StateStopped {
		t.Errorf("State = %q, want %q", info.State, protocol.StateStopped)
	}
	if info.Busy {
		t.Errorf("Busy = true, want false")
	}
	if info.Idle {
		t.Errorf("Idle = true, want false")
	}
	if info.Status != "" {
		t.Errorf("Status = %q, want empty", info.Status)
	}
	if info.StatusAt != nil {
		t.Errorf("StatusAt = %v, want nil", info.StatusAt)
	}
	if info.LastOutput != nil {
		t.Errorf("LastOutput = %v, want nil", info.LastOutput)
	}
	if info.Approval != nil {
		t.Errorf("Approval = %v, want nil", info.Approval)
	}
	if info.Dialog != nil {
		t.Errorf("Dialog = %v, want nil", info.Dialog)
	}
	if info.AuthError != nil {
		t.Errorf("AuthError = %v, want nil", info.AuthError)
	}
	if info.ProgramStatus != nil {
		t.Errorf("ProgramStatus = %v, want nil", info.ProgramStatus)
	}
	if len(info.Tasks) != 0 {
		t.Errorf("Tasks = %d, want 0", len(info.Tasks))
	}
	if info.Caps != 0 {
		t.Errorf("Caps = %d, want 0", info.Caps)
	}
}

func TestLeaseMutualExclusionAndShutdown(t *testing.T) {
	t.Parallel()

	s := New("node-1", testLogger())

	// Empty session ID must be rejected.
	if _, err := s.AcquireLease(context.Background(), "", LeaseStart); err == nil {
		t.Fatal("AcquireLease with empty sessionID should fail")
	}
	if _, _, err := s.TryAcquireLease("", LeaseStart); err == nil {
		t.Fatal("TryAcquireLease with empty sessionID should fail")
	}

	// Acquire initial lease on s1.
	l1, err := s.AcquireLease(context.Background(), "s1", LeaseStart)
	if err != nil {
		t.Fatalf("AcquireLease s1: %v", err)
	}
	if l1.SessionID() != "s1" || l1.Kind() != LeaseStart {
		t.Fatalf("unexpected lease metadata: id=%q kind=%q", l1.SessionID(), l1.Kind())
	}
	if !s.HasLease("s1") || s.HasLease("s2") {
		t.Fatalf("HasLease mismatch: s1=%v s2=%v", s.HasLease("s1"), s.HasLease("s2"))
	}

	// Different session acquires independently.
	l2, ok, err := s.TryAcquireLease("s2", LeasePromote)
	if err != nil || !ok || l2 == nil {
		t.Fatalf("TryAcquireLease s2: lease=%v ok=%v err=%v", l2, ok, err)
	}

	// TryAcquireLease on s1 fails without blocking.
	if got, ok, err := s.TryAcquireLease("s1", LeaseSwitch); err != nil || ok || got != nil {
		t.Fatalf("TryAcquireLease s1 while held: lease=%v ok=%v err=%v", got, ok, err)
	}

	// AcquireLease on s1 respects context cancellation.
	cancelCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := s.AcquireLease(cancelCtx, "s1", LeaseSwitch); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AcquireLease canceled ctx: got err=%v, want DeadlineExceeded", err)
	}

	// AcquireLease blocks until l1 releases, then acquires cleanly.
	acquired := make(chan *Lease, 1)
	errCh := make(chan error, 1)
	go func() {
		l, err := s.AcquireLease(context.Background(), "s1", LeaseSwitch)
		if err != nil {
			errCh <- err
			return
		}
		acquired <- l
	}()

	select {
	case <-acquired:
		t.Fatal("second waiter acquired s1 before l1 released")
	case <-time.After(15 * time.Millisecond):
	}

	l1.Release()
	// Double release must be a safe no-op and must not release the new holder's lease.
	var l1Next *Lease
	select {
	case l1Next = <-acquired:
	case err := <-errCh:
		t.Fatalf("waiter failed: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for s1 lease acquisition")
	}
	l1.Release()
	if !s.HasLease("s1") {
		t.Fatal("idempotent release of old l1 cleared active lease l1Next")
	}

	// Acquire a LeaseClose on s3 before BeginShutdown to verify BeginShutdown
	// excludes LeaseClose from returned wait channels.
	lClosePre, ok, err := s.TryAcquireLease("s3", LeaseClose)
	if err != nil || !ok {
		t.Fatalf("TryAcquireLease s3 close: ok=%v err=%v", ok, err)
	}
	defer lClosePre.Release()

	// BeginShutdown marks store shutting down and returns done channels for
	// active non-close leases (s1 and s2, not s3).
	waits := s.BeginShutdown()
	if !s.IsShuttingDown() {
		t.Fatal("expected IsShuttingDown=true")
	}
	if len(waits) != 2 {
		t.Fatalf("BeginShutdown returned %d wait channels, want 2 (s1, s2)", len(waits))
	}

	// New non-close leases must fail with ErrShuttingDown.
	if _, err := s.AcquireLease(context.Background(), "s4", LeaseStart); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("AcquireLease after shutdown: got %v, want ErrShuttingDown", err)
	}
	if _, ok, err := s.TryAcquireLease("s4", LeasePromote); ok || !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("TryAcquireLease after shutdown: ok=%v err=%v, want ErrShuttingDown", ok, err)
	}

	// LeaseClose is still allowed during shutdown.
	lClose, err := s.AcquireLease(context.Background(), "s4", LeaseClose)
	if err != nil {
		t.Fatalf("AcquireLease LeaseClose during shutdown: %v", err)
	}
	lClose.Release()

	// Release active leases and verify all BeginShutdown channels close.
	l1Next.Release()
	l2.Release()
	for i, ch := range waits {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatalf("shutdown wait channel %d did not close after Release", i)
		}
	}
}

func TestHomeGateSharedAndExclusive(t *testing.T) {
	t.Parallel()

	s, _ := newTempStore(t, "node-1")

	// Multiple concurrent readers for the same agent succeed.
	r1, err := s.AcquireHomeRead(context.Background(), "agent-a", "s1")
	if err != nil {
		t.Fatalf("AcquireHomeRead r1: %v", err)
	}
	r2, err := s.AcquireHomeRead(context.Background(), "agent-a", "s2")
	if err != nil {
		t.Fatalf("AcquireHomeRead r2: %v", err)
	}
	// Duplicate reader for s1 deduplicates in ActiveAgentCount.
	r1Dup, err := s.AcquireHomeRead(context.Background(), "agent-a", "s1")
	if err != nil {
		t.Fatalf("AcquireHomeRead r1Dup: %v", err)
	}
	if got := s.ActiveAgentCount("agent-a"); got != 2 {
		t.Fatalf("ActiveAgentCount = %d, want 2", got)
	}

	// Exclusive lock is blocked by readers.
	if ex, busy := s.TryAcquireHomeExclusive("agent-a"); ex != nil || busy != 2 {
		t.Fatalf("TryAcquireHomeExclusive while readers held: ex=%v busy=%d, want nil, 2", ex, busy)
	}
	// Multi-agent exclusive lock is atomic: if agent-a is busy, agent-b must NOT stay locked.
	if ex, busy := s.TryAcquireHomeExclusive("agent-b", "agent-a"); ex != nil || busy != 2 {
		t.Fatalf("TryAcquireHomeExclusive multi busy: ex=%v busy=%d, want nil, 2", ex, busy)
	}
	if exB, busy := s.TryAcquireHomeExclusive("agent-b"); exB == nil || busy != 0 {
		t.Fatalf("agent-b should remain unlocked after failed multi-acquire: ex=%v busy=%d", exB, busy)
	} else {
		exB.Release()
	}

	// Releasing only one of s1's two readers still keeps s1 active.
	r1.Release()
	r1.Release() // idempotent
	if got := s.ActiveAgentCount("agent-a"); got != 2 {
		t.Fatalf("ActiveAgentCount after releasing one s1 ref = %d, want 2", got)
	}
	r1Dup.Release()
	r2.Release()
	if got := s.ActiveAgentCount("agent-a"); got != 0 {
		t.Fatalf("ActiveAgentCount after all readers released = %d, want 0", got)
	}

	// Active Run also blocks TryAcquireHomeExclusive even without a HomeReadGate.
	lease, err := s.AcquireLease(context.Background(), "s-run", LeaseStart)
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	var activeRun *Run
	if err := s.Commit(func(tx *Tx) error {
		var err error
		activeRun, err = tx.BeginRun(lease, Definition{NodeID: "node-1", Agent: "agent-a"}, Place{Project: "/p"}, ExecState{})
		return err
	}); err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if ex, busy := s.TryAcquireHomeExclusive("agent-a"); ex != nil || busy != 1 {
		t.Fatalf("TryAcquireHomeExclusive with active run: ex=%v busy=%d, want nil, 1", ex, busy)
	}
	if err := s.Commit(func(tx *Tx) error { return tx.AbortRun(lease, activeRun) }); err != nil {
		t.Fatalf("AbortRun: %v", err)
	}
	lease.Release()

	// Seed two records (agent-a and agent-b) to verify RelocateHome coverage check.
	lSeed, err := s.AcquireLease(context.Background(), "s-a", LeaseStart)
	if err != nil {
		t.Fatalf("AcquireLease s-a: %v", err)
	}
	if err := s.Commit(func(tx *Tx) error {
		_, err := tx.SeedRecord(lSeed, Record{
			ID:   "s-a",
			Def:  Definition{NodeID: "node-1", Agent: "agent-a"},
			Conv: Conversation{TranscriptPath: "/old/a.jsonl"},
		})
		return err
	}); err != nil {
		t.Fatalf("SeedRecord s-a: %v", err)
	}
	lSeed.Release()

	// Exclusive gate succeeds now that readers and runs are gone.
	ex, busy := s.TryAcquireHomeExclusive("agent-a", "agent-a")
	if ex == nil || busy != 0 {
		t.Fatalf("TryAcquireHomeExclusive expected success, got ex=%v busy=%d", ex, busy)
	}
	if !slices.Equal(ex.Agents(), []string{"agent-a"}) || !ex.Covers("agent-a") || ex.Covers("agent-b") {
		t.Fatalf("unexpected gate agents=%v", ex.Agents())
	}

	// While exclusive gate is held, AcquireHomeRead blocks and respects ctx cancellation.
	cctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := s.AcquireHomeRead(cctx, "agent-a", "s-wait"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AcquireHomeRead while exclusive held: err=%v, want DeadlineExceeded", err)
	}

	// Start a blocking reader that should wake once ex.Release() is called.
	readerDone := make(chan *HomeReadGate, 1)
	go func() {
		g, err := s.AcquireHomeRead(context.Background(), "agent-a", "s-wait")
		if err == nil {
			readerDone <- g
		}
	}()

	// RelocateHome succeeds under active exclusive gate.
	if err := s.Commit(func(tx *Tx) error {
		return tx.RelocateHome(ex, map[string]string{"s-a": "/new/a.jsonl"})
	}); err != nil {
		t.Fatalf("RelocateHome: %v", err)
	}
	rec, ok := s.Get("s-a")
	if !ok || rec.Conv.TranscriptPath != "/new/a.jsonl" {
		t.Fatalf("after RelocateHome: ok=%v path=%q", ok, rec.Conv.TranscriptPath)
	}

	ex.Release()
	// Using released gate in RelocateHome must fail.
	if err := s.Commit(func(tx *Tx) error {
		return tx.RelocateHome(ex, map[string]string{"s-a": "/newer/a.jsonl"})
	}); err == nil {
		t.Fatal("RelocateHome with released gate should fail")
	}

	select {
	case g := <-readerDone:
		g.Release()
	case <-time.After(2 * time.Second):
		t.Fatal("waiting reader did not wake after exclusive gate release")
	}
}

func TestBeginRunStagingCommitRunMergesAndPreservesIndependentUpdates(t *testing.T) {
	t.Parallel()

	s, dir := newTempStore(t, "node-1")

	// Seed an existing committed record with Meta, Checkpoint, Segments, Sandbox, and PromotionToken.
	l0, err := s.AcquireLease(context.Background(), "s1", LeaseStart)
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	t0 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	if err := s.Commit(func(tx *Tx) error {
		_, err := tx.SeedRecord(l0, Record{
			ID: "s1",
			Def: Definition{
				NodeID:       "node-1",
				Agent:        "agent-a",
				Sandbox:      "workspace-ssh",
				ParentID:     "parent-1",
				ParentNodeID: "node-0",
				PinnedRepo:   strPtr("/repo"),
				PinnedRemote: strPtr("origin"),
			},
			Meta: Meta{
				Name:      "user-name",
				AutoTitle: "old-auto",
				Title:     "old-title",
				Rev:       1,
			},
			Place: Place{
				Project:        "/repo/wt1",
				Worktree:       &protocol.Worktree{Repo: "/repo", Path: "/repo/wt1", Branch: "feat/1"},
				PromotionToken: "prm_abc",
			},
			Conv: Conversation{
				ConversationID: "conv-old",
				Segments: []TranscriptSegment{
					{Agent: "agent-b", ConversationID: "seg-1", SwitchedAt: t0},
				},
			},
			Checkpoint: &TurnCheckpoint{Commit: "aaa", Seq: 5, Captured: true},
			Outbox:     Outbox{PendingHandoff: "handoff-1", ForceFresh: true},
		})
		return err
	}); err != nil {
		t.Fatalf("SeedRecord: %v", err)
	}
	l0.Release()

	// Case 1: Early staged hint + staged provider + staged conv + staged titles,
	// plus independent SetName / SetTitles / SetCheckpoint both before and
	// concurrently during CommitRun's disk write.
	lease, err := s.AcquireLease(context.Background(), "s1", LeaseStart)
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	defer lease.Release()

	var run *Run
	if err := s.Commit(func(tx *Tx) error {
		var err error
		run, err = tx.BeginRun(lease, Definition{NodeID: "node-1", Agent: "agent-a", Sandbox: ""}, Place{Project: "/repo/wt1"}, ExecState{RunID: "0123456789abcdef"})
		return err
	}); err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	// BeginRun must ratchet Sandbox monotonically via agentspec.InheritedSandbox
	// ("workspace-ssh" with own="" tightens to "workspace", never downgrading to "").
	if rp, ok := s.RunPersist("s1"); !ok || rp.Launch.Sandbox != "workspace" {
		t.Fatalf("BeginRun ratchet: ok=%v sandbox=%q, want workspace", ok, rp.Launch.Sandbox)
	}

	earlyHint := &resume.Hint{Argv: []string{"editor", "--resume"}, CWD: "/repo/wt1", Source: resume.SourceOSC7577, UpdatedAt: t0}
	if ok, changed := s.RunSetHint(run, earlyHint); !ok || !changed {
		t.Fatalf("RunSetHint early: ok=%v changed=%v", ok, changed)
	}
	if !s.RunReportProvider(run, ProviderUpdate{
		Controls:    &protocol.AgentControls{Models: []string{"m1"}, FastMode: true},
		SetControls: true,
		Goal:        &protocol.GoalStatus{Source: "agent-a", Status: "active", Text: "ship it"},
		SetGoal:     true,
		FastMode:    boolPtr(true),
		Cols:        u32Ptr(120),
		Rows:        u32Ptr(40),
		Turns:       u64Ptr(3),
	}) {
		t.Fatal("RunReportProvider during PhaseStarting returned false")
	}
	if ok, err := s.RunBindConversation(run, ConversationUpdate{
		ConversationID:        strPtr("conv-provisional"),
		TranscriptPath:        strPtr("/tmp/tr.jsonl"),
		ACPSessionID:          strPtr("acp-1"),
		OMPTranscriptExpected: boolPtr(true),
	}); !ok || err != nil {
		t.Fatalf("RunBindConversation starting: ok=%v err=%v", ok, err)
	}
	if !s.RunSetAgentTitle(run, "staged-auto", "staged-title") {
		t.Fatal("RunSetAgentTitle starting returned false")
	}

	// Independent SetName & SetCheckpoint before CommitRun.
	if _, err := s.SetName("s1", "renamed-during-start"); err != nil {
		t.Fatalf("SetName during start: %v", err)
	}
	// Lower checkpoint Seq must be rejected by monotonic guard.
	if s.SetCheckpoint("s1", TurnCheckpoint{Commit: "stale", Seq: 4}) {
		t.Fatal("SetCheckpoint accepted regressed Seq 4 < 5")
	}
	if !s.SetCheckpoint("s1", TurnCheckpoint{Commit: "bbb", Seq: 6, Captured: true}) {
		t.Fatal("SetCheckpoint failed for Seq 6")
	}

	// Inject concurrent independent SetCheckpoint + late RunSetHint during CommitRun's disk write
	// to prove CommitRun runs disk I/O off Store.mu and preserves concurrent updates.
	var injected atomic.Bool
	s.SetWriteFunc(func(path string, data []byte) error {
		if injected.CompareAndSwap(false, true) {
			// Verify Store.mu is NOT held during writeFn: Reader and StageUpdate must not deadlock.
			if _, ok := s.Get("s1"); !ok {
				t.Error("Reader.Get failed inside writeFn")
			}
			// Stage a concurrent checkpoint update (higher Seq=7) directly via StageUpdate
			// so it executes while Commit holds commitMu.
			gen := s.StageUpdate(func(records map[string]*Record) bool {
				cur := records["s1"]
				next := cur.Clone()
				next.Checkpoint = &TurnCheckpoint{Commit: "ccc", Seq: 7, Captured: true}
				records["s1"] = next
				return true
			})
			if gen == 0 {
				t.Error("concurrent StageUpdate returned gen=0")
			}
		}
		return os.WriteFile(path, data, 0o600)
	})

	appliedHint := &resume.Hint{Argv: []string{"default-launch"}, Source: resume.SourceOSC7577, UpdatedAt: t0}
	startedAt := t0.Add(time.Minute)
	var committed *Record
	if err := s.Commit(func(tx *Tx) error {
		var err error
		committed, err = tx.CommitRun(lease, run, CommitRunOpts{
			Def: Definition{
				NodeID:  "node-1",
				Agent:   "agent-a",
				Sandbox: "", // must NOT downgrade "workspace-ssh"
			},
			Place: Place{
				Project:  "/repo/wt1",
				Worktree: &protocol.Worktree{Repo: "/repo", Path: "/repo/wt1", Branch: "feat/1"},
			},
			AppliedHint:     appliedHint,
			Restored:        true,
			WorkDir:         "/repo/wt1",
			Exec:            ExecState{RunID: "0123456789abcdef", AgentPID: 4242},
			StartedAt:       &startedAt,
			ClearForceFresh: true,
		})
		return err
	}); err != nil {
		t.Fatalf("CommitRun: %v", err)
	}
	s.SetWriteFunc(nil)
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush after concurrent StageUpdate: %v", err)
	}

	got, ok := s.Get("s1")
	if !ok {
		t.Fatal("missing s1 after CommitRun")
	}
	if committed.Def.Sandbox != "workspace" || got.Def.Sandbox != "workspace" {
		t.Errorf("Sandbox downgraded: %q, want workspace", got.Def.Sandbox)
	}
	if got.Def.ParentID != "parent-1" || got.Def.PinnedRepo == nil || *got.Def.PinnedRepo != "/repo" {
		t.Errorf("lineage/pins not preserved: %+v", got.Def)
	}
	if got.Meta.Name != "renamed-during-start" || got.Meta.AutoTitle != "staged-auto" || got.Meta.Title != "staged-title" {
		t.Errorf("Meta mismatch: %+v", got.Meta)
	}
	if got.Place.PromotionToken != "prm_abc" {
		t.Errorf("PromotionToken lost: %q", got.Place.PromotionToken)
	}
	if got.Conv.ConversationID != "conv-provisional" || got.Conv.TranscriptPath != "/tmp/tr.jsonl" ||
		got.Conv.ACPSessionID != "acp-1" || !got.Conv.OMPTranscriptExpected || len(got.Conv.Segments) != 1 {
		t.Errorf("Conv mismatch: %+v", got.Conv)
	}
	if !got.Provider.FastMode || got.Provider.Cols != 120 || got.Provider.Rows != 40 || got.Provider.Turns != 3 ||
		got.Provider.Controls == nil || got.Provider.Goal == nil || got.Provider.Goal.Text != "ship it" {
		t.Errorf("Provider mismatch: %+v", got.Provider)
	}
	if !got.Restore.WasRunning || !got.Restore.Hint.Equal(earlyHint) {
		t.Errorf("Restore hint should use early staged hint: got=%+v want=%+v", got.Restore.Hint, earlyHint)
	}
	if got.Checkpoint == nil || got.Checkpoint.Seq != 7 || got.Checkpoint.Commit != "ccc" {
		t.Errorf("concurrent Checkpoint update lost: %+v", got.Checkpoint)
	}
	if got.Outbox.ForceFresh || got.Outbox.PendingHandoff != "handoff-1" {
		t.Errorf("Outbox mismatch: %+v", got.Outbox)
	}
	if run.Phase() != PhaseLive {
		t.Errorf("run.Phase() = %q, want live", run.Phase())
	}

	// Verify RunAckHandoff works in PhaseLive.
	if !s.RunAckHandoff(run, "handoff-1") {
		t.Fatal("RunAckHandoff in PhaseLive returned false")
	}
	if recAfterAck, _ := s.Get("s1"); recAfterAck.Outbox.PendingHandoff != "" {
		t.Errorf("PendingHandoff not cleared: %q", recAfterAck.Outbox.PendingHandoff)
	}

	// Case 2: Explicit nil clear via RunSetHint(r, nil) overrides non-nil AppliedHint!
	if err := s.Commit(func(tx *Tx) error {
		return tx.EndRun("s1", run, lease, EndRunOpts{ExitCode: i64Ptr(0)})
	}); err != nil {
		t.Fatalf("EndRun: %v", err)
	}
	var run2 *Run
	if err := s.Commit(func(tx *Tx) error {
		var err error
		run2, err = tx.BeginRun(lease, Definition{NodeID: "node-1", Agent: "agent-a"}, Place{Project: "/repo/wt1"}, ExecState{})
		return err
	}); err != nil {
		t.Fatalf("BeginRun 2: %v", err)
	}
	if ok, changed := s.RunSetHint(run2, earlyHint); !ok || !changed {
		t.Fatalf("RunSetHint set before clear: ok=%v changed=%v", ok, changed)
	}
	if ok, changed := s.RunSetHint(run2, nil); !ok || !changed {
		t.Fatalf("RunSetHint explicit nil clear: ok=%v changed=%v", ok, changed)
	}
	// Repeating nil clear is accepted but unchanged.
	if ok, changed := s.RunSetHint(run2, nil); !ok || changed {
		t.Fatalf("RunSetHint duplicate nil clear: ok=%v changed=%v, want true, false", ok, changed)
	}
	if err := s.Commit(func(tx *Tx) error {
		_, err := tx.CommitRun(lease, run2, CommitRunOpts{
			Def:         Definition{NodeID: "node-1", Agent: "agent-a"},
			Place:       Place{Project: "/repo/wt1"},
			AppliedHint: appliedHint, // MUST be overridden by explicit nil clear!
		})
		return err
	}); err != nil {
		t.Fatalf("CommitRun 2: %v", err)
	}
	rec2, _ := s.Get("s1")
	if rec2.Restore.Hint != nil {
		t.Fatalf("expected Restore.Hint == nil after explicit RunSetHint(nil), got %+v", rec2.Restore.Hint)
	}

	// Verify reload from disk matches committed state.
	reloaded := New("node-1", testLogger())
	if _, err := reloaded.Load(dir, "node-1"); err != nil {
		t.Fatalf("reload store: %v", err)
	}
	recReloaded, ok := reloaded.Get("s1")
	if !ok || recReloaded.Restore.Hint != nil || recReloaded.Checkpoint.Seq != 7 {
		t.Fatalf("reloaded mismatch: ok=%v rec=%+v", ok, recReloaded)
	}
}

func TestAbortRunLeavesRecordByteForByteIdentical(t *testing.T) {
	t.Parallel()

	s, _ := newTempStore(t, "node-1")

	// Subcase A: Existing committed record must remain byte-for-byte identical (I1).
	l1, err := s.AcquireLease(context.Background(), "s1", LeaseStart)
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	defer l1.Release()

	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if err := s.Commit(func(tx *Tx) error {
		_, err := tx.SeedRecord(l1, Record{
			ID:  "s1",
			Rev: 3,
			Def: Definition{
				NodeID:  "node-1",
				Agent:   "agent-a",
				Sandbox: "workspace-ssh",
			},
			Meta:  Meta{Name: "keep-me", AutoTitle: "auto", Title: "title", Rev: 2},
			Place: Place{Project: "/proj"},
			Conv:  Conversation{ConversationID: "conv-1", TranscriptPath: "/tr-1"},
			Provider: ProviderState{
				FastMode: false,
				Cols:     80,
				Rows:     24,
				Rev:      1,
			},
			Restore: RestorePolicy{
				WasRunning: false,
				Hint:       &resume.Hint{Argv: []string{"orig"}, Source: resume.SourceOSC7577, UpdatedAt: t0},
				Rev:        1,
			},
			Outbox:     Outbox{PendingHandoff: "keep-handoff"},
			Checkpoint: &TurnCheckpoint{Commit: "c1", Seq: 2, Captured: true},
		})
		return err
	}); err != nil {
		t.Fatalf("SeedRecord: %v", err)
	}

	beforeRec, ok := s.Get("s1")
	if !ok {
		t.Fatal("missing s1")
	}
	beforeBytes, err := json.Marshal(beforeRec)
	if err != nil {
		t.Fatalf("marshal beforeRec: %v", err)
	}

	var run *Run
	if err := s.Commit(func(tx *Tx) error {
		var err error
		run, err = tx.BeginRun(l1, Definition{NodeID: "node-1", Agent: "agent-b", Sandbox: "workspace"}, Place{Project: "/other"}, ExecState{RunID: "aaaa1111bbbb2222"})
		return err
	}); err != nil {
		t.Fatalf("BeginRun: %v", err)
	}

	// Stage every kind of Run* callback during PhaseStarting.
	if ok, _ := s.RunSetHint(run, &resume.Hint{Argv: []string{"mutated"}, UpdatedAt: t0}); !ok {
		t.Fatal("RunSetHint set failed")
	}
	if ok, _ := s.RunSetHint(run, nil); !ok {
		t.Fatal("RunSetHint clear failed")
	}
	if !s.RunReportProvider(run, ProviderUpdate{FastMode: boolPtr(true), Cols: u32Ptr(200), Turns: u64Ptr(99)}) {
		t.Fatal("RunReportProvider failed")
	}
	if ok, err := s.RunBindConversation(run, ConversationUpdate{ConversationID: strPtr("conv-bad"), TranscriptPath: strPtr("/bad")}); !ok || err != nil {
		t.Fatalf("RunBindConversation failed: ok=%v err=%v", ok, err)
	}
	if !s.RunSetAgentTitle(run, "bad-auto", "bad-title") {
		t.Fatal("RunSetAgentTitle failed")
	}
	if ok, err := s.RunSetExec(run, func(e *ExecState) { e.AgentPID = 9999; e.ExemptADBPorts = []int{5555} }); !ok || err != nil {
		t.Fatalf("RunSetExec failed: ok=%v err=%v", ok, err)
	}
	// RunAckHandoff must be rejected while PhaseStarting.
	if s.RunAckHandoff(run, "keep-handoff") {
		t.Fatal("RunAckHandoff should return false during PhaseStarting")
	}

	// Even BEFORE AbortRun, Record must already be untouched.
	midRec, _ := s.Get("s1")
	midBytes, err := json.Marshal(midRec)
	if err != nil {
		t.Fatalf("marshal midRec: %v", err)
	}
	if !bytes.Equal(beforeBytes, midBytes) {
		t.Fatalf("Record mutated during PhaseStarting!\nbefore: %s\nduring: %s", beforeBytes, midBytes)
	}

	// AbortRun deletes runs["s1"] and leaves Record byte-for-byte identical.
	if err := s.Commit(func(tx *Tx) error { return tx.AbortRun(l1, run) }); err != nil {
		t.Fatalf("AbortRun: %v", err)
	}
	if s.HasRun("s1") {
		t.Fatal("HasRun still true after AbortRun")
	}
	afterRec, ok := s.Get("s1")
	if !ok {
		t.Fatal("s1 missing after AbortRun")
	}
	afterBytes, err := json.Marshal(afterRec)
	if err != nil {
		t.Fatalf("marshal afterRec: %v", err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("Record changed after AbortRun!\nbefore: %s\nafter:  %s", beforeBytes, afterBytes)
	}

	// Subcase B: Brand-new session (no Record) aborted leaves zero Record and zero Run.
	l2, err := s.AcquireLease(context.Background(), "s-new", LeaseStart)
	if err != nil {
		t.Fatalf("AcquireLease s-new: %v", err)
	}
	defer l2.Release()
	var runNew *Run
	if err := s.Commit(func(tx *Tx) error {
		var err error
		runNew, err = tx.BeginRun(l2, Definition{NodeID: "node-1", Agent: "agent-a", Sandbox: "workspace"}, Place{Project: "/p"}, ExecState{})
		return err
	}); err != nil {
		t.Fatalf("BeginRun s-new: %v", err)
	}
	s.RunSetHint(runNew, &resume.Hint{Argv: []string{"x"}})
	s.RunReportProvider(runNew, ProviderUpdate{FastMode: boolPtr(true)})
	if err := s.Commit(func(tx *Tx) error { return tx.AbortRun(l2, runNew) }); err != nil {
		t.Fatalf("AbortRun s-new: %v", err)
	}
	if s.HasRecord("s-new") || s.HasRun("s-new") {
		t.Fatalf("aborted new session leaked state: hasRec=%v hasRun=%v", s.HasRecord("s-new"), s.HasRun("s-new"))
	}
}

// What a starting run last reports wins over the provider state it commits
// with, a report of zero included, whether it comes before the commit reads
// the run or while the commit is under way.
func TestStartingRunReportsOverrideCommittedProvider(t *testing.T) {
	t.Parallel()

	on := ProviderState{
		Controls: &protocol.AgentControls{Models: []string{"m1"}},
		Goal:     &protocol.GoalStatus{Status: "active", Text: "g"},
		FastMode: true, Cols: 80, Rows: 24, Turns: 3,
	}
	cleared := ProviderUpdate{SetGoal: true, FastMode: boolPtr(false), Turns: u64Ptr(0)}
	for _, tc := range []struct {
		name          string
		before, after []ProviderUpdate
	}{
		{name: "before the commit", before: []ProviderUpdate{cleared}},
		{name: "on then off before the commit", before: []ProviderUpdate{{FastMode: boolPtr(true), Turns: u64Ptr(9)}, cleared}},
		{name: "during the commit", after: []ProviderUpdate{cleared}},
		{name: "on before, off during", before: []ProviderUpdate{{FastMode: boolPtr(true)}}, after: []ProviderUpdate{cleared}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _ := newTempStore(t, "node-1")
			l, err := s.AcquireLease(t.Context(), "s1", LeaseStart)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Release()
			def := Definition{NodeID: "node-1", Agent: "agent-a", Sandbox: "workspace"}
			var run *Run
			if err := s.Commit(func(tx *Tx) error {
				var err error
				run, err = tx.BeginRun(l, def, Place{Project: "/p"}, ExecState{})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			report := func(upds []ProviderUpdate) {
				for _, upd := range upds {
					if !s.RunReportProvider(run, upd) {
						t.Error("the starting run's report was refused")
					}
				}
			}
			report(tc.before)
			if err := s.Commit(func(tx *Tx) error {
				_, err := tx.CommitRun(l, run, CommitRunOpts{Def: def, Place: Place{Project: "/p"}, Provider: on})
				report(tc.after)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			rec, ok := s.Get("s1")
			if !ok {
				t.Fatal("no record after the commit")
			}
			got := rec.Provider
			if got.FastMode || got.Turns != 0 || got.Goal != nil {
				t.Errorf("fast %v turns %d goal %v survived their clearing", got.FastMode, got.Turns, got.Goal)
			}
			if !proto.Equal(got.Controls, on.Controls) || got.Cols != 80 || got.Rows != 24 {
				t.Errorf("unreported fields changed: %+v", got)
			}
		})
	}
}

func TestStaleRunWitnessRejectedAfterAbortAndEnd(t *testing.T) {
	t.Parallel()

	s, _ := newTempStore(t, "node-1")

	assertStaleRejected := func(label string, stale *Run) {
		t.Helper()
		if ok, changed := s.RunSetHint(stale, &resume.Hint{Argv: []string{"stale"}}); ok || changed {
			t.Errorf("%s: RunSetHint accepted stale run", label)
		}
		if s.RunReportProvider(stale, ProviderUpdate{FastMode: boolPtr(true)}) {
			t.Errorf("%s: RunReportProvider accepted stale run", label)
		}
		if ok, err := s.RunBindConversation(stale, ConversationUpdate{ConversationID: strPtr("stale")}); ok || err != nil {
			t.Errorf("%s: RunBindConversation accepted stale run: ok=%v err=%v", label, ok, err)
		}
		if s.RunSetAgentTitle(stale, "stale-auto", "stale-title") {
			t.Errorf("%s: RunSetAgentTitle accepted stale run", label)
		}
		if ok, err := s.RunSetExec(stale, func(e *ExecState) { e.AgentPID = 1 }); ok || err != nil {
			t.Errorf("%s: RunSetExec accepted stale run: ok=%v err=%v", label, ok, err)
		}
		if s.RunAckHandoff(stale, "") {
			t.Errorf("%s: RunAckHandoff accepted stale run", label)
		}
		if s.RunAttachSession(stale, nil) {
			t.Errorf("%s: RunAttachSession accepted stale run", label)
		}
		if s.MarkTransportLost(stale.SessionID(), stale) {
			t.Errorf("%s: MarkTransportLost accepted stale run", label)
		}
	}

	lease, err := s.AcquireLease(context.Background(), "s1", LeaseStart)
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	defer lease.Release()

	// 1. BeginRun -> AbortRun -> r1 is stale.
	var r1 *Run
	if err := s.Commit(func(tx *Tx) error {
		var err error
		r1, err = tx.BeginRun(lease, Definition{NodeID: "node-1", Agent: "agent-a"}, Place{Project: "/p"}, ExecState{})
		return err
	}); err != nil {
		t.Fatalf("BeginRun r1: %v", err)
	}
	if err := s.Commit(func(tx *Tx) error { return tx.AbortRun(lease, r1) }); err != nil {
		t.Fatalf("AbortRun r1: %v", err)
	}
	assertStaleRejected("after AbortRun (no active run)", r1)

	// 2. Start & Commit r2 -> r1 must still be rejected and not disturb r2.
	var r2 *Run
	if err := s.Commit(func(tx *Tx) error {
		var err error
		r2, err = tx.BeginRun(lease, Definition{NodeID: "node-1", Agent: "agent-a"}, Place{Project: "/p"}, ExecState{})
		if err != nil {
			return err
		}
		_, err = tx.CommitRun(lease, r2, CommitRunOpts{
			Def:   Definition{NodeID: "node-1", Agent: "agent-a"},
			Place: Place{Project: "/p"},
			Conv:  Conversation{ConversationID: "conv-live"},
		})
		return err
	}); err != nil {
		t.Fatalf("BeginRun+CommitRun r2: %v", err)
	}
	assertStaleRejected("r1 while r2 is live", r1)

	// 3. EndRun r2 -> r2 is stale.
	if err := s.Commit(func(tx *Tx) error {
		return tx.EndRun("s1", r2, lease, EndRunOpts{ExitCode: i64Ptr(0)})
	}); err != nil {
		t.Fatalf("EndRun r2: %v", err)
	}
	assertStaleRejected("after EndRun r2", r2)

	// 4. Start r3 and ensure EndRun with stale r2 witness is a safe no-op that does NOT kill r3.
	var r3 *Run
	if err := s.Commit(func(tx *Tx) error {
		var err error
		r3, err = tx.BeginRun(lease, Definition{NodeID: "node-1", Agent: "agent-a"}, Place{Project: "/p"}, ExecState{})
		return err
	}); err != nil {
		t.Fatalf("BeginRun r3: %v", err)
	}
	if err := s.Commit(func(tx *Tx) error {
		return tx.EndRun("s1", r2, nil, EndRunOpts{ExitCode: i64Ptr(99)})
	}); err != nil {
		t.Fatalf("stale EndRun r2: %v", err)
	}
	if cur, ok := s.Run("s1"); !ok || cur != r3 {
		t.Fatalf("stale EndRun clobbered active r3: ok=%v cur==r3:%v", ok, cur == r3)
	}
	rec, _ := s.Get("s1")
	if rec.Last.ExitCode == nil || *rec.Last.ExitCode != 0 {
		t.Fatalf("stale EndRun overwrote ExitCode: %v", rec.Last.ExitCode)
	}
}

func TestCOWCommitFailingDiskWriteLeavesMemoryUnchanged(t *testing.T) {
	t.Parallel()

	s, dir := newTempStore(t, "node-1")

	l1, err := s.AcquireLease(context.Background(), "s1", LeaseStart)
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	var liveRun *Run
	if err := s.Commit(func(tx *Tx) error {
		var err error
		liveRun, err = tx.BeginRun(l1, Definition{NodeID: "node-1", Agent: "agent-a"}, Place{Project: "/p1"}, ExecState{RunID: "1111222233334444"})
		if err != nil {
			return err
		}
		_, err = tx.CommitRun(l1, liveRun, CommitRunOpts{
			Def:         Definition{NodeID: "node-1", Agent: "agent-a", Sandbox: "workspace-ssh"},
			InitialMeta: Meta{Name: "initial"},
			Place:       Place{Project: "/p1"},
			Conv:        Conversation{ConversationID: "c1", TranscriptPath: "/t1"},
			Exec:        ExecState{RunID: "1111222233334444", AgentPID: 100},
		})
		return err
	}); err != nil {
		t.Fatalf("initial CommitRun: %v", err)
	}

	snapJSON := func() []byte {
		t.Helper()
		recs, runs := s.SnapshotClone()
		b, err := marshalFileV2("node-1", recs, runs)
		if err != nil {
			t.Fatalf("marshal snapshot: %v", err)
		}
		return b
	}
	before := snapJSON()

	diskErr := errors.New("injected ENOSPC")
	s.SetWriteFunc(func(path string, data []byte) error {
		return diskErr
	})

	// Every Commit mutation must return diskErr and leave memory 100% unchanged (I4).
	if _, err := s.SetName("s1", "should-not-stick"); !errors.Is(err, diskErr) {
		t.Fatalf("SetName: got err=%v, want %v", err, diskErr)
	}
	if err := s.Commit(func(tx *Tx) error {
		_, err := tx.Move(l1, MoveOpts{Place: Place{Project: "/p2", PromotionToken: "prm_fail"}})
		return err
	}); !errors.Is(err, diskErr) {
		t.Fatalf("Move: got err=%v, want %v", err, diskErr)
	}
	if err := s.Commit(func(tx *Tx) error {
		_, err := tx.CommitSwitch(l1, SwitchOpts{
			Def:  Definition{NodeID: "node-1", Agent: "agent-b"},
			Conv: Conversation{ConversationID: "c2"},
		})
		return err
	}); !errors.Is(err, diskErr) {
		t.Fatalf("CommitSwitch: got err=%v, want %v", err, diskErr)
	}
	if ok, err := s.RunSetExec(liveRun, func(e *ExecState) { e.AgentPID = 999 }); ok || !errors.Is(err, diskErr) {
		t.Fatalf("RunSetExec: ok=%v err=%v, want false, %v", ok, err, diskErr)
	}
	if _, err := s.RunBindConversation(liveRun, ConversationUpdate{ConversationID: strPtr("c-fail")}); !errors.Is(err, diskErr) {
		t.Fatalf("RunBindConversation live: err=%v, want %v", err, diskErr)
	}
	if err := s.Commit(func(tx *Tx) error { return tx.EndRun("s1", liveRun, l1, EndRunOpts{ExitCode: i64Ptr(1)}) }); !errors.Is(err, diskErr) {
		t.Fatalf("EndRun: err=%v, want %v", err, diskErr)
	}
	if err := s.Commit(func(tx *Tx) error { return tx.DeleteSession(l1) }); !errors.Is(err, diskErr) {
		t.Fatalf("DeleteSession: err=%v, want %v", err, diskErr)
	}

	l2, err := s.AcquireLease(context.Background(), "s2", LeaseStart)
	if err != nil {
		t.Fatalf("AcquireLease s2: %v", err)
	}
	if err := s.Commit(func(tx *Tx) error {
		_, err := tx.BeginRun(l2, Definition{NodeID: "node-1", Agent: "agent-b"}, Place{Project: "/p2"}, ExecState{})
		return err
	}); !errors.Is(err, diskErr) {
		t.Fatalf("BeginRun s2: err=%v, want %v", err, diskErr)
	}
	l2.Release()

	afterFail := snapJSON()
	if !bytes.Equal(before, afterFail) {
		t.Fatalf("in-memory snapshot changed after failed disk writes!\nbefore:\n%s\nafter:\n%s", before, afterFail)
	}
	if cur, ok := s.Run("s1"); !ok || cur != liveRun {
		t.Fatalf("liveRun pointer changed after failed commits")
	}

	// Restore working disk writer -> subsequent Commit succeeds and persists cleanly.
	s.SetWriteFunc(nil)
	if _, err := s.SetName("s1", "after-recovery"); err != nil {
		t.Fatalf("SetName after recovery: %v", err)
	}
	l1.Release()

	reloaded := New("node-1", testLogger())
	if _, err := reloaded.Load(dir, "node-1"); err != nil {
		t.Fatalf("reload after recovery: %v", err)
	}
	rec, ok := reloaded.Get("s1")
	if !ok || rec.Meta.Name != "after-recovery" {
		t.Fatalf("reloaded s1 mismatch: ok=%v rec=%+v", ok, rec)
	}
	if reloaded.HasRecord("s2") || reloaded.HasRun("s2") {
		t.Fatal("failed BeginRun s2 leaked onto disk")
	}
}

func TestReaderSandboxLookupAndFailClosed(t *testing.T) {
	t.Parallel()

	s, _ := newTempStore(t, "node-1")
	r := s.Reader()

	// Empty session ID -> ("", true).
	if mode, known := r.Sandbox(""); mode != "" || !known {
		t.Fatalf("Sandbox(\"\") = (%q, %v), want (\"\", true)", mode, known)
	}

	// Unknown non-empty ID -> ("", false) (fail-closed I8).
	if mode, known := r.Sandbox("unknown-id"); mode != "" || known {
		t.Fatalf("Sandbox(unknown) = (%q, %v), want (\"\", false)", mode, known)
	}

	// Starting Run with no committed Record -> checks runs[id].Launch.Sandbox.
	l1, err := s.AcquireLease(context.Background(), "s-only-run", LeaseStart)
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	var run1 *Run
	if err := s.Commit(func(tx *Tx) error {
		var err error
		run1, err = tx.BeginRun(l1, Definition{NodeID: "node-1", Agent: "agent-a", Sandbox: "workspace"}, Place{Project: "/p"}, ExecState{})
		return err
	}); err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if mode, known := r.Sandbox("s-only-run"); mode != "workspace" || !known {
		t.Fatalf("Sandbox(s-only-run) = (%q, %v), want (\"workspace\", true)", mode, known)
	}
	// After AbortRun with no Record, must return ("", false) again.
	if err := s.Commit(func(tx *Tx) error { return tx.AbortRun(l1, run1) }); err != nil {
		t.Fatalf("AbortRun: %v", err)
	}
	l1.Release()
	if mode, known := r.Sandbox("s-only-run"); mode != "" || known {
		t.Fatalf("Sandbox(s-only-run) after abort = (%q, %v), want (\"\", false)", mode, known)
	}

	// Committed Record ("workspace-ssh") + active Run ("workspace") -> Run wins first.
	l2, err := s.AcquireLease(context.Background(), "s-both", LeaseStart)
	if err != nil {
		t.Fatalf("AcquireLease s-both: %v", err)
	}
	if err := s.Commit(func(tx *Tx) error {
		_, err := tx.SeedRecord(l2, Record{
			ID:  "s-both",
			Def: Definition{NodeID: "node-1", Agent: "agent-a", Sandbox: "workspace-ssh"},
		})
		return err
	}); err != nil {
		t.Fatalf("SeedRecord: %v", err)
	}
	if mode, known := r.Sandbox("s-both"); mode != "workspace-ssh" || !known {
		t.Fatalf("Sandbox(s-both) record-only = (%q, %v), want (\"workspace-ssh\", true)", mode, known)
	}
	var run2 *Run
	if err := s.Commit(func(tx *Tx) error {
		var err error
		run2, err = tx.BeginRun(l2, Definition{NodeID: "node-1", Agent: "agent-a", Sandbox: "workspace"}, Place{Project: "/p"}, ExecState{})
		return err
	}); err != nil {
		t.Fatalf("BeginRun s-both: %v", err)
	}
	if mode, known := r.Sandbox("s-both"); mode != "workspace" || !known {
		t.Fatalf("Sandbox(s-both) with active run = (%q, %v), want (\"workspace\", true)", mode, known)
	}
	if err := s.Commit(func(tx *Tx) error { return tx.AbortRun(l2, run2) }); err != nil {
		t.Fatalf("AbortRun s-both: %v", err)
	}
	l2.Release()
	// Falls back to records[id].Def.Sandbox after Run is aborted.
	if mode, known := r.Sandbox("s-both"); mode != "workspace-ssh" || !known {
		t.Fatalf("Sandbox(s-both) after abort = (%q, %v), want (\"workspace-ssh\", true)", mode, known)
	}
}

func TestLoadAndMigrateV1FailClosedAndPreservation(t *testing.T) {
	t.Parallel()

	t.Run("fail-closed on corrupt, node mismatch, and unknown future version", func(t *testing.T) {
		t.Parallel()

		badV1Cases := []struct {
			name string
			body string
		}{
			{name: "empty", body: ""},
			{name: "corrupt json", body: "{not-json"},
			{name: "non-object", body: "[]"},
			{name: "node_id mismatch", body: `{"version":1,"node_id":"other-node","sessions":{}}`},
			{name: "future version 2", body: `{"version":2,"node_id":"node-1","sessions":{}}`},
			{name: "negative version", body: `{"version":-1,"node_id":"node-1","sessions":{}}`},
			{name: "null session entry", body: `{"version":1,"node_id":"node-1","sessions":{"s1":null}}`},
			{name: "bad info protojson", body: `{"version":1,"node_id":"node-1","sessions":{"s1":{"info":"not-obj"}}}`},
			{name: "bad request protojson", body: `{"version":1,"node_id":"node-1","sessions":{"s1":{"request":123}}}`},
		}
		for _, tc := range badV1Cases {
			t.Run("v1/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				v1Path := filepath.Join(dir, V1Filename)
				if err := os.WriteFile(v1Path, []byte(tc.body), 0o600); err != nil {
					t.Fatal(err)
				}
				s := New("node-1", testLogger())
				if _, err := s.Load(dir, "node-1"); err == nil {
					t.Fatalf("Load unexpectedly succeeded on %s", tc.name)
				}
				// Must not create sessions.v2.json on failure.
				if _, err := os.Stat(filepath.Join(dir, V2Filename)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("sessions.v2.json should not exist after failed migration")
				}
			})
		}

		badV2Cases := []struct {
			name string
			body string
		}{
			{name: "corrupt json", body: "{"},
			{name: "node_id mismatch", body: `{"version":2,"node_id":"other-node","records":{}}`},
			{name: "future version 3", body: `{"version":3,"node_id":"node-1","records":{}}`},
			{name: "wrong version 1", body: `{"version":1,"node_id":"node-1","records":{}}`},
			{name: "null record", body: `{"version":2,"node_id":"node-1","records":{"s1":null}}`},
		}
		for _, tc := range badV2Cases {
			t.Run("v2/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, V2Filename), []byte(tc.body), 0o600); err != nil {
					t.Fatal(err)
				}
				s := New("node-1", testLogger())
				if _, err := s.Load(dir, "node-1"); err == nil {
					t.Fatalf("Load unexpectedly succeeded on v2 %s", tc.name)
				}
			})
		}
	})

	t.Run("full v1 migration preserves fields, backups, runs, and legacy promotions", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		t0 := time.Date(2026, 4, 10, 8, 30, 0, 0, time.UTC)
		exitCode := int64(42)

		info1 := &protocol.SessionInfo{
			Id:             "s1",
			NodeId:         "node-1",
			Agent:          "agent-a",
			Profile:        "prof-1",
			AgentProtocol:  "acp",
			Headless:       true,
			Name:           "My Session",
			AutoTitle:      "Auto T",
			Title:          "Custom T",
			Project:        "/repo/wt1",
			Worktree:       &protocol.Worktree{Repo: "/repo", Path: "/repo/wt1", Branch: "feat/x"},
			ConversationId: "conv-1",
			Controls:       &protocol.AgentControls{Models: []string{"m1", "m2"}, FastMode: true},
			Goal:           &protocol.GoalStatus{Source: "agent-a", Status: "active", Text: "goal-1"},
			FastMode:       true,
			Cols:           100,
			Rows:           30,
			Turns:          7,
			StartedAt:      timestamppb.New(t0),
			LastMessage:    timestamppb.New(t0.Add(time.Minute)),
			ExitCode:       &exitCode,
			// Ephemeral UI fields that MUST be discarded on migration:
			State:         protocol.StateRunning,
			Busy:          true,
			Idle:          true,
			Status:        "working",
			StatusAt:      timestamppb.New(t0),
			Approval:      &protocol.Approval{Id: "ap-1"},
			Dialog:        &protocol.ScreenDialog{Id: "d-1", Text: "dlg"},
			AuthError:     &protocol.AuthError{Kind: "provider_auth", Summary: "err"},
			ProgramStatus: &protocol.ProgramStatus{State: "working", App: "p"},
			Tasks:         []*protocol.BackgroundTask{{Id: "t1"}},
			Caps:          7,
		}
		req1 := &protocol.OpenSession{
			NodeId:  "node-1",
			Agent:   "agent-a",
			Profile: "prof-1",
			Project: "/repo/wt1",
		}
		info1JSON, err := protoMarshal.Marshal(info1)
		if err != nil {
			t.Fatal(err)
		}
		req1JSON, err := protoMarshal.Marshal(req1)
		if err != nil {
			t.Fatal(err)
		}

		info2 := &protocol.SessionInfo{
			Id:      "s2",
			NodeId:  "ssh:remote-box",
			Agent:   "shell",
			Name:    "Shell Session",
			Project: "/repo/main",
		}
		req2 := &protocol.OpenSession{
			NodeId:  "ssh:remote-box",
			Agent:   "shell",
			Project: "/repo/main",
		}
		info2JSON, _ := protoMarshal.Marshal(info2)
		req2JSON, _ := protoMarshal.Marshal(req2)

		v1Payload := map[string]any{
			"version": 1,
			"node_id": "node-1",
			"sessions": map[string]any{
				"s1": map[string]any{
					"run_id":                  "abcdef0123456789",
					"codex_run_id":            "0123456789abcdef",
					"intent":                  "live",
					"agent_pid":               1337,
					"info":                    json.RawMessage(info1JSON),
					"request":                 json.RawMessage(req1JSON),
					"transcript_path":         "/var/tr/s1.jsonl",
					"acp_session_id":          "acp-sess-1",
					"acp":                     corewire.ACPMeta{Transport: "acphttp", ProtocolVersion: "v2", AgentSessionID: "acp-sess-1", Endpoint: "http://127.0.0.1:9999"},
					"acp_init":                json.RawMessage(`{"protocol":2}`),
					"parent_session":          "parent-0",
					"parent_node":             "node-0",
					"plugin_id":               "plug-1",
					"plugin_install_id":       9,
					"pinned_repo":             "/pinned/repo",
					"pinned_remote":           "upstream",
					"sandbox":                 "workspace",
					"segments":                []TranscriptSegment{{Agent: "agent-b", ConversationID: "seg-0", SwitchedAt: t0}},
					"pending_handoff":         "handoff-msg",
					"force_fresh":             true,
					"pending_promotion":       map[string]any{"repo": "/repo", "worktree_path": "/repo/wt1", "branch": "feat/x", "snapshot_prefix": "refs/mako/promote/s1", "phase": "made"},
					"turn_checkpoint":         map[string]any{"commit": "deadbeef", "captured": true, "seq": 0},
					"resume_hint":             &resume.Hint{Argv: []string{"sh", "-l"}, CWD: "/repo/wt1", Source: resume.SourceOSC7577, UpdatedAt: t0},
					"was_running":             true,
					"restored":                true,
					"work_dir":                "/repo/wt1",
					"omp_transcript_expected": true,
					"external_remote":         true,
					"exempt_adb_ports":        []int{5557, 5555, 5557},
				},
				"s2": map[string]any{
					"info":    json.RawMessage(info2JSON),
					"request": json.RawMessage(req2JSON),
					"sandbox": "workspace-ssh",
					"pending_promotion": map[string]any{
						"repo":          "/repo",
						"worktree_path": "/repo/other-wt",
						"branch":        "feat/other",
						"phase":         "intended",
					},
				},
			},
		}
		v1Bytes, err := json.MarshalIndent(v1Payload, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		v1Path := filepath.Join(dir, V1Filename)
		if err := os.WriteFile(v1Path, v1Bytes, 0o600); err != nil {
			t.Fatal(err)
		}

		s := New("node-1", testLogger())
		res, err := s.Load(dir, "node-1")
		if err != nil {
			t.Fatalf("Load migrating v1: %v", err)
		}
		if !res.Migrated {
			t.Fatal("expected Migrated=true")
		}

		// Legacy sessions.json must remain byte-for-byte untouched.
		afterV1, err := os.ReadFile(v1Path)
		if err != nil {
			t.Fatalf("read legacy sessions.json: %v", err)
		}
		if !bytes.Equal(v1Bytes, afterV1) {
			t.Fatal("legacy sessions.json was modified during migration")
		}

		// Verify .bak and .bak.sha256.
		wantSum := sha256.Sum256(v1Bytes)
		wantHex := hex.EncodeToString(wantSum[:])
		if res.BackupSHA256 != wantHex {
			t.Fatalf("BackupSHA256 = %q, want %q", res.BackupSHA256, wantHex)
		}
		bakBytes, err := os.ReadFile(res.BackupPath)
		if err != nil || !bytes.Equal(bakBytes, v1Bytes) {
			t.Fatalf("backup file mismatch: err=%v equal=%v", err, bytes.Equal(bakBytes, v1Bytes))
		}
		shaBytes, err := os.ReadFile(res.BackupPath + ".sha256")
		if err != nil || string(shaBytes) != wantHex+"  "+V1Filename+"\n" {
			t.Fatalf("sha256 file mismatch: err=%v got=%q", err, string(shaBytes))
		}

		// Verify s1 record fields 100% preserved.
		r1, ok := s.Get("s1")
		if !ok {
			t.Fatal("missing migrated s1")
		}
		if r1.Def.Sandbox != "workspace" || !r1.Def.ExternalRemote ||
			r1.Def.PinnedRepo == nil || *r1.Def.PinnedRepo != "/pinned/repo" ||
			r1.Def.PinnedRemote == nil || *r1.Def.PinnedRemote != "upstream" ||
			r1.Def.ParentID != "parent-0" || r1.Def.PluginID != "plug-1" || r1.Def.PluginInstallID != 9 {
			t.Errorf("Def mismatch: %+v", r1.Def)
		}
		if r1.Meta.Name != "My Session" || r1.Meta.AutoTitle != "Auto T" || r1.Meta.Title != "Custom T" {
			t.Errorf("Meta mismatch: %+v", r1.Meta)
		}
		if r1.Conv.ConversationID != "conv-1" || r1.Conv.TranscriptPath != "/var/tr/s1.jsonl" ||
			r1.Conv.ACPSessionID != "acp-sess-1" || !r1.Conv.OMPTranscriptExpected || len(r1.Conv.Segments) != 1 {
			t.Errorf("Conv mismatch: %+v", r1.Conv)
		}
		if !proto.Equal(r1.Provider.Controls, info1.Controls) || !proto.Equal(r1.Provider.Goal, info1.Goal) ||
			!r1.Provider.FastMode || r1.Provider.Cols != 100 || r1.Provider.Rows != 30 || r1.Provider.Turns != 7 {
			t.Errorf("Provider mismatch: %+v", r1.Provider)
		}
		if !r1.Restore.WasRunning || !r1.Restore.Restored || r1.Restore.WorkDir != "/repo/wt1" || r1.Restore.Hint == nil {
			t.Errorf("Restore mismatch: %+v", r1.Restore)
		}
		if r1.Checkpoint == nil || r1.Checkpoint.Commit != "deadbeef" || r1.Checkpoint.Seq != 1 {
			t.Errorf("Checkpoint mismatch (seq 0 should normalize to 1): %+v", r1.Checkpoint)
		}
		if r1.Last.ExitCode == nil || *r1.Last.ExitCode != 42 {
			t.Errorf("Last.ExitCode mismatch: %+v", r1.Last)
		}

		// Ephemeral UI fields must be completely absent from SynthesizeStoppedInfo.
		assertNoEphemeralUI(t, SynthesizeStoppedInfo(r1, "node-1"))

		// Intent != "" converted into Runs["s1"].
		rp1, ok := s.RunPersist("s1")
		if !ok {
			t.Fatal("missing migrated Run for s1")
		}
		if rp1.Phase != PhaseLive || rp1.Exec.RunID != "abcdef0123456789" || rp1.Exec.CodexRunID != "0123456789abcdef" ||
			rp1.Exec.AgentPID != 1337 || rp1.Exec.ACP == nil || rp1.Exec.ACP.Endpoint != "http://127.0.0.1:9999" ||
			!slices.Equal(rp1.Exec.ExemptADBPorts, []int{5555, 5557}) {
			t.Errorf("RunPersist s1 mismatch: %+v", rp1)
		}
		if s.HasRun("s2") {
			t.Fatal("s2 had empty Intent and should not have a Run")
		}

		// s2 preserves SSH node ID and Sandbox.
		r2, ok := s.Get("s2")
		if !ok || r2.Def.NodeID != "ssh:remote-box" || r2.Def.Sandbox != "workspace-ssh" {
			t.Fatalf("s2 mismatch: ok=%v def=%+v", ok, r2.Def)
		}

		// LegacyPromotions lifted deterministically (sorted by session ID).
		if len(res.LegacyPromotions) != 2 {
			t.Fatalf("LegacyPromotions len = %d, want 2", len(res.LegacyPromotions))
		}
		if res.LegacyPromotions[0].SessionID != "s1" || !res.LegacyPromotions[0].MatchedPlace || res.LegacyPromotions[0].Branch != "feat/x" {
			t.Errorf("LegacyPromotions[0] mismatch: %+v", res.LegacyPromotions[0])
		}
		if res.LegacyPromotions[1].SessionID != "s2" || res.LegacyPromotions[1].MatchedPlace || res.LegacyPromotions[1].Branch != "feat/other" {
			t.Errorf("LegacyPromotions[1] mismatch: %+v", res.LegacyPromotions[1])
		}

		// Second Load reads sessions.v2.json directly with Migrated == false.
		sReload := New("node-1", testLogger())
		res2, err := sReload.Load(dir, "node-1")
		if err != nil {
			t.Fatalf("second Load: %v", err)
		}
		if res2.Migrated {
			t.Fatal("expected second Load to read sessions.v2.json without migrating")
		}
		if sReload.RecordCount() != 2 || !sReload.HasRun("s1") {
			t.Fatalf("reloaded store count=%d hasRun(s1)=%v", sReload.RecordCount(), sReload.HasRun("s1"))
		}
	})
}

func TestReaderQueriesAndCaptureShutdown(t *testing.T) {
	t.Parallel()

	s, _ := newTempStore(t, "node-1")

	// Seed two records: s1 (stopped, WasRunning=true, Request!=nil) and s2 (live with ADB ports).
	l1, _ := s.AcquireLease(context.Background(), "s1", LeaseStart)
	l2, _ := s.AcquireLease(context.Background(), "s2", LeaseStart)
	if err := s.Commit(func(tx *Tx) error {
		if _, err := tx.SeedRecord(l1, Record{
			ID:      "s1",
			Rev:     4,
			Def:     Definition{NodeID: "node-1", Agent: "shell", Request: &protocol.OpenSession{Agent: "shell"}},
			Conv:    Conversation{ConversationID: "conv-1"},
			Restore: RestorePolicy{WasRunning: true},
		}); err != nil {
			return err
		}
		r2, err := tx.BeginRun(l2, Definition{NodeID: "node-1", Agent: "agent-a"}, Place{Project: "/p"}, ExecState{ExemptADBPorts: []int{5556, 5555, 5556}})
		if err != nil {
			return err
		}
		_, err = tx.CommitRun(l2, r2, CommitRunOpts{
			Def:   Definition{NodeID: "node-1", Agent: "agent-a", Request: &protocol.OpenSession{Agent: "agent-a"}},
			Place: Place{Project: "/p"},
			Conv:  Conversation{ConversationID: "conv-2"},
			Exec:  ExecState{ExemptADBPorts: []int{5556, 5555, 5556}},
		})
		return err
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	l1.Release()
	l2.Release()

	// RestoreTickets includes only s1 (s2 already has an active Run).
	tickets := s.RestoreTickets()
	if len(tickets) != 1 || tickets[0] != (RestoreTicket{SessionID: "s1", ExpectedRev: 4}) {
		t.Fatalf("RestoreTickets = %+v", tickets)
	}

	// ClaimedConversations excludes self.
	claimed := s.ClaimedConversations("s1")
	if claimed["conv-1"] || !claimed["conv-2"] {
		t.Fatalf("ClaimedConversations(s1) = %+v", claimed)
	}

	// ReservedADBPorts and ExemptADBPortsFor.
	if ports := s.ExemptADBPortsFor("s2"); !slices.Equal(ports, []int{5555, 5556}) {
		t.Fatalf("ExemptADBPortsFor(s2) = %v", ports)
	}
	reserved := s.ReservedADBPorts("s1")
	if !reserved[5555] || !reserved[5556] || len(reserved) != 2 {
		t.Fatalf("ReservedADBPorts(s1) = %v", reserved)
	}
	if len(s.ReservedADBPorts("s2")) != 0 {
		t.Fatalf("ReservedADBPorts(s2) should exclude s2 itself")
	}

	// CaptureShutdown MUST skip stopped (no Run) and PhaseStarting sessions (Invariant I1),
	// update PhaseLive sessions while not shutting down, and be a no-op after BeginShutdown.
	h := &resume.Hint{Argv: []string{"shell-cmd"}, Source: resume.SourceOSC7577}
	// s1 has no active Run (stopped): CaptureShutdown must skip it.
	s.CaptureShutdown([]ShutdownSnapshot{
		{SessionID: "s1", IsShell: true, RestoreCfg: true, Hint: h},
	})
	if rec, _ := s.Get("s1"); rec.Restore.Hint != nil {
		t.Fatalf("CaptureShutdown mutated stopped session s1 without PhaseLive run: %+v", rec.Restore)
	}
	// s1 with a PhaseStarting Run: CaptureShutdown must still skip it (I1).
	l1Start, _ := s.AcquireLease(context.Background(), "s1", LeaseStart)
	var r1Start *Run
	if err := s.Commit(func(tx *Tx) error {
		var err error
		r1Start, err = tx.BeginRun(l1Start, Definition{NodeID: "node-1", Agent: "shell"}, Place{Project: "/p"}, ExecState{})
		return err
	}); err != nil {
		t.Fatalf("BeginRun(s1): %v", err)
	}
	s.CaptureShutdown([]ShutdownSnapshot{
		{SessionID: "s1", IsShell: true, RestoreCfg: true, Hint: h},
	})
	if rec, _ := s.Get("s1"); rec.Restore.Hint != nil {
		t.Fatalf("CaptureShutdown mutated PhaseStarting session s1: %+v", rec.Restore)
	}
	if err := s.Commit(func(tx *Tx) error { return tx.AbortRun(l1Start, r1Start) }); err != nil {
		t.Fatalf("AbortRun(s1): %v", err)
	}
	l1Start.Release()

	// s2 is PhaseLive: CaptureShutdown updates its shell hint while not shutting down.
	s.CaptureShutdown([]ShutdownSnapshot{
		{SessionID: "s2", IsShell: true, RestoreCfg: true, Hint: h},
	})
	if rec, _ := s.Get("s2"); !rec.Restore.Hint.Equal(h) {
		t.Fatalf("CaptureShutdown did not save hint for PhaseLive s2: %+v", rec.Restore)
	}

	s.BeginShutdown()
	s.CaptureShutdown([]ShutdownSnapshot{
		{SessionID: "s2", IsShell: true, RestoreCfg: true, Hint: &resume.Hint{Argv: []string{"ignored"}}},
	})
	if rec, _ := s.Get("s2"); !rec.Restore.Hint.Equal(h) {
		t.Fatalf("CaptureShutdown mutated hint after BeginShutdown: %+v", rec.Restore)
	}

	// Concurrent Readers under race detector.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				_ = s.AllRecords()
				_ = s.AllRuns()
				_, _ = s.Info("s1", nil)
				_, _ = s.Sandbox("s2")
			}
		}()
	}
	wg.Wait()
}

func TestCachedMarshalConsistencyAndNoOpRunSetExec(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	nodeID := `node-"special"\<1>&日本語`
	s := New(nodeID, testLogger())
	if _, err := s.Load(dir, nodeID); err != nil {
		t.Fatalf("Load: %v", err)
	}

	var writes atomic.Int32
	var failNext atomic.Bool
	s.SetWriteFunc(func(path string, data []byte) error {
		if failNext.Load() {
			return errors.New("injected disk failure")
		}
		writes.Add(1)
		return os.WriteFile(path, data, 0o600)
	})

	verifyDiskMatchesMemory := func(label string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, V2Filename))
		if err != nil {
			t.Fatalf("%s: read v2: %v", label, err)
		}
		parsed, err := ParseFileV2(raw, nodeID)
		if err != nil {
			t.Fatalf("%s: ParseFileV2: %v\nraw=%s", label, err, raw)
		}
		wantRecs, wantRuns := s.SnapshotClone()
		wantBytes, err := marshalFileV2(nodeID, wantRecs, wantRuns)
		if err != nil {
			t.Fatalf("%s: direct marshalFileV2: %v", label, err)
		}
		wantParsed, err := ParseFileV2(wantBytes, nodeID)
		if err != nil {
			t.Fatalf("%s: parse direct marshal: %v", label, err)
		}
		if len(parsed.Records) != len(wantParsed.Records) || len(parsed.Runs) != len(wantParsed.Runs) {
			t.Fatalf("%s: count mismatch disk=(%d recs,%d runs) want=(%d recs,%d runs)",
				label, len(parsed.Records), len(parsed.Runs), len(wantParsed.Records), len(wantParsed.Runs))
		}
		for id, wr := range wantParsed.Records {
			gr, ok := parsed.Records[id]
			if !ok {
				t.Fatalf("%s: missing record %q on disk", label, id)
			}
			gb, _ := json.Marshal(gr)
			wb, _ := json.Marshal(wr)
			if !bytes.Equal(gb, wb) {
				t.Fatalf("%s: record %q mismatch\ndisk: %s\nwant: %s", label, id, gb, wb)
			}
		}
		for id, wr := range wantParsed.Runs {
			gr, ok := parsed.Runs[id]
			if !ok {
				t.Fatalf("%s: missing run %q on disk", label, id)
			}
			gb, _ := json.Marshal(gr)
			wb, _ := json.Marshal(wr)
			if !bytes.Equal(gb, wb) {
				t.Fatalf("%s: run %q mismatch\ndisk: %s\nwant: %s", label, id, gb, wb)
			}
		}
	}

	ids := []string{"sess-a", `sess-"b"\`, "sess-日本語"}
	runs := map[string]*Run{}
	for i, id := range ids {
		lease, err := s.AcquireLease(context.Background(), id, LeaseStart)
		if err != nil {
			t.Fatal(err)
		}
		var run *Run
		if err := s.Commit(func(tx *Tx) error {
			var err error
			run, err = tx.BeginRun(lease, Definition{
				NodeID:  nodeID,
				Agent:   "codex",
				Sandbox: "workspace",
				Request: &protocol.OpenSession{Agent: "codex", Project: "/repo/" + id, NodeId: nodeID},
			}, Place{Project: "/repo/" + id, ExtraDirs: []string{"/extra"}}, ExecState{RunID: fmt.Sprintf("run-%d", i)})
			if err != nil {
				return err
			}
			_, err = tx.CommitRun(lease, run, CommitRunOpts{
				Def: Definition{
					NodeID:  nodeID,
					Agent:   "codex",
					Sandbox: "workspace",
					Request: &protocol.OpenSession{Agent: "codex", Project: "/repo/" + id, NodeId: nodeID},
				},
				InitialMeta: Meta{Name: fmt.Sprintf("Session %d", i)},
				Place:       Place{Project: "/repo/" + id, Worktree: &protocol.Worktree{Repo: "/repo", Path: "/repo/" + id, Branch: "main"}},
				Provider: ProviderState{
					Controls: &protocol.AgentControls{
						Models: []string{"gpt-5", "gpt-5-mini"},
						ModelCatalog: []*protocol.AgentModel{
							{Id: "gpt-5", Name: "GPT-5"},
						},
					},
					FastMode: true,
				},
				Exec: ExecState{RunID: fmt.Sprintf("run-%d", i), CodexOverrides: json.RawMessage(`{"model":"gpt-5"}`)},
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		lease.Release()
		runs[id] = run
	}
	verifyDiskMatchesMemory("after seed")

	// No-op RunSetExec on an already-persisted Run must skip disk write completely.
	beforeWrites := writes.Load()
	if ok, err := s.RunSetExec(runs["sess-a"], func(ex *ExecState) {
		ex.CodexOverrides = json.RawMessage(`{"model":"gpt-5"}`)
	}); !ok || err != nil {
		t.Fatalf("no-op RunSetExec: ok=%v err=%v", ok, err)
	}
	if writes.Load() != beforeWrites {
		t.Fatalf("no-op RunSetExec wrote to disk (%d -> %d)", beforeWrites, writes.Load())
	}

	// Real RunSetExec update writes to disk and updates run cache cleanly.
	if ok, err := s.RunSetExec(runs["sess-a"], func(ex *ExecState) {
		ex.CodexOverrides = json.RawMessage(`{"model":"gpt-5-mini"}`)
	}); !ok || err != nil {
		t.Fatalf("changed RunSetExec: ok=%v err=%v", ok, err)
	}
	if writes.Load() != beforeWrites+1 {
		t.Fatalf("changed RunSetExec did not write once (%d -> %d)", beforeWrites, writes.Load())
	}
	verifyDiskMatchesMemory("after changed RunSetExec")

	// Failed Commit must not corrupt memory or poison the JSON cache.
	failNext.Store(true)
	if _, err := s.SetName("sess-a", "failed-name"); err == nil {
		t.Fatal("expected injected failure")
	}
	failNext.Store(false)
	if _, err := s.SetName(`sess-"b"\`, "updated-b"); err != nil {
		t.Fatalf("SetName after failed commit: %v", err)
	}
	verifyDiskMatchesMemory("after failed commit + next commit")

	// Concurrent SetCheckpoint during Commit disk write must NOT be lost due to
	// pre-merge pointer caching when Flush runs afterward.
	var injectedOnce atomic.Bool
	cpDone := make(chan struct{})
	s.SetWriteFunc(func(path string, data []byte) error {
		if injectedOnce.CompareAndSwap(false, true) {
			beforeGen := s.StagedGen()
			go func() {
				defer close(cpDone)
				if !s.SetCheckpoint("sess-a", TurnCheckpoint{Commit: "abc123", Seq: 9, Captured: true}) {
					t.Error("concurrent SetCheckpoint returned false")
				}
			}()
			for s.StagedGen() == beforeGen {
				time.Sleep(time.Millisecond)
			}
		}
		writes.Add(1)
		return os.WriteFile(path, data, 0o600)
	})
	if _, err := s.SetName("sess-a", "renamed-with-concurrent-cp"); err != nil {
		t.Fatalf("SetName with concurrent checkpoint: %v", err)
	}
	<-cpDone
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush after concurrent checkpoint: %v", err)
	}
	verifyDiskMatchesMemory("after concurrent checkpoint merge + flush")

	// External Update mutating a record in place must still invalidate cache via externalUpdateGen.
	s.Update(func(records map[string]*Record) bool {
		records["sess-a"].Meta.Title = "via-external-update"
		return true
	})
	verifyDiskMatchesMemory("after external Update in-place mutation")

	// ReattachRun marks run unpersisted so an empty RunSetExec persists it.
	rp := runs["sess-a"].Persist()
	reattached := s.ReattachRun("sess-a", rp, nil)
	beforeWrites = writes.Load()
	if ok, err := s.RunSetExec(reattached, func(*ExecState) {}); !ok || err != nil {
		t.Fatalf("RunSetExec after ReattachRun: ok=%v err=%v", ok, err)
	}
	if writes.Load() != beforeWrites+1 {
		t.Fatalf("RunSetExec after ReattachRun skipped disk write (%d -> %d)", beforeWrites, writes.Load())
	}
	verifyDiskMatchesMemory("after ReattachRun persist")
}

func TestCOWReadSnapshotsRaceAndIsolation(t *testing.T) {
	t.Parallel()

	s, _ := newTempStore(t, "node-cow")
	for i := range 20 {
		id := fmt.Sprintf("s-%02d", i)
		lease, err := s.AcquireLease(context.Background(), id, LeaseStart)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Commit(func(tx *Tx) error {
			_, err := tx.SeedRecord(lease, Record{
				ID:    id,
				Def:   Definition{NodeID: "node-cow", Agent: "claude", Request: &protocol.OpenSession{Agent: "claude", Project: "/p/" + id}},
				Meta:  Meta{Name: "initial-" + id},
				Place: Place{Project: "/p/" + id},
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		lease.Release()
	}

	// Mutating the slice returned by AllRecords must not corrupt the cached sorted slice.
	recs := s.AllRecords()
	if len(recs) != 20 || recs[0].ID != "s-00" || recs[19].ID != "s-19" {
		t.Fatalf("unexpected initial AllRecords: len=%d", len(recs))
	}
	firstSnap := recs[0]
	recs[0] = nil
	recs2 := s.AllRecords()
	if recs2[0] == nil || recs2[0].ID != "s-00" {
		t.Fatal("mutating returned AllRecords slice corrupted Store cache")
	}

	// Updating s-00 must not mutate the previously returned snapshot pointer.
	if _, err := s.SetName("s-00", "renamed-s-00"); err != nil {
		t.Fatal(err)
	}
	if firstSnap.Meta.Name != "initial-s-00" {
		t.Fatalf("earlier COW snapshot mutated: got %q, want initial-s-00", firstSnap.Meta.Name)
	}
	latest, ok := s.Get("s-00")
	if !ok || latest.Meta.Name != "renamed-s-00" {
		t.Fatalf("latest Get(s-00) = %+v, ok=%v", latest, ok)
	}

	// Hammer concurrent readers and writers under -race.
	var wg sync.WaitGroup
	for r := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 50 {
				id := fmt.Sprintf("s-%02d", (worker+i)%20)
				if rec, ok := s.Get(id); ok {
					_ = SynthesizeStoppedInfo(rec, "node-cow")
				}
				all := s.AllRecords()
				for j := 1; j < len(all); j++ {
					if all[j-1].ID >= all[j].ID {
						t.Errorf("AllRecords not strictly sorted: %q >= %q", all[j-1].ID, all[j].ID)
						return
					}
				}
				_, _ = s.Info(id, nil)
			}
		}(r)
	}
	for w := range 2 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 25 {
				id := fmt.Sprintf("s-%02d", (worker*10+i)%20)
				_, _ = s.SetName(id, fmt.Sprintf("w%d-n%d", worker, i))
				s.SetCheckpoint(id, TurnCheckpoint{Commit: fmt.Sprintf("c%d", i), Seq: uint64(i + 1), Captured: true})
			}
		}(w)
	}
	wg.Wait()
}

func makeBenchStore(b *testing.B, n int) *Store {
	b.Helper()
	dir := b.TempDir()
	s := New("node-bench", testLogger())
	if _, err := s.Load(dir, "node-bench"); err != nil {
		b.Fatal(err)
	}
	// Use a no-op writeFn to isolate serialization + store overhead from OS fsync latency.
	s.SetWriteFunc(func(string, []byte) error { return nil })
	catalog := make([]*protocol.AgentModel, 12)
	for i := range catalog {
		catalog[i] = &protocol.AgentModel{
			Id:      fmt.Sprintf("model-%02d", i),
			Name:    fmt.Sprintf("Model Display Name %02d", i),
			Efforts: []string{"low", "medium", "high"},
		}
	}
	for i := range n {
		id := fmt.Sprintf("sess-%03d", i)
		lease, err := s.AcquireLease(context.Background(), id, LeaseStart)
		if err != nil {
			b.Fatal(err)
		}
		if err := s.Commit(func(tx *Tx) error {
			run, err := tx.BeginRun(lease, Definition{
				NodeID:  "node-bench",
				Agent:   "codex",
				Sandbox: "workspace",
				Request: &protocol.OpenSession{
					Agent:   "codex",
					Project: "/Users/dev/work/project-" + id,
					NodeId:  "node-bench",
					Worktree: &protocol.Worktree{
						Repo:   "/Users/dev/work/repo",
						Path:   "/Users/dev/work/project-" + id,
						Branch: "feat/" + id,
					},
				},
			}, Place{Project: "/Users/dev/work/project-" + id}, ExecState{RunID: "run-" + id})
			if err != nil {
				return err
			}
			_, err = tx.CommitRun(lease, run, CommitRunOpts{
				Def: Definition{
					NodeID:  "node-bench",
					Agent:   "codex",
					Sandbox: "workspace",
					Request: &protocol.OpenSession{
						Agent:   "codex",
						Project: "/Users/dev/work/project-" + id,
						NodeId:  "node-bench",
					},
				},
				InitialMeta: Meta{Name: "Session " + id},
				Place: Place{
					Project:  "/Users/dev/work/project-" + id,
					Worktree: &protocol.Worktree{Repo: "/Users/dev/work/repo", Path: "/Users/dev/work/project-" + id, Branch: "feat/" + id},
				},
				Provider: ProviderState{
					Controls: &protocol.AgentControls{
						Modes:        []string{"default", "auto", "plan"},
						Models:       []string{"model-00", "model-01"},
						ModelCatalog: catalog,
					},
					Goal:     &protocol.GoalStatus{Text: "Optimize memory allocations"},
					FastMode: true,
					Turns:    10,
				},
				Exec: ExecState{RunID: "run-" + id},
			})
			return err
		}); err != nil {
			b.Fatal(err)
		}
		lease.Release()
	}
	return s
}

func BenchmarkReaderAllRecords50(b *testing.B) {
	s := makeBenchStore(b, 50)
	_ = s.AllRecords()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		recs := s.AllRecords()
		if len(recs) != 50 {
			b.Fatal(len(recs))
		}
	}
}

func BenchmarkReaderGet50(b *testing.B) {
	s := makeBenchStore(b, 50)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		rec, ok := s.Get("sess-025")
		if !ok || rec.ID != "sess-025" {
			b.Fatal("missing")
		}
	}
}

func BenchmarkCommitSingleOf50(b *testing.B) {
	s := makeBenchStore(b, 50)
	// Warm the per-record/per-run JSON cache.
	if _, err := s.SetName("sess-000", "warm"); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if _, err := s.SetName("sess-000", fmt.Sprintf("name-%d", i)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMarshalFileV2Cached50(b *testing.B) {
	s := makeBenchStore(b, 50)
	s.commitMu.Lock()
	defer s.commitMu.Unlock()

	s.mu.RLock()
	recs := make(map[string]*Record, len(s.records))
	for id, rec := range s.records {
		recs[id] = rec
	}
	runs := make(map[string]RunPersist, len(s.runs))
	runTokens := make(map[string]uint64, len(s.runs))
	for id, r := range s.runs {
		runs[id] = r.persist
		runTokens[id] = r.persistToken
	}
	extGen := s.externalUpdateGen
	s.mu.RUnlock()

	// Warm cache.
	_, pending, err := s.marshalFileV2CachedLocked("node-bench", recs, runs, runTokens, extGen)
	if err != nil {
		b.Fatal(err)
	}
	s.applyMarshalCacheLocked(pending, recs, runs)

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		next := *recs["sess-000"]
		next.Meta.Name = fmt.Sprintf("name-%d", i)
		recs["sess-000"] = &next
		_, pending, err := s.marshalFileV2CachedLocked("node-bench", recs, runs, runTokens, extGen)
		if err != nil {
			b.Fatal(err)
		}
		s.applyMarshalCacheLocked(pending, recs, runs)
	}
}
