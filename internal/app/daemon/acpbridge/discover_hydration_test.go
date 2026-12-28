package acpbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	acpproto "github.com/ironpark/mako/internal/agent/acp/proto"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/corewire"
)

const acpProbeHydrateHelperEnv = "MAKO_ACPBRIDGE_PROBE_HYDRATE_HELPER"

var tinyPNGBytes = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

func TestACPProbeAndHydrationHelper(t *testing.T) {
	mode := os.Getenv(acpProbeHydrateHelperEnv)
	if mode == "" {
		return
	}
	if spawnDir := os.Getenv("MAKO_ACP_TEST_SPAWN_COUNT_DIR"); spawnDir != "" {
		_ = os.WriteFile(filepath.Join(spawnDir, fmt.Sprintf("spawn-%d-%d", os.Getpid(), time.Now().UnixNano())), []byte("1"), 0o600)
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 2<<20)
	for sc.Scan() {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ProtocolVersion int    `json:"protocolVersion"`
				SessionID       string `json:"sessionId"`
				Cwd             string `json:"cwd"`
			} `json:"params"`
		}
		if json.Unmarshal(raw, &req) != nil || len(req.ID) == 0 {
			continue
		}
		id := string(req.ID)
		switch req.Method {
		case "initialize":
			switch mode {
			case "dual-resume-load":
				fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"list":{},"resume":{}}}}}`+"\n", id)
			case "no-load-or-resume":
				fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":false,"sessionCapabilities":{"list":{}}}}}`+"\n", id)
			case "fail-load":
				fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"list":{}}}}}`+"\n", id)
			default:
				fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"list":{}}}}}`+"\n", id)
			}
		case "session/list":
			switch mode {
			case "hang":
				time.Sleep(time.Minute)
				return
			case "slow-coalesce":
				time.Sleep(150 * time.Millisecond)
			}
			wd, _ := os.Getwd()
			payload, _ := json.Marshal(map[string]any{
				"sessions": []map[string]any{{
					"sessionId": "probe-s1",
					"cwd":       req.Params.Cwd,
					"title":     "wd=" + wd,
				}},
			})
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", id, string(payload))
		case "session/resume":
			if methodFile := os.Getenv("MAKO_ACP_TEST_METHOD_FILE"); methodFile != "" {
				_ = os.WriteFile(methodFile, []byte("session/resume"), 0o600)
			}
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", id)
		case "session/new":
			if methodFile := os.Getenv("MAKO_ACP_TEST_METHOD_FILE"); methodFile != "" {
				_ = os.WriteFile(methodFile, []byte("session/new"), 0o600)
			}
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"unexpected-fresh-session"}}`+"\n", id)
		case "session/load":
			if methodFile := os.Getenv("MAKO_ACP_TEST_METHOD_FILE"); methodFile != "" {
				_ = os.WriteFile(methodFile, []byte("session/load"), 0o600)
			}
			if mode == "fail-load" {
				fmt.Printf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32001,"message":"session not found in cwd"}}`+"\n", id)
				continue
			}
			sid := req.Params.SessionID
			imgB64 := base64.StdEncoding.EncodeToString(tinyPNGBytes)
			// Replay user text, assistant text + image, plan, subagent, and trailing assistant text.
			fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"user_message_chunk","messageId":"u-1","content":{"type":"text","text":"Hydrated user prompt"}}}}`+"\n", sid)
			fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","messageId":"a-1","content":{"type":"text","text":"Hydrated assistant intro"}}}}`+"\n", sid)
			fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","messageId":"a-1","content":{"type":"image","mimeType":"image/png","data":%q}}}}`+"\n", sid, imgB64)
			fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"plan","entries":[{"content":"Inspect tree","priority":"high","status":"completed"}]}}}`+"\n", sid)
			fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"subagent_update","sessionId":"sub-1","title":"Reviewer","description":"Check invariants"}}}`+"\n", sid)
			fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","messageId":"a-2","content":{"type":"text","text":"Hydrated final summary"}}}}`+"\n", sid)
			// Reply to session/load, then IMMEDIATELY emit an unsolicited live update
			// before the caller opens and publishes logWriter!
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", id)
			fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","messageId":"live-post","content":{"type":"text","text":"Live update after load"}}}}`+"\n", sid)
		default:
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", id)
		}
	}
}

type noopTestConfinement struct{}

