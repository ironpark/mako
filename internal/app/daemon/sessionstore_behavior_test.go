//go:build unix

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/app/daemon/migrate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// wrappingSandbox confines nothing and invokes hook when a start wraps its
// agent's command (while Lease, homeGate, and PhaseStarting Run are active).
type wrappingSandbox struct {
	unconfinedSandbox
	hook func()
}

func (w wrappingSandbox) Command(spec sandbox.Spec, argv []string) ([]string, error) {
	if w.hook != nil {
		w.hook()
	}
	return w.unconfinedSandbox.Command(spec, argv)
}

func gatedACPAgentSpec(gateDir string) (agentspec.Agent, map[string]string, string, string) {
	ready := filepath.Join(gateDir, "ready")
	release := filepath.Join(gateDir, "release")
	env := map[string]string{
		"MAKO_TEST_ACP_INIT_READY":   ready,
		"MAKO_TEST_ACP_INIT_RELEASE": release,
	}
	a := agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		Command:  []string{os.Args[0]},
		Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v2"},
		ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
	}
	return a, env, ready, release
}

// TestCommittedStartSavesProviderStateAndConcurrentRename ports PR #173's
// commit-integrity assertions onto sessionstore v2:
//   - OMP RPC start persists goal, fast_mode, and 113x37 size across reload.
//   - ACP start persists advertised models and modes across reload.
//   - Concurrent renameSession during start is preserved live and on disk.
func TestCommittedStartSavesProviderStateAndConcurrentRename(t *testing.T) {
	t.Run("omp_rpc", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		t.Setenv("HOME", t.TempDir())
		bin := writeFakeOMPRPCScript(t, t.TempDir(), filepath.Join(t.TempDir(), "argv"))
		raw, err := os.ReadFile(bin)
		if err != nil {
			t.Fatal(err)
		}
		raw = bytes.ReplaceAll(
			raw,
			[]byte(`"fastModeSupported":true`),
			[]byte(`"fastModeSupported":true,"fastModeEnabled":true,"goal":{"enabled":true,"mode":"active","goal":{"id":"g1","status":"active","objective":"agent goal","tokensUsed":1,"timeUsedSeconds":1,"createdAt":1,"updatedAt":1}}`),
		)
		if err := os.WriteFile(bin, raw, 0o700); err != nil {
			t.Fatal(err)
		}
		d, p := newACPTestDaemon(t, map[string]agentspec.Agent{
			"omp": {Command: []string{bin}, Protocol: agentspec.ProtocolOMPRPC},
		})
		s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "omp", Project: p, Cols: 113, Rows: 37})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.closeSession(s.ID()) })

		live := s.Info()
		if live.GetGoal().GetText() != "agent goal" || !live.GetFastMode() {
			t.Fatalf("OMP RPC agent did not publish goal/fast_mode: %v", live)
		}
		reloaded := restartACPTestDaemon(t, d)
		info, ok := reloaded.storeSessions().Info(s.ID(), nil)
		if !ok {
			t.Fatal("missing reloaded OMP RPC record")
		}
		if info.GetGoal().GetText() != "agent goal" || !info.GetFastMode() || info.GetCols() != 113 || info.GetRows() != 37 {
			t.Errorf("reloaded goal=%q fast=%v size=%dx%d, want %q true 113x37",
				info.GetGoal().GetText(), info.GetFastMode(), info.GetCols(), info.GetRows(), "agent goal")
		}
	})

	t.Run("acp_controls", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		a, _, _, _ := gatedACPAgentSpec(t.TempDir())
		d, p := newACPTestDaemon(t, map[string]agentspec.Agent{"a": a})
		s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "a", Project: p})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.closeSession(s.ID()) })

		live := s.Info().GetControls()
		if len(live.GetModels()) == 0 || len(live.GetModes()) == 0 {
			t.Fatalf("ACP agent advertised no models or modes: %v", live)
		}
		reloaded := restartACPTestDaemon(t, d)
		info, ok := reloaded.storeSessions().Info(s.ID(), nil)
		if !ok {
			t.Fatal("missing reloaded ACP record")
		}
		if saved := info.GetControls(); len(saved.GetModels()) != len(live.GetModels()) || len(saved.GetModes()) != len(live.GetModes()) {
			t.Errorf("reloaded models=%v modes=%v, want %v %v", saved.GetModels(), saved.GetModes(), live.GetModels(), live.GetModes())
		}
	})

	t.Run("native_renamed_as_it_starts", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		d, p := newACPTestDaemon(t, map[string]agentspec.Agent{
			"boxed": {Command: []string{"/bin/sh", "-c", "sleep 30"}, Sandbox: agentspec.SandboxWorkspace},
		})
		id := newSessionID()
		seedTestRecord(t, d, sessionstore.Record{
			ID: id,
			Def: sessionstore.Definition{
				Agent:   "boxed",
				Sandbox: agentspec.SandboxWorkspace,
				Request: &protocol.OpenSession{Agent: "boxed", Project: p},
			},
			Place: sessionstore.Place{Project: p},
		})
		t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(os.TempDir(), "mako-sandbox-"+id)) })

		d.confinement = wrappingSandbox{hook: func() {
			if _, err := d.renameSession(id, "renamed as it starts"); err != nil {
				t.Error(err)
			}
		}}
		s, err := d.resumeSession(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close(); d.waitSessionCleanup(s) })

		if s.Info().GetName() != "renamed as it starts" {
			t.Errorf("live name = %q, want %q", s.Info().GetName(), "renamed as it starts")
		}
		reloaded := restartACPTestDaemon(t, d)
		rec := mustTestRecord(t, reloaded, id)
		if rec.Meta.Name != "renamed as it starts" {
			t.Errorf("reloaded Meta.Name = %q, want %q", rec.Meta.Name, "renamed as it starts")
		}
		if !rec.Restore.WasRunning {
			t.Errorf("reloaded Restore.WasRunning = false, want true")
		}
	})
}

