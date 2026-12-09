package sessionstore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type storeOpKind uint8

const (
	opAcquireLease storeOpKind = iota
	opReleaseLease
	opBeginRun
	opRunSetHint
	opRunReportProvider
	opRunBindConversation
	opRunSetAgentTitle
	opRunSetExec
	opRunAckHandoff
	opCommitRun
	opAbortRun
	opEndRun
	opSetName
	opSetTitles
	opSetCheckpoint
	opMove
	opCommitSwitch
	opRelocateHome
	opCaptureShutdown
	opFailNextDiskWrite
	opSimulateCrashAndReload
	opKindCount
)

type storeOp struct {
	stepIdx int
	kind    storeOpKind
	sid     string
	arg1    byte
	arg2    byte
}

var (
	fuzzSessions  = []string{"s0", "s1", "s2"}
	fuzzAgents    = []string{"agent-a", "agent-b", "shell"}
	fuzzSandboxes = []string{"", "workspace-ssh", "workspace"}
	fuzzLeases    = []LeaseKind{LeaseStart, LeaseSwitch, LeasePromote, LeaseResume, LeaseRewind}
	fuzzBaseTime  = time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
)

func decodeStoreOps(data []byte) []storeOp {
	const maxOps = 64
	var ops []storeOp
	for i := 0; i+2 < len(data) && len(ops) < maxOps; i += 3 {
		ops = append(ops, storeOp{
			stepIdx: len(ops),
			kind:    storeOpKind(data[i] % byte(opKindCount)),
			sid:     fuzzSessions[int(data[i+1])%len(fuzzSessions)],
			arg1:    data[i+1],
			arg2:    data[i+2],
		})
	}
	return ops
}

func canonicalJSONTree(t testing.TB, b []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode canonical json: %v\n%s", err, b)
	}
	return v
}

func marshalSnapshotBytes(t testing.TB, nodeID string, recs map[string]*Record, runs map[string]RunPersist, stripRevs bool) []byte {
	t.Helper()
	cpRecs := make(map[string]*Record, len(recs))
	for id, rec := range recs {
		c := rec.Clone()
		if stripRevs {
			c.Rev = 0
			c.Meta.Rev = 0
			c.Provider.Rev = 0
			c.Restore.Rev = 0
		}
		cpRecs[id] = c
	}
	b, err := marshalFileV2(nodeID, cpRecs, runs)
	if err != nil {
		t.Fatalf("marshalFileV2: %v", err)
	}
	return b
}

func assertSnapshotsEqual(t testing.TB, label, nodeID string, recsA map[string]*Record, runsA map[string]RunPersist, recsB map[string]*Record, runsB map[string]RunPersist, stripRevs bool) {
	t.Helper()
	bA := marshalSnapshotBytes(t, nodeID, recsA, runsA, stripRevs)
	bB := marshalSnapshotBytes(t, nodeID, recsB, runsB, stripRevs)
	vA := canonicalJSONTree(t, bA)
	vB := canonicalJSONTree(t, bB)
	if !reflect.DeepEqual(vA, vB) {
		t.Fatalf("%s mismatch:\n--- A ---\n%s\n--- B ---\n%s", label, bA, bB)
	}
}

type stepTrace struct {
	op                storeOp
	attemptID         int
	failedWrite       bool
	blockedByAttempts []int
}

type fuzzExecResult struct {
	recs            map[string]*Record
	runs            map[string]RunPersist
	trace           []stepTrace
	abortedAttempts map[int]bool
}

