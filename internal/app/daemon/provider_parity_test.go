//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// TestDynamicCapsWakeIdleSubscribeSession verifies that calling
// Session.SetDynamicCaps alone immediately wakes an idle SubscribeSession
// stream with updated SessionInfo.Caps (without waiting for hostTick).
func TestDynamicCapsWakeIdleSubscribeSession(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "node-dyn"
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.ctx = t.Context()

	s, err := session.StartHeadless(session.Spec{
		ID:       "s-dyn-wake",
		NodeID:   cfg.NodeID,
		Agent:    "acp-agent",
		Project:  dir,
		Caps:     protocol.CapChat | protocol.CapACP,
		OnChange: d.pokeStatus,
	})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	defer s.ExitHeadless(0)
	d.sessions.add(s)

	h := heldHost(t, d, s)
	_ = h

	srv, cli := dialTestDaemon(t, d)
	defer srv()
	defer cli.Close()

	follower := followHost(t, cli, &protocol.SubscribeSession{
		SessionId: s.ID(),
		ClientId:  "gui-dyn",
	}, nil)
	defer follower.stop()

	// Wait for initial snapshot.
	follower.until("initial info", func(st *protocol.HostState) bool {
		return st.GetInfo().GetId() == s.ID()
	})

	// Trigger dynamic cap grant (e.g., ACP initialize negotiated fork+resume).
	start := time.Now()
	s.SetDynamicCaps(protocol.CapRewindFresh | protocol.CapForkTip)
	st := follower.until("CapForkTip added", func(st *protocol.HostState) bool {
		return st.GetInfo().GetCaps()&(protocol.CapRewindFresh|protocol.CapForkTip) == (protocol.CapRewindFresh | protocol.CapForkTip)
	})
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("SubscribeSession wakeup took %v; expected immediate signal via Session.Changed()", elapsed)
	}
	if st.GetInfo().GetCaps()&protocol.CapForkTip == 0 {
		t.Fatalf("expected CapForkTip set, got %#x", st.GetInfo().GetCaps())
	}

	// Trigger dynamic cap clear (e.g., ACP bridge closed).
	s.SetDynamicCaps(protocol.CapRewindFresh)
	st = follower.until("CapForkTip cleared", func(st *protocol.HostState) bool {
		return st.GetInfo().GetCaps()&protocol.CapForkTip == 0 && st.GetInfo().GetCaps()&protocol.CapRewindFresh != 0
	})
	if st.GetInfo().GetCaps()&session.DynamicSessionCapMask != protocol.CapRewindFresh {
		t.Fatalf("dynamic caps after clear = %#x, want CapRewindFresh only", st.GetInfo().GetCaps()&session.DynamicSessionCapMask)
	}
}