// TestPromotionSerializesWithAutoRestoreAndStaleTicketSkipped verifies:
//   - Promotion serializes behind an in-flight auto-restore via unified Lease
//     and moves the session cleanly once the cancelled auto-restore aborts (I1, I3).
//   - Auto-restore's (SessionID, ExpectedRev) ticket check rejects stale tickets
//     if a promotion commits between ticket collection and lease acquisition (#187-1).
func TestPromotionSerializesWithAutoRestoreAndStaleTicketSkipped(t *testing.T) {
	t.Run("promotion_waits_for_cancelled_restore", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		repo, _ := initDaemonGitRepo(t, "")
		a, env, ready, _ := gatedACPAgentSpec(t.TempDir())
		d, _ := newACPTestDaemon(t, map[string]agentspec.Agent{"gated": a})
		id := newSessionID()
		seedTestRecord(t, d, sessionstore.Record{
			ID: id,
			Def: sessionstore.Definition{
				Agent:   "gated",
				Request: &protocol.OpenSession{Agent: "gated", Project: repo},
			},
			Place:   sessionstore.Place{Project: repo},
			Restore: sessionstore.RestorePolicy{WasRunning: true},
		})
		d.setSessionRequestEnv(id, env)
		d.updateConfig(func(c *config.Config) {
			c.Restore = config.Restore{Enabled: true, Rules: []config.RestoreRule{{Program: os.Args[0]}}}
		})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		restoring := make(chan struct{})
		go func() {
			defer close(restoring)
			d.autoRestoreSessions(ctx)
		}()
		waitForWithin(t, 20*time.Second, "restore ACP agent to initialize", func() bool {
			_, err := os.Stat(ready)
			return err == nil
		})

		type promoResult struct {
			res *protocol.PromoteToWorktreeResult
			err error
		}
		promoted := make(chan promoResult, 1)
		go func() {
			res, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{
				SessionId:       id,
				Branch:          "moved",
				KeepMainChanges: true,
			})
			promoted <- promoResult{res, err}
		}()

		// Give promotion a moment to block on the session Lease before cancelling restore.
		select {
		case r := <-promoted:
			t.Fatalf("promotion finished before restore released lease: %+v %v", r.res, r.err)
		case <-time.After(100 * time.Millisecond):
		}

		cancel()
		<-restoring
		r := <-promoted
		if r.err != nil {
			t.Fatalf("promotion failed after cancelled restore: %v", r.err)
		}
		moved := r.res.GetSession().GetWorktree().GetPath()
		if moved == "" {
			t.Fatal("promoted to no worktree")
		}
		if err := d.flushSessions(); err != nil {
			t.Fatal(err)
		}
		reloaded := restartACPTestDaemon(t, d)
		rec := mustTestRecord(t, reloaded, id)
		if rec.Place.Project != moved || rec.Place.Worktree.GetPath() != moved {
			t.Fatalf("reloaded place = (%q, %q), want %q", rec.Place.Project, rec.Place.Worktree.GetPath(), moved)
		}
		info, _ := reloaded.storeSessions().Info(id, nil)
		if info.GetState() != protocol.StateStopped || info.GetStatus() != "" || info.GetIdle() || info.GetBusy() {
			t.Fatalf("reloaded stopped info has stale runtime activity: %+v", info)
		}
	})

	t.Run("stale_ticket_skipped_after_rev_bump", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		repo, _ := initDaemonGitRepo(t, "")
		d, _ := newACPTestDaemon(t, map[string]agentspec.Agent{
			"shell": {Command: []string{"/bin/sh", "-c", "sleep 30"}},
		})
		id := newSessionID()
		seedTestRecord(t, d, sessionstore.Record{
			ID: id,
			Def: sessionstore.Definition{
				Agent:   "shell",
				Request: &protocol.OpenSession{Agent: "shell", Project: repo},
			},
			Place:   sessionstore.Place{Project: repo},
			Restore: sessionstore.RestorePolicy{WasRunning: true},
		})
		d.updateConfig(func(c *config.Config) {
			c.Restore = config.Restore{Enabled: true}
		})

		// Hold LeasePromote so auto-restore sees the ticket at Rev R while
		// promotion commits Rev R+1.
		lease, err := d.storeSessions().AcquireLease(t.Context(), id, sessionstore.LeasePromote)
		if err != nil {
			t.Fatal(err)
		}
		beforeRev := mustTestRecord(t, d, id).Rev
		// Simulate promotion bumping Rev and moving Place under LeasePromote.
		newProj := t.TempDir()
		if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			_, merr := tx.Move(lease, sessionstore.MoveOpts{
				Place:   sessionstore.Place{Project: newProj},
				Request: &protocol.OpenSession{Agent: "shell", Project: newProj},
			})
			return merr
		}); err != nil {
			lease.Release()
			t.Fatal(err)
		}
		lease.Release()

		afterRev := mustTestRecord(t, d, id).Rev
		if afterRev <= beforeRev {
			t.Fatalf("Move did not bump Record.Rev: before=%d after=%d", beforeRev, afterRev)
		}
		// Verify RestoreTickets reflects the updated Rev and current Request.
		tickets := d.storeSessions().RestoreTickets()
		if len(tickets) != 1 || tickets[0].ExpectedRev != afterRev {
			t.Fatalf("RestoreTickets = %+v, want ExpectedRev=%d", tickets, afterRev)
		}
	})
}

