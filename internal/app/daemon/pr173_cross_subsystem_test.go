package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/metaprompt"
	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestPR173CrossSubsystemLifecycleEndToEnd verifies PR-1..PR-5 operating together
// in a single daemon lifecycle:
//   - PR-5 launchgate.CheckedLaunch + sandboxFor lattice + PR-3 sessionstore v2 + PR-4 ScopeLive ExecRef
//   - PR-1 fail-closed endpoint-only ACP refusal with 0 network dials under sandboxed parent ExecRef
//   - PR-4 D3 & #187-3: closing the sandboxed session revokes ExecRef while preserving immutable Origin floor
//   - PR-2 PromotionLedger + real Git repo + .gitignore'd .env survival across crash & reload
//   - PR-2 Move-Then-Verify Retire (unapproved refusal preserving .env, then explicit approved Retire)
func TestPR173CrossSubsystemLifecycleEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell and git integration test")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("MAKO_HOME", t.TempDir())

	// 1. Set up a real Git repository with .gitignore'd .env + tracked/untracked files.
	repo := t.TempDir()
	t.Cleanup(func() { _ = os.RemoveAll(repo + ".worktrees") })
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@mako.local"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit(repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", "-A")
	runGit(repo, "commit", "-q", "-m", "init")
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("v2-dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("MAIN_SECRET=keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Start fake endpoint-only ACP server and daemon with sandboxed + unsandboxed + remote-acp agents.
	remote := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	cfgDir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "e2e-node"
	cfg.P2P.Disabled = true
	cfg.Agents = map[string]agentspec.Agent{
		"worker": {Command: []string{"/bin/sh", "-c", "sleep 30"}},
		"boxed": {
			Command: []string{"/bin/sh", "-c", "sleep 30"},
			Sandbox: agentspec.SandboxWorkspace,
		},
		"remote-acp": remote.agent(),
	}

	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.mcp = nil
	d.dir = cfgDir
	d.ctx = t.Context()
	conf := &recordingConfinement{}
	d.confinement = conf
	if err := d.loadSessions(cfgDir); err != nil {
		t.Fatalf("loadSessions: %v", err)
	}
	t.Cleanup(func() { closeTestDaemonSessions(d) })

	// 3. Stage A: Start sandboxed session in a separate project dir (so repo isn't sandbox-tainted for promotion).
	boxedDir := t.TempDir()
	boxedSess, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "boxed",
		Project: boxedDir,
	})
	if err != nil {
		t.Fatalf("openSession(boxed): %v", err)
	}

	boxedRef, err := d.storeSessions().LiveExecRef(boxedSess.ID())
	if err != nil {
		t.Fatalf("LiveExecRef(boxed): %v", err)
	}
	if boxedRef.Scope() != sessionstore.ScopeLive || boxedRef.Origin().SandboxFloor != agentspec.SandboxWorkspace {
		t.Fatalf("boxed LiveExecRef = (scope=%s, floor=%q), want (live, workspace)", boxedRef.Scope(), boxedRef.Origin().SandboxFloor)
	}
	if len(conf.recordedCalls()) == 0 {
		t.Fatal("expected sandboxed launch to pass through launchgate.CheckedLaunch confinement")
	}

	// Sandboxed parent meta-prompt host MUST refuse endpoint-only ACP with 0 network dials (PR-1 + PR-4 + PR-5).
	boxedHost := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: boxedSess.ID()}, boxedDir, "", nil, "")
	if err := boxedHost.actsFor(); err != nil {
		t.Fatalf("boxedHost.actsFor: %v", err)
	}
	if _, err := boxedHost.Spawn(t.Context(), metaprompt.SpawnRequest{Agent: "remote-acp", Prompt: "hi"}); !errors.Is(err, errSandboxEndpoint) {
		t.Fatalf("boxedHost.Spawn(remote-acp) err = %v, want errSandboxEndpoint", err)
	}
	if _, err := boxedHost.Ask(t.Context(), metaprompt.AskRequest{Agent: "remote-acp", Prompt: "hi"}); !errors.Is(err, errSandboxEndpoint) {
		t.Fatalf("boxedHost.Ask(remote-acp) err = %v, want errSandboxEndpoint", err)
	}
	if n := remote.accepts.Load(); n != 0 {
		t.Fatalf("sandboxed host dialed remote ACP endpoint %d times, want 0", n)
	}

	// Rename boxed session and close it: verify D3 rejection + #187-3 immutable floor retention.
	if _, err := d.storeSessions().SetName(boxedSess.ID(), "Boxed-v1"); err != nil {
		t.Fatalf("SetName(boxed): %v", err)
	}
	boxedSess.Close()
	d.waitSessionCleanup(boxedSess)
	if d.storeSessions().HasRun(boxedSess.ID()) {
		t.Fatal("closed boxed session still has an active Run (D3 violation)")
	}
	if boxedHost.actsFor() == nil {
		t.Fatal("closed boxedHost still admitted by actsFor (D3 violation)")
	}
	if got := boxedHost.sandboxFloor(); got != agentspec.SandboxWorkspace {
		t.Fatalf("closed boxedHost.sandboxFloor() = %q, want workspace (#187-3)", got)
	}

	// 4. Stage B: Start unsandboxed worker session in repo, set independent Meta & Checkpoint.
	workerSess, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "worker",
		Project: repo,
	})
	if err != nil {
		t.Fatalf("openSession(worker): %v", err)
	}
	if _, err := d.storeSessions().SetName(workerSess.ID(), "PromoteMe"); err != nil {
		t.Fatalf("SetName(worker): %v", err)
	}
	d.storeSessions().SetCheckpoint(workerSess.ID(), sessionstore.TurnCheckpoint{
		Commit:      "deadbeef",
		WorktreeKey: workerSess.ID(),
		Captured:    true,
		Seq:         5,
	})

	// Simulate a mid-promotion crash at PromoMade with a .gitignore'd .env file in the new worktree.
	var (
		recMu       sync.Mutex
		destructive []string
	)
	autoCtx := gitops.WithGitCommandObserver(t.Context(), func(_ string, args []string) {
		if gitops.IsDestructiveGitCommand(args) {
			recMu.Lock()
			destructive = append(destructive, strings.Join(args, " "))
			recMu.Unlock()
		}
	})

	tok, err := gitops.NewPromotionToken()
	if err != nil {
		t.Fatal(err)
	}
	prep, err := gitops.PreparePromotion(autoCtx, gitops.PromoteOptions{
		SessionID: workerSess.ID(),
		Token:     tok,
		Project:   repo,
		OnBeforeCreate: func(mark gitops.PromotionMark) error {
			return d.promotions.Put(PromotionEntry{
				Token:          mark.Token,
				SessionID:      workerSess.ID(),
				Repo:           mark.Repo,
				SourceProject:  repo,
				WorktreePath:   mark.WorktreePath,
				DestProject:    mark.DestProject,
				Branch:         mark.Branch,
				BaseOID:        mark.BaseOID,
				SnapshotPrefix: mark.SnapshotPrefix,
				Phase:          PromoIntended,
			})
		},
	})
	if err != nil {
		t.Fatalf("PreparePromotion: %v", err)
	}
	wtEnvPath := filepath.Join(prep.Made.Path, ".env")
	if err := os.WriteFile(wtEnvPath, []byte("WT_SECRET=must-survive\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.promotions.Update(tok, func(e *PromotionEntry) error {
		e.Phase = PromoMade
		e.BootstrapFiles = prep.BootstrapFiles
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.storeSessions().Flush(); err != nil {
		t.Fatal(err)
	}

	// Verify sessions.v2.json contains ZERO ephemeral UI state fields (I2).
	v2Raw, err := os.ReadFile(filepath.Join(cfgDir, sessionstore.V2Filename))
	if err != nil {
		t.Fatalf("read sessions.v2.json: %v", err)
	}
	var v2Map map[string]any
	if err := json.Unmarshal(v2Raw, &v2Map); err != nil {
		t.Fatalf("parse sessions.v2.json: %v", err)
	}
	if recs, ok := v2Map["records"].(map[string]any); ok {
		for sid, rawRec := range recs {
			recMap, _ := rawRec.(map[string]any)
			for _, forbidden := range []string{"state", "busy", "idle", "status", "approval", "dialog", "caps"} {
				if _, leaked := recMap[forbidden]; leaked {
					t.Fatalf("sessions.v2.json record %s leaked ephemeral UI field %q", sid, forbidden)
				}
			}
		}
	}

	// Close live sessions (simulating crash) and boot a fresh Daemon against the same cfgDir.
	closeTestDaemonSessions(d)

	d2 := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d2.mcp = nil
	d2.dir = cfgDir
	d2.ctx = t.Context()
	if err := d2.loadSessions(cfgDir); err != nil {
		t.Fatalf("d2.loadSessions: %v", err)
	}
	d2.reconcilePromotions(autoCtx)

	// Zero destructive Git commands on automatic boot reconciliation (I5).
	recMu.Lock()
	gotDest := append([]string(nil), destructive...)
	recMu.Unlock()
	if len(gotDest) > 0 {
		t.Fatalf("automatic boot reconciliation ran destructive Git commands: %v", gotDest)
	}

	// Crashed promotion became PromoOrphaned and its .gitignore'd .env survived 100% (B1, I5, I6).
	entry, ok := d2.promotions.Get(tok)
	if !ok || entry.Phase != PromoOrphaned {
		t.Fatalf("reconciled promotion entry = (%+v, ok=%v), want PromoOrphaned", entry, ok)
	}
	if got, err := os.ReadFile(wtEnvPath); err != nil || string(got) != "WT_SECRET=must-survive\n" {
		t.Fatalf("orphaned worktree .env = %q (err=%v), want preserved secret", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(repo, ".env")); err != nil || string(got) != "MAIN_SECRET=keep\n" {
		t.Fatalf("main checkout .env = %q (err=%v), want preserved secret", got, err)
	}

	// Worker independent Meta & Checkpoint + Boxed Sandbox survived reload intact (I1, I2, I8).
	wRec, ok := d2.storeSessions().Get(workerSess.ID())
	if !ok || wRec.Meta.Name != "PromoteMe" || wRec.Checkpoint == nil || wRec.Checkpoint.Seq != 5 {
		t.Fatalf("reloaded worker record lost Meta/Checkpoint: ok=%v rec=%+v", ok, wRec)
	}
	bRec, ok := d2.storeSessions().Get(boxedSess.ID())
	if !ok || bRec.Meta.Name != "Boxed-v1" || bRec.Def.Sandbox != agentspec.SandboxWorkspace {
		t.Fatalf("reloaded boxed record lost Meta/Sandbox: ok=%v rec=%+v", ok, bRec)
	}

	// Unapproved Retire refuses to delete .env; explicit authorized Retire cleans up cleanly (I5, I6).
	refused, err := d2.resolveWorktreeLeftover(t.Context(), &protocol.ResolveWorktreeLeftover{
		Token:  tok,
		Action: protocol.LeftoverActionRetire,
	})
	if err == nil && refused.GetResolved() {
		t.Fatal("unapproved Retire removed orphaned worktree containing .env")
	}
	if _, err := os.Stat(wtEnvPath); err != nil {
		t.Fatalf(".env vanished after refused Retire: %v", err)
	}

	approved, err := d2.resolveWorktreeLeftover(t.Context(), &protocol.ResolveWorktreeLeftover{
		Token:          tok,
		Action:         protocol.LeftoverActionRetire,
		AllowModified:  true,
		AllowUntracked: true,
		AllowIgnored:   true,
		DeleteBranch:   true,
	})
	if err != nil || !approved.GetResolved() {
		t.Fatalf("authorized Retire failed: res=%+v err=%v", approved, err)
	}
	if _, ok := d2.promotions.Get(tok); ok {
		t.Fatal("ledger entry still present after authorized Retire")
	}
}

// TestPR173CrossSubsystemSchedulesSynctest deterministically exercises cross-subsystem
// concurrency schedules inside testing/synctest bubbles (zero sleeps, zero flakiness):
//  1. Boot restore ticket vs concurrent Promotion Move serialized on unified Lease (#187-1, I3).
//  2. HomeReadGate exclusion vs TryAcquireHomeExclusive + CaptureShutdown during PhaseStarting
//     + ScopeProbe sink refusal + AbortRun release (#187-2, I1, I3, I8).
func TestPR173CrossSubsystemSchedulesSynctest(t *testing.T) {
	t.Run("boot_restore_waits_for_promotion_lease_and_observes_new_rev", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			st := sessionstore.New("sync-node", slog.New(slog.DiscardHandler))

			// Seed a stopped session that wants boot auto-restore at Rev=1 in /repo.
			seedLease, err := st.AcquireLease(t.Context(), "s-promo", sessionstore.LeaseStart)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.Commit(func(tx *sessionstore.Tx) error {
				_, err := tx.SeedRecord(seedLease, sessionstore.Record{
					ID:  "s-promo",
					Rev: 1,
					Def: sessionstore.Definition{
						NodeID:  "sync-node",
						Agent:   "shell",
						Request: &protocol.OpenSession{Agent: "shell", Project: "/repo"},
					},
					Place:   sessionstore.Place{Project: "/repo"},
					Restore: sessionstore.RestorePolicy{WasRunning: true},
				})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			seedLease.Release()

			// Collect boot restore tickets BEFORE promotion runs (#187-1).
			tickets := st.RestoreTickets()
			if len(tickets) != 1 || tickets[0].ExpectedRev != 1 {
				t.Fatalf("RestoreTickets = %+v, want [{s-promo 1}]", tickets)
			}

			// Acquire LeasePromote before boot restore enters AcquireLease.
			promoLease, err := st.AcquireLease(t.Context(), "s-promo", sessionstore.LeasePromote)
			if err != nil {
				t.Fatal(err)
			}

			var restoreAcquired atomic.Bool
			var observedRev uint64
			var observedProject string
			restoreDone := make(chan struct{})
			go func() {
				defer close(restoreDone)
				rl, lerr := st.AcquireLease(context.Background(), tickets[0].SessionID, sessionstore.LeaseRestore)
				if lerr != nil {
					return
				}
				defer rl.Release()
				restoreAcquired.Store(true)
				if rec, ok := st.Get(tickets[0].SessionID); ok {
					observedRev = rec.Rev
					observedProject = rec.Place.Project
				}
			}()

			// Deterministically confirm boot restore is parked on LeasePromote.
			synctest.Wait()
			if restoreAcquired.Load() {
				t.Fatal("boot restore acquired Lease while Promotion held LeasePromote")
			}

			// Commit promotion Move under LeasePromote, then release.
			if err := st.Commit(func(tx *sessionstore.Tx) error {
				_, merr := tx.Move(promoLease, sessionstore.MoveOpts{
					ExpectedProject: "/repo",
					Place: sessionstore.Place{
						Project:        "/repo.worktrees/wt-1",
						Worktree:       &protocol.Worktree{Repo: "/repo", Path: "/repo.worktrees/wt-1", Branch: "feat/1"},
						PromotionToken: "prm_sync_1",
					},
					Request: &protocol.OpenSession{Agent: "shell", Project: "/repo.worktrees/wt-1"},
				})
				return merr
			}); err != nil {
				t.Fatal(err)
			}
			promoLease.Release()

			synctest.Wait()
			<-restoreDone

			if !restoreAcquired.Load() {
				t.Fatal("boot restore did not wake after LeasePromote release")
			}
			if observedRev == tickets[0].ExpectedRev {
				t.Fatalf("boot restore observed stale Rev=%d after Promotion Move", observedRev)
			}
			if observedProject != "/repo.worktrees/wt-1" {
				t.Fatalf("boot restore observed stale Project=%q, want /repo.worktrees/wt-1", observedProject)
			}
		})
	})

	t.Run("home_gate_and_phase_starting_isolation_on_abort", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			st := sessionstore.New("sync-node", slog.New(slog.DiscardHandler))

			// Seed an existing stopped session with WasRunning=false, Name="Original".
			l0, err := st.AcquireLease(t.Context(), "s-home", sessionstore.LeaseStart)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.Commit(func(tx *sessionstore.Tx) error {
				_, err := tx.SeedRecord(l0, sessionstore.Record{
					ID:      "s-home",
					Def:     sessionstore.Definition{NodeID: "sync-node", Agent: "codex"},
					Meta:    sessionstore.Meta{Name: "Original"},
					Place:   sessionstore.Place{Project: "/proj"},
					Conv:    sessionstore.Conversation{TranscriptPath: "/old-home/t.jsonl"},
					Restore: sessionstore.RestorePolicy{WasRunning: false},
				})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			l0.Release()

			// Start an in-flight attempt: Lease -> HomeReadGate -> BeginRun -> BeginExec(ScopeProbe).
			startLease, err := st.AcquireLease(t.Context(), "s-home", sessionstore.LeaseStart)
			if err != nil {
				t.Fatal(err)
			}
			homeRead, err := st.AcquireHomeRead(t.Context(), "codex", "s-home")
			if err != nil {
				t.Fatal(err)
			}
			var run *sessionstore.Run
			if err := st.Commit(func(tx *sessionstore.Tx) error {
				var berr error
				run, berr = tx.BeginRun(startLease, sessionstore.Definition{
					NodeID: "sync-node",
					Agent:  "codex",
				}, sessionstore.Place{Project: "/proj"}, sessionstore.ExecState{RunID: "probe-1"})
				return berr
			}); err != nil {
				t.Fatal(err)
			}
			probeExec, err := st.BeginExec(run, sessionstore.ScopeProbe, "probe-1", sessionstore.ExecOrigin{})
			if err != nil {
				t.Fatal(err)
			}

			// 1. Exclusive home migration MUST be blocked while HomeReadGate + PhaseStarting Run exist (#187-2).
			if gate, busy := st.TryAcquireHomeExclusive("codex"); gate != nil || busy != 1 {
				t.Fatalf("TryAcquireHomeExclusive during in-flight start = (%v, %d), want (nil, 1)", gate, busy)
			}

			// 2. CaptureShutdown during PhaseStarting MUST NOT mutate Record.Restore (I1).
			st.CaptureShutdown([]sessionstore.ShutdownSnapshot{{
				SessionID:  "s-home",
				IsShell:    true,
				RestoreCfg: true,
				Hint:       &resume.Hint{Argv: []string{"bad"}, Source: resume.SourceOSC7577},
			}})
			if rec, _ := st.Get("s-home"); rec.Restore.WasRunning || rec.Restore.Hint != nil {
				t.Fatalf("CaptureShutdown mutated PhaseStarting Record.Restore: %+v", rec.Restore)
			}

			// 3. ScopeProbe MUST be rejected by all Run* sinks (I8).
			if ok, _ := st.RunSetHint(run, &resume.Hint{Argv: []string{"probe"}}); ok {
				t.Fatal("RunSetHint accepted under ScopeProbe")
			}
			if ok := st.RunReportProvider(run, sessionstore.ProviderUpdate{}); ok {
				t.Fatal("RunReportProvider accepted under ScopeProbe")
			}

			// 4. Independent SetName during PhaseStarting survives AbortRun (I1).
			if _, err := st.SetName("s-home", "RenamedDuringStart"); err != nil {
				t.Fatal(err)
			}
			if err := st.Commit(func(tx *sessionstore.Tx) error {
				return tx.AbortRun(startLease, run)
			}); err != nil {
				t.Fatal(err)
			}
			homeRead.Release()
			startLease.Release()

			if !probeExec.Ended() {
				t.Fatal("probeExec was not retired by AbortRun")
			}

			// 5. After AbortRun + HomeReadGate release, home migration succeeds immediately and preserves Meta.
			excl, busy := st.TryAcquireHomeExclusive("codex")
			if excl == nil || busy != 0 {
				t.Fatalf("TryAcquireHomeExclusive after AbortRun = (%v, %d), want (non-nil, 0)", excl, busy)
			}
			if err := st.Commit(func(tx *sessionstore.Tx) error {
				return tx.RelocateHome(excl, map[string]string{"s-home": "/new-home/t.jsonl"})
			}); err != nil {
				t.Fatal(err)
			}
			excl.Release()

			finalRec, ok := st.Get("s-home")
			if !ok {
				t.Fatal("missing final record")
			}
			if finalRec.Meta.Name != "RenamedDuringStart" {
				t.Fatalf("Meta.Name = %q, want RenamedDuringStart", finalRec.Meta.Name)
			}
			if finalRec.Conv.TranscriptPath != "/new-home/t.jsonl" {
				t.Fatalf("TranscriptPath = %q, want /new-home/t.jsonl", finalRec.Conv.TranscriptPath)
			}
			if finalRec.Restore.WasRunning || finalRec.Restore.Hint != nil {
				t.Fatalf("Restore polluted after AbortRun: %+v", finalRec.Restore)
			}
		})
	})
}
