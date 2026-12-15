package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func startTestDaemonForLimits(t *testing.T, cfg *config.Config) (*Daemon, context.Context, func(), <-chan struct{}) {
	t.Helper()
	if cfg == nil {
		cfg = config.Default()
	}
	cfg.P2P.Disabled = true
	cfg.Discovery = config.Discovery{}
	d := New(cfg, nil)
	d.dir = t.TempDir()

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	done := make(chan struct{})
	var runErr error
	go func() {
		runErr = d.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-d.Ready():
	case <-done:
		t.Fatalf("daemon startup failed: %v", runErr)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return d, ctx, cancel, done
}

func TestShutdownDaemonIfIdleRefusesWhenBusyAndStopsWhenIdle(t *testing.T) {
	d, ctx, _, done := startTestDaemonForLimits(t, nil)

	// 1. Seed a live session and an exited session.
	liveSess, err := session.StartHeadless(session.Spec{ID: "live-1"})
	if err != nil {
		t.Fatal(err)
	}
	_, liveRun := seedTestRecordWithRun(t, d, sessionstore.Record{ID: liveSess.ID()}, sessionstore.PhaseLive, sessionstore.ExecState{})
	d.storeSessions().RunAttachSession(liveRun, liveSess)
	d.sessions.add(liveSess)

	exitedSess, err := session.StartHeadless(session.Spec{ID: "exited-1"})
	if err != nil {
		t.Fatal(err)
	}
	exitedSess.ExitHeadless(0)
	seedTestRecord(t, d, sessionstore.Record{ID: exitedSess.ID()})
	d.sessions.add(exitedSess)

	// Also open an active Watch stream from another client.
	watchStream, _, err := transport.Dial(ctx, d.Socket(), &protocol.Hello{Name: "watcher"})
	if err != nil {
		t.Fatal(err)
	}
	defer watchStream.Close()
	if err := watchStream.Send(protocol.TypeWatch, "w1", &protocol.Watch{}); err != nil {
		t.Fatal(err)
	}
	if first, err := watchStream.Recv(); err != nil || first.Type() != protocol.TypeChanged {
		t.Fatalf("initial watch Changed = %v, %v", first, err)
	}

	// 2. ShutdownDaemon{IfIdle: true} must report Busy=true with 1 active session and 1 active client.
	ctlStream, _, err := transport.Dial(ctx, d.Socket(), &protocol.Hello{Name: "ctl"})
	if err != nil {
		t.Fatal(err)
	}
	defer ctlStream.Close()

	res, err := transport.CallContext[*protocol.ShutdownDaemonResult](ctx, ctlStream, protocol.TypeShutdownDaemon, &protocol.ShutdownDaemon{
		IfIdle: true,
	})
	if err != nil {
		t.Fatalf("ShutdownDaemon(if_idle=true while busy): %v", err)
	}
	if !res.GetBusy() || res.GetActiveSessions() != 1 || res.GetActiveClients() != 1 {
		t.Fatalf("busy result = %+v, want busy=true active_sessions=1 active_clients=1", res)
	}
	select {
	case <-done:
		t.Fatal("daemon exited despite busy if_idle refusal")
	default:
	}

	// 3. Close the live session while keeping watchStream connected -> still busy with active_clients=1.
	if err := d.closeSession(liveSess.ID()); err != nil {
		t.Fatal(err)
	}
	res2, err := transport.CallContext[*protocol.ShutdownDaemonResult](ctx, ctlStream, protocol.TypeShutdownDaemon, &protocol.ShutdownDaemon{
		IfIdle: true,
	})
	if err != nil {
		t.Fatalf("ShutdownDaemon(if_idle=true with watcher): %v", err)
	}
	if !res2.GetBusy() || res2.GetActiveSessions() != 0 || res2.GetActiveClients() != 1 {
		t.Fatalf("watcher-only result = %+v, want busy=true active_sessions=0 active_clients=1", res2)
	}

	// 4. Disconnect watchStream; once watcher count drops to 0, if_idle stops the daemon cleanly
	// even though exited-1 remains in history.
	_ = watchStream.Close()
	deadline := time.Now().Add(3 * time.Second)
	for d.changes.clientWatcherCount() > 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}

	res3, err := transport.CallContext[*protocol.ShutdownDaemonResult](ctx, ctlStream, protocol.TypeShutdownDaemon, &protocol.ShutdownDaemon{
		IfIdle: true,
	})
	if err != nil {
		t.Fatalf("ShutdownDaemon(if_idle=true when idle): %v", err)
	}
	if res3.GetBusy() {
		t.Fatalf("expected busy=false when idle, got %+v", res3)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not shut down when idle")
	}
}

