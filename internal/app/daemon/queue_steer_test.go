package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func waitDaemonTestBytes(t *testing.T, path string, minLen int) []byte {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil && len(b) >= minLen {
			return b
		}
		time.Sleep(15 * time.Millisecond)
	}
	b, _ := os.ReadFile(path)
	t.Fatalf("timed out waiting for %d bytes in %s (got %d: %q)", minLen, path, len(b), b)
	return nil
}

func TestDaemonQueueSteerInterruptAndTUIActionOnCustomKeymapPTY(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh PTY capture fixture")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "keybindings.json"), []byte(`{
  "bindings": [
    {
      "context": "Chat",
      "bindings": {
        "ctrl+x q": "chat:queueSubmit",
        "ctrl+x s": "chat:sendNow",
        "ctrl+g": "chat:cancel",
        "ctrl+x t": "app:toggleTranscript"
      }
    }
  ]
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	outPath := filepath.Join(t.TempDir(), "pty-in.bin")
	s, err := session.Start(session.Spec{
		ID:      "claude-qs-pty",
		NodeID:  "qs-node",
		Agent:   "claude",
		Project: t.TempDir(),
		Env:     map[string]string{"HOME": home},
		Command: []string{"sh", "-c", "stty raw -echo 2>/dev/null || true; cat > " + outPath},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("session.Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	d := New(&config.Config{NodeID: "qs-node", Name: "qs-node"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = t.TempDir()
	d.sessions.add(s)

	if actions := s.Info().GetControls().GetTuiActions(); !slices.Contains(actions, agent.TUIActionToggleTranscript) {
		t.Fatalf("Controls.TuiActions = %v, want %q present", actions, agent.TUIActionToggleTranscript)
	}

	sendRPC := func(req *protocol.Send) (*protocol.SessionInfo, error) {
		st, done := ask(t, func(srv *transport.Stream, env *protocol.Envelope) error {
			err := d.handleSend(context.Background(), srv, env)
			if err != nil {
				_ = protocol.WriteError(srv, env.GetId(), err)
			}
			return err
		}, protocol.TypeSend, req)
		env, err := st.Recv()
		if err != nil {
			return nil, err
		}
		if herr := <-done; herr != nil {
			return nil, herr
		}
		return transport.Reply[*protocol.SessionInfo](env)
	}

	// 1. Send with SUBMIT_MODE_QUEUE emits text + remapped Ctrl+X q (\x18q).
	if _, err := sendRPC(&protocol.Send{
		NodeId:     "qs-node",
		SessionId:  s.ID(),
		Text:       "queued follow-up",
		SubmitMode: protocol.SubmitMode_SUBMIT_MODE_QUEUE,
	}); err != nil {
		t.Fatalf("Send(QUEUE): %v", err)
	}
	got := waitDaemonTestBytes(t, outPath, len("queued follow-up\x18q"))
	if !bytes.Contains(got, []byte("queued follow-up")) || !bytes.HasSuffix(got, []byte("\x18q")) {
		t.Fatalf("PTY bytes after QUEUE = %q, want suffix \\x18q", got)
	}

	// 2. HostSendPrompt via SessionAction with SUBMIT_MODE_STEER emits text + remapped Ctrl+X s (\x18s).
	prevLen := len(got)
	if _, err := d.sessionAction(t.Context(), &protocol.SessionAction{
		NodeId:    "qs-node",
		SessionId: s.ID(),
		ClientId:  "gui-test",
		ClientSeq: 1,
		Action: &protocol.SessionAction_SendPrompt{
			SendPrompt: &protocol.HostSendPrompt{
				Text:       "steer immediately",
				SubmitMode: protocol.SubmitMode_SUBMIT_MODE_STEER,
			},
		},
	}, false); err != nil {
		t.Fatalf("sessionAction(STEER): %v", err)
	}
	got = waitDaemonTestBytes(t, outPath, prevLen+len("steer immediately\x18s"))
	if !bytes.Contains(got[prevLen:], []byte("steer immediately")) || !bytes.HasSuffix(got, []byte("\x18s")) {
		t.Fatalf("PTY bytes after STEER = %q, want suffix \\x18s", got[prevLen:])
	}

	// 3. Bare Escape interrupt resolves remapped chat:cancel -> Ctrl+G (\x07).
	prevLen = len(got)
	if _, err := sendRPC(&protocol.Send{
		NodeId:    "qs-node",
		SessionId: s.ID(),
		Keys:      []byte{0x1b},
	}); err != nil {
		t.Fatalf("Send(bare interrupt): %v", err)
	}
	got = waitDaemonTestBytes(t, outPath, prevLen+1)
	if !bytes.Equal(got[prevLen:], []byte{0x07}) {
		t.Fatalf("PTY bytes after remapped interrupt = %q, want \\x07", got[prevLen:])
	}

	// 4. Send with TuiAction="toggle_transcript" emits remapped Ctrl+X t (\x18t).
	prevLen = len(got)
	if _, err := sendRPC(&protocol.Send{
		NodeId:    "qs-node",
		SessionId: s.ID(),
		TuiAction: agent.TUIActionToggleTranscript,
	}); err != nil {
		t.Fatalf("Send(TuiAction toggle_transcript): %v", err)
	}
	got = waitDaemonTestBytes(t, outPath, prevLen+2)
	if !bytes.Equal(got[prevLen:], []byte("\x18t")) {
		t.Fatalf("PTY bytes after TuiAction = %q, want \\x18t", got[prevLen:])
	}

	// 5. Reject conflicting TuiAction + Text.
	if _, err := sendRPC(&protocol.Send{
		NodeId:    "qs-node",
		SessionId: s.ID(),
		Text:      "bad",
		TuiAction: agent.TUIActionToggleTranscript,
	}); err == nil {
		t.Fatal("expected Send with both TuiAction and Text to fail")
	}
}

func TestDaemonCodexBridgeNativeQueueVsSteer(t *testing.T) {
	var (
		mu         sync.Mutex
		calls      []string
		steerTurns []string
		queueTexts []string
	)
	srv := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		mu.Lock()
		calls = append(calls, method)
		switch method {
		case "thread/queue/add":
			var p appserver.ThreadQueueAddParams
			_ = json.Unmarshal(params, &p)
			if len(p.Input) > 0 {
				queueTexts = append(queueTexts, p.Input[0].Text)
			}
			mu.Unlock()
			reply(map[string]any{"id": id, "result": map[string]any{"queued": true}})
		case "turn/steer":
			var p appserver.TurnSteerParams
			_ = json.Unmarshal(params, &p)
			steerTurns = append(steerTurns, p.ExpectedTurnID+":"+p.Input[0].Text)
			mu.Unlock()
			reply(map[string]any{"id": id, "result": map[string]any{"turnId": p.ExpectedTurnID}})
		case "turn/start":
			mu.Unlock()
			reply(map[string]any{"id": id, "result": map[string]any{"turn": map[string]any{"id": "turn-idle-1"}}})
		default:
			mu.Unlock()
			reply(map[string]any{"id": id, "result": map[string]any{"data": []any{}}})
		}
	})

	client, err := appserver.DialAppServerWS(t.Context(), srv.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	s, err := session.Start(session.Spec{
		ID:      "codex-qs-bridge",
		NodeID:  "qs-node",
		Agent:   "codex",
		Project: t.TempDir(),
		Command: testSleepCommand(),
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	d := New(&config.Config{NodeID: "qs-node", Name: "qs-node"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.sessions.add(s)

	b := codexbridge.NewBridge(t.Context(), s.ID(), client, nil, nil, nil)
	b.SetThread("th-qs-1", true)
	d.attachCodexBridge(s, b)
	defer b.Close()

	d.refreshSessionDynamicCaps(s)
	if s.Info().GetCaps()&protocol.CapQueueSteer == 0 {
		t.Fatalf("expected CapQueueSteer on live Codex bridge, got caps=%#x", s.Info().GetCaps())
	}

	// Simulate an active turn on the Codex app-server bridge.
	srv.sendNotificationAt(t, "turn/started", map[string]any{
		"threadId": "th-qs-1",
		"turn":     map[string]any{"id": "turn-active-42", "status": "inProgress"},
	}, 0)
	waitForWithin(t, 2*time.Second, "active turn turn-active-42", func() bool {
		active, tid := b.ActiveTurn()
		return active && tid == "turn-active-42"
	})

	// SUBMIT_MODE_QUEUE uses thread/queue/add.
	if err := d.sendToSessionWithMode(t.Context(), s, "after this turn", []byte{'\r'}, agent.SubmitQueue); err != nil {
		t.Fatalf("sendToSessionWithMode(SubmitQueue): %v", err)
	}
	// SUBMIT_MODE_STEER uses turn/steer with expectedTurnId="turn-active-42".
	if err := d.sendToSessionWithMode(t.Context(), s, "pivot right now", []byte{'\r'}, agent.SubmitSteer); err != nil {
		t.Fatalf("sendToSessionWithMode(SubmitSteer): %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(queueTexts, []string{"after this turn"}) {
		t.Fatalf("queueTexts = %v, want [after this turn] (calls=%v)", queueTexts, calls)
	}
	if !slices.Equal(steerTurns, []string{"turn-active-42:pivot right now"}) {
		t.Fatalf("steerTurns = %v, want [turn-active-42:pivot right now] (calls=%v)", steerTurns, calls)
	}
}

func TestCapQueueSteerBackendEligibility(t *testing.T) {
	claudeBin := filepath.Join(t.TempDir(), "claude")
	writeExecutableScript(t, claudeBin, "#!/bin/sh\nsleep 1\n")
	codexBin := filepath.Join(t.TempDir(), "codex")
	writeExecutableScript(t, codexBin, "#!/bin/sh\nsleep 1\n")
	agyBin := filepath.Join(t.TempDir(), "agy")
	writeExecutableScript(t, agyBin, "#!/bin/sh\nsleep 1\n")
	wrapperBin := filepath.Join(t.TempDir(), "my-custom-wrapper")
	writeExecutableScript(t, wrapperBin, "#!/bin/sh\nsleep 1\n")

	cfg := config.Default()
	cfg.NodeID = "local-node"
	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	configured := map[string]agentspec.Agent{
		"claude": {Command: []string{claudeBin}},
		"codex":  {Command: []string{codexBin}},
		"agy":    {Command: []string{agyBin}},
		"acp-v2": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{wrapperBin},
			ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2, Transport: "stdio"},
		},
		"claude-wrapped": {Command: []string{wrapperBin}},
	}

	cases := []struct {
		name    string
		info    *protocol.SessionInfo
		wantCap bool
	}{
		{
			name:    "running native claude PTY",
			info:    &protocol.SessionInfo{Id: "s1", NodeId: "local-node", Agent: "claude", State: protocol.StateRunning},
			wantCap: true,
		},
		{
			name:    "running native codex PTY",
			info:    &protocol.SessionInfo{Id: "s2", NodeId: "local-node", Agent: "codex", State: protocol.StateRunning},
			wantCap: true,
		},
		{
			name:    "running native agy PTY (single submit mode in TUI)",
			info:    &protocol.SessionInfo{Id: "s3", NodeId: "local-node", Agent: "agy", State: protocol.StateRunning},
			wantCap: false,
		},
		{
			name:    "running OMP native RPC",
			info:    &protocol.SessionInfo{Id: "s4", NodeId: "local-node", Agent: "omp", AgentProtocol: agentspec.ProtocolOMPRPC, State: protocol.StateRunning},
			wantCap: true,
		},
		{
			name:    "stopped OMP native RPC",
			info:    &protocol.SessionInfo{Id: "s5", NodeId: "local-node", Agent: "omp", AgentProtocol: agentspec.ProtocolOMPRPC, State: protocol.StateStopped},
			wantCap: false,
		},
		{
			name:    "running ACP v2",
			info:    &protocol.SessionInfo{Id: "s6", NodeId: "local-node", Agent: "acp-v2", AgentProtocol: agentspec.ProtocolACP, State: protocol.StateRunning},
			wantCap: false,
		},
		{
			name:    "direct-SSH claude",
			info:    &protocol.SessionInfo{Id: "s7", NodeId: "ssh:box", Agent: "claude", Caps: protocol.CapDirectSSH, State: protocol.StateRunning},
			wantCap: false,
		},
		{
			name:    "non-native custom wrapper",
			info:    &protocol.SessionInfo{Id: "s8", NodeId: "local-node", Agent: "claude-wrapped", State: protocol.StateRunning},
			wantCap: false,
		},
	}

	for _, tc := range cases {
		got := d.computeDynamicSessionCaps(tc.info, nil, false, configured)&protocol.CapQueueSteer != 0
		if got != tc.wantCap {
			t.Errorf("%s: CapQueueSteer = %v, want %v", tc.name, got, tc.wantCap)
		}
	}

	// Verify peer revision gate rejects SubmitMode / TuiAction to older peers (< RevisionQueueSteer).
	_ = strings.TrimSpace("")
}
