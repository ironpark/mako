package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	acpproto "github.com/ironpark/mako/internal/agent/acp/proto"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/metaprompt"
	"github.com/ironpark/mako/internal/app/daemon/acpbridge"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestExecD1CodexRestartTiming verifies Invariant I7 / D1:
//   - On Session.Restart entry (OnProcessDown, BEFORE old PTY teardown and
//     prepareRestart), the old *Exec is retired and its derived context is
//     cancelled immediately.
//   - Throughout prepareRestart, both the pre-restart host and any newly
//     constructed host are rejected.
//   - When the replacement PTY starts up (OnProcessUp), a new ScopeLive *Exec
//     is minted BEFORE s.PID() exposes the new PID and BEFORE Restart returns.
//   - No post-Restart rotation occurs, so a host sampled as soon as the
//     replacement PID is running remains valid after Restart returns.
//   - Hook/MCP tokens rotate on Restart so the old generation's token is
//     rejected while the replacement generation's token on disk is accepted.
func TestExecD1CodexRestartTiming(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell sleep fixture")
	}
	t.Setenv("MAKO_HOME", t.TempDir())
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"codex-sim": {Command: []string{"/bin/sh", "-c", "sleep 30"}},
	})
	runDir := t.TempDir()
	d.hookRun = runDir
	if err := ensureTokenDir(runDir, hookTokenDir); err != nil {
		t.Fatal(err)
	}

	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "codex-sim", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Issue a hook token and an agent-MCP/CLI peer token bound to the initial live *Exec.
	if err := d.giveHookToken(s.ID()); err != nil {
		t.Fatal(err)
	}
	origRef, err := d.storeSessions().LiveExecRef(s.ID())
	if err != nil {
		t.Fatalf("LiveExecRef before restart: %v", err)
	}
	d.bindSessionTokensToExec(s.ID(), origRef)
	origHookTok := d.hookToken(s.ID())
	if !d.hookTokens.match(s.ID(), origHookTok) {
		t.Fatal("initial hook token should match before restart")
	}
	origPeer := d.projectAgents.peer(s.ID())
	var origAgentTok string
	if origPeer != nil {
		d.projectAgents.mu.Lock()
		origAgentTok = origPeer.token
		d.projectAgents.mu.Unlock()
		if d.projectAgents.byToken(origAgentTok) != origPeer {
			t.Fatal("initial agent MCP token should match before restart")
		}
	}

	oldPID := s.PID()
	oldHost := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: s.ID()}, project, "", nil, "")
	if err := oldHost.actsFor(); err != nil {
		t.Fatalf("oldHost.actsFor before restart: %v", err)
	}
	oldOpCtx, cancelOldOp := oldHost.execContext(t.Context())
	defer cancelOldOp()

	inPrepare := make(chan struct{})
	releasePrepare := make(chan struct{})
	var midHostValid, midFreshValid atomic.Bool
	var midOldCtxCancelled atomic.Bool
	var midHookTokMatched atomic.Bool

	restartDone := make(chan error, 1)
	go func() {
		restartDone <- s.Restart(func(ctx context.Context) ([]string, map[string]string, error) {
			midHostValid.Store(oldHost.actsFor() == nil)
			midFresh := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: s.ID()}, project, "", nil, "")
			midFreshValid.Store(midFresh.actsFor() == nil)
			midOldCtxCancelled.Store(oldOpCtx.Err() != nil)
			midHookTokMatched.Store(d.hookTokens.match(s.ID(), origHookTok))
			close(inPrepare)
			<-releasePrepare
			return []string{"/bin/sh", "-c", "sleep 30"}, nil, nil
		})
	}()

	select {
	case <-inPrepare:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for prepareRestart")
	}

	if midHostValid.Load() {
		t.Fatal("D1 violation: old host remained valid during prepareRestart")
	}
	if midFreshValid.Load() {
		t.Fatal("D1 violation: fresh host admitted during prepareRestart gap")
	}
	if !midOldCtxCancelled.Load() {
		t.Fatal("D1 violation: in-flight old host context was not cancelled on Restart entry")
	}
	if midHookTokMatched.Load() {
		t.Fatal("old hook token still matched during prepareRestart")
	}

	// Poll concurrently for the replacement PID becoming visible while Restart
	// completes, and sample a host at that instant.
	var sampledHost *daemonMetaPromptHost
	var sampledMu sync.Mutex
	sampleDone := make(chan struct{})
	go func() {
		defer close(sampleDone)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			pid := s.PID()
			if pid != 0 && pid != oldPID {
				h := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: s.ID()}, project, "", nil, "")
				sampledMu.Lock()
				sampledHost = h
				sampledMu.Unlock()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	close(releasePrepare)
	select {
	case err := <-restartDone:
		if err != nil {
			t.Fatalf("s.Restart: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for s.Restart")
	}
	<-sampleDone

	sampledMu.Lock()
	newHost := sampledHost
	sampledMu.Unlock()
	if newHost == nil {
		t.Fatal("did not observe replacement PID")
	}
	// Host sampled as soon as the new PID ran MUST remain valid after Restart returns.
	if err := newHost.actsFor(); err != nil {
		t.Fatalf("D1 violation: host sampled at replacement PID became stale after Restart return: %v", err)
	}
	if newHost.ref.Equal(oldHost.ref) {
		t.Fatal("D1 violation: replacement host shares old *Exec generation")
	}
	if oldHost.actsFor() == nil {
		t.Fatal("D1 violation: old host became valid again after Restart")
	}

	// Hook and agent-MCP tokens rotated on Restart: old tokens are rejected, new on-disk tokens match.
	if d.hookTokens.match(s.ID(), origHookTok) {
		t.Fatal("stale hook token from pre-restart generation accepted after restart")
	}
	if origAgentTok != "" && d.projectAgents.byToken(origAgentTok) != nil {
		t.Fatal("stale agent MCP token from pre-restart generation accepted after restart")
	}
	rawNewTok, err := os.ReadFile(hookTokenFile(runDir, s.ID()))
	if err != nil {
		t.Fatalf("read rotated hook token file: %v", err)
	}
	if string(rawNewTok) == origHookTok {
		t.Fatal("hook token file was not rotated on Restart")
	}
	if !d.hookTokens.match(s.ID(), string(rawNewTok)) {
		t.Fatal("rotated hook token did not authenticate replacement generation")
	}
}