func TestMaxSessionsEnforcedConcurrentlyAndFreedOnExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell test")
	}
	cfg := config.Default()
	cfg.Shell.Command = []string{"/bin/sh"}
	cfg.Limits.MaxSessions = 2
	d, ctx, _, _ := startTestDaemonForLimits(t, cfg)

	proj := t.TempDir()
	const attempts = 6
	var wg sync.WaitGroup
	results := make([]*protocol.SessionInfo, attempts)
	errs := make([]error, attempts)

	for i := range attempts {
		wg.Go(func() {
			s, _, err := transport.Dial(ctx, d.Socket(), &protocol.Hello{})
			if err != nil {
				errs[i] = err
				return
			}
			defer s.Close()
			info, err := transport.CallContext[*protocol.SessionInfo](ctx, s, protocol.TypeOpenSession, &protocol.OpenSession{
				Agent:   "shell",
				Project: proj,
				Args:    []string{"-c", "sleep 30"},
			})
			results[i] = info
			errs[i] = err
		})
	}
	wg.Wait()

	var opened []*protocol.SessionInfo
	var limitErrs int
	for i := range attempts {
		if errs[i] == nil && results[i] != nil {
			opened = append(opened, results[i])
		} else if errs[i] != nil && strings.Contains(errs[i].Error(), "maximum active sessions limit reached (2)") {
			limitErrs++
		} else {
			t.Fatalf("attempt %d unexpected result: info=%v err=%v", i, results[i], errs[i])
		}
	}
	if len(opened) != 2 || limitErrs != attempts-2 {
		t.Fatalf("opened=%d limitErrs=%d, want 2 opened and %d refused", len(opened), limitErrs, attempts-2)
	}

	// Closing one session frees a slot so a new session can launch.
	if err := d.closeSession(opened[0].GetId()); err != nil {
		t.Fatalf("closeSession: %v", err)
	}
	s, _, err := transport.Dial(ctx, d.Socket(), &protocol.Hello{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	nextInfo, err := transport.CallContext[*protocol.SessionInfo](ctx, s, protocol.TypeOpenSession, &protocol.OpenSession{
		Agent:   "shell",
		Project: proj,
		Args:    []string{"-c", "sleep 30"},
	})
	if err != nil {
		t.Fatalf("expected new session launch after freeing slot, got: %v", err)
	}
	_ = d.closeSession(nextInfo.GetId())
	_ = d.closeSession(opened[1].GetId())
}

func TestMaxDetachedLogBytesCapsCoreRingBuffer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell test")
	}
	coreBin := os.Getenv("MAKO_CORE_BIN")
	if coreBin == "" {
		tmp := t.TempDir()
		coreBin = filepath.Join(tmp, "mako-core")
		outDir, err := filepath.Abs("../../../cmd/mako-core")
		if err != nil {
			t.Fatal(err)
		}
		buildCmd := exec.Command("go", "build", "-o", coreBin, outDir)
		buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("build mako-core: %v\n%s", err, string(out))
		}
	}
	// Verify ClampRingSize and corewire BootConfig cap directly on core.NewRing
	// and end-to-end via core.Spawn when core binary is available.
	if got := core.ClampRingSize(2048, core.DefaultRingSize); got != 2048 {
		t.Fatalf("ClampRingSize(2048) = %d, want 2048", got)
	}
	if got := core.ClampRingSize(0, core.DefaultRingSize); got != core.DefaultRingSize {
		t.Fatalf("ClampRingSize(0) = %d, want %d", got, core.DefaultRingSize)
	}

	// End-to-end check on core.Spawn if mako-core binary exists on disk.
	if st, err := os.Stat(coreBin); err == nil && !st.IsDir() {
		runDir := t.TempDir()
		boot := corewire.BootConfig{
			SessionID:           "cap-sess",
			RunID:               "0123456789abcdef",
			Role:                "pty",
			Mode:                corewire.ModePTY,
			Argv:                []string{"/bin/sh", "-c", "head -c 16384 /dev/zero | tr '\\0' 'A'; sleep 5"},
			Dir:                 t.TempDir(),
			Cols:                80,
			Rows:                24,
			MaxDetachedLogBytes: 2048,
		}
		c, meta, err := core.Spawn(t.Context(), coreBin, runDir, boot)
		if err != nil {
			t.Fatalf("core.Spawn: %v", err)
		}
		addr, err := corewire.SocketAddr(runDir, meta.SessionID, meta.RunID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if rc, derr := core.DialAddr(context.Background(), addr, meta.Token, meta.SessionID, meta.RunID); derr == nil {
				_ = rc.Close(500 * time.Millisecond)
			}
		})
		_ = c.Detach()

		// Wait until the detached child writes > 2048 bytes into the capped ring.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			rc, err := core.DialAddr(t.Context(), addr, meta.Token, meta.SessionID, meta.RunID)
			if err != nil {
				t.Fatalf("DialAddr: %v", err)
			}
			h := rc.Hello()
			_ = rc.Detach()
			if h.HeadSeq >= 16384 {
				retained := h.HeadSeq - h.RingStartSeq
				if retained > 2048 {
					t.Fatalf("retained ring bytes = %d (head=%d start=%d), want <= 2048", retained, h.HeadSeq, h.RingStartSeq)
				}
				return
			}
			time.Sleep(30 * time.Millisecond)
		}
		t.Fatal("timed out waiting for detached child output to exceed 16384 bytes")
	}
}