func executeStoreOps(t testing.TB, nodeID string, ops []storeOp, checkFaults bool) fuzzExecResult {
	t.Helper()

	var diskBytes []byte
	memWrite := func(path string, data []byte) error {
		diskBytes = bytes.Clone(data)
		return nil
	}

	var reloadDir string
	store := New(nodeID, testLogger())
	store.BindPath(V2Filename, nodeID)
	store.SetWriteFunc(memWrite)

	leases := map[string]*Lease{}
	activeRuns := map[string]*Run{}
	staleRuns := map[string]*Run{}
	runAttempt := map[string]int{}  // sid -> attemptID while PhaseStarting
	runAgent := map[string]string{} // sid -> agent while active
	abortedAttempts := map[int]bool{}
	nextAttempt := 0
	failNextWrite := false
	errDisk := errors.New("fuzz injected disk failure")
	maxSandboxRank := map[string]int{}
	sandboxRank := func(m string) int {
		switch m {
		case "":
			return 0
		case "workspace-ssh":
			return 1
		default:
			return 2
		}
	}

	defer func() {
		for _, l := range leases {
			l.Release()
		}
	}()

	withLease := func(sid string, kind LeaseKind, fn func(*Lease)) bool {
		if l := leases[sid]; l != nil {
			fn(l)
			return true
		}
		l, ok, err := store.TryAcquireLease(sid, kind)
		if err != nil || !ok {
			return false
		}
		defer l.Release()
		fn(l)
		return true
	}

	// runDurable executes a Commit-backed op; if failNextWrite is armed, it
	// injects a write failure and asserts COW atomicity (Invariant I4).
	runDurable := func(opName string, fn func() error) (failedByFault bool, err error) {
		if !failNextWrite || !checkFaults {
			return false, fn()
		}
		failNextWrite = false
		beforeRecs, beforeRuns := store.SnapshotClone()
		writeAttempts := 0
		store.SetWriteFunc(func(path string, data []byte) error {
			writeAttempts++
			return errDisk
		})
		err = fn()
		store.SetWriteFunc(memWrite)
		if writeAttempts > 0 {
			if !errors.Is(err, errDisk) {
				t.Fatalf("I4 fault injection (%s): writeFn called %d times, got err=%v, want %v", opName, writeAttempts, err, errDisk)
			}
			afterRecs, afterRuns := store.SnapshotClone()
			assertSnapshotsEqual(t, "I4 COW atomicity ("+opName+")", nodeID, beforeRecs, beforeRuns, afterRecs, afterRuns, false)
			return true, err
		}
		return false, err
	}

	assertStaleNoOp := func(sid string, arg byte) {
		stale := staleRuns[sid]
		if stale == nil {
			return
		}
		if cur, ok := store.Run(sid); ok && cur == stale {
			return
		}
		switch arg % 5 {
		case 0:
			if ok, ch := store.RunSetHint(stale, &resume.Hint{Argv: []string{"stale"}}); ok || ch {
				t.Fatalf("stale RunSetHint accepted for %s", sid)
			}
		case 1:
			if store.RunReportProvider(stale, ProviderUpdate{FastMode: boolPtr(true)}) {
				t.Fatalf("stale RunReportProvider accepted for %s", sid)
			}
		case 2:
			if ok, err := store.RunBindConversation(stale, ConversationUpdate{ConversationID: strPtr("stale")}); ok || err != nil {
				t.Fatalf("stale RunBindConversation accepted for %s: ok=%v err=%v", sid, ok, err)
			}
		case 3:
			if store.RunSetAgentTitle(stale, "stale-auto", "stale-title") {
				t.Fatalf("stale RunSetAgentTitle accepted for %s", sid)
			}
		case 4:
			if ok, err := store.RunSetExec(stale, func(e *ExecState) { e.AgentPID = 1 }); ok || err != nil {
				t.Fatalf("stale RunSetExec accepted for %s: ok=%v err=%v", sid, ok, err)
			}
		}
	}

	trace := make([]stepTrace, 0, len(ops))

	for _, op := range ops {
		st := stepTrace{op: op}
		ts := fuzzBaseTime.Add(time.Duration(op.stepIdx+1) * time.Second)
		sid := op.sid
		agent := fuzzAgents[int(op.arg1>>2)%len(fuzzAgents)]
		sandbox := fuzzSandboxes[int(op.arg2)%len(fuzzSandboxes)]

		switch op.kind {
		case opAcquireLease:
			if leases[sid] == nil {
				kind := fuzzLeases[int(op.arg2)%len(fuzzLeases)]
				if l, ok, err := store.TryAcquireLease(sid, kind); err == nil && ok {
					leases[sid] = l
				}
			}

		case opReleaseLease:
			if l := leases[sid]; l != nil {
				l.Release()
				delete(leases, sid)
			}

		case opBeginRun:
			if activeRuns[sid] != nil {
				if att := runAttempt[sid]; att > 0 {
					st.blockedByAttempts = []int{att}
				}
				break
			}
			withLease(sid, LeaseStart, func(l *Lease) {
				var newRun *Run
				failed, err := runDurable("BeginRun", func() error {
					return store.Commit(func(tx *Tx) error {
						var err error
						newRun, err = tx.BeginRun(l,
							Definition{
								NodeID:  nodeID,
								Agent:   agent,
								Sandbox: sandbox,
								Request: &protocol.OpenSession{NodeId: nodeID, Agent: agent, Project: fmt.Sprintf("/p/%s", sid)},
							},
							Place{Project: fmt.Sprintf("/p/%s", sid)},
							ExecState{RunID: fmt.Sprintf("%016x", op.stepIdx+1)},
						)
						return err
					})
				})
				st.failedWrite = failed
				if err == nil && newRun != nil {
					nextAttempt++
					activeRuns[sid] = newRun
					runAttempt[sid] = nextAttempt
					runAgent[sid] = agent
					st.attemptID = nextAttempt
				}
			})

		case opRunSetHint:
			r := activeRuns[sid]
			if r == nil {
				assertStaleNoOp(sid, op.arg2)
				break
			}
			var hint *resume.Hint
			if op.arg2%2 == 0 {
				hint = &resume.Hint{
					Argv:      []string{"cmd", fmt.Sprintf("arg-%d", op.stepIdx)},
					CWD:       fmt.Sprintf("/p/%s", sid),
					Source:    resume.SourceOSC7577,
					UpdatedAt: ts,
				}
			}
			ok, _ := store.RunSetHint(r, hint)
			if r.Phase() == PhaseStarting {
				st.attemptID = runAttempt[sid]
				if !ok {
					t.Fatalf("RunSetHint rejected active PhaseStarting run for %s", sid)
				}
			}

		case opRunReportProvider:
			r := activeRuns[sid]
			if r == nil {
				assertStaleNoOp(sid, op.arg2)
				break
			}
			fast := op.arg2%2 == 1
			cols := uint32(80 + int(op.arg2%40))
			rows := uint32(24 + int(op.arg1%20))
			turns := uint64(op.stepIdx + 1)
			upd := ProviderUpdate{
				FastMode: &fast,
				Cols:     &cols,
				Rows:     &rows,
				Turns:    &turns,
			}
			if op.arg2&4 != 0 {
				upd.SetControls = true
				upd.Controls = &protocol.AgentControls{Models: []string{fmt.Sprintf("m-%d", op.arg2%3)}, FastMode: fast}
			}
			if op.arg2&8 != 0 {
				upd.SetGoal = true
				upd.Goal = &protocol.GoalStatus{Source: agent, Status: "active", Text: fmt.Sprintf("g-%d", op.stepIdx)}
			}
			if r.Phase() == PhaseStarting {
				st.attemptID = runAttempt[sid]
			}
			store.RunReportProvider(r, upd)

		case opRunBindConversation:
			r := activeRuns[sid]
			if r == nil {
				assertStaleNoOp(sid, op.arg2)
				break
			}
			convID := fmt.Sprintf("conv-%s-%d", sid, op.stepIdx)
			trPath := fmt.Sprintf("/tr/%s-%d.jsonl", sid, op.stepIdx)
			acpID := fmt.Sprintf("acp-%d", op.stepIdx)
			ompExp := op.arg2%2 == 1
			upd := ConversationUpdate{
				ConversationID:        &convID,
				TranscriptPath:        &trPath,
				ACPSessionID:          &acpID,
				OMPTranscriptExpected: &ompExp,
			}
			if r.Phase() == PhaseStarting {
				st.attemptID = runAttempt[sid]
				if ok, err := store.RunBindConversation(r, upd); !ok || err != nil {
					t.Fatalf("RunBindConversation PhaseStarting: ok=%v err=%v", ok, err)
				}
			} else {
				failed, _ := runDurable("RunBindConversation", func() error {
					_, err := store.RunBindConversation(r, upd)
					return err
				})
				st.failedWrite = failed
			}

		case opRunSetAgentTitle:
			r := activeRuns[sid]
			if r == nil {
				assertStaleNoOp(sid, op.arg2)
				break
			}
			if r.Phase() == PhaseStarting {
				st.attemptID = runAttempt[sid]
			}
			store.RunSetAgentTitle(r, fmt.Sprintf("auto-%d", op.stepIdx), fmt.Sprintf("title-%d", op.stepIdx))

		case opRunSetExec:
			r := activeRuns[sid]
			if r == nil {
				assertStaleNoOp(sid, op.arg2)
				break
			}
			if r.Phase() == PhaseStarting {
				st.attemptID = runAttempt[sid]
			}
			failed, _ := runDurable("RunSetExec", func() error {
				_, err := store.RunSetExec(r, func(e *ExecState) {
					e.AgentPID = 1000 + op.stepIdx
					e.ExemptADBPorts = []int{5555 + int(op.arg2%4), 5555}
					if op.arg2%2 == 0 {
						e.ACP = &corewire.ACPMeta{
							Transport:       "acphttp",
							ProtocolVersion: "v2",
							AgentSessionID:  fmt.Sprintf("as-%d", op.stepIdx),
							Endpoint:        "http://127.0.0.1:8080",
						}
						e.ACPInit = []byte(`{"v":2}`)
					}
				})
				return err
			})
			st.failedWrite = failed

		case opRunAckHandoff:
			r := activeRuns[sid]
			if r == nil {
				assertStaleNoOp(sid, op.arg2)
				break
			}
			if r.Phase() == PhaseStarting {
				st.attemptID = runAttempt[sid]
				if store.RunAckHandoff(r, "") {
					t.Fatalf("RunAckHandoff succeeded during PhaseStarting for %s", sid)
				}
				break
			}
			if rec, ok := store.Get(sid); ok {
				store.RunAckHandoff(r, rec.Outbox.PendingHandoff)
			}

		case opCommitRun:
			r := activeRuns[sid]
			if r == nil || r.Phase() != PhaseStarting {
				break
			}
			withLease(sid, LeaseStart, func(l *Lease) {
				var appliedHint *resume.Hint
				if op.arg2%2 == 0 {
					appliedHint = &resume.Hint{Argv: []string{"applied", sid}, Source: resume.SourceOSC7577, UpdatedAt: ts}
				}
				failed, err := runDurable("CommitRun", func() error {
					return store.Commit(func(tx *Tx) error {
						_, err := tx.CommitRun(l, r, CommitRunOpts{
							Def: Definition{
								NodeID:  nodeID,
								Agent:   runAgent[sid],
								Sandbox: sandbox,
								Request: &protocol.OpenSession{NodeId: nodeID, Agent: runAgent[sid], Project: fmt.Sprintf("/p/%s", sid)},
							},
							InitialMeta: Meta{Name: fmt.Sprintf("init-%s", sid)},
							Place:       Place{Project: fmt.Sprintf("/p/%s", sid)},
							Conv:        Conversation{ConversationID: fmt.Sprintf("launch-conv-%d", op.stepIdx)},
							Provider:    ProviderState{Cols: 80, Rows: 24},
							AppliedHint: appliedHint,
							WorkDir:     fmt.Sprintf("/p/%s", sid),
							Exec:        ExecState{RunID: fmt.Sprintf("%016x", op.stepIdx+1), AgentPID: 2000 + op.stepIdx},
							StartedAt:   &ts,
						})
						return err
					})
				})
				st.failedWrite = failed
				if err == nil {
					runAttempt[sid] = 0
				}
			})

		case opAbortRun:
			r := activeRuns[sid]
			if r == nil {
				break
			}
			att := runAttempt[sid]
			if att > 0 {
				st.attemptID = att
			}
			withLease(sid, LeaseStart, func(l *Lease) {
				failed, err := runDurable("AbortRun", func() error {
					return store.Commit(func(tx *Tx) error {
						return tx.AbortRun(l, r)
					})
				})
				st.failedWrite = failed
				if err == nil && att > 0 {
					abortedAttempts[att] = true
					staleRuns[sid] = r
					delete(activeRuns, sid)
					delete(runAttempt, sid)
					delete(runAgent, sid)
				}
			})

		case opEndRun:
			r := activeRuns[sid]
			if r == nil {
				break
			}
			withLease(sid, LeaseSleep, func(l *Lease) {
				code := int64(op.arg2 % 5)
				failed, err := runDurable("EndRun", func() error {
					return store.Commit(func(tx *Tx) error {
						return tx.EndRun(sid, r, l, EndRunOpts{
							ExitCode:     &code,
							EndedAt:      &ts,
							ClearRestore: op.arg2%2 == 1,
						})
					})
				})
				st.failedWrite = failed
				if err == nil {
					staleRuns[sid] = r
					delete(activeRuns, sid)
					delete(runAttempt, sid)
					delete(runAgent, sid)
				}
			})

		case opSetName:
			if !store.HasRecord(sid) {
				break
			}
			failed, _ := runDurable("SetName", func() error {
				_, err := store.SetName(sid, fmt.Sprintf("name-%d", op.stepIdx))
				return err
			})
			st.failedWrite = failed

		case opSetTitles:
			store.SetTitles(sid, func(m *Meta) bool {
				m.AutoTitle = fmt.Sprintf("st-auto-%d", op.stepIdx)
				m.Title = fmt.Sprintf("st-title-%d", op.stepIdx)
				return true
			})

		case opSetCheckpoint:
			// Use small bounded seq numbers so both accepting and rejecting regressions are tested.
			seq := uint64(op.arg2%16) + 1
			store.SetCheckpoint(sid, TurnCheckpoint{
				Commit:      fmt.Sprintf("c%04x", op.stepIdx),
				WorktreeKey: sid,
				CreatedAt:   ts.Unix(),
				Captured:    op.arg2%2 == 0,
				Seq:         seq,
			})

		case opMove:
			if !store.HasRecord(sid) {
				break
			}
			withLease(sid, LeasePromote, func(l *Lease) {
				wtPath := fmt.Sprintf("/repo/wt-%s-%d", sid, op.stepIdx)
				failed, _ := runDurable("Move", func() error {
					return store.Commit(func(tx *Tx) error {
						_, err := tx.Move(l, MoveOpts{
							Place: Place{
								Project:        wtPath,
								Worktree:       &protocol.Worktree{Repo: "/repo", Path: wtPath, Branch: fmt.Sprintf("b-%d", op.stepIdx)},
								PromotionToken: fmt.Sprintf("prm_%04x", op.stepIdx),
							},
							Outbox: &Outbox{PendingHandoff: fmt.Sprintf("ho-%d", op.stepIdx), ForceFresh: op.arg2%2 == 1},
						})
						return err
					})
				})
				st.failedWrite = failed
			})

		case opCommitSwitch:
			if !store.HasRecord(sid) {
				break
			}
			withLease(sid, LeaseSwitch, func(l *Lease) {
				failed, _ := runDurable("CommitSwitch", func() error {
					return store.Commit(func(tx *Tx) error {
						_, err := tx.CommitSwitch(l, SwitchOpts{
							Def: Definition{
								NodeID:  nodeID,
								Agent:   agent,
								Sandbox: sandbox,
								Request: &protocol.OpenSession{NodeId: nodeID, Agent: agent, Project: fmt.Sprintf("/p/%s", sid)},
							},
							Conv: Conversation{
								ConversationID: fmt.Sprintf("sw-conv-%d", op.stepIdx),
								TranscriptPath: fmt.Sprintf("/tr/sw-%d.jsonl", op.stepIdx),
								Segments: []TranscriptSegment{
									{Agent: agent, ConversationID: fmt.Sprintf("seg-%d", op.stepIdx), SwitchedAt: ts},
								},
							},
							Outbox: Outbox{PendingHandoff: fmt.Sprintf("sw-ho-%d", op.stepIdx), ForceFresh: true},
						})
						return err
					})
				})
				st.failedWrite = failed
			})

		case opRelocateHome:
			gate, busy := store.TryAcquireHomeExclusive(agent)
			if gate == nil || busy > 0 {
				// Record if the only active runs blocking this agent are in-flight PhaseStarting attempts.
				var blockers []int
				nonAttemptBlocker := false
				for rsid, a := range runAgent {
					if a == agent {
						if att := runAttempt[rsid]; att > 0 {
							blockers = append(blockers, att)
						} else {
							nonAttemptBlocker = true
						}
					}
				}
				if !nonAttemptBlocker && len(blockers) > 0 {
					st.blockedByAttempts = blockers
				}
				break
			}
			updates := map[string]string{}
			for _, rec := range store.AllRecords() {
				if rec.Def.Agent == agent {
					updates[rec.ID] = fmt.Sprintf("/relocated/%s/%s-%d.jsonl", agent, rec.ID, op.stepIdx)
				}
			}
			failed, _ := runDurable("RelocateHome", func() error {
				return store.Commit(func(tx *Tx) error {
					return tx.RelocateHome(gate, updates)
				})
			})
			gate.Release()
			st.failedWrite = failed

		case opCaptureShutdown:
			var hint *resume.Hint
			if op.arg2%2 == 0 {
				hint = &resume.Hint{
					Argv:      []string{"shutdown-cmd", fmt.Sprintf("s-%d", op.stepIdx)},
					CWD:       fmt.Sprintf("/p/%s", sid),
					Source:    resume.SourceOSC7577,
					UpdatedAt: ts,
				}
			}
			beforeRec, hadBefore := store.Get(sid)
			store.CaptureShutdown([]ShutdownSnapshot{{
				SessionID:  sid,
				IsShell:    true,
				Restored:   op.arg2&4 != 0,
				Hint:       hint,
				RestoreCfg: true,
			}})
			if r := activeRuns[sid]; r == nil || r.Phase() != PhaseLive {
				afterRec, hadAfter := store.Get(sid)
				if hadBefore != hadAfter || (hadBefore && !reflect.DeepEqual(beforeRec.Restore, afterRec.Restore)) {
					t.Fatalf("step %d: CaptureShutdown mutated non-PhaseLive session %s: before=%+v after=%+v",
						op.stepIdx, sid, beforeRec.Restore, afterRec.Restore)
				}
			}

		case opFailNextDiskWrite:
			if checkFaults {
				failNextWrite = true
			}

		case opSimulateCrashAndReload:
			// Flush any coalesced staged updates (e.g. live RunSetHint) before reload.
			if err := store.Flush(); err != nil {
				t.Fatalf("Flush before SimulateCrashAndReload: %v", err)
			}
			beforeRecs, beforeRuns := store.SnapshotClone()

			reloaded := New(nodeID, testLogger())
			if len(diskBytes) > 0 {
				if reloadDir == "" {
					reloadDir = t.TempDir()
				}
				if err := os.WriteFile(filepath.Join(reloadDir, V2Filename), diskBytes, 0o600); err != nil {
					t.Fatalf("write virtual sessions.v2.json: %v", err)
				}
				res, err := reloaded.Load(reloadDir, nodeID)
				if err != nil {
					t.Fatalf("SimulateCrashAndReload Load failed: %v", err)
				}
				if res.Migrated {
					t.Fatalf("SimulateCrashAndReload unexpectedly migrated")
				}
			} else {
				reloaded.BindPath(V2Filename, nodeID)
			}
			afterRecs, afterRuns := reloaded.SnapshotClone()
			assertSnapshotsEqual(t, "SimulateCrashAndReload durability", nodeID, beforeRecs, beforeRuns, afterRecs, afterRuns, false)

			// Verify SynthesizeStoppedInfo has zero ephemeral UI fields for every record.
			for id, rec := range afterRecs {
				info := SynthesizeStoppedInfo(rec, nodeID)
				if info == nil || info.State != protocol.StateStopped || info.Busy || info.Idle ||
					info.Status != "" || info.StatusAt != nil || info.LastOutput != nil ||
					info.Approval != nil || info.Dialog != nil || info.AuthError != nil ||
					info.ProgramStatus != nil || len(info.Tasks) != 0 || info.Caps != 0 {
					t.Fatalf("SynthesizeStoppedInfo(%s) leaked ephemeral UI state: %+v", id, info)
				}
			}

			// Swap to reloaded store (simulating daemon restart): release old leases,
			// rebind activeRuns to reloaded *Run pointers.
			for _, l := range leases {
				l.Release()
			}
			leases = map[string]*Lease{}
			store = reloaded
			store.BindPath(V2Filename, nodeID)
			store.SetWriteFunc(memWrite)
			newActive := map[string]*Run{}
			for _, sName := range fuzzSessions {
				if r, ok := store.Run(sName); ok {
					newActive[sName] = r
				} else {
					delete(runAttempt, sName)
					delete(runAgent, sName)
				}
			}
			activeRuns = newActive
			staleRuns = map[string]*Run{}
		}

		trace = append(trace, st)

		// Verify Sandbox monotonicity across every committed Record (Invariant I8).
		for _, rec := range store.AllRecords() {
			r := sandboxRank(rec.Def.Sandbox)
			if prev, ok := maxSandboxRank[rec.ID]; ok && r < prev {
				t.Fatalf("step %d: Record %s Sandbox weakened from rank %d to %d (%q)", op.stepIdx, rec.ID, prev, r, rec.Def.Sandbox)
			}
			maxSandboxRank[rec.ID] = r
		}
	}

	if err := store.Flush(); err != nil {
		t.Fatalf("final Flush: %v", err)
	}
	recs, runs := store.SnapshotClone()
	return fuzzExecResult{
		recs:            recs,
		runs:            runs,
		trace:           trace,
		abortedAttempts: abortedAttempts,
	}
}

