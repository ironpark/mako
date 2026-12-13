package daemon

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func buildTestMakoCoreAndFakeCodex(t *testing.T) (coreBin, buildHash, fakeCodex, cfgDir, runDir string) {
	t.Helper()
	cfgDir = t.TempDir()
	var err error
	runDir, err = config.RunDir(cfgDir)
	if err != nil {
		t.Fatalf("config.RunDir: %v", err)
	}
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatalf("mkdir runDir: %v", err)
	}
	coreBin, buildHash = prepareTestMakoCore(t, runDir)
	return coreBin, buildHash, testFakeCodex(t), cfgDir, runDir
}

type recordedCodexRPC struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func readRecordedCodexRPCs(t *testing.T, logPath string) []recordedCodexRPC {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read rpc log %s: %v", logPath, err)
	}
	var out []recordedCodexRPC
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec recordedCodexRPC
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode rpc log line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func TestCodexAppServerCoreSpawnDetachAndReattach(t *testing.T) {
	coreBin, buildHash, fakeCodex, cfgDir, actualRunDir := buildTestMakoCoreAndFakeCodex(t)
	defer corewire.CloseAllInDir(t.Context(), actualRunDir, 500*time.Millisecond)

	projDir := t.TempDir()
	rpcLog := filepath.Join(t.TempDir(), "rpc.jsonl")
	triggerFile := filepath.Join(t.TempDir(), "emit.trigger")

	d1 := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d1.dir = cfgDir

	runID := "0123456789abcdef"
	sessionID := "codex-core-1"
	launch := agentspec.Launch{
		Command: []string{fakeCodex, "--model", "gpt-6.2-sol"},
		Env: map[string]string{
			"MAKO_FAKE_CODEX_LOG":            rpcLog,
			"MAKO_FAKE_CODEX_THREAD":         "th-core-1",
			"MAKO_FAKE_CODEX_STATUS":         "waitingOnApproval",
			"MAKO_FAKE_CODEX_EMIT_ON_RESUME": "1",
			"MAKO_FAKE_CODEX_TRIGGER_FILE":   triggerFile,
		},
	}
	var convID, transcriptPath string
	cl1 := mustCheckTestLaunch(t, d1, "codex", projDir, launch)
	cl1, b1, stop1 := d1.prepareCodexAppServerWithCore(
		t.Context(), sessionID, cl1, nil, &convID, &transcriptPath,
		codexbridge.CoreOptions{
			CoreBinary: coreBin,
			BuildHash:  buildHash,
			CodexRunID: runID,
		},
	)
	if b1 == nil {
		t.Fatal("prepareCodexAppServerWithCore returned nil bridge")
	}
	defer stop1()

	if b1.CoreClient() == nil {
		t.Fatal("expected non-nil coreClient on spawned codexBridge")
	}
	if !strings.Contains(strings.Join(cl1.Command(), " "), "--remote ") {
		t.Fatalf("launch.Command not rewritten to --remote: %q", cl1.Command())
	}

	metaPath, err := corewire.MetadataPath(actualRunDir, sessionID, runID)
	if err != nil {
		t.Fatal(err)
	}
	var meta corewire.Metadata
	waitFor(t, "codex core metadata not persisted with addr", func() bool {
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			return false
		}
		return json.Unmarshal(raw, &meta) == nil && meta.Codex != nil && meta.Codex.Addr != ""
	})
	if meta.Role != "codex-server" || meta.Mode != corewire.ModeExec || meta.RunID != runID {
		t.Fatalf("unexpected core metadata: %+v", meta)
	}
	if meta.CoreBuild != buildHash {
		t.Fatalf("meta.CoreBuild = %q, want %q", meta.CoreBuild, buildHash)
	}

	s1, err := session.Start(session.Spec{
		ID: sessionID, NodeID: "test-node", Agent: "codex", Project: projDir,
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	d1.sessions.add(s1)
	d1.attachCodexBridge(s1, b1)

	// Detach via daemon detachAllCodexBridges: must NOT kill the server core or delete socket/meta!
	d1.detachAllCodexBridges()
	// A subsequent Close() after Detach() must be a safe no-op.
	b1.Close()

	if _, err := os.Stat(metaPath); err != nil {
		t.Fatalf("metaPath vanished after Detach: %v", err)
	}
	if meta.Codex.Transport == "unix" {
		sockPath := strings.TrimPrefix(meta.Codex.Addr, "unix://")
		if _, err := os.Stat(sockPath); err != nil {
			t.Fatalf("unix socket vanished after Detach: %v", err)
		}
	}

	// Simulate restarted daemon re-dialing the surviving core and reattaching bridge.
	if err := os.Truncate(rpcLog, 0); err != nil {
		t.Fatal(err)
	}
	coreClient2, meta2, err := core.Dial(t.Context(), metaPath)
	if err != nil {
		t.Fatalf("core.Dial after Detach: %v", err)
	}
	if meta2.Exited {
		t.Fatalf("reattached core unexpectedly exited: %+v", meta2)
	}

	s2, err := session.Start(session.Spec{
		ID: sessionID, NodeID: "test-node", Agent: "codex", Project: projDir,
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	d2 := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d2.ctx = t.Context()
	d2.sessions.add(s2)

	b2, err := d2.reattachCodexBridge(t.Context(), s2, &protocol.SessionInfo{Id: sessionID}, meta2, coreClient2, b1.LaunchConfig())
	if err != nil {
		t.Fatalf("reattachCodexBridge: %v", err)
	}
	defer b2.Close()

	if b2.ThreadID() != "th-core-1" {
		t.Fatalf("reattached threadID = %q, want th-core-1", b2.ThreadID())
	}
	if got := s2.Info().GetCaps() & (protocol.CapRewind | protocol.CapRewindFresh); got != (protocol.CapRewind | protocol.CapRewindFresh) {
		t.Fatalf("reattached dynamic caps = %#x, want CapRewind|CapRewindFresh set after attachCodexBridge", got)
	}
	if s2.Info().GetStatus() != protocol.AgentWaiting {
		t.Fatalf("reattached status = %q, want %q (waitingOnApproval)", s2.Info().GetStatus(), protocol.AgentWaiting)
	}
	if !s2.Info().GetFastMode() {
		t.Fatal("reattached FastMode = false, want true")
	}
	if rep := s2.Reported(); rep.GetModel() != "gpt-6.2-sol" || rep.GetEffort() != "high" {
		t.Fatalf("reattached Reported = %+v", rep)
	}
	if goal := s2.Info().GetGoal(); goal == nil || goal.GetText() != "ship phase 1" {
		t.Fatalf("reattached Goal = %+v", goal)
	}
	_, activeTurn := b2.ActiveTurn()
	subscribed := b2.Subscribed()
	if activeTurn != "turn-live" || !subscribed {
		t.Fatalf("reattached activeTurn=%q subscribed=%v, want turn-live / true", activeTurn, subscribed)
	}

	// Verify initialize(NonOriginatingClientName), thread/loaded/list, thread/read(includeTurns=true), and thread/resume(excludeTurns=true).
	rpcs := readRecordedCodexRPCs(t, rpcLog)
	var methods []string
	var sawInitNonOrig, sawReadWithTurns, sawResumeExcludeTurns bool
	for _, r := range rpcs {
		methods = append(methods, r.Method)
		switch r.Method {
		case "initialize":
			var p appserver.InitializeParams
			if json.Unmarshal(r.Params, &p) == nil && p.ClientInfo.Name == appserver.NonOriginatingClientName {
				sawInitNonOrig = true
			}
		case "thread/read":
			var p appserver.ThreadReadParams
			if json.Unmarshal(r.Params, &p) == nil && p.ThreadID == "th-core-1" && p.IncludeTurns {
				sawReadWithTurns = true
			}
		case "thread/resume":
			var p appserver.ThreadResumeParams
			if json.Unmarshal(r.Params, &p) == nil && p.ThreadID == "th-core-1" && p.ExcludeTurns {
				sawResumeExcludeTurns = true
			}
		}
	}
	if !sawInitNonOrig || !sawReadWithTurns || !sawResumeExcludeTurns {
		t.Fatalf("unexpected RPC handshake sequence %v (init=%v read=%v resume=%v)",
			methods, sawInitNonOrig, sawReadWithTurns, sawResumeExcludeTurns)
	}

	// Release live notifications from fake server and verify TUI approval clearance + live blocks + completion flow.
	if err := os.WriteFile(triggerFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "post-reattach live notifications not received", func() bool {
		blocks := d2.live.blocks(liveKey(s2.ID(), ""))
		return s2.Info().GetStatus() == protocol.AgentDone && len(blocks) == 1 && blocks[0].GetText() == "resumed live!"
	})

	// Explicit Close tears down the core, removes metaPath and transport files.
	b2.Close()
	waitFor(t, "metaPath not removed after Close", func() bool {
		_, err := os.Stat(metaPath)
		return os.IsNotExist(err)
	})
	if meta.Codex.Transport == "unix" {
		sockPath := strings.TrimPrefix(meta.Codex.Addr, "unix://")
		if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
			t.Fatalf("unix socket still exists after Close: %v", err)
		}
	}
}

func TestCodexReattachThreadResumeErrorGracefulFallback(t *testing.T) {
	coreBin, buildHash, fakeCodex, cfgDir, runDir := buildTestMakoCoreAndFakeCodex(t)
	defer corewire.CloseAllInDir(t.Context(), runDir, 500*time.Millisecond)

	d1 := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d1.dir = cfgDir

	runID := "fedcba9876543210"
	sessionID := "codex-core-resume-err"
	launch := agentspec.Launch{
		Command: []string{fakeCodex},
		Env: map[string]string{
			"MAKO_FAKE_CODEX_THREAD":         "th-busy",
			"MAKO_FAKE_CODEX_STATUS":         "working",
			"MAKO_FAKE_CODEX_RESUME_ERR":     "no rollout found for thread id",
			"MAKO_FAKE_CODEX_EMIT_ON_RESUME": "1",
		},
	}
	var convID, transcriptPath string
	_, b1, stop1 := d1.prepareCodexAppServerWithCore(
		t.Context(), sessionID, mustCheckTestLaunch(t, d1, "codex", t.TempDir(), launch), nil, &convID, &transcriptPath,
		codexbridge.CoreOptions{CoreBinary: coreBin, BuildHash: buildHash, CodexRunID: runID},
	)
	if b1 == nil {
		t.Fatal("prepareCodexAppServerWithCore returned nil bridge")
	}
	defer stop1()
	b1.Detach()

	metaPath, err := corewire.MetadataPath(runDir, sessionID, runID)
	if err != nil {
		t.Fatal(err)
	}
	coreClient2, meta2, err := core.Dial(t.Context(), metaPath)
	if err != nil {
		t.Fatal(err)
	}

	s2, err := session.Start(session.Spec{
		ID: sessionID, NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	d2 := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d2.ctx = t.Context()
	d2.sessions.add(s2)

	b2, err := d2.reattachCodexBridge(t.Context(), s2, &protocol.SessionInfo{Id: sessionID}, meta2, coreClient2, nil)
	if err != nil {
		t.Fatalf("reattachCodexBridge should succeed when thread/resume fails: %v", err)
	}
	defer b2.Close()

	subscribed := b2.Subscribed()
	tid := b2.ThreadID()
	if tid != "th-busy" || subscribed {
		t.Fatalf("tid=%q subscribed=%v, want th-busy / false", tid, subscribed)
	}
	if goal := s2.Info().GetGoal(); goal == nil || goal.GetText() != "ship phase 1" {
		t.Fatalf("ThreadRead synced goal lost on ThreadResume error: %+v", goal)
	}
	// Live turn/completed emitted on the still-connected WS client must still be processed.
	waitFor(t, "turn/completed after graceful ThreadResume error fallback not processed", func() bool {
		return s2.Info().GetStatus() == protocol.AgentDone
	})
}

func TestCodexForceRestartWriteAheadHook(t *testing.T) {
	origGrace := codexbridge.AbortGracePeriod
	codexbridge.AbortGracePeriod = 40 * time.Millisecond
	t.Cleanup(func() { codexbridge.AbortGracePeriod = origGrace })

	coreBin, buildHash, fakeCodex, cfgDir, runDir := buildTestMakoCoreAndFakeCodex(t)
	defer corewire.CloseAllInDir(t.Context(), runDir, 500*time.Millisecond)

	projDir := t.TempDir()
	sessionID := "codex-core-restart"
	oldRunID := "1111111111111111"

	var waMu sync.Mutex
	var writeAheadIDs []string
	var metaExistedAtWriteAhead bool
	writeAheadFn := func(newRunID string) error {
		waMu.Lock()
		defer waMu.Unlock()
		writeAheadIDs = append(writeAheadIDs, newRunID)
		p, err := corewire.MetadataPath(runDir, sessionID, newRunID)
		if err == nil {
			if _, statErr := os.Stat(p); statErr == nil {
				metaExistedAtWriteAhead = true
			}
		}
		return nil
	}

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = cfgDir
	d.ctx = t.Context()

	launch := agentspec.Launch{
		Command: []string{fakeCodex},
		Env: map[string]string{
			"MAKO_FAKE_CODEX_THREAD": "th-restart-1",
		},
	}
	var convID, transcriptPath string
	_, b, stop := d.prepareCodexAppServerWithCore(
		t.Context(), sessionID, mustCheckTestLaunch(t, d, "codex", projDir, launch), nil, &convID, &transcriptPath,
		codexbridge.CoreOptions{
			CoreBinary:      coreBin,
			BuildHash:       buildHash,
			CodexRunID:      oldRunID,
			WriteAheadRunID: writeAheadFn,
		},
	)
	if b == nil {
		t.Fatal("prepareCodexAppServerWithCore returned nil bridge")
	}
	defer stop()

	// Point TUI command to testSleepCommand so Session.Start and Session.Restart stay lightweight.
	s, err := session.Start(session.Spec{
		ID: sessionID, NodeID: "test-node", Agent: "codex", Project: projDir,
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d.sessions.add(s)
	d.attachCodexBridge(s, b)

	oldMetaPath, err := corewire.MetadataPath(runDir, sessionID, oldRunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldMetaPath); err != nil {
		t.Fatalf("old metaPath missing before restart: %v", err)
	}

	// Simulate active turn and trigger forceRestartCodexBridge.
	b.SetThread("th-restart-1", false)
	d.codexMgr().HandleNotification(s, b, appserver.Notification{
		Method: "turn/started",
		Params: json.RawMessage(`{"threadId":"th-restart-1","turn":{"id":"turn-stuck","status":"inProgress"}}`),
	}, b.Epoch())
	s.SetStatus(protocol.AgentWorking)

	res := d.abortCodexTurn(t.Context(), s, b, codexbridge.AbortOptions{GracePeriod: 40 * time.Millisecond})
	if !res.ForcedRestart || !res.ResumedThread || res.Err != nil {
		t.Fatalf("abortCodexTurn result = %+v, want ForcedRestart=true ResumedThread=true Err=nil", res)
	}

	waMu.Lock()
	ids := slices.Clone(writeAheadIDs)
	existedBefore := metaExistedAtWriteAhead
	waMu.Unlock()
	if len(ids) != 1 || !corewire.ValidRunID(ids[0]) || ids[0] == oldRunID {
		t.Fatalf("writeAheadIDs = %v, want single fresh runID != %s", ids, oldRunID)
	}
	if existedBefore {
		t.Fatal("replacement core metadata already existed when WriteAheadRunID was called")
	}

	newRunID := ids[0]
	if _, err := os.Stat(oldMetaPath); !os.IsNotExist(err) {
		t.Fatalf("old core metaPath still exists after force restart: %v", err)
	}
	newMetaPath, err := corewire.MetadataPath(runDir, sessionID, newRunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(newMetaPath); err != nil {
		t.Fatalf("new core metaPath missing after force restart: %v", err)
	}
	gotRunID := b.CodexRunID()
	hasNewCore := b.CoreClient() != nil
	if !hasNewCore || gotRunID != newRunID {
		t.Fatalf("bridge post-restart coreClient=%v CodexRunID=%q, want non-nil / %q", hasNewCore, gotRunID, newRunID)
	}

	b.Close()
	waitFor(t, "new metaPath not removed after Close", func() bool {
		_, err := os.Stat(newMetaPath)
		return os.IsNotExist(err)
	})
}

func TestCodexBridgeSessionDetachDoesNotCloseCore(t *testing.T) {
	coreBin, buildHash, fakeCodex, cfgDir, runDir := buildTestMakoCoreAndFakeCodex(t)
	defer corewire.CloseAllInDir(t.Context(), runDir, 500*time.Millisecond)

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = cfgDir
	d.ctx = t.Context()

	sessionID := "codex-sess-detach"
	runID := "2222222222222222"
	launch := agentspec.Launch{Command: []string{fakeCodex}}
	var convID, transcriptPath string
	_, b, stop := d.prepareCodexAppServerWithCore(
		t.Context(), sessionID, mustCheckTestLaunch(t, d, "codex", t.TempDir(), launch), nil, &convID, &transcriptPath,
		codexbridge.CoreOptions{CoreBinary: coreBin, BuildHash: buildHash, CodexRunID: runID},
	)
	if b == nil {
		t.Fatal("prepareCodexAppServerWithCore returned nil bridge")
	}
	defer stop()

	s, err := session.Start(session.Spec{
		ID: sessionID, NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.sessions.add(s)
	d.attachCodexBridge(s, b)

	// Detaching the session must cause runCodexBridge to Detach() (not Close()) the bridge.
	if err := s.Detach(); err != nil {
		t.Fatalf("s.Detach: %v", err)
	}
	waitFor(t, "bridge not removed after s.Detach", func() bool {
		return d.codexBridge(sessionID) == nil
	})

	metaPath, err := corewire.MetadataPath(runDir, sessionID, runID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(metaPath); err != nil {
		t.Fatalf("metaPath vanished after s.Detach (Close ran instead of Detach): %v", err)
	}

	// Re-dial and close cleanly.
	sc, _, err := core.Dial(t.Context(), metaPath)
	if err != nil {
		t.Fatalf("core.Dial after s.Detach: %v", err)
	}
	if err := sc.Close(500 * time.Millisecond); err != nil {
		t.Fatalf("sc.Close: %v", err)
	}
}

func TestCodexReattachWSWithTokenFileAndCoreExitMonitoring(t *testing.T) {
	coreBin, buildHash, fakeCodex, cfgDir, runDir := buildTestMakoCoreAndFakeCodex(t)
	defer corewire.CloseAllInDir(t.Context(), runDir, 500*time.Millisecond)

	// Launch fake codex app-server on loopback WS with --ws-token-file inside mako-core --mode exec.
	tokPath := filepath.Join(runDir, "codex-ws-reattach.tok")
	token := "secret-ws-token-123"
	if err := os.WriteFile(tokPath, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}

	sessionID := "codex-ws-reattach"
	runID := "3333333333333333"
	sc1, _, err := core.Spawn(t.Context(), coreBin, runDir, corewire.BootConfig{
		SessionID: sessionID,
		RunID:     runID,
		Role:      "codex-server",
		Mode:      corewire.ModeExec,
		BuildHash: buildHash,
		Argv:      []string{fakeCodex, "app-server", "--listen", "ws://127.0.0.1:0", "--ws-token-file", tokPath},
		Dir:       t.TempDir(),
		Env: append(os.Environ(),
			"MAKO_FAKE_CODEX_THREAD=th-ws-1",
			"MAKO_FAKE_CODEX_STATUS=active",
		),
		Scope: "scope-ws-reattach-33",
		Codex: &corewire.CodexMeta{
			Transport: "ws",
			TokenFile: tokPath,
		},
	})
	if err != nil {
		t.Fatalf("core.Spawn: %v", err)
	}
	if err := sc1.Attach(0, false); err != nil {
		t.Fatalf("sc1.Attach: %v", err)
	}

	var stderrBuf strings.Builder
	wsURL := ""
	deadline := time.After(5 * time.Second)
	for wsURL == "" {
		select {
		case ev, ok := <-sc1.Events():
			if !ok {
				t.Fatalf("core events closed before ws URL printed (stderr=%q)", stderrBuf.String())
			}
			if ev.Type == corewire.FrameOutput {
				stderrBuf.Write(ev.Data)
				if idx := strings.Index(stderrBuf.String(), "ws://127.0.0.1:"); idx >= 0 {
					line := stderrBuf.String()[idx:]
					if nl := strings.IndexAny(line, "\r\n "); nl >= 0 {
						wsURL = line[:nl]
					}
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for ws URL (stderr=%q)", stderrBuf.String())
		}
	}
	if err := sc1.UpdateMeta(corewire.UpdateMetaPayload{
		Codex: &corewire.CodexMeta{
			Transport: "ws",
			Addr:      wsURL,
			TokenFile: tokPath,
		},
	}); err != nil {
		t.Fatalf("UpdateMeta: %v", err)
	}
	if err := sc1.Detach(); err != nil {
		t.Fatalf("sc1.Detach: %v", err)
	}

	metaPath, err := corewire.MetadataPath(runDir, sessionID, runID)
	if err != nil {
		t.Fatal(err)
	}
	var meta2 corewire.Metadata
	waitFor(t, "WS CodexMeta not persisted", func() bool {
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			return false
		}
		return json.Unmarshal(raw, &meta2) == nil && meta2.Codex != nil && meta2.Codex.Addr == wsURL
	})

	sc2, meta2, err := core.Dial(t.Context(), metaPath)
	if err != nil {
		t.Fatalf("core.Dial: %v", err)
	}

	s, err := session.Start(session.Spec{
		ID: sessionID, NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = cfgDir
	d.ctx = t.Context()
	d.sessions.add(s)

	b, err := d.reattachCodexBridge(t.Context(), s, &protocol.SessionInfo{Id: sessionID}, meta2, sc2, nil)
	if err != nil {
		t.Fatalf("reattachCodexBridge WS: %v", err)
	}
	defer b.Close()

	if b.ThreadID() != "th-ws-1" || s.Info().GetStatus() != protocol.AgentWorking {
		t.Fatalf("reattach WS threadID=%q status=%q, want th-ws-1 / working", b.ThreadID(), s.Info().GetStatus())
	}

	// Simulate unexpected server core termination: monitor detects exit/EOF and settles active turn.
	if err := sc2.Signal(9); err != nil {
		t.Fatalf("Signal(9): %v", err)
	}
	waitFor(t, "active turn not settled after core child exit", func() bool {
		active, _ := b.ActiveTurn()
		return !active
	})
}