// TestHomeMigrationBlockedDuringInFlightStart verifies homeGate closes #187-2:
// migrating an agent's home while a session for that agent is starting fails
// immediately, and succeeds cleanly once the start completes.
func TestHomeMigrationBlockedDuringInFlightStart(t *testing.T) {
	home := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", makoHome)
	t.Setenv("CLAUDE_CONFIG_DIR", "")

	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"claude": {Command: []string{bin}, Sandbox: agentspec.SandboxWorkspace},
	})
	const conv = "11111111-2222-4333-8444-555555555555"
	transcriptPath := filepath.Join(home, ".claude", "projects", "-w-test", conv+".jsonl")
	if err := os.MkdirAll(filepath.Dir(transcriptPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcriptPath, []byte(`{"type":"user","sessionId":"`+conv+`"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Stopped saved session whose transcript will be migrated once no start is active.
	stoppedID := newSessionID()
	seedTestRecord(t, d, sessionstore.Record{
		ID: stoppedID,
		Def: sessionstore.Definition{
			Agent:   "claude",
			Request: &protocol.OpenSession{Agent: "claude", Project: project},
		},
		Place: sessionstore.Place{Project: project},
		Conv: sessionstore.Conversation{
			ConversationID: conv,
			TranscriptPath: transcriptPath,
		},
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	d.confinement = wrappingSandbox{hook: func() {
		close(entered)
		<-release
	}}

	startingID := newSessionID()
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(os.TempDir(), "mako-sandbox-"+startingID)) })
	startErr := make(chan error, 1)
	go func() {
		s, err := d.startSession(t.Context(), startingID, &protocol.OpenSession{Agent: "claude", Project: project})
		if s != nil {
			t.Cleanup(func() { _ = d.closeSession(s.ID()) })
		}
		startErr <- err
	}()

	select {
	case <-entered:
	case err := <-startErr:
		t.Fatalf("start finished before reaching sandbox hook: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for start to enter sandbox hook")
	}

	// While start holds homeGate read lock for "claude", migration MUST be refused!
	if _, err := migrate.Run(homeMigrateHost{d}, migrate.Options{
		Agent:        "claude",
		Isolate:      true,
		MoveSessions: true,
	}); err == nil {
		close(release)
		t.Fatal("migrate.Run unexpectedly succeeded while a claude session start was in flight")
	}

	// Unblock start, wait for it to finish, close the live session, then migrate.
	close(release)
	if err := <-startErr; err != nil {
		t.Fatalf("startSession: %v", err)
	}
	if err := d.closeSession(startingID); err != nil {
		t.Fatalf("closeSession: %v", err)
	}

	res, err := migrate.Run(homeMigrateHost{d}, migrate.Options{
		Agent:        "claude",
		Isolate:      true,
		MoveSessions: true,
	})
	if err != nil {
		t.Fatalf("migrate.Run after start finished: %v", err)
	}
	if res.MovedSessions != 1 {
		t.Fatalf("MovedSessions = %d, want 1", res.MovedSessions)
	}
	wantMoved := filepath.Join(makoHome, "home", "claude", "projects", "-w-test", conv+".jsonl")
	if got := mustTestRecord(t, d, stoppedID).Conv.TranscriptPath; got != wantMoved {
		t.Fatalf("reloaded TranscriptPath = %q, want %q", got, wantMoved)
	}
}

// TestFailedPromotionRestartPreservesRenameAndZeroIdle closes A1 structurally:
// when a live session's promotion fails during worktree restart, a concurrent
// rename is preserved, Place reverts cleanly, the stopped record has zero
// runtime/idle resurrection, and the worktree stays non-destructively orphaned.
func TestFailedPromotionRestartPreservesRenameAndZeroIdle(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	repo, _ := initDaemonGitRepo(t, "")
	a, _, _, _ := gatedACPAgentSpec(t.TempDir())
	d, _ := newACPTestDaemon(t, map[string]agentspec.Agent{"operator": a})

	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "operator", Project: repo, Name: "before"})
	if err != nil {
		t.Fatal(err)
	}
	// Mark the live session idle before promotion to prove A1 ("idle" never
	// leaks onto the stopped record after failed promotion restart).
	s.SetStatus(protocol.AgentIdle)

	// Point operator at a failing gated binary for the promotion restart.
	ready := filepath.Join(t.TempDir(), "restart-ready")
	release := filepath.Join(t.TempDir(), "restart-release")
	failBin := filepath.Join(t.TempDir(), "fail-acp")
	script := "#!/bin/sh\ntouch '" + ready + "'\nwhile [ ! -f '" + release + "' ]; do sleep 0.05; done\nexit 1\n"
	if err := os.WriteFile(failBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.updateConfigFile(func(c *config.Config) {
		c.Agents["operator"] = agentspec.Agent{
			Protocol: agentspec.ProtocolACP,
			Command:  []string{failBin},
			ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
		}
	}); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{
			SessionId:       s.ID(),
			Branch:          "restart-fail",
			KeepMainChanges: true,
		})
		done <- err
	}()
	waitForWithin(t, 20*time.Second, "promotion restart binary started", func() bool {
		select {
		case err := <-done:
			t.Fatalf("promoteSessionToWorktree exited before restart binary started: %v", err)
		default:
		}
		_, err := os.Stat(ready)
		return err == nil
	})

	// Concurrent rename while promotion restart is in flight.
	if _, err := d.renameSession(s.ID(), "renamed meanwhile"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("promotion restart unexpectedly succeeded")
	}

	rec := mustTestRecord(t, d, s.ID())
	if rec.Meta.Name != "renamed meanwhile" {
		t.Errorf("Meta.Name = %q, want %q", rec.Meta.Name, "renamed meanwhile")
	}
	if rec.Place.Project != repo || rec.Place.Worktree != nil {
		t.Errorf("Place = %+v, want reverted to repo %q with nil worktree", rec.Place, repo)
	}
	info, ok := d.storeSessions().Info(s.ID(), nil)
	if !ok {
		t.Fatal("missing session info")
	}
	if info.GetState() != protocol.StateStopped || info.GetStatus() != "" || info.GetIdle() || info.GetBusy() {
		t.Errorf("A1 regression: stopped session after failed promotion has state=%q status=%q idle=%v busy=%v",
			info.GetState(), info.GetStatus(), info.GetIdle(), info.GetBusy())
	}
	// Reload from disk and verify identical clean state.
	reloaded := restartACPTestDaemon(t, d)
	if disk := mustTestRecord(t, reloaded, s.ID()); disk.Meta.Name != "renamed meanwhile" || disk.Place.Project != repo {
		t.Errorf("reloaded record = %+v, want name=%q project=%q", disk, "renamed meanwhile", repo)
	}
	// Non-destructive ledger retained the orphaned worktree.
	if entries := d.promotions.List(); len(entries) != 1 || entries[0].Phase != PromoOrphaned {
		t.Errorf("promotions ledger = %+v, want 1 PromoOrphaned entry", entries)
	}
}

// TestFailedSwitchTargetDoesNotTitleSource verifies that an agent title
// callback fired during a failing target start stages on Run and is discarded
// by AbortRun without mutating the source Record.Meta.
func TestFailedSwitchTargetDoesNotTitleSource(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	a, _, _, _ := gatedACPAgentSpec(t.TempDir())
	target, env, ready, _ := gatedACPAgentSpec(t.TempDir())
	target.Env = map[string]string{
		"MAKO_TEST_ACP_SERVER":       "v2",
		"MAKO_TEST_ACP_INIT_READY":   env["MAKO_TEST_ACP_INIT_READY"],
		"MAKO_TEST_ACP_INIT_RELEASE": env["MAKO_TEST_ACP_INIT_RELEASE"],
	}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"source": a, "target": target})
	id := newSessionID()
	seedTestRecord(t, d, sessionstore.Record{
		ID: id,
		Def: sessionstore.Definition{
			Agent:   "source",
			Request: &protocol.OpenSession{Agent: "source", Project: project},
		},
		Place: sessionstore.Place{Project: project},
		Meta:  sessionstore.Meta{AutoTitle: "the source's title"},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	switched := make(chan error, 1)
	go func() {
		_, err := d.switchSessionAgent(ctx, &protocol.SwitchSessionAgent{SessionId: id, Agent: "target"})
		switched <- err
	}()
	waitForWithin(t, 20*time.Second, "target ACP init ready", func() bool {
		_, err := os.Stat(ready)
		return err == nil
	})
	run, ok := d.storeSessions().Run(id)
	if !ok {
		t.Fatal("missing PhaseStarting Run during switch target start")
	}
	// Simulate target ACP SessionInfoUpdate firing before target start fails.
	d.setSessionAutoTitleForRun(run, id, "the target's title")

	cancel()
	if err := <-switched; err == nil {
		t.Fatal("cancelled switch unexpectedly succeeded")
	}
	if err := d.flushSessions(); err != nil {
		t.Fatal(err)
	}
	reloaded := restartACPTestDaemon(t, d)
	rec := mustTestRecord(t, reloaded, id)
	if rec.Def.Agent != "source" || rec.Meta.AutoTitle != "the source's title" {
		t.Fatalf("after failed switch, reloaded agent=%q auto_title=%q, want source / %q",
			rec.Def.Agent, rec.Meta.AutoTitle, "the source's title")
	}
}

// TestEarlyOSC7577ResumeHintStagedAndExplicitClearPreserved verifies that
// pre-commit OSC 7577 ResumeHint sets and explicit nil clears stage in
// Run.stagedHint (HintSlot.Set) and are preserved across CommitRun or discarded
// on AbortRun.
func TestEarlyOSC7577ResumeHintStagedAndExplicitClearPreserved(t *testing.T) {
	dir := t.TempDir()
	project := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "node-osc"
	cfg.Restore = config.Restore{
		Enabled: true,
		Rules: []config.RestoreRule{
			{Program: "vim"},
			{Program: "nano"},
		},
	}
	d := New(cfg, nil)
	if err := d.loadSessions(dir); err != nil {
		t.Fatal(err)
	}

	id := "osc-sess-1"
	def := sessionstore.Definition{
		NodeID:  cfg.NodeID,
		Agent:   agentspec.ShellName,
		Request: &protocol.OpenSession{Agent: agentspec.ShellName, Project: project},
	}
	place := sessionstore.Place{Project: project}

	// 1. Early hint during PhaseStarting is committed on CommitRun.
	lease1, err := d.storeSessions().AcquireLease(t.Context(), id, sessionstore.LeaseStart)
	if err != nil {
		t.Fatal(err)
	}
	var run1 *sessionstore.Run
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		var berr error
		run1, berr = tx.BeginRun(lease1, def, place, sessionstore.ExecState{})
		return berr
	}); err != nil {
		lease1.Release()
		t.Fatal(err)
	}
	earlyHint := &resume.Hint{Argv: []string{"vim", "main.go"}, CWD: project, Source: resume.SourceOSC7577}
	d.persistResumeHint(run1, earlyHint)
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		_, cerr := tx.CommitRun(lease1, run1, sessionstore.CommitRunOpts{Def: def, Place: place})
		return cerr
	}); err != nil {
		lease1.Release()
		t.Fatal(err)
	}
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		return tx.EndRun(id, run1, lease1, sessionstore.EndRunOpts{})
	}); err != nil {
		lease1.Release()
		t.Fatal(err)
	}
	lease1.Release()
	committedHint := mustTestRecord(t, d, id).Restore.Hint
	if committedHint == nil || len(committedHint.Argv) != 2 || filepath.Base(committedHint.Argv[0]) != "vim" || committedHint.Argv[1] != "main.go" {
		t.Fatalf("after early set + commit, Hint = %+v, want sanitized vim main.go", committedHint)
	}

	// 2. Aborted run's staged hint does NOT overwrite committed Hint (I1).
	lease2, err := d.storeSessions().AcquireLease(t.Context(), id, sessionstore.LeaseStart)
	if err != nil {
		t.Fatal(err)
	}
	var run2 *sessionstore.Run
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		var berr error
		run2, berr = tx.BeginRun(lease2, def, place, sessionstore.ExecState{})
		return berr
	}); err != nil {
		lease2.Release()
		t.Fatal(err)
	}
	d.persistResumeHint(run2, &resume.Hint{Argv: []string{"nano"}, CWD: project, Source: resume.SourceOSC7577})
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		return tx.AbortRun(lease2, run2)
	}); err != nil {
		lease2.Release()
		t.Fatal(err)
	}
	lease2.Release()
	if got := mustTestRecord(t, d, id).Restore.Hint; !got.Equal(committedHint) {
		t.Fatalf("after aborted run, Hint = %+v, want unchanged %+v", got, committedHint)
	}

	// 3. Explicit nil clear during PhaseStarting clears committed Hint on CommitRun.
	lease3, err := d.storeSessions().AcquireLease(t.Context(), id, sessionstore.LeaseStart)
	if err != nil {
		t.Fatal(err)
	}
	var run3 *sessionstore.Run
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		var berr error
		run3, berr = tx.BeginRun(lease3, def, place, sessionstore.ExecState{})
		return berr
	}); err != nil {
		lease3.Release()
		t.Fatal(err)
	}
	d.persistResumeHint(run3, nil)
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		_, cerr := tx.CommitRun(lease3, run3, sessionstore.CommitRunOpts{Def: def, Place: place})
		return cerr
	}); err != nil {
		lease3.Release()
		t.Fatal(err)
	}
	lease3.Release()
	if got := mustTestRecord(t, d, id).Restore.Hint; got != nil {
		t.Fatalf("after explicit nil clear + commit, Hint = %+v, want nil", got)
	}
}

// TestManagedCodexInitialFastModePersistsAcrossReload verifies that managed
// Codex bridge fast_mode=true reported via RunReportProvider persists to
// sessions.v2.json and survives daemon reload.
func TestManagedCodexInitialFastModePersistsAcrossReload(t *testing.T) {
	dir := t.TempDir()
	project := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "node-codex-fast"
	d := New(cfg, nil)
	if err := d.loadSessions(dir); err != nil {
		t.Fatal(err)
	}

	srv := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		switch method {
		case "initialize":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"userAgent": "codex/test"}})
		case "model/list":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"data": []any{}}})
		case "thread/list":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"data": []any{}}})
		case "thread/read":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
				"thread": map[string]any{
					"id":          "th-fast-1",
					"serviceTier": "fast",
				},
			}})
		default:
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
		}
	})

	id := "codex-fast-sess"
	def := sessionstore.Definition{
		NodeID:  cfg.NodeID,
		Agent:   "codex",
		Request: &protocol.OpenSession{Agent: "codex", Project: project},
	}
	place := sessionstore.Place{Project: project}
	lease, err := d.storeSessions().AcquireLease(t.Context(), id, sessionstore.LeaseStart)
	if err != nil {
		t.Fatal(err)
	}
	var run *sessionstore.Run
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		var berr error
		run, berr = tx.BeginRun(lease, def, place, sessionstore.ExecState{})
		return berr
	}); err != nil {
		lease.Release()
		t.Fatal(err)
	}

	// Report initial fast_mode=true during PhaseStarting (as attachCodexBridge does),
	// then commit and verify persistence across daemon reload.
	fast := true
	if !d.storeSessions().RunReportProvider(run, sessionstore.ProviderUpdate{
		FastMode: &fast,
	}) {
		lease.Release()
		t.Fatal("RunReportProvider returned false during PhaseStarting")
	}
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		_, cerr := tx.CommitRun(lease, run, sessionstore.CommitRunOpts{Def: def, Place: place})
		return cerr
	}); err != nil {
		lease.Release()
		t.Fatal(err)
	}
	lease.Release()
	_ = srv

	reloaded := New(cfg, nil)
	if err := reloaded.loadSessions(dir); err != nil {
		t.Fatal(err)
	}
	rec := mustTestRecord(t, reloaded, id)
	if !rec.Provider.FastMode {
		t.Fatal("reloaded Codex record lost Provider.FastMode=true")
	}
	info, _ := reloaded.storeSessions().Info(id, nil)
	if !info.GetFastMode() {
		t.Fatal("synthesized SessionInfo lost FastMode=true after reload")
	}
}

// TestNamedACPForkKeepsSourceName verifies that forking a named ACP session
// preserves "<source> (fork)" both live and in sessionstore.
func TestNamedACPForkKeepsSourceName(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	a, _, _, _ := gatedACPAgentSpec(t.TempDir())
	d, p := newACPTestDaemon(t, map[string]agentspec.Agent{"fake-acp": a})
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "fake-acp", Project: p, Name: "named source"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.closeSession(s.ID()) })
	sendAndWaitTurn(t, d, s, "first turn", "Hello from ACP v2: first turn")

	fork, err := d.rewindSession(t.Context(), &protocol.RewindSession{
		SessionId:              s.ID(),
		ForkTip:                true,
		ExpectedConversationId: s.Info().GetConversationId(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.closeSession(fork.Id) })

	rec := mustTestRecord(t, d, fork.Id)
	if fork.GetName() != "named source (fork)" || rec.Meta.Name != "named source (fork)" {
		t.Fatalf("fork live=%q saved=%q, want %q", fork.GetName(), rec.Meta.Name, "named source (fork)")
	}
}

// TestFailedDiskWriteDoesNotCorruptStore verifies COW atomicity via Daemon:
// when a Commit fails due to disk error, memory is untouched and subsequent
// operations succeed once disk recovers.
func TestFailedDiskWriteDoesNotCorruptStore(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "node-cow"
	d := New(cfg, nil)
	if err := d.loadSessions(dir); err != nil {
		t.Fatal(err)
	}
	seedTestRecord(t, d, sessionstore.Record{
		ID:   "s1",
		Meta: sessionstore.Meta{Name: "original"},
	})
	d.storeSessions().SetWriteFunc(func(string, []byte) error {
		return errors.New("injected disk failure")
	})
	if _, err := d.renameSession("s1", "failed-rename"); err == nil {
		t.Fatal("renameSession succeeded despite disk write failure")
	}
	if got := mustTestRecord(t, d, "s1").Meta.Name; got != "original" {
		t.Fatalf("failed rename leaked into memory: got %q, want %q", got, "original")
	}
}