// TestExecD2ACPNegotiationProbeAndFallback verifies Invariants I7 & I8 / D2:
//   - Direct ACP v2 probe -> v1 fallback rotates *Exec per process attempt:
//     the rejected v2 probe gets a distinct ScopeProbe *Exec that is retired
//     before the v1 fallback *Exec is installed.
//   - ScopeProbe is barred from Run* sinks and external LiveExecRef authority.
//   - Winning transport promotes ScopeProbe -> ScopeBootstrap -> ScopeLive at CommitRun.
//   - Core transport RunID replacement rotates *Exec with the new coreID.
func TestExecD2ACPNegotiationProbeAndFallback(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	probeLog := filepath.Join(t.TempDir(), "probes.log")
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"v1only": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{os.Args[0], "-test.run=^$"},
			Env: map[string]string{
				"MAKO_TEST_ACP_SERVER":    "v1",
				"MAKO_TEST_ACP_PROBE_LOG": probeLog,
			},
			ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersionAuto},
		},
	})

	// Clear any cached version for the test binary so auto-negotiation probes v2 then falls back to v1.
	acpproto.DefaultVersionCache.Delete(acpproto.BinaryCacheKey([]string{os.Args[0], "-test.run=^$"}))

	// 1. Real direct ACP v2->v1 fallback session starts cleanly and commits at ScopeLive.
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "v1only", Project: project})
	if err != nil {
		t.Fatalf("openSession(v1only): %v", err)
	}
	defer s.Close()

	// Confirm auto-negotiation really spawned a rejected v2 probe child before
	// spawning the v1 fallback child (2 process attempts).
	rawLog, err := os.ReadFile(probeLog)
	if err != nil {
		t.Fatalf("read probeLog: %v", err)
	}
	probeCount := 0
	for _, b := range rawLog {
		if b == '\n' {
			probeCount++
		}
	}
	if probeCount < 2 {
		t.Fatalf("expected >=2 ACP child attempts (v2 probe + v1 fallback), got %d (%q)", probeCount, string(rawLog))
	}

	liveRef, err := d.storeSessions().LiveExecRef(s.ID())
	if err != nil {
		t.Fatalf("LiveExecRef after v1 fallback CommitRun: %v", err)
	}
	if liveRef.Scope() != sessionstore.ScopeLive {
		t.Fatalf("scope = %s, want live", liveRef.Scope())
	}

	// 2. Verify direct probe->fallback->bootstrap->live isolation & core RunID
	// replacement directly on acpBridge.beginProbeExec / promoteBootstrapExec /
	// BeginExecWithCommit.
	sid := "acp-d2-core"
	lease, err := d.storeSessions().AcquireLease(t.Context(), sid, sessionstore.LeaseStart)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()

	var run *sessionstore.Run
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		var berr error
		run, berr = tx.BeginRun(lease, sessionstore.Definition{
			NodeID: d.config().NodeID,
			Agent:  "v1only",
		}, sessionstore.Place{Project: project}, sessionstore.ExecState{RunID: "core-v2-probe"})
		return berr
	}); err != nil {
		t.Fatal(err)
	}
	b := d.acpMgr().NewBridge(acpbridge.BridgeOptions{Run: run, SessionID: sid, AgentName: "v1only", Project: project})

	// Attempt 1: v2 probe (ScopeProbe).
	execV2, err := b.BeginProbeExec("core-v2-probe")
	if err != nil {
		t.Fatalf("beginProbeExec(v2): %v", err)
	}
	if execV2.Scope() != sessionstore.ScopeProbe || execV2.CoreID() != "core-v2-probe" {
		t.Fatalf("execV2 = (scope=%s, coreID=%q), want (probe, core-v2-probe)", execV2.Scope(), execV2.CoreID())
	}
	// Probe host must be rejected (neither Bootstrap nor Live).
	probeHost := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: sid}, project, "", nil, "")
	if probeHost.actsFor() == nil {
		t.Fatal("D2 violation: meta prompt host admitted during ScopeProbe")
	}
	if !probeHost.catalogLimit().cacheOnly {
		t.Fatal("D2 violation: ScopeProbe allowed catalog refresh")
	}
	// Run* sinks must reject ScopeProbe.
	convProbe := "bad-probe-conv"
	if ok, _ := d.storeSessions().RunBindConversation(run, sessionstore.ConversationUpdate{ConversationID: &convProbe}); ok {
		t.Fatal("D2 violation: RunBindConversation accepted during ScopeProbe")
	}

	// Attempt 2: v1 fallback rotates coreID and retires execV2 BEFORE minting execV1.
	execV1, err := d.storeSessions().BeginExecWithCommit(run, sessionstore.ScopeProbe, "core-v1-fallback", d.execOriginForRun(run), func(ex *sessionstore.ExecState) {
		ex.RunID = "core-v1-fallback"
	})
	if err != nil {
		t.Fatalf("BeginExecWithCommit(v1): %v", err)
	}
	b.SetCurrentExec(execV1)

	if !execV2.Ended() {
		t.Fatal("D2 violation: rejected v2 probe *Exec was not retired on v1 fallback")
	}
	if execV1 == execV2 {
		t.Fatal("D2 violation: v1 fallback reused v2 probe *Exec pointer")
	}
	if execV1.CoreID() != "core-v1-fallback" {
		t.Fatalf("execV1.CoreID() = %q, want core-v1-fallback", execV1.CoreID())
	}

	// Promote selected v1 transport to ScopeBootstrap: allows RunBindConversation,
	// still rejects external LiveExecRef / meta prompt host.
	b.PromoteBootstrapExec()
	if execV1.Scope() != sessionstore.ScopeBootstrap {
		t.Fatalf("scope after promoteBootstrapExec = %s, want bootstrap", execV1.Scope())
	}
	convV1 := "v1-conv-1"
	if ok, err := d.storeSessions().RunBindConversation(run, sessionstore.ConversationUpdate{ConversationID: &convV1}); !ok || err != nil {
		t.Fatalf("RunBindConversation during ScopeBootstrap = (%v, %v), want (true, nil)", ok, err)
	}
	bootHost := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: sid}, project, "", nil, "")
	if bootHost.actsFor() == nil {
		t.Fatal("D2 violation: meta prompt host admitted during ScopeBootstrap before CommitRun")
	}

	// CommitRun promotes ScopeBootstrap -> ScopeLive.
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		_, cerr := tx.CommitRun(lease, run, sessionstore.CommitRunOpts{
			Def:   sessionstore.Definition{NodeID: d.config().NodeID, Agent: "v1only"},
			Place: sessionstore.Place{Project: project},
			Exec:  sessionstore.ExecState{RunID: "core-v1-fallback"},
		})
		return cerr
	}); err != nil {
		t.Fatalf("CommitRun: %v", err)
	}
	committedHost := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: sid}, project, "", nil, "")
	if err := committedHost.actsFor(); err != nil {
		t.Fatalf("host after CommitRun rejected: %v", err)
	}
	if !committedHost.ref.Equal(execV1.Ref()) {
		t.Fatal("CommitRun did not preserve promoted execV1 identity")
	}
	if err := execV2.Ref().Check(sessionstore.ScopeProbe); !errors.Is(err, sessionstore.ErrExecEnded) {
		t.Fatalf("execV2 still admissible after CommitRun: %v", err)
	}
}