func TestLimitsHotReloadValidatesAndRetainsPreviousValidCap(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	initial := `{
  "node_id": "reload-limits-node",
  "name": "reload-box",
  "p2p": {"disabled": true},
  "limits": {"max_sessions": 3, "max_detached_log_bytes": 131072}
}
`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.P2P.Disabled = true
	cfg.Limits = config.Limits{MaxSessions: 3, MaxDetachedLogBytes: 131072}
	d := New(cfg, nil)
	d.dir = dir
	d.FollowAgents(cfgPath)

	if d.maxSessions() != 3 || d.maxDetachedLogBytes() != 131072 {
		t.Fatalf("initial limits = (%d, %d), want (3, 131072)", d.maxSessions(), d.maxDetachedLogBytes())
	}

	// Hot-reloading a negative limit logs a warning and retains the previous valid Limits!
	time.Sleep(15 * time.Millisecond)
	invalid := `{
  "node_id": "reload-limits-node",
  "name": "reload-box-edited",
  "p2p": {"disabled": true},
  "limits": {"max_sessions": -1, "max_detached_log_bytes": -500}
}
`
	if err := os.WriteFile(cfgPath, []byte(invalid), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(cfgPath, now, now)

	if got := d.maxSessions(); got != 3 {
		t.Fatalf("maxSessions after negative hot-reload = %d, want retained 3", got)
	}
	if got := d.maxDetachedLogBytes(); got != 131072 {
		t.Fatalf("maxDetachedLogBytes after negative hot-reload = %d, want retained 131072", got)
	}

	// Subsequent valid hot-reload updates Limits cleanly.
	validNext := `{
  "node_id": "reload-limits-node",
  "name": "reload-box-edited",
  "p2p": {"disabled": true},
  "limits": {"max_sessions": 7, "max_detached_log_bytes": 262144}
}
`
	if err := os.WriteFile(cfgPath, []byte(validNext), 0o600); err != nil {
		t.Fatal(err)
	}
	now2 := now.Add(2 * time.Second)
	_ = os.Chtimes(cfgPath, now2, now2)

	if d.maxSessions() != 7 || d.maxDetachedLogBytes() != 262144 {
		t.Fatalf("updated limits = (%d, %d), want (7, 262144)", d.maxSessions(), d.maxDetachedLogBytes())
	}
}

func TestMaxSessionsEnforcedOnBranchAndInactiveSwitchWhileAllowingActiveSwitch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell test")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	proj := t.TempDir()

	claudeCmd, claudeRoot := fakeAgent(t, "claude")
	codexCmd, codexRoot := fakeAgent(t, "codex")

	cfg := config.Default()
	cfg.Limits.MaxSessions = 1
	cfg.Agents = map[string]agentspec.Agent{
		"claude": {
			Command: []string{claudeCmd},
			Env: map[string]string{
				"MAKO_FAKE_AGENT":   "claude",
				"MAKO_FAKE_ROOT":    claudeRoot,
				"CLAUDE_CONFIG_DIR": claudeRoot,
			},
		},
		"codex": {
			Command: []string{codexCmd},
			Env: map[string]string{
				"MAKO_FAKE_AGENT": "codex",
				"MAKO_FAKE_ROOT":  codexRoot,
				"CODEX_HOME":      codexRoot,
			},
		},
	}
	d, ctx, _, _ := startTestDaemonForLimits(t, cfg)

	// Seed a real 1-turn Claude JSONL transcript so BranchSessionFromTurn and SwitchSessionAgent can read it.
	convID := "11111111-2222-3333-4444-555555555555"
	transcriptPath := filepath.Join(t.TempDir(), convID+".jsonl")
	prompt := "hello world"
	sum := sha256.Sum256([]byte(prompt))
	promptSHA := hex.EncodeToString(sum[:])
	jsonl := `{"type":"user","uuid":"u1","sessionId":"` + convID + `","message":{"role":"user","content":"` + prompt + `"}}` + "\n" +
		`{"type":"assistant","uuid":"a1","sessionId":"` + convID + `","message":{"role":"assistant","content":[{"type":"text","text":"hi"}]}}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(jsonl), 0o600); err != nil {
		t.Fatal(err)
	}

	// Open 1 active claude session (occupying the sole MaxSessions=1 slot).
	ctl, _, err := transport.Dial(ctx, d.Socket(), &protocol.Hello{})
	if err != nil {
		t.Fatal(err)
	}
	defer ctl.Close()

	activeInfo, err := transport.CallContext[*protocol.SessionInfo](ctx, ctl, protocol.TypeOpenSession, &protocol.OpenSession{
		Agent:   "claude",
		Project: proj,
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	liveSess, ok := d.sessions.get(activeInfo.GetId())
	if !ok {
		t.Fatal("missing live session")
	}
	liveSess.SetConversation(convID, transcriptPath)
	_ = d.bindConversation(liveSess, convID, transcriptPath)

	// 1a. BranchSessionFromTurn creates a net-new session and MUST be refused at MaxSessions=1.
	turnZero := uint32(0)
	_, branchErr := d.branchSessionFromTurn(ctx, &protocol.BranchSessionFromTurn{
		SourceSessionId:        activeInfo.GetId(),
		ExpectedConversationId: liveSess.Info().GetConversationId(),
		SegmentUserTurn:        &turnZero,
		PromptSha256:           promptSHA,
	})
	if branchErr == nil || !strings.Contains(branchErr.Error(), "maximum active sessions limit reached (1)") {
		t.Fatalf("BranchSessionFromTurn err = %v, want maximum active sessions limit reached (1)", branchErr)
	}

	// 1b. Direct runStartAttempt with switching(ctx) on a new session ID MUST also enforce reserveSessionSlot.
	branchLease, lerr := d.storeSessions().AcquireLease(ctx, "branched-new-id", sessionstore.LeaseStart)
	if lerr != nil {
		t.Fatal(lerr)
	}
	_, directSwitchCtxErr := d.startSessionWithLease(switching(ctx), branchLease, &protocol.OpenSession{
		Agent:   "claude",
		Project: proj,
	}, "", "", "")
	branchLease.Release()
	if directSwitchCtxErr == nil || !strings.Contains(directSwitchCtxErr.Error(), "maximum active sessions limit reached (1)") {
		t.Fatalf("startSessionWithLease(switching(ctx)) err = %v, want maximum active sessions limit reached (1)", directSwitchCtxErr)
	}

	// 2. Seed a stopped/inactive saved session and attempt SwitchSessionAgent while MaxSessions=1 is full:
	// MUST be refused before mutating the stopped record's agent!
	seedTestRecord(t, d, sessionstore.Record{
		ID: "stopped-sess-1",
		Def: sessionstore.Definition{
			NodeID:  d.config().NodeID,
			Agent:   "claude",
			Request: &protocol.OpenSession{Agent: "claude", Project: proj},
		},
		Place: sessionstore.Place{Project: proj},
		Conv: sessionstore.Conversation{
			ConversationID: "99999999-8888-7777-6666-555555555555",
			TranscriptPath: transcriptPath,
		},
	})
	_, inactiveSwitchErr := d.switchSessionAgent(ctx, &protocol.SwitchSessionAgent{
		SessionId: "stopped-sess-1",
		Agent:     "codex",
	})
	if inactiveSwitchErr == nil || !strings.Contains(inactiveSwitchErr.Error(), "maximum active sessions limit reached (1)") {
		t.Fatalf("inactive SwitchSessionAgent err = %v, want maximum active sessions limit reached (1)", inactiveSwitchErr)
	}
	if rec, ok := d.storeSessions().Get("stopped-sess-1"); !ok || rec.Def.Agent != "claude" {
		t.Fatalf("failed inactive SwitchSessionAgent mutated saved record: %+v", rec)
	}

	// 3. Switching the ACTIVE running session in-place carries over its own slot and succeeds at MaxSessions=1!
	swRes, activeSwitchErr := d.switchSessionAgent(ctx, &protocol.SwitchSessionAgent{
		SessionId: activeInfo.GetId(),
		Agent:     "codex",
	})
	if activeSwitchErr != nil {
		t.Fatalf("active in-place SwitchSessionAgent failed at MaxSessions=1: %v", activeSwitchErr)
	}
	if swRes.GetSession().GetAgent() != "codex" || swRes.GetSession().GetState() != protocol.StateRunning {
		t.Fatalf("unexpected switched session info: %+v", swRes.GetSession())
	}
	_ = d.closeSession(activeInfo.GetId())
}

func TestShutdownDaemonIfIdleIgnoresGitPluginWatcherAndSealsSessionStarts(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	cfg := config.Default()
	cfg.Limits.MaxDetachedLogBytes = 32768
	d, ctx, _, done := startTestDaemonForLimits(t, cfg)

	// Verify codexbridge runtime config inherits MaxDetachedLogBytes for reattach/restart.
	rt := d.bridgeRuntime()
	if rt.MaxDetachedLogBytes != 32768 {
		t.Fatalf("bridgeRuntime.MaxDetachedLogBytes = %d, want 32768", rt.MaxDetachedLogBytes)
	}
	var launchCfg codexbridge.ServerLaunchConfig
	launchCfg.MaxDetachedLogBytes = d.maxDetachedLogBytes()
	if launchCfg.MaxDetachedLogBytes != 32768 {
		t.Fatalf("ServerLaunchConfig.MaxDetachedLogBytes = %d, want 32768", launchCfg.MaxDetachedLogBytes)
	}

	// Initialize a temporary git repository and start daemonGitHost.Watch (as mako-git plugin does).
	repo := t.TempDir()
	initCmd := exec.Command("git", "-C", repo, "init")
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, string(out))
	}

	watchCtx, cancelGitWatch := context.WithCancel(ctx)
	defer cancelGitWatch()
	gitWatchDone := make(chan error, 1)
	go func() {
		gitWatchDone <- daemonGitHost{d}.Watch(watchCtx, plugin.GitTarget{Path: repo}, func() {})
	}()

	// Wait until daemonGitHost.Watch subscribes to d.changes.watch().
	deadline := time.Now().Add(3 * time.Second)
	for !d.changes.watched() && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if !d.changes.watched() {
		t.Fatal("daemonGitHost.Watch did not subscribe to d.changes")
	}
	if got := d.changes.clientWatcherCount(); got != 0 {
		t.Fatalf("internal git plugin watch counted as external client watcher: %d", got)
	}

	// ShutdownDaemon{IfIdle: true} MUST succeed even while plugin_git's internal watcher is active!
	ctl, _, err := transport.Dial(ctx, d.Socket(), &protocol.Hello{Name: "ctl"})
	if err != nil {
		t.Fatal(err)
	}
	defer ctl.Close()

	res, err := transport.CallContext[*protocol.ShutdownDaemonResult](ctx, ctl, protocol.TypeShutdownDaemon, &protocol.ShutdownDaemon{
		IfIdle: true,
	})
	if err != nil {
		t.Fatalf("ShutdownDaemon(if_idle=true with plugin_git watch): %v", err)
	}
	if res.GetBusy() {
		t.Fatalf("expected busy=false with only internal plugin_git watch active, got %+v", res)
	}

	// Non-dispatch session starts (e.g. routines/Forge) and reserveSessionSlot are immediately sealed!
	if _, err := d.openSession(context.Background(), &protocol.OpenSession{Agent: "shell", Project: repo}); !errors.Is(err, sessionstore.ErrShuttingDown) {
		t.Fatalf("openSession after idle shutdown commit = %v, want ErrShuttingDown", err)
	}
	if _, err := d.reserveSessionSlot("late-start"); !errors.Is(err, sessionstore.ErrShuttingDown) {
		t.Fatalf("reserveSessionSlot after idle shutdown commit = %v, want ErrShuttingDown", err)
	}

	cancelGitWatch()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not exit after idle shutdown")
	}
}