func stripAbortedOps(res fuzzExecResult) []storeOp {
	out := make([]storeOp, 0, len(res.trace))
	for _, st := range res.trace {
		if st.op.kind == opFailNextDiskWrite {
			continue
		}
		if st.failedWrite {
			continue
		}
		if st.attemptID > 0 && res.abortedAttempts[st.attemptID] {
			continue
		}
		if len(st.blockedByAttempts) > 0 {
			allAborted := true
			for _, att := range st.blockedByAttempts {
				if !res.abortedAttempts[att] {
					allAborted = false
					break
				}
			}
			if allAborted {
				continue
			}
		}
		out = append(out, st.op)
	}
	return out
}

func encodeOps(ops ...[3]byte) []byte {
	out := make([]byte, 0, len(ops)*3)
	for _, op := range ops {
		out = append(out, op[0], op[1], op[2])
	}
	return out
}

func FuzzStoreOps(f *testing.F) {
	// Seed 1: Full lifecycle with staging + CommitRun + RunSetExec + RunAckHandoff + Move + EndRun + Reload.
	f.Add(encodeOps(
		[3]byte{byte(opBeginRun), 0, 1},
		[3]byte{byte(opRunSetHint), 0, 0},
		[3]byte{byte(opRunSetHint), 0, 1},
		[3]byte{byte(opRunReportProvider), 0, 13},
		[3]byte{byte(opRunBindConversation), 0, 1},
		[3]byte{byte(opRunSetAgentTitle), 0, 0},
		[3]byte{byte(opCommitRun), 0, 2},
		[3]byte{byte(opRunSetExec), 0, 2},
		[3]byte{byte(opMove), 0, 1},
		[3]byte{byte(opRunAckHandoff), 0, 0},
		[3]byte{byte(opSimulateCrashAndReload), 0, 0},
		[3]byte{byte(opEndRun), 0, 3},
	))

	// Seed 2: Non-interference (I1): committed session + aborted run interleaved with SetName, SetTitles, SetCheckpoint.
	f.Add(encodeOps(
		[3]byte{byte(opBeginRun), 0, 1},
		[3]byte{byte(opCommitRun), 0, 0},
		[3]byte{byte(opEndRun), 0, 0},
		[3]byte{byte(opBeginRun), 0, 2},
		[3]byte{byte(opRunSetHint), 0, 0},
		[3]byte{byte(opRunReportProvider), 0, 15},
		[3]byte{byte(opRunBindConversation), 0, 1},
		[3]byte{byte(opRunSetAgentTitle), 0, 0},
		[3]byte{byte(opRunSetExec), 0, 0},
		[3]byte{byte(opSetName), 0, 1},
		[3]byte{byte(opSetTitles), 0, 2},
		[3]byte{byte(opSetCheckpoint), 0, 7},
		[3]byte{byte(opAbortRun), 0, 0},
		[3]byte{byte(opSimulateCrashAndReload), 0, 0},
	))

	// Seed 3: COW disk write fault injection (I4) across multiple durable ops + recovery.
	f.Add(encodeOps(
		[3]byte{byte(opBeginRun), 0, 1},
		[3]byte{byte(opCommitRun), 0, 0},
		[3]byte{byte(opFailNextDiskWrite), 0, 0},
		[3]byte{byte(opSetName), 0, 1},
		[3]byte{byte(opFailNextDiskWrite), 0, 0},
		[3]byte{byte(opMove), 0, 1},
		[3]byte{byte(opFailNextDiskWrite), 0, 0},
		[3]byte{byte(opCommitSwitch), 0, 2},
		[3]byte{byte(opFailNextDiskWrite), 0, 0},
		[3]byte{byte(opEndRun), 0, 1},
		[3]byte{byte(opEndRun), 0, 1},
		[3]byte{byte(opRelocateHome), 0, 0},
		[3]byte{byte(opSimulateCrashAndReload), 0, 0},
	))

	// Seed 4: Multi-session interleaving + crash while starting + abort after reload.
	f.Add(encodeOps(
		[3]byte{byte(opAcquireLease), 0, 0},
		[3]byte{byte(opBeginRun), 0, 1},
		[3]byte{byte(opBeginRun), 1, 2},
		[3]byte{byte(opRunSetHint), 1, 0},
		[3]byte{byte(opCommitRun), 1, 0},
		[3]byte{byte(opSimulateCrashAndReload), 0, 0},
		[3]byte{byte(opAbortRun), 0, 0},
		[3]byte{byte(opCommitSwitch), 1, 2},
		[3]byte{byte(opEndRun), 1, 1},
		[3]byte{byte(opRelocateHome), 1, 0},
	))

	// Seed 5: Empty & short inputs (R9 edge case).
	f.Add([]byte{})
	f.Add([]byte{0, 1})

	// Seed 6: ABA on Name + Checkpoint seq regression/advance + SetTitles during aborted Run (R9).
	f.Add(encodeOps(
		[3]byte{byte(opBeginRun), 0, 2},
		[3]byte{byte(opCommitRun), 0, 0},
		[3]byte{byte(opEndRun), 0, 1},
		[3]byte{byte(opSetName), 0, 1},
		[3]byte{byte(opSetCheckpoint), 0, 10},
		[3]byte{byte(opBeginRun), 0, 0}, // attempts weaker sandbox (ratcheted) + later aborted
		[3]byte{byte(opSetName), 0, 2},
		[3]byte{byte(opSetName), 0, 1},
		[3]byte{byte(opSetTitles), 0, 3},
		[3]byte{byte(opSetCheckpoint), 0, 4},  // regression rejected
		[3]byte{byte(opSetCheckpoint), 0, 12}, // advance accepted
		[3]byte{byte(opAbortRun), 0, 0},
		[3]byte{byte(opSimulateCrashAndReload), 0, 0},
	))

	// Seed 7: Early OSC 7577 explicit nil hint clear overriding AppliedHint on CommitRun (R9 note 1).
	f.Add(encodeOps(
		[3]byte{byte(opBeginRun), 0, 1},
		[3]byte{byte(opRunSetHint), 0, 0}, // set non-nil hint
		[3]byte{byte(opRunSetHint), 0, 1}, // explicit nil clear
		[3]byte{byte(opCommitRun), 0, 0},  // arg2%2==0 supplies non-nil AppliedHint
		[3]byte{byte(opSimulateCrashAndReload), 0, 0},
	))

	// Seed 8: Failed disk write on BeginRun/Move followed by independent SetName + reload (C1/I4).
	f.Add(encodeOps(
		[3]byte{byte(opBeginRun), 0, 1},
		[3]byte{byte(opCommitRun), 0, 0},
		[3]byte{byte(opEndRun), 0, 0},
		[3]byte{byte(opFailNextDiskWrite), 0, 0},
		[3]byte{byte(opBeginRun), 0, 2}, // fails write -> zero phantom Run
		[3]byte{byte(opFailNextDiskWrite), 0, 0},
		[3]byte{byte(opMove), 0, 1}, // fails write -> zero phantom Move
		[3]byte{byte(opSetName), 0, 3},
		[3]byte{byte(opSimulateCrashAndReload), 0, 0},
	))

	// Seed 9: CaptureShutdown during PhaseStarting + AbortRun (must not mutate Record) vs PhaseLive (R9 #1).
	f.Add(encodeOps(
		[3]byte{byte(opBeginRun), 0, 1},
		[3]byte{byte(opCommitRun), 0, 0},
		[3]byte{byte(opEndRun), 0, 1}, // ClearRestore=true (WasRunning=false, Hint=nil)
		[3]byte{byte(opBeginRun), 0, 1},
		[3]byte{byte(opCaptureShutdown), 0, 0}, // PhaseStarting -> MUST be no-op!
		[3]byte{byte(opAbortRun), 0, 0},
		[3]byte{byte(opCaptureShutdown), 0, 0}, // At-rest stopped -> MUST be no-op!
		[3]byte{byte(opBeginRun), 0, 1},
		[3]byte{byte(opCommitRun), 0, 0},
		[3]byte{byte(opCaptureShutdown), 0, 0}, // PhaseLive -> updates Restore!
		[3]byte{byte(opSimulateCrashAndReload), 0, 0},
	))

	f.Fuzz(func(t *testing.T, data []byte) {
		ops := decodeStoreOps(data)
		if len(ops) == 0 {
			return
		}
		const nodeID = "fuzz-node"

		// Execute σ with I4 fault injection and crash-reload durability checks.
		resFull := executeStoreOps(t, nodeID, ops, true)

		// Non-interference oracle (I1): Exec(σ) == Exec(stripAbortedRuns(σ)) modulo Revs.
		if len(resFull.abortedAttempts) > 0 {
			stripped := stripAbortedOps(resFull)
			resStripped := executeStoreOps(t, nodeID, stripped, false)
			assertSnapshotsEqual(t, "I1 non-interference Exec(σ) vs Exec(stripAbortedRuns(σ))",
				nodeID, resFull.recs, resFull.runs, resStripped.recs, resStripped.runs, true)
		}
	})
}