func (noopTestConfinement) Supported() error { return nil }
func (noopTestConfinement) Command(_ sandbox.Spec, argv []string) ([]string, error) {
	return argv, nil
}

type recordingTestSandboxer struct {
	mu    sync.Mutex
	roots [][]string
}

func (s *recordingTestSandboxer) SandboxHome(string, *agentspec.Launch) (string, error) {
	return "", nil
}

func (s *recordingTestSandboxer) NewSandbox(_ string, _ string, _ string, roots []string, _ string, _ *agent.Launch) (*sandbox.Spec, func(), error) {
	s.mu.Lock()
	s.roots = append(s.roots, slices.Clone(roots))
	s.mu.Unlock()
	return &sandbox.Spec{Roots: slices.Clone(roots)}, func() {}, nil
}

func (s *recordingTestSandboxer) CheckSandbox(string, string, *agentspec.Launch, []string) error {
	return nil
}

func TestListExternalSessionsConfinesProbeToTempDirAndEnforcesTimeoutAndCoalescing(t *testing.T) {
	makoHome := t.TempDir()
	t.Setenv("MAKO_HOME", makoHome)

	t.Run("confines_workDir_and_sandbox_roots_to_tempDir_ignoring_caller_cwd", func(t *testing.T) {
		sensitiveCallerDir := t.TempDir()
		sbox := &recordingTestSandboxer{}
		mgr := newTestManager(t, ManagerConfig{
			Sandboxer: sbox,
			StaticRuntime: bridgehost.RuntimeConfig{
				ConfigDir:   makoHome,
				RunDir:      func() (string, error) { return filepath.Join(makoHome, "run"), nil },
				Confinement: noopTestConfinement{},
			},
		})
		cmd := []string{os.Args[0], "-test.run=^TestACPProbeAndHydrationHelper$", "--", "probe-confine"}
		acpVersionCache.Store(acpproto.BinaryCacheKey(cmd), "v1")
		configured := map[string]agentspec.Agent{
			"probe-agent": {
				Command:  cmd,
				Env:      map[string]string{acpProbeHydrateHelperEnv: "normal"},
				Sandbox:  agentspec.SandboxWorkspace,
				Protocol: agentspec.ProtocolACP,
				ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion1},
			},
		}

		sessions, ver, err := mgr.ListExternalSessions(t.Context(), "probe-agent", "", sensitiveCallerDir, configured)
		if err != nil {
			t.Fatalf("ListExternalSessions: %v", err)
		}
		if ver != "v1" || len(sessions) != 1 {
			t.Fatalf("got (%q, %+v)", ver, sessions)
		}
		// JSON-RPC cwd filter was forwarded cleanly.
		if filepath.Clean(sessions[0].Cwd) != filepath.Clean(sensitiveCallerDir) {
			t.Fatalf("session.Cwd = %q, want %q", sessions[0].Cwd, sensitiveCallerDir)
		}
		// Subprocess actual working directory was tempDir, NEVER sensitiveCallerDir.
		actualWD := strings.TrimPrefix(sessions[0].Title, "wd=")
		if actualWD == "" || sameCleanEvalPath(actualWD, sensitiveCallerDir) {
			t.Fatalf("probe subprocess ran inside caller cwd %q (actual wd %q)!", sensitiveCallerDir, actualWD)
		}
		// Sandbox roots contained ONLY tempDir, NEVER sensitiveCallerDir.
		sbox.mu.Lock()
		recordedRoots := slices.Clone(sbox.roots)
		sbox.mu.Unlock()
		if len(recordedRoots) != 1 || len(recordedRoots[0]) != 1 {
			t.Fatalf("recorded sandbox roots = %v, want single [tempDir]", recordedRoots)
		}
		if sameCleanEvalPath(recordedRoots[0][0], sensitiveCallerDir) {
			t.Fatalf("sandbox roots leaked caller cwd %q: %v", sensitiveCallerDir, recordedRoots[0])
		}
	})

	t.Run("enforces_probe_timeout_even_when_caller_context_has_longer_forwardWithin_deadline", func(t *testing.T) {
		mgr := newTestManager(t, ManagerConfig{
			StaticRuntime: bridgehost.RuntimeConfig{
				ConfigDir: makoHome,
				RunDir:    func() (string, error) { return filepath.Join(makoHome, "run"), nil },
			},
		})
		mgr.listProbeTimeout = 150 * time.Millisecond

		cmd := []string{os.Args[0], "-test.run=^TestACPProbeAndHydrationHelper$", "--", "probe-hang"}
		configured := map[string]agentspec.Agent{
			"hang-agent": {
				Command:  cmd,
				Env:      map[string]string{acpProbeHydrateHelperEnv: "hang"},
				Protocol: agentspec.ProtocolACP,
				ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion1},
			},
		}

		// Simulate a forwarded peer RPC carrying a 2-minute forwardWithin deadline.
		longCtx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()

		start := time.Now()
		_, _, err := mgr.ListExternalSessions(longCtx, "hang-agent", "", "", configured)
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed > 5*time.Second {
			t.Fatalf("probe took %v despite 150ms probe timeout", elapsed)
		}
	})

	t.Run("coalesces_concurrent_identical_probes_and_survives_single_follower_cancel", func(t *testing.T) {
		spawnDir := t.TempDir()
		mgr := newTestManager(t, ManagerConfig{
			StaticRuntime: bridgehost.RuntimeConfig{
				ConfigDir: makoHome,
				RunDir:    func() (string, error) { return filepath.Join(makoHome, "run"), nil },
			},
		})
		cmd := []string{os.Args[0], "-test.run=^TestACPProbeAndHydrationHelper$", "--", "probe-coalesce"}
		configured := map[string]agentspec.Agent{
			"coalesce-agent": {
				Command: cmd,
				Env: map[string]string{
					acpProbeHydrateHelperEnv:        "slow-coalesce",
					"MAKO_ACP_TEST_SPAWN_COUNT_DIR": spawnDir,
				},
				Protocol: agentspec.ProtocolACP,
				ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion1},
			},
		}

		const callers = 5
		errs := make([]error, callers)
		counts := make([]int, callers)
		var wg sync.WaitGroup
		for i := range callers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				cctx := t.Context()
				var cancel context.CancelFunc
				if idx == 0 {
					cctx, cancel = context.WithTimeout(cctx, 20*time.Millisecond)
					defer cancel()
				}
				res, _, err := mgr.ListExternalSessions(cctx, "coalesce-agent", "", "/tmp/filter", configured)
				errs[idx] = err
				counts[idx] = len(res)
			}(i)
		}
		wg.Wait()

		if !errors.Is(errs[0], context.DeadlineExceeded) {
			t.Fatalf("cancelled caller[0] err = %v, want DeadlineExceeded", errs[0])
		}
		for i := 1; i < callers; i++ {
			if errs[i] != nil || counts[i] != 1 {
				t.Fatalf("coalesced caller[%d] = (count=%d, err=%v), want (1, nil)", i, counts[i], errs[i])
			}
		}
		entries, err := os.ReadDir(spawnDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Fatalf("expected 1 coalesced probe process spawn, got %d", len(entries))
		}
	})

	t.Run("cancels_in_flight_probe_on_daemon_lifetime_shutdown", func(t *testing.T) {
		lifeCtx, lifeCancel := context.WithCancel(t.Context())
		defer lifeCancel()
		mgr := newTestManager(t, ManagerConfig{
			StaticRuntime: bridgehost.RuntimeConfig{
				Lifetime:  lifeCtx,
				ConfigDir: makoHome,
				RunDir:    func() (string, error) { return filepath.Join(makoHome, "run"), nil },
			},
		})
		cmd := []string{os.Args[0], "-test.run=^TestACPProbeAndHydrationHelper$", "--", "probe-shutdown-cancel"}
		configured := map[string]agentspec.Agent{
			"shutdown-agent": {
				Command:  cmd,
				Env:      map[string]string{acpProbeHydrateHelperEnv: "hang"},
				Protocol: agentspec.ProtocolACP,
				ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion1},
			},
		}

		go func() {
			time.Sleep(80 * time.Millisecond)
			lifeCancel()
		}()
		start := time.Now()
		_, _, err := mgr.ListExternalSessions(t.Context(), "shutdown-agent", "", "", configured)
		if err == nil {
			t.Fatal("expected error when daemon lifetime context is cancelled")
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("in-flight probe not cancelled promptly by daemon shutdown: took %v", elapsed)
		}
	})
}

