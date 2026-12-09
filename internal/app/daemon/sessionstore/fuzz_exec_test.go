package sessionstore

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/resume"
)

// FuzzExecAuthority fuzzes arbitrary interleaved sequences of BeginRun,
// BeginExec (probe/bootstrap/live), PromoteScope, CommitRun, EndExec, EndRun,
// AbortRun, MarkStopping, MarkTransportLost, NewHost, HostCheck, and
// ParentClose across multiple sessions against an exact reference model of
// Invariants I7 and I8.
func FuzzExecAuthority(f *testing.F) {
	// Seed 1: D1 restart sequence (BeginRun -> BeginExec(boot) -> CommitRun -> NewHost -> EndExec -> HostCheck -> BeginExec(live) -> NewHost -> HostCheck).
	f.Add([]byte{0, 0, 1, 2, 1, 4, 0, 8, 0, 9, 5, 0, 9, 1, 2, 8, 0, 9})
	// Seed 2: D2 ACP probe -> fallback -> bootstrap -> commit -> live.
	f.Add([]byte{0, 0, 1, 0, 9, 1, 0, 9, 2, 1, 9, 4, 0, 8, 0, 9})
	// Seed 3: D3 natural exit + fresh host rejected.
	f.Add([]byte{0, 0, 1, 1, 4, 0, 8, 0, 6, 0, 8, 0, 9})
	// Seed 4: #187-3 sandboxed parent + host creation + parent close/delete.
	f.Add([]byte{0, 2, 1, 1, 4, 0, 8, 0, 10, 0, 9})
	// Seed 5: AbortRun / MarkStopping / MarkTransportLost interleaving.
	f.Add([]byte{0, 1, 1, 1, 7, 0, 9, 0, 1, 1, 2, 4, 0, 8, 0, 11, 0, 9, 12, 0, 9})
	// Seed 6: Empty input (edge case).
	f.Add([]byte{})
	// Seed 7: ScopeProbe rejected across all Run* sinks and NOT promoted by CommitRun (I8).
	f.Add([]byte{0, 2, 1, 0, 3, 0, 3, 1, 3, 2, 3, 3, 3, 4, 4, 0, 8, 0, 9})
	// Seed 8: Core write-ahead BeginExecWithCommit probe -> fallback -> bootstrap -> commit -> live (D2).
	f.Add([]byte{0, 1, 13, 0, 3, 0, 13, 1, 3, 2, 4, 0, 8, 0, 9})

	f.Fuzz(func(t *testing.T, ops []byte) {
		s := New("fuzz-node", nil)

		type modelExec struct {
			exec   *Exec
			run    *Run
			sid    string
			scope  ExecScope
			ended  bool
			origin ExecOrigin
		}
		type trackedHost struct {
			sid           string
			ref           ExecRef
			mexec         *modelExec
			expectedFloor string
			ctx           context.Context
			cancel        context.CancelFunc
		}

		sandboxes := []string{"", agentspec.SandboxWorkspaceSSH, agentspec.SandboxWorkspace}
		scopes := []ExecScope{ScopeProbe, ScopeBootstrap, ScopeLive}
		sessions := []string{"s0", "s1"}

		activeRun := map[string]*Run{}
		runPhase := map[string]RunPhase{}
		runSandbox := map[string]string{}
		recSandbox := map[string]string{}
		curExec := map[string]*modelExec{}
		var allExecs []*modelExec
		var hosts []*trackedHost
		defer func() {
			for _, h := range hosts {
				h.cancel()
			}
		}()

		retireCurExec := func(sid string) {
			if me := curExec[sid]; me != nil {
				me.ended = true
				delete(curExec, sid)
			}
		}

		verifyOracle := func(step int) {
			// Verify every tracked host against the exact I7/I8 necessary and sufficient oracle:
			// admitted(host, minScope) <=> runs[sid] == host.run && runs[sid].exec == host.e && !host.e.ended && scope >= minScope.
			for hi, h := range hosts {
				me := h.mexec
				cur := curExec[h.sid]
				shouldBeActive := me != nil && !me.ended && cur == me && activeRun[h.sid] == me.run

				if h.ref.Active() != shouldBeActive {
					t.Fatalf("step %d host[%d]: Active()=%v, want %v", step, hi, h.ref.Active(), shouldBeActive)
				}
				for _, reqScope := range scopes {
					wantOK := shouldBeActive && me.scope >= reqScope
					err := h.ref.Check(reqScope)
					if wantOK && err != nil {
						t.Fatalf("step %d host[%d]: Check(%s)=%v, want nil", step, hi, reqScope, err)
					}
					if !wantOK && err == nil {
						t.Fatalf("step %d host[%d]: Check(%s)=nil, want error", step, hi, reqScope)
					}
				}
				// I8: Immutable SandboxFloor must NEVER weaken, even after EndExec/EndRun/ParentClose.
				if got := h.ref.Origin().SandboxFloor; got != h.expectedFloor {
					t.Fatalf("step %d host[%d]: Origin.SandboxFloor=%q drifted from %q", step, hi, got, h.expectedFloor)
				}
				// Derived context must be cancelled iff exec ended.
				if !shouldBeActive && h.ctx.Err() == nil {
					t.Fatalf("step %d host[%d]: derived Context still live after Exec retired", step, hi)
				}
				if shouldBeActive && h.ctx.Err() != nil {
					t.Fatalf("step %d host[%d]: derived Context cancelled while Exec active: %v", step, hi, h.ctx.Err())
				}
			}
			// Verify at-rest sessions (no active Run) NEVER yield LiveExecRef or ExecRefAt.
			for _, sid := range sessions {
				me := curExec[sid]
				for _, reqScope := range scopes {
					ref, err := s.ExecRefAt(sid, reqScope)
					wantOK := activeRun[sid] != nil && me != nil && !me.ended && me.scope >= reqScope
					if wantOK {
						if err != nil {
							t.Fatalf("step %d sid=%s ExecRefAt(%s)=%v, want ok", step, sid, reqScope, err)
						}
						if !ref.Equal(me.exec.Ref()) {
							t.Fatalf("step %d sid=%s ExecRefAt(%s) returned wrong *Exec pointer", step, sid, reqScope)
						}
					} else if err == nil {
						t.Fatalf("step %d sid=%s ExecRefAt(%s) unexpectedly admitted (hasRun=%v, curExec=%v)", step, sid, reqScope, activeRun[sid] != nil, me != nil)
					}
				}
			}
		}

		for i := 0; i < len(ops); i += 2 {
			op := ops[i] % 14
			arg := byte(0)
			if i+1 < len(ops) {
				arg = ops[i+1]
			}
			sid := sessions[(arg>>4)%byte(len(sessions))]

			switch op {
			case 0: // BeginRun
				sb := sandboxes[int(arg)%len(sandboxes)]
				lease, err := s.AcquireLease(t.Context(), sid, LeaseStart)
				if err != nil {
					t.Fatalf("AcquireLease: %v", err)
				}
				var r *Run
				err = s.Commit(func(tx *Tx) error {
					var berr error
					r, berr = tx.BeginRun(lease, Definition{
						NodeID:  "fuzz-node",
						Agent:   "agent-a",
						Sandbox: sb,
					}, Place{Project: "/proj"}, ExecState{RunID: fmt.Sprintf("r-%d", i)})
					return berr
				})
				lease.Release()
				if activeRun[sid] == nil {
					if err != nil || r == nil {
						t.Fatalf("step %d BeginRun failed unexpectedly: %v", i, err)
					}
					activeRun[sid] = r
					runPhase[sid] = PhaseStarting
					runSandbox[sid] = MonotonicSandbox(recSandbox[sid], sb)
				} else if err == nil {
					t.Fatalf("step %d BeginRun succeeded while Run already active", i)
				}

			case 1: // BeginExec
				sc := scopes[int(arg)%len(scopes)]
				origSB := sandboxes[int(arg/3)%len(sandboxes)]
				r := activeRun[sid]
				e, err := s.BeginExec(r, sc, fmt.Sprintf("core-%d", i), ExecOrigin{SandboxFloor: origSB})
				canBegin := r != nil && runPhase[sid] != PhaseStopping && runPhase[sid] != PhaseClosing
				if canBegin {
					if err != nil || e == nil {
						t.Fatalf("step %d BeginExec(%s) failed unexpectedly: %v", i, sc, err)
					}
					// Prior exec MUST already be retired before e was returned (I7).
					if prev := curExec[sid]; prev != nil {
						if !prev.exec.Ended() || prev.exec == e {
							t.Fatalf("step %d BeginExec failed to retire prior exec", i)
						}
						prev.ended = true
					}
					floor := mergeExecFloor(runSandbox[sid], origSB)
					floor = mergeExecFloor(recSandbox[sid], floor)
					if e.Origin().SandboxFloor != floor {
						t.Fatalf("step %d BeginExec floor=%q, want %q", i, e.Origin().SandboxFloor, floor)
					}
					me := &modelExec{
						exec:   e,
						run:    r,
						sid:    sid,
						scope:  sc,
						origin: e.Origin(),
					}
					curExec[sid] = me
					allExecs = append(allExecs, me)
				} else if err == nil {
					t.Fatalf("step %d BeginExec succeeded on inactive/stopping run", i)
				}

			case 2: // PromoteScope on current or historical exec
				if len(allExecs) == 0 {
					continue
				}
				target := scopes[int(arg)%len(scopes)]
				me := allExecs[int(arg/3)%len(allExecs)]
				ok := me.exec.PromoteScope(target)
				isCur := !me.ended && curExec[me.sid] == me && activeRun[me.sid] == me.run
				if ok != isCur {
					t.Fatalf("step %d PromoteScope(%s)=%v, want %v", i, target, ok, isCur)
				}
				if isCur && target > me.scope {
					me.scope = target
				}
				if me.exec.Scope() != me.scope {
					t.Fatalf("step %d scope=%s, want %s", i, me.exec.Scope(), me.scope)
				}

			case 3: // Run* sink check across ALL sinks (ScopeProbe must be rejected; ScopeBootstrap/Live accepted)
				r := activeRun[sid]
				if r == nil {
					continue
				}
				me := curExec[sid]
				wantAccepted := (runPhase[sid] == PhaseStarting || runPhase[sid] == PhaseLive) &&
					(me == nil || (!me.ended && me.scope >= ScopeBootstrap))
				if runPhase[sid] == PhaseLive && !s.HasRecord(sid) {
					wantAccepted = false
				}
				switch arg % 5 {
				case 0:
					accepted, _ := s.RunSetHint(r, &resume.Hint{Argv: []string{fmt.Sprintf("p-%d", i)}})
					if accepted != wantAccepted {
						t.Fatalf("step %d RunSetHint=%v, want %v (phase=%s, exec=%v)", i, accepted, wantAccepted, runPhase[sid], me)
					}
				case 1:
					fast := true
					accepted := s.RunReportProvider(r, ProviderUpdate{FastMode: &fast})
					if accepted != wantAccepted {
						t.Fatalf("step %d RunReportProvider=%v, want %v (phase=%s, exec=%v)", i, accepted, wantAccepted, runPhase[sid], me)
					}
				case 2:
					cid := fmt.Sprintf("conv-%d", i)
					accepted, err := s.RunBindConversation(r, ConversationUpdate{ConversationID: &cid})
					if err != nil {
						t.Fatalf("step %d RunBindConversation err=%v", i, err)
					}
					if accepted != wantAccepted {
						t.Fatalf("step %d RunBindConversation=%v, want %v (phase=%s, exec=%v)", i, accepted, wantAccepted, runPhase[sid], me)
					}
				case 3:
					accepted := s.RunSetAgentTitle(r, fmt.Sprintf("auto-%d", i), fmt.Sprintf("title-%d", i))
					if accepted != wantAccepted {
						t.Fatalf("step %d RunSetAgentTitle=%v, want %v (phase=%s, exec=%v)", i, accepted, wantAccepted, runPhase[sid], me)
					}
				case 4:
					// RunAckHandoff is ONLY accepted during PhaseLive (with a Record and >= ScopeBootstrap).
					wantAck := runPhase[sid] == PhaseLive && s.HasRecord(sid) &&
						(me == nil || (!me.ended && me.scope >= ScopeBootstrap))
					accepted := s.RunAckHandoff(r, "")
					if accepted != wantAck {
						t.Fatalf("step %d RunAckHandoff=%v, want %v (phase=%s, exec=%v)", i, accepted, wantAck, runPhase[sid], me)
					}
				}

			case 4: // CommitRun
				r := activeRun[sid]
				if r == nil || runPhase[sid] != PhaseStarting {
					continue
				}
				lease, err := s.AcquireLease(t.Context(), sid, LeaseStart)
				if err != nil {
					t.Fatalf("AcquireLease: %v", err)
				}
				err = s.Commit(func(tx *Tx) error {
					_, cerr := tx.CommitRun(lease, r, CommitRunOpts{
						Def:   Definition{NodeID: "fuzz-node", Agent: "agent-a", Sandbox: runSandbox[sid]},
						Place: Place{Project: "/proj"},
					})
					return cerr
				})
				lease.Release()
				if err != nil {
					t.Fatalf("step %d CommitRun: %v", i, err)
				}
				runPhase[sid] = PhaseLive
				recSandbox[sid] = MonotonicSandbox(recSandbox[sid], runSandbox[sid])
				if me := curExec[sid]; me != nil && !me.ended && me.scope == ScopeBootstrap {
					me.scope = ScopeLive
				}

			case 5: // EndExec on current or historical exec (idempotent)
				if len(allExecs) == 0 {
					continue
				}
				me := allExecs[int(arg)%len(allExecs)]
				s.EndExec(me.exec, ErrExecEnded)
				me.ended = true
				if curExec[me.sid] == me {
					delete(curExec, me.sid)
				}

			case 6: // EndRun
				r := activeRun[sid]
				if r == nil {
					continue
				}
				if err := s.Commit(func(tx *Tx) error {
					return tx.EndRun(sid, r, nil, EndRunOpts{})
				}); err != nil {
					t.Fatalf("step %d EndRun: %v", i, err)
				}
				retireCurExec(sid)
				delete(activeRun, sid)
				delete(runPhase, sid)
				delete(runSandbox, sid)

			case 7: // AbortRun
				r := activeRun[sid]
				if r == nil {
					continue
				}
				lease, err := s.AcquireLease(t.Context(), sid, LeaseStart)
				if err != nil {
					t.Fatalf("AcquireLease: %v", err)
				}
				err = s.Commit(func(tx *Tx) error {
					return tx.AbortRun(lease, r)
				})
				lease.Release()
				if err != nil {
					t.Fatalf("step %d AbortRun: %v", i, err)
				}
				if runPhase[sid] == PhaseStarting {
					retireCurExec(sid)
					delete(activeRun, sid)
					delete(runPhase, sid)
					delete(runSandbox, sid)
				}

			case 8: // NewHost (LiveExecRef)
				ref, err := s.LiveExecRef(sid)
				me := curExec[sid]
				wantOK := activeRun[sid] != nil && me != nil && !me.ended && me.scope >= ScopeLive
				if wantOK {
					if err != nil {
						t.Fatalf("step %d NewHost LiveExecRef failed: %v", i, err)
					}
					hctx, hcancel := ref.Context(context.Background())
					hosts = append(hosts, &trackedHost{
						sid:           sid,
						ref:           ref,
						mexec:         me,
						expectedFloor: me.origin.SandboxFloor,
						ctx:           hctx,
						cancel:        hcancel,
					})
				} else {
					if err == nil {
						t.Fatalf("step %d NewHost LiveExecRef unexpectedly succeeded for sid=%s", i, sid)
					}
					if !ref.IsZero() || ref.Active() {
						t.Fatalf("step %d failed LiveExecRef returned non-zero ref", i)
					}
				}

			case 9: // HostCheck (full oracle check)
				verifyOracle(i)

			case 10: // ParentClose (DeleteSession)
				lease, err := s.AcquireLease(t.Context(), sid, LeaseClose)
				if err != nil {
					t.Fatalf("AcquireLease(close): %v", err)
				}
				err = s.Commit(func(tx *Tx) error {
					return tx.DeleteSession(lease)
				})
				lease.Release()
				if err != nil {
					t.Fatalf("step %d DeleteSession: %v", i, err)
				}
				retireCurExec(sid)
				delete(activeRun, sid)
				delete(runPhase, sid)
				delete(runSandbox, sid)
				delete(recSandbox, sid)

			case 11: // MarkStopping
				lease, err := s.AcquireLease(t.Context(), sid, LeaseSleep)
				if err != nil {
					t.Fatalf("AcquireLease(sleep): %v", err)
				}
				err = s.Commit(func(tx *Tx) error {
					return tx.MarkStopping(lease, false)
				})
				lease.Release()
				if err != nil {
					t.Fatalf("step %d MarkStopping: %v", i, err)
				}
				if activeRun[sid] != nil {
					runPhase[sid] = PhaseStopping
					retireCurExec(sid)
				}

			case 12: // MarkTransportLost
				r := activeRun[sid]
				ok := s.MarkTransportLost(sid, r)
				if r != nil {
					if !ok {
						t.Fatalf("step %d MarkTransportLost returned false for active run", i)
					}
					retireCurExec(sid)
				}

			case 13: // BeginExecWithCommit (coreID write-ahead rotation)
				r := activeRun[sid]
				sc := scopes[int(arg)%len(scopes)]
				coreID := fmt.Sprintf("wa-%d", i)
				e, err := s.BeginExecWithCommit(r, sc, coreID, ExecOrigin{}, func(ex *ExecState) {
					ex.RunID = coreID
				})
				canBegin := r != nil && runPhase[sid] != PhaseStopping && runPhase[sid] != PhaseClosing
				if r != nil {
					// BeginExecWithCommit always retires any prior exec first.
					retireCurExec(sid)
				}
				if canBegin {
					if err != nil || e == nil {
						t.Fatalf("step %d BeginExecWithCommit failed: %v", i, err)
					}
					if e.CoreID() != coreID {
						t.Fatalf("step %d CoreID=%q, want %q", i, e.CoreID(), coreID)
					}
					me := &modelExec{
						exec:   e,
						run:    r,
						sid:    sid,
						scope:  sc,
						origin: e.Origin(),
					}
					curExec[sid] = me
					allExecs = append(allExecs, me)
				} else if err == nil {
					t.Fatalf("step %d BeginExecWithCommit succeeded on inactive/stopping run", i)
				}
			}

			verifyOracle(i)
		}

		// Final sanity check: zero ExecRef always fails closed.
		var zero ExecRef
		if zero.Active() || !errors.Is(zero.Check(ScopeProbe), ErrExecInvalid) {
			t.Fatal("zero ExecRef did not fail closed")
		}
	})
}