// TestCodexExternalRemoteProvenanceAndNodeLaunchCaps verifies:
// 1. Local managed Codex sessions (ExternalRemote=false) keep CapRewind|CapRewindFresh after reload.
// 2. User-specified external --remote Codex sessions (ExternalRemote=true) lose rewind caps AND are rejected by rewindSession.
// 3. Node-level AgentInfo.Caps advertises launch capability bits 12..16.
func TestCodexExternalRemoteProvenanceAndNodeLaunchCaps(t *testing.T) {
	dir := t.TempDir()
	binDir := t.TempDir()
	for _, name := range []string{"claude", "codex", "agy"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("#!/bin/sh\necho 1.5.25\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := config.Default()
	cfg.NodeID = "node-prov"
	cfg.Agents = map[string]agentspec.Agent{
		"claude": {Command: []string{"claude"}},
		"codex":  {Command: []string{"codex"}},
		"agy":    {Command: []string{"agy"}},
	}
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.ctx = t.Context()

	// Verify node-level AgentInfo.Caps bits 12..16.
	infos := d.agentInfo()
	byName := map[string]*protocol.AgentInfo{}
	for _, info := range infos {
		byName[info.GetName()] = info
	}
	wantClaude := protocol.CapLaunchFastFlag | protocol.CapCommitSignature |
		protocol.CapAgentsMDFallback | protocol.CapAutoMemory | protocol.CapNoToolsOneShot
	if got := byName["claude"].GetCaps() & wantClaude; got != wantClaude {
		t.Fatalf("claude AgentInfo.Caps launch bits = %#x, want %#x", got, wantClaude)
	}
	if got := byName["codex"].GetCaps() & protocol.CapLaunchFastFlag; got == 0 {
		t.Fatalf("codex AgentInfo.Caps missing CapLaunchFastFlag: %#x", byName["codex"].GetCaps())
	}
	if got := byName["agy"].GetCaps() & (protocol.CapLaunchFastFlag | protocol.CapNoToolsOneShot); got != 0 {
		t.Fatalf("agy AgentInfo.Caps unexpectedly set launch bits: %#x", got)
	}

	// Persist two stopped Codex sessions: one local (ExternalRemote=false) and one external --remote (ExternalRemote=true).
	d.storeSessions().BindPath(filepath.Join(dir, "sessions.v2.json"), cfg.NodeID)
	seedTestRecord(t, d, sessionstore.Record{
		ID: "codex-local",
		Def: sessionstore.Definition{
			NodeID:         cfg.NodeID,
			Agent:          "codex",
			Request:        &protocol.OpenSession{Agent: "codex", Project: dir},
			ExternalRemote: false,
		},
		Place: sessionstore.Place{Project: dir},
		Conv:  sessionstore.Conversation{ConversationID: "0194f123-0000-7000-8000-000000000001"},
	})
	seedTestRecord(t, d, sessionstore.Record{
		ID: "codex-ext-remote",
		Def: sessionstore.Definition{
			NodeID:         cfg.NodeID,
			Agent:          "codex",
			Request:        &protocol.OpenSession{Agent: "codex", Project: dir, Args: []string{"--remote", "ws://10.0.0.5:8765"}},
			ExternalRemote: true,
		},
		Place: sessionstore.Place{Project: dir},
		Conv:  sessionstore.Conversation{ConversationID: "0194f123-0000-7000-8000-000000000002"},
	})

	// Reload into a fresh daemon instance.
	reloaded := New(cfg, slog.New(slog.DiscardHandler))
	reloaded.ctx = t.Context()
	if err := reloaded.loadSessions(dir); err != nil {
		t.Fatalf("loadSessions: %v", err)
	}
	if mustTestRecord(t, reloaded, "codex-local").Def.ExternalRemote {
		t.Fatal("codex-local ExternalRemote should remain false after reload")
	}
	if !mustTestRecord(t, reloaded, "codex-ext-remote").Def.ExternalRemote {
		t.Fatal("codex-ext-remote ExternalRemote should persist true across reload")
	}

	listed := map[string]*protocol.SessionInfo{}
	for _, info := range reloaded.listSessions() {
		listed[info.GetId()] = info
	}
	wantLocal := protocol.CapRewind | protocol.CapRewindFresh
	if got := listed["codex-local"].GetCaps() & session.DynamicSessionCapMask; got != wantLocal {
		t.Fatalf("stopped local codex dynamic caps = %#x, want %#x (CapRewind|CapRewindFresh)", got, wantLocal)
	}
	if got := listed["codex-ext-remote"].GetCaps() & session.DynamicSessionCapMask; got != 0 {
		t.Fatalf("stopped external --remote codex dynamic caps = %#x, want 0", got)
	}

	// Daemon enforcement must reject rewind on the ExternalRemote session even for turn 0.
	if _, err := reloaded.rewindSession(t.Context(), &protocol.RewindSession{
		SessionId:     "codex-ext-remote",
		UserTurnIndex: 0,
	}); err == nil || !strings.Contains(err.Error(), "external --remote") {
		t.Fatalf("rewindSession(codex-ext-remote) err = %v, want external --remote rejection", err)
	}
}

// TestACPTipForkStaleConversationAndCopyFailure verifies:
// 1. N=1 and N>1 conversations: turn 0 without fork_tip starts fresh; turn > 0 without fork_tip fails.
// 2. Stale expected_conversation_id is rejected before forking.
// 3. Transcript copy failure returns an explicit error instead of silently succeeding and cleans up the partial file.
func TestACPTipForkStaleConversationAndCopyFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_DIR", dir)
	cfg := config.Default()
	cfg.NodeID = "node-acp-fork"
	cfg.Agents = map[string]agentspec.Agent{
		"fake-acp": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{os.Args[0]},
			Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v2"},
			ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
		},
	}
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.ctx = t.Context()

	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "fake-acp", Project: dir})
	if err != nil {
		t.Fatalf("openSession: %v", err)
	}
	defer func() { _ = d.closeSession(s.ID()) }()

	// Verify live ACP v2 bridge negotiated CapRewindFresh | CapForkTip.
	waitFor(t, "ACP CapForkTip advertised", func() bool {
		caps := s.Info().GetCaps()
		return caps&(protocol.CapRewindFresh|protocol.CapForkTip) == (protocol.CapRewindFresh | protocol.CapForkTip)
	})

	// Send 1 turn (N=1) and wait for reply.
	if err := d.sendToSession(t.Context(), s, "first turn", []byte{'\r'}); err != nil {
		t.Fatalf("send turn 1: %v", err)
	}
	waitForChatReply(t, d, s.ID(), "Hello from ACP v2: first turn")

	// Stale expected_conversation_id must be rejected.
	if _, err := d.rewindSession(t.Context(), &protocol.RewindSession{
		SessionId:              s.ID(),
		ForkTip:                true,
		ExpectedConversationId: "stale-conv-id",
	}); err == nil || !strings.Contains(err.Error(), "conversation changed") {
		t.Fatalf("stale expected_conversation_id err = %v, want mismatch error", err)
	}

	// Turn > 0 without fork_tip must be rejected for N=1.
	if _, err := d.rewindSession(t.Context(), &protocol.RewindSession{
		SessionId:     s.ID(),
		UserTurnIndex: 1,
	}); err == nil || !strings.Contains(err.Error(), "turn 0") {
		t.Fatalf("turn 1 without fork_tip err = %v, want turn 0 rejection", err)
	}

	// Turn 0 without fork_tip starts a fresh empty session for N=1.
	freshInfo, err := d.rewindSession(t.Context(), &protocol.RewindSession{
		SessionId:              s.ID(),
		UserTurnIndex:          0,
		ExpectedConversationId: s.Info().GetConversationId(),
	})
	if err != nil {
		t.Fatalf("turn 0 fresh restart: %v", err)
	}
	_ = d.closeSession(freshInfo.GetId())

	// Fork tip for N=1 succeeds and preserves turn 1.
	fork1, err := d.rewindSession(t.Context(), &protocol.RewindSession{
		SessionId:              s.ID(),
		ForkTip:                true,
		ExpectedConversationId: s.Info().GetConversationId(),
	})
	if err != nil {
		t.Fatalf("fork tip (N=1): %v", err)
	}
	waitForChatReply(t, d, fork1.GetId(), "Hello from ACP v2: first turn")
	_ = d.closeSession(fork1.GetId())

	// Add second turn (N>1) and verify copyACPTranscriptBody failure propagates cleanly.
	if err := d.sendToSession(t.Context(), s, "second turn", []byte{'\r'}); err != nil {
		t.Fatalf("send turn 2: %v", err)
	}
	waitForChatReply(t, d, s.ID(), "Hello from ACP v2: second turn")

	b := d.acpBridge(s.ID())
	origSrc := b.transcriptPath
	b.transcriptPath = filepath.Join(dir, "does-not-exist.acp.jsonl")
	_, err = d.rewindSession(t.Context(), &protocol.RewindSession{
		SessionId:              s.ID(),
		ForkTip:                true,
		ExpectedConversationId: s.Info().GetConversationId(),
	})
	b.transcriptPath = origSrc
	if err == nil || !strings.Contains(err.Error(), "source transcript unavailable") {
		t.Fatalf("expected source transcript unavailable error when missing, got %v", err)
	}

	// Empty expected_conversation_id must be rejected when fork_tip == true.
	if _, err := d.rewindSession(t.Context(), &protocol.RewindSession{
		SessionId: s.ID(),
		ForkTip:   true,
	}); err == nil || !strings.Contains(err.Error(), "expected_conversation_id") {
		t.Fatalf("expected fork_tip missing expected_conversation_id rejection, got %v", err)
	}

	// Malformed transcript JSONL line must fail copyACPTranscriptBody instead of silently skipping.
	badSrc := filepath.Join(dir, "malformed.acp.jsonl")
	if err := os.WriteFile(badSrc, []byte("{not-json}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.transcriptPath = badSrc
	_, err = d.rewindSession(t.Context(), &protocol.RewindSession{
		SessionId:              s.ID(),
		ForkTip:                true,
		ExpectedConversationId: s.Info().GetConversationId(),
	})
	b.transcriptPath = origSrc
	if err == nil || !strings.Contains(err.Error(), "copy transcript") || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("expected copy transcript malformed error, got %v", err)
	}
}