func sameCleanEvalPath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	if ra, err := filepath.EvalSymlinks(ca); err == nil {
		ca = filepath.Clean(ra)
	}
	if rb, err := filepath.EvalSymlinks(cb); err == nil {
		cb = filepath.Clean(rb)
	}
	return ca == cb
}

func TestSessionLoadHydrationOrderingUpdateTypesAndMemoryCap(t *testing.T) {
	makoHome := t.TempDir()
	t.Setenv("MAKO_HOME", makoHome)
	proj := t.TempDir()

	t.Run("preserves_images_plans_subagents_and_orders_hydrated_records_before_unsolicited_live_updates", func(t *testing.T) {
		convID := bridgehost.NewUUID()
		logPath := acp.LogPath(makoHome, convID)
		cmd := []string{os.Args[0], "-test.run=^TestACPProbeAndHydrationHelper$", "--", "hydrate-order"}

		mgr := newTestManager(t, ManagerConfig{
			StaticRuntime: bridgehost.RuntimeConfig{
				ConfigDir: makoHome,
				RunDir:    func() (string, error) { return filepath.Join(makoHome, "run"), nil },
			},
		})
		b := mgr.NewBridge(BridgeOptions{
			SessionID:       "sess-hydrate-order",
			AgentName:       "hydrate-agent",
			Project:         proj,
			ConversationID:  convID,
			TranscriptPath:  logPath,
			HydrateExternal: true,
			Launch: agentspec.Launch{
				Launch: agent.Launch{
					Command: cmd,
					Env:     map[string]string{acpProbeHydrateHelperEnv: "hydrate"},
				},
				Protocol: agentspec.ProtocolACP,
				ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion1},
			},
		})
		b.pendingTranscript.Store(true)
		t.Cleanup(func() { _ = b.Close() })

		ra, ver, err := b.SpawnAndInitialize(b.ctx, agentspec.ACPVersion1, false, false)
		if err != nil {
			t.Fatalf("SpawnAndInitialize: %v", err)
		}
		b.applyMu.Lock()
		b.agent = ra
		b.protoVersion = ver
		b.applyMu.Unlock()

		if err := b.openOrResumeSession(t.Context(), nil, "ext-hydrate-1", true); err != nil {
			t.Fatalf("openOrResumeSession(load): %v", err)
		}
		// Give the unsolicited post-load notification a brief moment to arrive on
		// the live reader BEFORE publishTranscriptWriter runs, reproducing the
		// exact Manager.Start window.
		time.Sleep(60 * time.Millisecond)
		b.flushOpenMessage()

		writer, err := acp.OpenWriter(logPath, convID, b.ACPSessionID(), proj, "hydrate-agent", ver)
		if err != nil {
			t.Fatalf("OpenWriter: %v", err)
		}
		b.publishTranscriptWriter(writer)
		_ = b.Close()

		rawLog, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", logPath, err)
		}
		var recs []acp.Record
		for line := range strings.SplitSeq(strings.TrimSpace(string(rawLog)), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var r acp.Record
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatalf("unmarshal record %q: %v", line, err)
			}
			recs = append(recs, r)
		}

		var gotTypes []string
		for _, r := range recs {
			gotTypes = append(gotTypes, r.Type)
		}
		wantTypes := []string{"header", "user", "assistant", "plan", "subagent", "assistant", "assistant"}
		if !slices.Equal(gotTypes, wantTypes) {
			t.Fatalf("transcript record types = %v, want %v\nrecords=%+v", gotTypes, wantTypes, recs)
		}
		if recs[1].Text != "Hydrated user prompt" {
			t.Fatalf("recs[1] user = %+v", recs[1])
		}
		if recs[2].Text != "Hydrated assistant intro" || len(recs[2].Images) != 1 {
			t.Fatalf("recs[2] assistant (want 1 hydrated image) = %+v", recs[2])
		}
		if len(recs[3].Entries) != 1 || recs[3].Entries[0].Content != "Inspect tree" {
			t.Fatalf("recs[3] plan = %+v", recs[3])
		}
		if recs[4].ID != "sub-1" || recs[4].Kind != "Reviewer" {
			t.Fatalf("recs[4] subagent = %+v", recs[4])
		}
		if recs[5].Text != "Hydrated final summary" {
			t.Fatalf("recs[5] final hydrated assistant = %+v", recs[5])
		}
		if recs[6].Text != "Live update after load" {
			t.Fatalf("recs[6] unsolicited live update landed out of order: %+v", recs[6])
		}
	})

	t.Run("bounds_in_memory_hydration_record_count_and_byte_budget", func(t *testing.T) {
		mgr := newTestManager(t, ManagerConfig{
			StaticRuntime: bridgehost.RuntimeConfig{
				ConfigDir: makoHome,
				RunDir:    func() (string, error) { return filepath.Join(makoHome, "run"), nil },
			},
		})
		b := mgr.NewBridge(BridgeOptions{
			SessionID:      "sess-hydrate-cap",
			AgentName:      "hydrate-cap-agent",
			Project:        proj,
			ConversationID: "conv-cap",
			TranscriptPath: filepath.Join(makoHome, "cap.jsonl"),
		})
		b.replaying.Store(true)
		b.hydrating.Store(true)

		// 1. Oversized single streamed message delta is capped at acpMaxHydratedRecordText.
		hugeChunk := strings.Repeat("x", acpMaxHydratedRecordText+4096)
		b.appendAssistantDelta("m-huge", hugeChunk)
		b.flushOpenMessage()

		b.transcriptMu.Lock()
		if len(b.hydratedRecords) != 1 || len(b.hydratedRecords[0].Text) > acpMaxHydratedRecordText+len("…") {
			t.Fatalf("oversized hydrated record not capped: count=%d len=%d", len(b.hydratedRecords), len(b.hydratedRecords[0].Text))
		}
		b.transcriptMu.Unlock()

		// 2. Excess record count evicts oldest records while retaining the newest tail.
		for i := range acpMaxHydratedRecords + 150 {
			b.appendRecord(acp.Record{
				Type: "user",
				ID:   fmt.Sprintf("u-%d", i),
				Text: fmt.Sprintf("msg-%d", i),
			})
		}
		b.transcriptMu.Lock()
		gotCount := len(b.hydratedRecords)
		gotBytes := b.hydratedBytes
		lastID := b.hydratedRecords[len(b.hydratedRecords)-1].ID
		b.transcriptMu.Unlock()

		if gotCount > acpMaxHydratedRecords {
			t.Fatalf("hydratedRecords count = %d, exceeds max %d", gotCount, acpMaxHydratedRecords)
		}
		if gotBytes > acpMaxHydratedBytes {
			t.Fatalf("hydratedBytes = %d, exceeds max %d", gotBytes, acpMaxHydratedBytes)
		}
		wantLast := fmt.Sprintf("u-%d", acpMaxHydratedRecords+149)
		if lastID != wantLast {
			t.Fatalf("last retained ID = %q, want %q", lastID, wantLast)
		}
	})

	t.Run("non_imported_empty_transcript_uses_session_resume_while_hydrateExternal_enforces_requireResume", func(t *testing.T) {
		mgr := newTestManager(t, ManagerConfig{
			StaticRuntime: bridgehost.RuntimeConfig{
				ConfigDir: makoHome,
				RunDir:    func() (string, error) { return filepath.Join(makoHome, "run"), nil },
			},
		})
		cmd := []string{os.Args[0], "-test.run=^TestACPProbeAndHydrationHelper$", "--", "hydrate-flag-gate"}
		acpVersionCache.Store(acpproto.BinaryCacheKey(cmd), "v1")

		// (a) Non-imported session with missing/empty transcript file uses session/resume
		// rather than forcing session/load hydration.
		methodFile := filepath.Join(t.TempDir(), "method.txt")
		missingTranscript := filepath.Join(t.TempDir(), "empty-or-missing.jsonl")
		bNormal := mgr.NewBridge(BridgeOptions{
			SessionID:       "sess-normal-empty",
			AgentName:       "dual-agent",
			Project:         proj,
			ConversationID:  bridgehost.NewUUID(),
			TranscriptPath:  missingTranscript,
			HydrateExternal: false,
			Launch: agentspec.Launch{
				Launch: agent.Launch{
					Command: cmd,
					Env: map[string]string{
						acpProbeHydrateHelperEnv:    "dual-resume-load",
						"MAKO_ACP_TEST_METHOD_FILE": methodFile,
					},
				},
				Protocol: agentspec.ProtocolACP,
				ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion1},
			},
		})
		t.Cleanup(func() { _ = bNormal.Close() })
		ra, ver, err := bNormal.SpawnAndInitialize(bNormal.ctx, agentspec.ACPVersion1, false, false)
		if err != nil {
			t.Fatalf("SpawnAndInitialize(normal): %v", err)
		}
		bNormal.agent, bNormal.protoVersion = ra, ver
		if err := bNormal.openOrResumeSession(t.Context(), nil, "normal-acp-1", false); err != nil {
			t.Fatalf("openOrResumeSession(normal): %v", err)
		}
		gotMethod, err := os.ReadFile(methodFile)
		if err != nil || string(gotMethod) != "session/resume" {
			t.Fatalf("normal session with empty transcript called %q (err=%v), want session/resume", string(gotMethod), err)
		}
		if bNormal.ExternalHydrated() {
			t.Fatal("normal session must not mark ExternalHydrated")
		}

		// (b) HydrateExternal=true enforces RequireResume=true even when caller passed
		// requireResume=false, failing cleanly instead of falling back to session/new.
		for _, failMode := range []string{"fail-load", "no-load-or-resume"} {
			failMethodFile := filepath.Join(t.TempDir(), "fail-"+failMode+".txt")
			bImp := mgr.NewBridge(BridgeOptions{
				SessionID:       "sess-imp-" + failMode,
				AgentName:       "imp-agent",
				Project:         proj,
				ConversationID:  bridgehost.NewUUID(),
				TranscriptPath:  filepath.Join(t.TempDir(), failMode+".jsonl"),
				HydrateExternal: true,
				ACPSessionID:    "ext-keep-id",
				Launch: agentspec.Launch{
					Launch: agent.Launch{
						Command: cmd,
						Env: map[string]string{
							acpProbeHydrateHelperEnv:    failMode,
							"MAKO_ACP_TEST_METHOD_FILE": failMethodFile,
						},
					},
					Protocol: agentspec.ProtocolACP,
					ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion1},
				},
			})
			t.Cleanup(func() { _ = bImp.Close() })
			raImp, verImp, err := bImp.SpawnAndInitialize(bImp.ctx, agentspec.ACPVersion1, false, false)
			if err != nil {
				t.Fatalf("SpawnAndInitialize(%s): %v", failMode, err)
			}
			bImp.agent, bImp.protoVersion = raImp, verImp
			if err := bImp.openOrResumeSession(t.Context(), nil, "ext-keep-id", false); err == nil {
				t.Fatalf("openOrResumeSession(%s) succeeded unexpectedly; want error without session/new fallback", failMode)
			}
			if rawM, _ := os.ReadFile(failMethodFile); string(rawM) == "session/new" {
				t.Fatalf("openOrResumeSession(%s) fell back to session/new", failMode)
			}
			if bImp.ACPSessionID() != "ext-keep-id" {
				t.Fatalf("ACPSessionID overwritten to %q on failed hydration, want ext-keep-id", bImp.ACPSessionID())
			}
		}
	})
}