// TestExecD3FreshHostRejectedAfterNaturalExit verifies Invariant I7 / D3:
//   - On natural exit, EndExec + EndRun run synchronously BEFORE plugin
//     TopicSessionEnded listeners observe the exit.
//   - Both the pre-exit host and a brand-new host created at exit or after
//     cleanup are 100% rejected for actsFor, Spawn, Ask, and Agents(refresh=true),
//     and never promoted to sessionless.
//   - An at-rest exited session has NO Run and NO Exec in sessionstore.
func TestExecD3FreshHostRejectedAfterNaturalExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell exit gate fixture")
	}
	t.Setenv("MAKO_HOME", t.TempDir())
	remote := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	gate := filepath.Join(t.TempDir(), "exit")
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"short":  {Command: []string{"/bin/sh", "-c", `while [ ! -f "$1" ]; do sleep 0.02; done`, "sh", gate}},
		"remote": remote.agent(),
	})
	d.plugins = plugin.New(plugin.Config{})

	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "short", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	beforeHost := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: s.ID()}, project, "", nil, "")
	if err := beforeHost.actsFor(); err != nil {
		t.Fatalf("beforeHost.actsFor while running: %v", err)
	}
	beforeCtx, cancelBefore := beforeHost.execContext(t.Context())
	defer cancelBefore()

	type verdict struct {
		state        string
		oldAllowed   bool
		oldRefresh   bool
		freshAllowed bool
		freshRefresh bool
		hasRun       bool
		oldCancelled bool
	}
	seen := make(chan verdict, 1)
	t.Cleanup(d.plugins.RegisterSessionLifecycleSink([]string{plugin.TopicSessionEnded}, func(ev plugin.SessionLifecycleEvent) {
		freshAtExit := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: s.ID()}, project, "", nil, "")
		seen <- verdict{
			state:        ev.Session.GetState(),
			oldAllowed:   beforeHost.actsFor() == nil,
			oldRefresh:   !beforeHost.catalogLimit().cacheOnly,
			freshAllowed: freshAtExit.actsFor() == nil,
			freshRefresh: !freshAtExit.catalogLimit().cacheOnly,
			hasRun:       d.storeSessions().HasRun(s.ID()),
			oldCancelled: beforeCtx.Err() != nil,
		}
	}))

	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	select {
	case v := <-seen:
		if v.state != protocol.StateExited {
			t.Fatalf("published exit state = %q, want exited", v.state)
		}
		if v.oldAllowed || v.oldRefresh || v.freshAllowed || v.freshRefresh || v.hasRun || !v.oldCancelled {
			t.Fatalf("D3 violation at published exit: %+v", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for TopicSessionEnded")
	}

	d.waitSessionCleanup(s)
	if d.storeSessions().HasRun(s.ID()) {
		t.Fatal("D3 violation: exited at-rest session still has Run in sessionstore")
	}
	if _, err := d.storeSessions().LiveExecRef(s.ID()); err == nil {
		t.Fatal("D3 violation: LiveExecRef succeeded for exited session")
	}

	// Fresh host after confirmed exit must be 100% rejected across actsFor,
	// Spawn, Ask, and Agents(refresh=true), with zero endpoint dials.
	after := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: s.ID()}, project, "", nil, "")
	if after.sessionless {
		t.Fatal("D3 violation: exited non-empty sessionID was promoted to sessionless")
	}
	if after.actsFor() == nil {
		t.Fatal("D3 violation: fresh host after exit admitted by actsFor")
	}
	if !after.catalogLimit().cacheOnly {
		t.Fatal("D3 violation: fresh host after exit allowed catalog refresh")
	}
	if _, err := after.Spawn(t.Context(), metaprompt.SpawnRequest{Agent: "remote", Prompt: "p"}); err == nil {
		t.Fatal("D3 violation: fresh host Spawn succeeded after exit")
	}
	if _, err := after.Ask(t.Context(), metaprompt.AskRequest{Agent: "remote", Prompt: "p"}); err == nil {
		t.Fatal("D3 violation: fresh host Ask succeeded after exit")
	}
	if _, err := after.Agents(t.Context(), "remote", true); err == nil {
		t.Fatal("D3 violation: fresh host Agents(refresh=true) succeeded after exit")
	}
	if n := remote.accepts.Load(); n != 0 {
		t.Fatalf("D3 violation: exited session host dialed remote endpoint %d times", n)
	}

	// Original pre-exit host must also remain rejected.
	if beforeHost.actsFor() == nil || !beforeHost.catalogLimit().cacheOnly {
		t.Fatal("pre-exit host still admitted after cleanup")
	}
}