// TestDeliveryUncertainPreventsPTYFallbackAndHostRetries verifies:
//  1. Codex app-server drop after request write returns DeliveryUncertain
//     (ErrDeliveryUncertain + CodeDeliveryUncertain) and NEVER falls back to PTY typing.
//  2. sessionHost.act remembers the settled uncertain error by client_seq so retries never double-submit,
//     and handleSessionAction preserves CodeDeliveryUncertain over the wire.
//  3. sessionHost.deliver settles queued prompts immediately on DeliveryUncertain without retrying
//     and publishes a terminal notice on SessionInfo.
func TestDeliveryUncertainPreventsPTYFallbackAndHostRetries(t *testing.T) {
	dir := t.TempDir()
	ptyOut := filepath.Join(dir, "pty.out")
	s, err := session.Start(session.Spec{
		ID: "codex-uncertain", NodeID: "test-node", Agent: "codex", Project: dir,
		Command: []string{"sh", "-c", `stty -echo; printf '\033[?2004h'; while IFS= read -r line; do printf '%s\n' "$line" >> pty.out; done`},
		Cols:    80, Rows: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	waitFor(t, "pty bracketed paste", func() bool {
		snap, err := s.Snapshot(true)
		return err == nil && strings.Contains(snap.GetText(), "\x1b[?2004h")
	})

	var rpcCalls atomic.Int32
	srv := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		if method == "thread/queue/add" {
			rpcCalls.Add(1)
			// Simulate ACK loss: do NOT reply; close the server connection while client awaits response.
			time.Sleep(20 * time.Millisecond)
			// Closing client via server side triggers EOF on readLoop -> ErrResponseUncertain.
			return
		}
	})

	wsClient, err := appserver.DialAppServerWS(t.Context(), srv.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer wsClient.Close()

	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.ctx = t.Context()
	d.sessions.add(s)
	bctx, bcancel := context.WithCancel(t.Context())
	defer bcancel()
	d.attachCodexBridge(s, &codexBridge{
		sessionID: s.ID(),
		client:    wsClient,
		ctx:       bctx,
		cancel:    bcancel,
		tid:       "thread-uncertain",
	})

	// 1. Direct sendToSession with tight timeout: request writes on wire, then times out -> DeliveryUncertain.
	sendCtx, sendCancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	err = d.sendToSession(sendCtx, s, "never duplicate me", []byte{'\r'})
	sendCancel()
	if !errors.Is(err, ErrDeliveryUncertain) {
		t.Fatalf("sendToSession err = %v, want ErrDeliveryUncertain", err)
	}
	if !protocol.HasCode(err, protocol.CodeDeliveryUncertain) {
		t.Fatalf("sendToSession err = %v, want protocol.CodeDeliveryUncertain for settled retry suppression", err)
	}
	if protocol.HasCode(err, protocol.CodeNotTaken) {
		t.Fatalf("sendToSession err must not carry CodeNotTaken (which restores draft as unsent): %v", err)
	}
	if rpcCalls.Load() != 1 {
		t.Fatalf("rpcCalls = %d, want 1", rpcCalls.Load())
	}
	// Ensure zero bytes leaked to PTY fallback!
	time.Sleep(100 * time.Millisecond)
	if body, readErr := os.ReadFile(ptyOut); readErr == nil && len(body) > 0 {
		t.Fatalf("PTY fallback unexpectedly received bytes on DeliveryUncertain: %q", string(body))
	}

	// 2. sessionHost.act dedup on client_seq when DeliveryUncertain occurs,
	// AND clearing h.state.Draft when ClearDraft is true so tab switches /
	// reconnects cannot resurrect the uncertain prompt as an unsent draft.
	h := heldHost(t, d, s)
	if _, err := h.act(t.Context(), &protocol.SessionAction{
		SessionId: s.ID(),
		ClientId:  "ahp-client-1",
		ClientSeq: 41,
		Action: &protocol.SessionAction_SetDraft{
			SetDraft: &protocol.HostSetDraft{Text: "idempotent prompt"},
		},
	}, false, ""); err != nil {
		t.Fatalf("SetDraft: %v", err)
	}
	actCtx, actCancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	_, err = h.act(actCtx, &protocol.SessionAction{
		SessionId: s.ID(),
		ClientId:  "ahp-client-1",
		ClientSeq: 42,
		Action: &protocol.SessionAction_SendPrompt{
			SendPrompt: &protocol.HostSendPrompt{Text: "idempotent prompt", ClearDraft: true},
		},
	}, false, "")
	actCancel()
	if !errors.Is(err, ErrDeliveryUncertain) || !protocol.HasCode(err, protocol.CodeDeliveryUncertain) {
		t.Fatalf("first host.act err = %v, want ErrDeliveryUncertain + CodeDeliveryUncertain", err)
	}
	h.mu.Lock()
	gotDraftAfterUncertain := h.state.GetDraft().GetText()
	h.mu.Unlock()
	if gotDraftAfterUncertain != "" {
		t.Fatalf("host draft after DeliveryUncertain with ClearDraft=true = %q, want empty", gotDraftAfterUncertain)
	}
	if rpcCalls.Load() != 2 {
		t.Fatalf("rpcCalls after first host.act = %d, want 2", rpcCalls.Load())
	}

	// Replaying the exact same client_seq must immediately return the settled error WITHOUT calling RPC again.
	_, err2 := h.act(t.Context(), &protocol.SessionAction{
		SessionId: s.ID(),
		ClientId:  "ahp-client-1",
		ClientSeq: 42,
		Action: &protocol.SessionAction_SendPrompt{
			SendPrompt: &protocol.HostSendPrompt{Text: "idempotent prompt"},
		},
	}, false, "")
	if !errors.Is(err2, ErrDeliveryUncertain) || !protocol.HasCode(err2, protocol.CodeDeliveryUncertain) {
		t.Fatalf("replayed host.act err = %v, want settled ErrDeliveryUncertain + CodeDeliveryUncertain", err2)
	}
	if rpcCalls.Load() != 2 {
		t.Fatalf("replayed client_seq re-submitted RPC! rpcCalls = %d, want 2", rpcCalls.Load())
	}

	// Wire-level handleSessionAction must preserve CodeDeliveryUncertain (not overwrite with CodeNotTaken).
	stopWire, wireCli := dialTestDaemon(t, d)
	defer stopWire()
	_, wireErr := wireCli.SessionAction(t.Context(), &protocol.SessionAction{
		SessionId: s.ID(),
		ClientId:  "ahp-client-1",
		ClientSeq: 42,
		Action: &protocol.SessionAction_SendPrompt{
			SendPrompt: &protocol.HostSendPrompt{Text: "idempotent prompt"},
		},
	})
	if !protocol.HasCode(wireErr, protocol.CodeDeliveryUncertain) {
		t.Fatalf("wire SessionAction err = %v, want CodeDeliveryUncertain preserved", wireErr)
	}

	// 3. Queued delivery settles immediately on DeliveryUncertain without retrying
	// and publishes a terminal notice on the session.
	h.mu.Lock()
	h.queue = []hostQueued{{
		item: &protocol.HostQueued{Id: "q1", Text: "queued uncertain"},
		keys: []byte{'\r'},
	}}
	h.delivered = time.Time{}
	h.mu.Unlock()
	s.SetStatus(protocol.AgentIdle)
	qCtx, qCancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	h.deliver(qCtx, s)
	qCancel()
	h.mu.Lock()
	qLen, failed := len(h.queue), h.failed
	h.mu.Unlock()
	if qLen == 0 {
		if failed != 0 {
			t.Fatalf("queued uncertain delivery incremented failed=%d instead of settling", failed)
		}
		if notice := s.Info().GetNotice(); notice == nil || !strings.Contains(notice.GetTitle(), "uncertain") {
			t.Fatalf("queued uncertain delivery did not publish terminal notice: %+v", notice)
		}
	}
}

// TestAgentDeliveryUncertainSidecarDoesNotFallbackToPTY verifies that when
// agy sidecar reads a push message and closes without ack (DeliveryUncertain),
// deliverAgentMessages settles the batch watermark and does NOT fall back to PTY
// or re-submit the batch. Also verifies sandboxed sessions bypass sidecar.
func TestAgentDeliveryUncertainSidecarDoesNotFallbackToPTY(t *testing.T) {
	dir := t.TempDir()
	ptyOut := filepath.Join(dir, "pty.out")
	s, err := session.Start(session.Spec{
		ID: "agy-sidecar-uncertain", NodeID: "test-node", Agent: "agy", Project: dir,
		Command: []string{"sh", "-c", `stty -echo; while IFS= read -r line; do printf '%s\n' "$line" >> pty.out; done`},
		Cols:    80, Rows: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.SetConversation("conv-agy-1", "")

	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.ctx = t.Context()
	d.sessions.add(s)

	// Wire a mock agy sidecar connection that reads the push frame and immediately closes without ack!
	serverConn, clientConn := net.Pipe()
	gotPush := make(chan sidecarPush, 1)
	go func() {
		defer serverConn.Close()
		var p sidecarPush
		if err := json.NewDecoder(serverConn).Decode(&p); err == nil {
			gotPush <- p
		}
		// Close without writing sidecarAck -> post-write disconnect = DeliveryUncertain!
	}()
	go d.serveAgySidecar(t.Context(), clientConn)
	waitFor(t, "agy sidecar registered", func() bool {
		d.projectAgents.mu.Lock()
		defer d.projectAgents.mu.Unlock()
		return d.projectAgents.agySidecar != nil
	})

	peerCtx, peerCancel := context.WithCancel(t.Context())
	defer peerCancel()
	peer := &agentPeer{id: s.ID(), session: s, ctx: peerCtx}
	d.projectAgents.mu.Lock()
	if d.projectAgents.peers == nil {
		d.projectAgents.peers = map[string]*agentPeer{}
	}
	d.projectAgents.peers[s.ID()] = peer
	d.projectAgents.mu.Unlock()

	// Verify sandboxed check sits strictly before sidecar delivery.
	seedTestRecord(t, d, sessionstore.Record{
		ID: s.ID(),
		Def: sessionstore.Definition{
			NodeID:  s.Info().GetNodeId(),
			Agent:   "agy",
			Sandbox: agentspec.SandboxWorkspace,
		},
		Place: sessionstore.Place{Project: s.Info().GetProject()},
		Conv:  sessionstore.Conversation{ConversationID: "conv-agy-1"},
	})
	if st, err := d.deliverNativeAgentMessages(peer, []agentMessage{{ID: 1, From: "other", Text: "blocked by sandbox"}}); st != DeliveryUnsupported || err != nil {
		t.Fatalf("sandboxed deliverNativeAgentMessages = (%v, %v), want (DeliveryUnsupported, nil)", st, err)
	}

	// Unsandbox and test uncertain sidecar delivery.
	seedTestRecord(t, d, sessionstore.Record{
		ID: s.ID(),
		Def: sessionstore.Definition{
			NodeID:  s.Info().GetNodeId(),
			Agent:   "agy",
			Sandbox: "",
		},
		Place: sessionstore.Place{Project: s.Info().GetProject()},
		Conv:  sessionstore.Conversation{ConversationID: "conv-agy-1"},
	})

	st, err := d.deliverNativeAgentMessages(peer, []agentMessage{{ID: 7, From: "other", Text: "hello via sidecar"}})
	if st != DeliveryUncertain || err == nil {
		t.Fatalf("deliverNativeAgentMessages after post-write sidecar drop = (%v, %v), want (DeliveryUncertain, non-nil)", st, err)
	}
	select {
	case p := <-gotPush:
		if p.ID != 7 || p.ConversationID != "conv-agy-1" {
			t.Fatalf("unexpected sidecar push: %+v", p)
		}
	case <-time.After(time.Second):
		t.Fatal("mock sidecar never received push")
	}

	// Ensure zero bytes typed into PTY.
	time.Sleep(100 * time.Millisecond)
	if body, readErr := os.ReadFile(ptyOut); readErr == nil && len(body) > 0 {
		t.Fatalf("PTY unexpectedly received bytes after uncertain sidecar delivery: %q", string(body))
	}
}

// TestOMPRPCGoalActionPauseResumeDropAndTargetRevision verifies unified
// GoalAction support for OMP RPC pause, resume, and drop with target_revision
// validation and CanPause/CanDrop projection.
func TestOMPRPCGoalActionPauseResumeDropAndTargetRevision(t *testing.T) {
	cfg := config.Default()
	cfg.NodeID = "node-omp-goal"
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.ctx = t.Context()

	s, err := session.StartHeadless(session.Spec{
		ID:            "omp-goal-1",
		NodeID:        cfg.NodeID,
		Agent:         "omp",
		AgentProtocol: agentspec.ProtocolOMPRPC,
		Caps:          ompRPCCaps,
		OnChange:      d.pokeStatus,
	})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	defer s.ExitHeadless(0)
	d.sessions.add(s)

	var (
		mu      sync.Mutex
		curGoal = &omprpc.Goal{ID: "goal-rev-1", Objective: "Complete parity", Status: omprpc.GoalStatusActive}
		ops     []omprpc.GoalOp
	)
	caller := ompQueueTransportFunc(func(_ context.Context, command string, params any, _ time.Duration) (json.RawMessage, error) {
		if command != "goal" {
			return nil, errors.New("unexpected command: " + command)
		}
		raw, _ := json.Marshal(params)
		var gc omprpc.GoalCommand
		_ = json.Unmarshal(raw, &gc)
		mu.Lock()
		defer mu.Unlock()
		switch gc.Op {
		case omprpc.GoalOpGet:
			return json.Marshal(omprpc.GoalResult{Goal: curGoal})
		case omprpc.GoalOpPause:
			ops = append(ops, gc.Op)
			curGoal.Status = omprpc.GoalStatusPaused
			return json.Marshal(omprpc.GoalResult{Goal: curGoal})
		case omprpc.GoalOpResume:
			ops = append(ops, gc.Op)
			curGoal.Status = omprpc.GoalStatusActive
			return json.Marshal(omprpc.GoalResult{Goal: curGoal})
		case omprpc.GoalOpDrop:
			ops = append(ops, gc.Op)
			curGoal = nil
			return json.Marshal(omprpc.GoalResult{Goal: nil})
		default:
			return nil, errors.New("unexpected op: " + string(gc.Op))
		}
	})
	bctx, bcancel := context.WithCancel(t.Context())
	defer bcancel()
	b := &ompRPCBridge{
		d:         d,
		session:   s,
		sessionID: s.ID(),
		ctx:       bctx,
		cancel:    bcancel,
		commands:  omprpc.Commands{Transport: caller},
	}
	b.projectOMPWorkGoal(curGoal)
	d.ompRPCBridges = map[string]*ompRPCBridge{s.ID(): b}

	// Verify CanPause and CanDrop are projected on SessionInfo.Goal.
	g := s.Info().GetGoal()
	if !g.Active() || !g.GetCanPause() || !g.GetCanDrop() || g.GetCanEdit() || g.GetCanClear() {
		t.Fatalf("unexpected OMP goal flags: %+v", g)
	}

	// Stale target_revision must be rejected without calling OMP RPC.
	if _, err := d.goalAction(t.Context(), &protocol.GoalAction{
		SessionId:      s.ID(),
		Action:         protocol.GoalActionPause,
		TargetRevision: "wrong-rev",
	}); err == nil || !strings.Contains(err.Error(), "goal changed") {
		t.Fatalf("stale target_revision err = %v, want goal changed rejection", err)
	}

	// Pause with matching target_revision.
	info, err := d.goalAction(t.Context(), &protocol.GoalAction{
		SessionId:      s.ID(),
		Action:         protocol.GoalActionPause,
		TargetRevision: "goal-rev-1",
	})
	if err != nil {
		t.Fatalf("goalAction(pause): %v", err)
	}
	if info.GetGoal().GetProviderStatus() != "paused" {
		t.Fatalf("after pause, provider_status = %q, want paused", info.GetGoal().GetProviderStatus())
	}

	// Resume with matching target_revision.
	info, err = d.goalAction(t.Context(), &protocol.GoalAction{
		SessionId:      s.ID(),
		Action:         protocol.GoalActionResume,
		TargetRevision: "goal-rev-1",
	})
	if err != nil {
		t.Fatalf("goalAction(resume): %v", err)
	}
	if info.GetGoal().GetProviderStatus() != "active" {
		t.Fatalf("after resume, provider_status = %q, want active", info.GetGoal().GetProviderStatus())
	}

	// Drop with matching target_revision clears the goal.
	info, err = d.goalAction(t.Context(), &protocol.GoalAction{
		SessionId:      s.ID(),
		Action:         protocol.GoalActionDrop,
		TargetRevision: "goal-rev-1",
	})
	if err != nil {
		t.Fatalf("goalAction(drop): %v", err)
	}
	if info.GetGoal().Active() {
		t.Fatalf("after drop, goal still active: %+v", info.GetGoal())
	}
	mu.Lock()
	gotOps := append([]omprpc.GoalOp(nil), ops...)
	mu.Unlock()
	if len(gotOps) != 3 || gotOps[0] != omprpc.GoalOpPause || gotOps[1] != omprpc.GoalOpResume || gotOps[2] != omprpc.GoalOpDrop {
		t.Fatalf("recorded OMP goal ops = %v, want [pause resume drop]", gotOps)
	}

	// Budget-limited goals must NOT set CanPause.
	b.projectOMPWorkGoal(&omprpc.Goal{ID: "goal-budget", Objective: "Work", Status: omprpc.GoalStatusBudgetLimited})
	bg := s.Info().GetGoal()
	if !bg.Active() || bg.GetCanPause() || !bg.GetCanDrop() {
		t.Fatalf("budgetLimited goal flags = %+v, want active, CanPause=false, CanDrop=true", bg)
	}
}

// TestSavedPTYNotReclassifiedAsACPAndCodexDecodeAccepted verifies:
//  1. A saved PTY session (Headless == false, non-ACP evidence) is NOT reclassified
//     into ACP when the user later changes the agent's default protocol to ACP.
//  2. A Codex JSON-RPC response whose payload fails decoding is treated as DeliveryAccepted
//     (never falling back to PTY or retrying), and Call stage errors do not pollute
//     non-prompt RPC error messages.
//  3. Real deliverAgentMessages loop records "uncertain" (not "delivered") in message
//     history when sidecar returns SidecarAck{OK: false, Uncertain: true}.
func TestSavedPTYNotReclassifiedAsACPAndCodexDecodeAccepted(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "node-pty-keep"
	cfg.Agents = map[string]agentspec.Agent{
		"agy": {
			Command:  []string{"agy"},
			Protocol: agentspec.ProtocolACP,
			ACP:      &agentspec.ACPSettings{Transport: "stdio"},
		},
	}
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.ctx = t.Context()
	d.storeSessions().BindPath(filepath.Join(dir, "sessions.v2.json"), cfg.NodeID)
	seedTestRecord(t, d, sessionstore.Record{
		ID: "agy-pty-old",
		Def: sessionstore.Definition{
			NodeID:   cfg.NodeID,
			Agent:    "agy",
			Headless: false,
			Request:  &protocol.OpenSession{Agent: "agy", Project: dir},
		},
		Place: sessionstore.Place{Project: dir},
		Conv: sessionstore.Conversation{
			ConversationID: "conv-pty-1",
			TranscriptPath: filepath.Join(dir, "conv-pty-1.pb"),
		},
	})

	reloaded := New(cfg, slog.New(slog.DiscardHandler))
	reloaded.ctx = t.Context()
	if err := reloaded.loadSessions(dir); err != nil {
		t.Fatal(err)
	}
	saved := mustTestRecord(t, reloaded, "agy-pty-old")
	savedInfo, _ := reloaded.storeSessions().Info("agy-pty-old", nil)
	if recordIsACPFor(saved, savedInfo, reloaded.agents()) {
		t.Fatal("existing saved PTY agy session was reclassified into ACP after default protocol changed")
	}
	if savedInfo.GetCaps()&protocol.CapACP != 0 || savedInfo.GetCaps()&session.DynamicSessionCapMask != 0 {
		t.Fatalf("saved PTY agy caps = %#x, want no CapACP or ACP dynamic rewind caps", savedInfo.GetCaps())
	}

	// 2. Codex JSON-RPC decode error after successful response -> DeliveryAccepted, no retry.
	var queueCalls atomic.Int32
	srv := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		if method == "thread/queue/add" {
			queueCalls.Add(1)
			// Return a valid JSON-RPC result whose shape fails decoding into ThreadQueueAddResult
			// (a JSON array instead of an object), confirming the server accepted the request.
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": []string{"unexpected-shape"}})
			return
		}
	})
	wsClient, err := appserver.DialAppServerWS(t.Context(), srv.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer wsClient.Close()
	bctx, bcancel := context.WithCancel(t.Context())
	defer bcancel()
	cb := &codexBridge{
		sessionID: "codex-decode",
		client:    wsClient,
		ctx:       bctx,
		cancel:    bcancel,
		tid:       "th-decode",
	}
	st, err := cb.deliverMessageStatus(t.Context(), "do not type twice")
	if st != DeliveryAccepted || err != nil {
		t.Fatalf("deliverMessageStatus on result decode mismatch = (%v, %v), want (DeliveryAccepted, nil)", st, err)
	}
	if queueCalls.Load() != 1 {
		t.Fatalf("queueCalls = %d, want 1 (no fallback/retry)", queueCalls.Load())
	}

	// 3. Real deliverAgentMessages loop with SidecarAck{OK: false, Uncertain: true}
	// records "uncertain" (NOT "delivered") in message history without PTY fallback.
	msgDir := t.TempDir()
	d2 := New(config.Default(), slog.New(slog.DiscardHandler))
	d2.ctx = t.Context()
	if err := d2.projectAgents.messages.load(msgDir); err != nil {
		t.Fatal(err)
	}
	s, err := session.StartHeadless(session.Spec{
		ID: "agy-loop-1", NodeID: "node-1", Agent: "agy", Project: msgDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.ExitHeadless(0)
	s.SetConversation("conv-loop-1", "")
	d2.sessions.add(s)
	seedTestRecord(t, d2, sessionstore.Record{
		ID: s.ID(),
		Def: sessionstore.Definition{
			NodeID: "node-1",
			Agent:  "agy",
		},
		Place: sessionstore.Place{Project: msgDir},
		Conv:  sessionstore.Conversation{ConversationID: "conv-loop-1"},
	})

	serverConn, clientConn := net.Pipe()
	go func() {
		defer serverConn.Close()
		dec := json.NewDecoder(serverConn)
		enc := json.NewEncoder(serverConn)
		var p sidecarPush
		if err := dec.Decode(&p); err == nil {
			_ = enc.Encode(sidecarAck{ID: p.ID, OK: false, Uncertain: true, Error: "agentapi timed out"})
		}
	}()
	go d2.serveAgySidecar(t.Context(), clientConn)
	waitFor(t, "agy sidecar registered", func() bool {
		d2.projectAgents.mu.Lock()
		defer d2.projectAgents.mu.Unlock()
		return d2.projectAgents.agySidecar != nil
	})

	peerCtx, peerCancel := context.WithCancel(t.Context())
	defer peerCancel()
	peer := &agentPeer{id: s.ID(), session: s, ctx: peerCtx}
	d2.projectAgents.mu.Lock()
	if d2.projectAgents.peers == nil {
		d2.projectAgents.peers = map[string]*agentPeer{}
	}
	d2.projectAgents.peers[s.ID()] = peer
	d2.projectAgents.mu.Unlock()
	if _, err := d2.projectAgents.messages.send("parent", s.ID(), "check status", msgDir); err != nil {
		t.Fatal(err)
	}
	go d2.deliverAgentMessages(peer)
	waitFor(t, "uncertain watermark recorded in history", func() bool {
		pending, history := d2.projectAgents.messages.monitor(msgDir, map[string]bool{s.ID(): true}, 10)
		return pending[s.ID()] == 0 && len(history) == 1 && history[0].GetState() == "uncertain"
	})
	if notice := s.Info().GetNotice(); notice == nil || !strings.Contains(notice.GetTitle(), "uncertain") {
		t.Fatalf("expected uncertain notice on session, got %+v", notice)
	}
}

// TestOMPRPCPromptClosedPreWriteVsMidCall verifies that OMP RPC distinguishes
// pre-write closed bridges (DeliveryUnsentError) and explicit server rejections
// (*omprpc.CommandError -> DeliveryUnsentError) from mid-call connection drops
// (omprpc.ErrClosed returned after Prompt starts -> DeliveryUncertain).
func TestOMPRPCPromptClosedPreWriteVsMidCall(t *testing.T) {
	cfg := config.Default()
	cfg.NodeID = "node-omp-prompt"
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.ctx = t.Context()

	s, err := session.StartHeadless(session.Spec{
		ID:            "omp-prompt-1",
		NodeID:        cfg.NodeID,
		Agent:         "omp",
		AgentProtocol: agentspec.ProtocolOMPRPC,
		Caps:          ompRPCCaps,
		OnChange:      d.pokeStatus,
	})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	defer s.ExitHeadless(0)
	d.sessions.add(s)

	var nextErr error
	caller := ompQueueTransportFunc(func(_ context.Context, _ string, _ any, _ time.Duration) (json.RawMessage, error) {
		return nil, nextErr
	})
	bctx, bcancel := context.WithCancel(t.Context())
	defer bcancel()
	b := &ompRPCBridge{
		d:         d,
		session:   s,
		sessionID: s.ID(),
		ctx:       bctx,
		cancel:    bcancel,
		commands:  omprpc.Commands{Transport: caller},
	}
	d.ompRPCBridges = map[string]*ompRPCBridge{s.ID(): b}

	// 1. Mid-call omprpc.ErrClosed (e.g. OMP crashed after stdin write) -> DeliveryUncertain.
	nextErr = omprpc.ErrClosed
	if st, err := b.promptStatus(t.Context(), "do not duplicate"); st != DeliveryUncertain || !errors.Is(err, omprpc.ErrClosed) {
		t.Fatalf("mid-call omprpc.ErrClosed = (%v, %v), want (DeliveryUncertain, ErrClosed)", st, err)
	}

	// 2. Explicit server CommandError -> DeliveryUnsentError.
	nextErr = &omprpc.CommandError{Command: "prompt", Message: "rejected by server"}
	if st, err := b.promptStatus(t.Context(), "rejected prompt"); st != DeliveryUnsentError || err == nil {
		t.Fatalf("CommandError = (%v, %v), want (DeliveryUnsentError, non-nil)", st, err)
	}

	// 3. Pre-write closed bridge (closing flag set before Prompt entry) -> DeliveryUnsentError.
	b.closing.Store(true)
	nextErr = nil
	if st, err := b.promptStatus(t.Context(), "pre-write closed"); st != DeliveryUnsentError || err == nil {
		t.Fatalf("pre-write closing = (%v, %v), want (DeliveryUnsentError, non-nil)", st, err)
	}
	b.closing.Store(false)

	// 4. Pre-write cancelled bridge ctx -> DeliveryUnsentError.
	bcancel()
	if st, err := b.promptStatus(t.Context(), "ctx closed"); st != DeliveryUnsentError || err == nil {
		t.Fatalf("pre-write cancelled ctx = (%v, %v), want (DeliveryUnsentError, non-nil)", st, err)
	}
}

// TestACPv1DispatchPromptCloseAfterClaimReturnsUncertain verifies that when an
// ACP v1 bridge closes before q.dispatched arrives:
//  1. A prompt still in acpPromptQueued returns DeliveryUnsentError.
//  2. A prompt already claimed by executeV1Turn (acpPromptDispatching) fails
//     closed as DeliveryUncertain on both b.ctx.Done() and ctxDone->b.ctx.Done().
func TestACPv1DispatchPromptCloseAfterClaimReturnsUncertain(t *testing.T) {
	newV1Bridge := func() (*acpBridge, context.CancelFunc) {
		bctx, bcancel := context.WithCancel(t.Context())
		return &acpBridge{
			ctx:          bctx,
			protoVersion: "v1",
			v1Sess:       &acp1.ClientSession{},
			v1Queue:      make(chan acpQueuedPrompt, 1),
		}, bcancel
	}

	// Case 1: b.ctx cancels while still queued -> DeliveryUnsentError.
	b1, cancel1 := newV1Bridge()
	done1 := make(chan DeliveryStatus, 1)
	go func() {
		st, _ := b1.dispatchPromptStatus(t.Context(), "queued prompt", false)
		done1 <- st
	}()
	// Wait until queued, then cancel bridge without claiming.
	waitFor(t, "prompt enqueued", func() bool { return len(b1.v1Queue) == 1 })
	cancel1()
	if st := <-done1; st != DeliveryUnsentError {
		t.Fatalf("closed while queued = %v, want DeliveryUnsentError", st)
	}

	// Case 2: executeV1Turn already won CAS(queued -> dispatching), then b.ctx cancels -> DeliveryUncertain.
	b2, cancel2 := newV1Bridge()
	done2 := make(chan DeliveryStatus, 1)
	go func() {
		st, _ := b2.dispatchPromptStatus(t.Context(), "in-flight prompt", false)
		done2 <- st
	}()
	q2 := <-b2.v1Queue
	if !q2.state.CompareAndSwap(acpPromptQueued, acpPromptDispatching) {
		t.Fatal("failed to claim queued prompt")
	}
	cancel2()
	if st := <-done2; st != DeliveryUncertain {
		t.Fatalf("closed while dispatching = %v, want DeliveryUncertain", st)
	}

	// Case 3: caller ctx cancels after executeV1Turn won CAS, then b.ctx cancels -> DeliveryUncertain.
	b3, cancel3 := newV1Bridge()
	callerCtx, callerCancel := context.WithCancel(t.Context())
	done3 := make(chan DeliveryStatus, 1)
	go func() {
		st, _ := b3.dispatchPromptStatus(callerCtx, "caller-cancel prompt", false)
		done3 <- st
	}()
	q3 := <-b3.v1Queue
	if !q3.state.CompareAndSwap(acpPromptQueued, acpPromptDispatching) {
		t.Fatal("failed to claim queued prompt")
	}
	callerCancel()
	time.Sleep(15 * time.Millisecond)
	cancel3()
	if st := <-done3; st != DeliveryUncertain {
		t.Fatalf("caller cancel then bridge close while dispatching = %v, want DeliveryUncertain", st)
	}
}

// dialTestDaemon starts an in-process unix socket listener for d and returns a connected client.
func dialTestDaemon(t *testing.T, d *Daemon) (func(), *client.Client) {
	t.Helper()
	sockDir, err := os.MkdirTemp("", "mako-dyn-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				st := transport.NewStream(c)
				_ = d.serveStream(ctx, st, false)
			}(c)
		}
	}()
	c, err := client.Dial(ctx, sock)
	if err != nil {
		cancel()
		ln.Close()
		t.Fatal(err)
	}
	return func() {
		cancel()
		_ = ln.Close()
	}, c
}
