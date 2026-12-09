package sessionstore

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/resume"
)

func TestExecAuthoritySynctestSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New("node-1", nil)
		id := "sess-synctest"

		lease, err := s.AcquireLease(t.Context(), id, LeaseStart)
		if err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		defer lease.Release()

		def := Definition{
			NodeID:       "node-1",
			Agent:        "codex",
			Sandbox:      agentspec.SandboxWorkspaceSSH,
			ParentID:     "parent-1",
			ParentNodeID: "node-1",
		}
		place := Place{Project: "/proj"}

		var run *Run
		if err := s.Commit(func(tx *Tx) error {
			var berr error
			run, berr = tx.BeginRun(lease, def, place, ExecState{RunID: "core-1"})
			return berr
		}); err != nil {
			t.Fatalf("BeginRun: %v", err)
		}

		// 1. ScopeProbe: rejected by Bootstrap/Live checks AND by Run* sinks.
		probeExec, err := s.BeginExec(run, ScopeProbe, "core-probe", ExecOrigin{})
		if err != nil {
			t.Fatalf("BeginExec(probe): %v", err)
		}
		probeRef := probeExec.Ref()
		if !probeRef.Active() {
			t.Fatal("probeRef.Active() = false, want true")
		}
		if err := probeRef.Check(ScopeProbe); err != nil {
			t.Fatalf("probeRef.Check(ScopeProbe): %v", err)
		}
		if err := probeRef.Check(ScopeBootstrap); !errors.Is(err, ErrExecScope) {
			t.Fatalf("probeRef.Check(ScopeBootstrap) = %v, want ErrExecScope", err)
		}
		if _, err := s.ExecRefAt(id, ScopeBootstrap); !errors.Is(err, ErrExecScope) {
			t.Fatalf("ExecRefAt(ScopeBootstrap) during probe = %v, want ErrExecScope", err)
		}
		if _, err := s.LiveExecRef(id); !errors.Is(err, ErrExecScope) {
			t.Fatalf("LiveExecRef during probe = %v, want ErrExecScope", err)
		}
		if ok, _ := s.RunSetHint(run, &resume.Hint{Argv: []string{"vim"}}); ok {
			t.Fatal("RunSetHint accepted during ScopeProbe, want rejected")
		}
		if ok := s.RunReportProvider(run, ProviderUpdate{FastMode: new(true)}); ok {
			t.Fatal("RunReportProvider accepted during ScopeProbe, want rejected")
		}
		conv := "conv-probe"
		if ok, _ := s.RunBindConversation(run, ConversationUpdate{ConversationID: &conv}); ok {
			t.Fatal("RunBindConversation accepted during ScopeProbe, want rejected")
		}

		// Track in-flight context on probeRef.
		probeCtx, probeCancel := probeRef.Context(context.Background())
		defer probeCancel()
		var probeCancelled atomic.Bool
		go func() {
			<-probeCtx.Done()
			probeCancelled.Store(true)
		}()
		synctest.Wait()
		if probeCancelled.Load() {
			t.Fatal("probeCtx cancelled prematurely")
		}

		// 2. Replacement BeginExec(ScopeBootstrap) atomically retires probeExec
		// and cancels its Context BEFORE returning bootstrapExec.
		bootExec, err := s.BeginExec(run, ScopeBootstrap, "core-boot", ExecOrigin{})
		if err != nil {
			t.Fatalf("BeginExec(bootstrap): %v", err)
		}
		synctest.Wait()
		if !probeCancelled.Load() {
			t.Fatal("probeCtx not cancelled after BeginExec superseded it")
		}
		if !probeExec.Ended() || probeRef.Active() {
			t.Fatal("probeExec still active after replacement BeginExec")
		}
		if probeExec == bootExec {
			t.Fatal("replacement BeginExec reused pointer identity")
		}

		// ScopeBootstrap allows Run* sinks and ExecRefAt(ScopeBootstrap), but rejects ScopeLive.
		bootRef, err := s.ExecRefAt(id, ScopeBootstrap)
		if err != nil || !bootRef.Equal(bootExec.Ref()) {
			t.Fatalf("ExecRefAt(ScopeBootstrap) = (%v, %v), want bootExec", bootRef, err)
		}
		if _, err := s.LiveExecRef(id); !errors.Is(err, ErrExecScope) {
			t.Fatalf("LiveExecRef during bootstrap = %v, want ErrExecScope", err)
		}
		convBoot := "conv-boot"
		if ok, err := s.RunBindConversation(run, ConversationUpdate{ConversationID: &convBoot}); !ok || err != nil {
			t.Fatalf("RunBindConversation during ScopeBootstrap = (%v, %v), want (true, nil)", ok, err)
		}

		// 3. CommitRun automatically promotes ScopeBootstrap -> ScopeLive.
		if err := s.Commit(func(tx *Tx) error {
			_, cerr := tx.CommitRun(lease, run, CommitRunOpts{
				Def:   def,
				Place: place,
				Exec:  ExecState{RunID: "core-boot"},
			})
			return cerr
		}); err != nil {
			t.Fatalf("CommitRun: %v", err)
		}

		liveRef, err := s.LiveExecRef(id)
		if err != nil {
			t.Fatalf("LiveExecRef after CommitRun: %v", err)
		}
		if !liveRef.Equal(bootRef) {
			t.Fatal("CommitRun should promote existing bootstrap *Exec in place")
		}
		if liveRef.Scope() != ScopeLive {
			t.Fatalf("scope = %v, want ScopeLive", liveRef.Scope())
		}
		// Monotonic: PromoteScope(ScopeProbe) must never demote ScopeLive.
		bootExec.PromoteScope(ScopeProbe)
		if liveRef.Scope() != ScopeLive {
			t.Fatalf("PromoteScope demoted ScopeLive to %v", liveRef.Scope())
		}
		if got := liveRef.Origin().SandboxFloor; got != agentspec.SandboxWorkspaceSSH {
			t.Fatalf("Origin.SandboxFloor = %q, want %q", got, agentspec.SandboxWorkspaceSSH)
		}

		// 4. In-flight goroutine on liveRef.Context cancels immediately on EndExec.
		liveCtx, liveCancel := liveRef.Context(context.Background())
		defer liveCancel()
		var liveCancelled atomic.Bool
		go func() {
			<-liveCtx.Done()
			liveCancelled.Store(true)
		}()
		synctest.Wait()
		if liveCancelled.Load() {
			t.Fatal("liveCtx cancelled prematurely")
		}

		// Simulate D1 restart: EndExec -> gap (no LiveExecRef) -> BeginExec(ScopeLive).
		s.EndExec(bootExec, ErrExecSuperseded)
		synctest.Wait()
		if !liveCancelled.Load() {
			t.Fatal("liveCtx not cancelled on EndExec")
		}
		if err := liveRef.Check(ScopeLive); !errors.Is(err, ErrExecEnded) {
			t.Fatalf("old liveRef.Check after EndExec = %v, want ErrExecEnded", err)
		}
		if _, err := s.LiveExecRef(id); !errors.Is(err, ErrExecEnded) {
			t.Fatalf("LiveExecRef during restart gap = %v, want ErrExecEnded", err)
		}

		restartedExec, err := s.BeginExec(run, ScopeLive, "core-2", ExecOrigin{SandboxFloor: agentspec.SandboxWorkspace})
		if err != nil {
			t.Fatalf("BeginExec(restart): %v", err)
		}
		restartedRef, err := s.LiveExecRef(id)
		if err != nil || !restartedRef.Equal(restartedExec.Ref()) {
			t.Fatalf("LiveExecRef after restart = (%v, %v)", restartedRef, err)
		}
		if restartedRef.Origin().SandboxFloor != agentspec.SandboxWorkspace {
			t.Fatalf("restarted Origin.SandboxFloor = %q, want workspace", restartedRef.Origin().SandboxFloor)
		}

		// 5. D3 + #187-3: DeleteSession / EndRun cancels in-flight context,
		// leaves no Run/Exec, and preserves immutable Origin.SandboxFloor on
		// already-held ExecRef.
		rCtx, rCancel := restartedRef.Context(context.Background())
		defer rCancel()
		var rCancelled atomic.Bool
		go func() {
			<-rCtx.Done()
			rCancelled.Store(true)
		}()
		synctest.Wait()

		if err := s.Commit(func(tx *Tx) error {
			return tx.DeleteSession(lease)
		}); err != nil {
			t.Fatalf("DeleteSession: %v", err)
		}
		synctest.Wait()
		if !rCancelled.Load() {
			t.Fatal("restartedRef.Context not cancelled on DeleteSession")
		}
		if err := restartedRef.Check(ScopeLive); !errors.Is(err, ErrExecEnded) {
			t.Fatalf("restartedRef.Check after DeleteSession = %v, want ErrExecEnded", err)
		}
		if _, err := s.LiveExecRef(id); !errors.Is(err, ErrRunNotActive) {
			t.Fatalf("LiveExecRef after DeleteSession = %v, want ErrRunNotActive", err)
		}
		if restartedRef.Origin().SandboxFloor != agentspec.SandboxWorkspace {
			t.Fatalf("Origin.SandboxFloor mutated after DeleteSession: %q", restartedRef.Origin().SandboxFloor)
		}
	})
}

func TestCommitRunNeverPromotesScopeProbe(t *testing.T) {
	s := New("node-1", nil)
	id := "sess-probe-commit"
	lease, err := s.AcquireLease(t.Context(), id, LeaseStart)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()

	var run *Run
	if err := s.Commit(func(tx *Tx) error {
		var berr error
		run, berr = tx.BeginRun(lease, Definition{NodeID: "node-1", Agent: "acp"}, Place{Project: "/p"}, ExecState{})
		return berr
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginExec(run, ScopeProbe, "probe-1", ExecOrigin{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(func(tx *Tx) error {
		_, cerr := tx.CommitRun(lease, run, CommitRunOpts{
			Def:   Definition{NodeID: "node-1", Agent: "acp"},
			Place: Place{Project: "/p"},
		})
		return cerr
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LiveExecRef(id); !errors.Is(err, ErrExecScope) {
		t.Fatalf("LiveExecRef after CommitRun on ScopeProbe = %v, want ErrExecScope", err)
	}
}