func TestObserveStdioSkipsUpdatesItCannotRead(t *testing.T) {
	makoHome := t.TempDir()
	proj := t.TempDir()
	mgr := newTestManager(t, ManagerConfig{
		StaticRuntime: bridgehost.RuntimeConfig{
			ConfigDir: makoHome,
			RunDir:    func() (string, error) { return filepath.Join(makoHome, "run"), nil },
		},
	})
	sess, err := session.StartHeadless(session.Spec{
		ID:      "sess-observe",
		Agent:   "obs-agent",
		Project: proj,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	b := mgr.NewBridge(BridgeOptions{
		Session:      sess,
		SessionID:    "sess-observe",
		AgentName:    "obs-agent",
		Project:      proj,
		ProtoVersion: "v1",
	})
	t.Cleanup(func() { _ = b.Close() })

	// An error would end the connection, and the session with it.
	for i, update := range []string{
		`{"sessionUpdate":"_vendor_telemetry_ping","foo":"bar"}`,
		`{"sessionUpdate":"agent_message_chunk","content":"invalid-string-instead-of-block"}`,
		`{"sessionUpdate":"usage_update","used":1.5,"size":10}`,
	} {
		seq := uint64(i + 1)
		deliver, err := b.observeStdio(core.StdioEvent{
			Type: corewire.FrameRPCRecv,
			Seq:  seq,
			Line: []byte(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":` + update + `}}`),
		})
		if err != nil || deliver || b.applied != seq {
			t.Errorf("%s: deliver=%v err=%v applied=%d, want it passed over", update, deliver, err, b.applied)
		}
	}
	// What is not JSON-RPC at all is left to the SDK, which logs it.
	if deliver, err := b.observeStdio(core.StdioEvent{Type: corewire.FrameRPCRecv, Seq: 9, Line: []byte(`npm WARN deprecated`)}); err != nil || !deliver {
		t.Errorf("a stray line: deliver=%v err=%v", deliver, err)
	}
}

var _ launchgate.Sandboxer = (*recordingTestSandboxer)(nil)