// TestExec187ParentCloseAndInFlightCancelSynctest verifies #187-3 and
// deterministic in-flight context cancellation using testing/synctest:
//   - Parent closure/deletion immediately cancels in-flight host operations
//     running on h.execContext(ctx) while preserving immutable Origin.SandboxFloor.
//   - Explicit sessionless host (sessionID == "") works without an ExecRef,
//     whereas an unknown/invalid non-empty sessionID fails closed and is never
//     promoted to sessionless.
func TestExec187ParentCloseAndInFlightCancelSynctest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := New(config.Default(), slog.New(slog.DiscardHandler))
		parentID := "parent-synctest"
		lease, err := d.storeSessions().AcquireLease(t.Context(), parentID, sessionstore.LeaseStart)
		if err != nil {
			t.Fatal(err)
		}

		def := sessionstore.Definition{
			NodeID:  d.config().NodeID,
			Agent:   "agent-a",
			Sandbox: agentspec.SandboxWorkspace,
		}
		place := sessionstore.Place{Project: "/proj"}
		var run *sessionstore.Run
		if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			var berr error
			run, berr = tx.BeginRun(lease, def, place, sessionstore.ExecState{RunID: "p-core-1"})
			return berr
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.storeSessions().BeginExec(run, sessionstore.ScopeBootstrap, "p-core-1", d.execOriginForRun(run)); err != nil {
			t.Fatal(err)
		}
		if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			_, cerr := tx.CommitRun(lease, run, sessionstore.CommitRunOpts{
				Def:   def,
				Place: place,
			})
			return cerr
		}); err != nil {
			t.Fatal(err)
		}
		lease.Release()

		h := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: parentID}, "/proj", "", nil, "")
		if err := h.actsFor(); err != nil {
			t.Fatalf("actsFor while live: %v", err)
		}
		if got := h.sandboxFloor(); got != agentspec.SandboxWorkspace {
			t.Fatalf("sandboxFloor = %q, want workspace", got)
		}
		if !h.catalogLimit().cacheOnly {
			t.Fatal("sandboxed host must enforce cacheOnly catalog limit")
		}

		// Launch an in-flight worker bound to h.execContext(ctx).
		opCtx, cancelOp := h.execContext(context.Background())
		defer cancelOp()
		var cancelled atomic.Bool
		go func() {
			<-opCtx.Done()
			cancelled.Store(true)
		}()
		synctest.Wait()
		if cancelled.Load() {
			t.Fatal("in-flight host context cancelled before parent close")
		}

		// Close/delete the parent session via DeleteSession.
		closeLease, err := d.storeSessions().AcquireLease(t.Context(), parentID, sessionstore.LeaseClose)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			return tx.DeleteSession(closeLease)
		}); err != nil {
			t.Fatal(err)
		}
		closeLease.Release()

		// In-flight context cancels deterministically without sleeps.
		synctest.Wait()
		if !cancelled.Load() {
			t.Fatal("in-flight host context not cancelled after parent DeleteSession")
		}
		if h.actsFor() == nil {
			t.Fatal("host still admitted after parent DeleteSession")
		}
		// Immutable Origin floor survives parent deletion (#187-3).
		if got := h.sandboxFloor(); got != agentspec.SandboxWorkspace {
			t.Fatalf("sandboxFloor weakened after parent deletion: %q", got)
		}
		if _, err := h.Spawn(t.Context(), metaprompt.SpawnRequest{Agent: "agent-a", Prompt: "p"}); err == nil {
			t.Fatal("Spawn succeeded after parent DeleteSession")
		}
		if _, err := h.Ask(t.Context(), metaprompt.AskRequest{Agent: "agent-a", Prompt: "p"}); err == nil {
			t.Fatal("Ask succeeded after parent DeleteSession")
		}

		// Sessionless host (sessionID == "") works explicitly, while unknown
		// non-empty sessionID fails closed and is never promoted to sessionless.
		sl := d.newMetaPromptHost(&protocol.RunMetaPrompt{}, "/proj", "", nil, "")
		if !sl.sessionless || sl.actsFor() != nil || sl.sandboxFloor() != "" || sl.catalogLimit().cacheOnly {
			t.Fatalf("sessionless host misconfigured: sessionless=%v actsFor=%v floor=%q cacheOnly=%v",
				sl.sessionless, sl.actsFor(), sl.sandboxFloor(), sl.catalogLimit().cacheOnly)
		}
		bad := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: "missing-session"}, "/proj", "", nil, "")
		if bad.sessionless || bad.actsFor() == nil || bad.sandboxFloor() != agentspec.SandboxWorkspace || !bad.catalogLimit().cacheOnly {
			t.Fatalf("unknown non-empty session did not fail closed: sessionless=%v actsFor=%v floor=%q cacheOnly=%v",
				bad.sessionless, bad.actsFor(), bad.sandboxFloor(), bad.catalogLimit().cacheOnly)
		}
	})
}
