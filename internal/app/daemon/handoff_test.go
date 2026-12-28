package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

func TestSwitchSessionAgentHandoffAndMCPTurnLookup(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	claudeCmd, claudeRoot := fakeAgent(t, "claude")
	codexCmd, codexRoot := fakeAgent(t, "codex")

	cfg := &config.Config{
		NodeID: "node-handoff",
		Agents: map[string]agentspec.Agent{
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
		},
	}

	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	cfg.P2P.Disabled = true
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.dir, d.mcp, d.hookBinary = dir, nil, "/bin/makod"
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-errCh
	})
	select {
	case <-d.Ready():
	case err := <-errCh:
		t.Fatalf("daemon exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("daemon not ready")
	}

	cli, err := client.Dial(t.Context(), d.Socket())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	project := t.TempDir()
	info, err := cli.Open(t.Context(), &protocol.OpenSession{Agent: "claude", Project: project, Name: "Design & Impl"})
	if err != nil {
		t.Fatal(err)
	}
	origSess, ok := d.sessions.get(info.GetId())
	if !ok {
		t.Fatal("opened session missing from daemon")
	}
	waitConversation(t, origSess)

	// Append 14 rich turns (including a failing shell command on turn 4) so a
	// tight handoff budget must slice original + recent + key outputs + pointers.
	at := time.Now().UTC()
	line := func(v map[string]any) string {
		at = at.Add(time.Second)
		v["timestamp"] = at.Format(time.RFC3339Nano)
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	assistant := func(content ...map[string]any) string {
		return line(map[string]any{"type": "assistant", "message": map[string]any{"id": fmt.Sprintf("m%d", at.UnixNano()), "role": "assistant", "content": content}})
	}
	var logBuf strings.Builder
	filler := strings.Repeat("Investigated retry state transitions and daemon locks. ", 30)
	for i := 2; i <= 14; i++ {
		logBuf.WriteString(line(map[string]any{
			"type":    "user",
			"message": map[string]any{"role": "user", "content": fmt.Sprintf("Turn %d prompt: inspect module %d", i, i)},
		}))
		if i == 4 {
			logBuf.WriteString(assistant(
				map[string]any{"type": "tool_use", "id": "t-fail", "name": "Bash", "input": map[string]any{"command": "go test ./internal/daemon"}},
			))
			logBuf.WriteString(line(map[string]any{
				"type": "user",
				"message": map[string]any{"role": "user", "content": []map[string]any{{
					"type":        "tool_result",
					"tool_use_id": "t-fail",
					"is_error":    true,
					"content":     "FAIL: TestRetryBackoff timeout",
				}}},
			}))
		}
		logBuf.WriteString(assistant(map[string]any{"type": "text", "text": fmt.Sprintf("Turn %d findings: %s", i, filler)}))
	}
	f, err := os.OpenFile(origSess.TranscriptPath(), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(logBuf.String()); err != nil {
		t.Fatal(err)
	}
	f.Close()

	// Switch the same session in-place from claude -> codex with a 1800-token budget.
	res, err := cli.SwitchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{
		NodeId:       cfg.NodeID,
		SessionId:    info.GetId(),
		Agent:        "codex",
		Model:        "gpt-5.4",
		BudgetTokens: 1800,
		Note:         "Implement the retry fix based on the investigation above.",
	})
	if err != nil {
		t.Fatalf("SwitchSessionAgent failed: %v", err)
	}
	if res.GetSession().GetId() != info.GetId() {
		t.Fatalf("session ID changed: %q -> %q", info.GetId(), res.GetSession().GetId())
	}
	if res.GetSession().GetAgent() != "codex" {
		t.Fatalf("switched agent = %q, want codex", res.GetSession().GetAgent())
	}
	if res.GetSession().GetName() != "Design & Impl" {
		t.Fatalf("session name lost: %q", res.GetSession().GetName())
	}
	handoff := res.GetHandoff()
	if handoff.GetFromAgent() != "claude" || handoff.GetToAgent() != "codex" {
		t.Fatalf("handoff agents = %s -> %s", handoff.GetFromAgent(), handoff.GetToAgent())
	}
	if handoff.GetTotalTurns() < 14 {
		t.Fatalf("total_turns = %d, want >= 14", handoff.GetTotalTurns())
	}
	if handoff.GetOmittedTurns() == 0 {
		t.Fatalf("expected omitted turns under 1800-token budget, got %+v", handoff)
	}
	if !handoff.GetMcpPointers() {
		t.Fatalf("expected mcp_pointers=true for codex with built-in mako MCP")
	}
	if handoff.GetEstimatedTokens() > handoff.GetBudgetTokens() {
		t.Fatalf("estimated tokens %d > budget %d", handoff.GetEstimatedTokens(), handoff.GetBudgetTokens())
	}

	// Verify sessions.v2.json persisted the archived claude segment.
	saved, ok := d.savedRecord(info.GetId())
	if !ok || len(saved.Conv.Segments) != 1 {
		t.Fatalf("expected 1 archived segment in saved session, got %+v", saved)
	}
	if saved.Conv.Segments[0].Agent != "claude" || saved.Conv.Segments[0].HandoffToAgent != "codex" {
		t.Fatalf("unexpected segment metadata: %+v", saved.Conv.Segments[0])
	}
	if !saved.Conv.Segments[0].SandboxKnown || saved.Conv.Segments[0].Sandbox != "" {
		t.Fatalf("expected SandboxKnown=true and Sandbox=\"\" on segment, got %+v", saved.Conv.Segments[0])
	}

	// Verify ReadChat returns prior claude messages + a "handoff" divider message
	// carrying compact JSON metadata in Result alongside the English fallback Text.
	chat, err := cli.ReadChat(t.Context(), &protocol.ReadChat{NodeId: cfg.NodeID, SessionId: info.GetId()})
	if err != nil {
		t.Fatalf("ReadChat after switch failed: %v", err)
	}
	var sawHandoffDivider bool
	for _, m := range chat.GetMessages() {
		if m.GetRole() == "handoff" && strings.Contains(m.GetText(), "Switched from claude to codex") {
			var meta struct {
				Turns  int `json:"turns"`
				Tokens int `json:"tokens"`
			}
			if err := json.Unmarshal([]byte(m.GetResult()), &meta); err != nil {
				t.Fatalf("handoff divider Result is not valid JSON (%q): %v", m.GetResult(), err)
			}
			if meta.Turns != saved.Conv.Segments[0].TurnCount || meta.Tokens != saved.Conv.Segments[0].HandoffTokens {
				t.Fatalf("handoff divider meta = %+v, want turns=%d tokens=%d", meta, saved.Conv.Segments[0].TurnCount, saved.Conv.Segments[0].HandoffTokens)
			}
			sawHandoffDivider = true
			break
		}
	}
	if !sawHandoffDivider {
		t.Fatalf("ReadChat missing handoff divider message; got %d messages", len(chat.GetMessages()))
	}

	// Verify the new codex session can fetch omitted earlier claude turns on
	// demand via the built-in mako MCP server's read_agent(from_turn, to_turn).
	newSess, ok := d.sessions.get(info.GetId())
	if !ok {
		t.Fatal("switched session missing from daemon")
	}
	mcpClient := projectMCPClient(t, d, newSess)
	fromTurn, toTurn := 2, 5
	fetched := callProjectTool[readAgentResult](t, mcpClient, "read_agent", readAgentArgs{
		SessionID: info.GetId(),
		FromTurn:  &fromTurn,
		ToTurn:    &toTurn,
	})
	if len(fetched.Turns) != 4 {
		t.Fatalf("read_agent(2..5) returned %d turns, want 4: %+v", len(fetched.Turns), fetched)
	}
	if fetched.Turns[0].Turn != 2 || fetched.Turns[0].Agent != "claude" || !strings.Contains(fetched.Turns[0].Message, "Turn 2 prompt") {
		t.Fatalf("unexpected turn 2: %+v", fetched.Turns[0])
	}
	if fetched.Turns[2].Turn != 4 || len(fetched.Turns[2].Parts) == 0 {
		t.Fatalf("unexpected turn 4: %+v", fetched.Turns[2])
	}
	if len(fetched.HandoffHistory) != 1 || fetched.HandoffHistory[0].Agent != "claude" {
		t.Fatalf("unexpected handoff history: %+v", fetched.HandoffHistory)
	}
	if fetched.TotalTurns < 14 {
		t.Fatalf("total_turns = %d, want >= 14", fetched.TotalTurns)
	}
}

func TestSwitchSessionAgentValidationPreservesRunningSession(t *testing.T) {
	d, s := projectMCPDaemon(t)
	if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{
		SessionId: s.ID(),
		Agent:     "shell",
	}); err == nil {
		t.Fatal("expected error switching to shell")
	}
	if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{
		SessionId: s.ID(),
		Agent:     "nonexistent-agent",
	}); err == nil {
		t.Fatal("expected error switching to unknown agent")
	}
	// Original session must still be running untouched.
	live, ok := d.sessions.get(s.ID())
	if !ok || live != s || live.Info().GetState() != protocol.StateRunning {
		t.Fatalf("original session disrupted by failed switch validation")
	}
}

func TestSwitchSessionAgentSandboxRatchetAndSegmentRead(t *testing.T) {
	// 1. Exhaustive truth table for monotonic sandbox ratchet across switches.
	cases := []struct {
		prior, target, want string
	}{
		{"", "", ""},
		{"", agentspec.SandboxWorkspaceSSH, agentspec.SandboxWorkspaceSSH},
		{"", agentspec.SandboxWorkspace, agentspec.SandboxWorkspace},
		{agentspec.SandboxWorkspaceSSH, "", agentspec.SandboxWorkspaceSSH},
		{agentspec.SandboxWorkspaceSSH, agentspec.SandboxWorkspaceSSH, agentspec.SandboxWorkspaceSSH},
		{agentspec.SandboxWorkspaceSSH, agentspec.SandboxWorkspace, agentspec.SandboxWorkspace},
		{agentspec.SandboxWorkspace, "", agentspec.SandboxWorkspace},
		{agentspec.SandboxWorkspace, agentspec.SandboxWorkspaceSSH, agentspec.SandboxWorkspace},
		{agentspec.SandboxWorkspace, agentspec.SandboxWorkspace, agentspec.SandboxWorkspace},
	}
	for _, tc := range cases {
		if got := ratchetSwitchSandbox(tc.prior, tc.target); got != tc.want {
			t.Errorf("ratchetSwitchSandbox(%q, %q) = %q, want %q", tc.prior, tc.target, got, tc.want)
		}
	}

	// 2. segmentSandbox distinguishes legacy unset vs explicitly unsandboxed.
	if got := segmentSandbox(transcriptSegment{}, agentspec.SandboxWorkspace); got != agentspec.SandboxWorkspace {
		t.Errorf("legacy segment sandbox = %q, want %q", got, agentspec.SandboxWorkspace)
	}
	if got := segmentSandbox(transcriptSegment{Sandbox: "", SandboxKnown: true}, agentspec.SandboxWorkspace); got != "" {
		t.Errorf("explicitly unsandboxed segment = %q, want empty", got)
	}
	if got := segmentSandbox(transcriptSegment{Sandbox: agentspec.SandboxWorkspace}, ""); got != agentspec.SandboxWorkspace {
		t.Errorf("explicitly sandboxed segment = %q, want %q", got, agentspec.SandboxWorkspace)
	}

	// 3. An explicitly unsandboxed prior segment (Sandbox == "", SandboxKnown == true)
	// resolves its conversation log from host home even after the session has
	// switched to a sandboxed agent whose saved.Sandbox == "workspace".
	makoHome := t.TempDir()
	t.Setenv("MAKO_HOME", makoHome)
	hostClaudeDir := filepath.Join(t.TempDir(), "host-claude")
	project := t.TempDir()
	convID := "11111111-1111-4111-8111-111111111111"
	slug := strings.NewReplacer("/", "-", "_", "-", ".", "-").Replace(project)
	logDir := filepath.Join(hostClaudeDir, "projects", slug)
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, convID+".jsonl")
	rec := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"from host home"}}`+"\n", convID, project)
	if err := os.WriteFile(logPath, []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	d := New(&config.Config{
		NodeID: "node-seg-sandbox",
		Agents: map[string]agentspec.Agent{
			"claude": {
				Command: []string{"/bin/sh"},
				Env:     map[string]string{"CLAUDE_CONFIG_DIR": hostClaudeDir},
			},
		},
	}, slog.New(slog.DiscardHandler))
	d.dir = makoHome

	seg := transcriptSegment{
		Agent:          "claude",
		Sandbox:        "",
		SandboxKnown:   true,
		ConversationID: convID,
	}
	msgs, _ := d.readSegmentMessages(t.Context(), project, seg, agentspec.SandboxWorkspace)
	if len(msgs) != 1 || msgs[0].GetText() != "from host home" {
		t.Fatalf("readSegmentMessages(unsandboxed prior under sandboxed session) = %+v, want 1 host-home message", msgs)
	}

	// 4. End-to-end switchSessionAgent sandbox ratchet when OS sandbox is available.
	if err := sandbox.Supported(); err != nil {
		return
	}
	if exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run() != nil {
		return
	}
	makoHome2 := t.TempDir()
	t.Setenv("MAKO_HOME", makoHome2)
	claudeCmd, claudeRoot := fakeAgent(t, "claude")
	codexCmd, codexRoot := fakeAgent(t, "codex")
	cfg := &config.Config{
		NodeID: "node-ratchet",
		Agents: map[string]agentspec.Agent{
			"claude": {
				Command: []string{claudeCmd},
				Env: map[string]string{
					"MAKO_FAKE_AGENT":   "claude",
					"MAKO_FAKE_ROOT":    claudeRoot,
					"CLAUDE_CONFIG_DIR": claudeRoot,
				},
				Profiles: []agentspec.Profile{
					{Name: "ssh", Sandbox: agentspec.SandboxWorkspaceSSH},
					{Name: "strict", Sandbox: agentspec.SandboxWorkspace},
				},
			},
			"codex": {
				Command: []string{codexCmd},
				Env: map[string]string{
					"MAKO_FAKE_AGENT": "codex",
					"MAKO_FAKE_ROOT":  codexRoot,
					"CODEX_HOME":      codexRoot,
				},
				Profiles: []agentspec.Profile{
					{Name: "strict", Sandbox: agentspec.SandboxWorkspace},
				},
			},
		},
	}
	d2 := New(cfg, slog.New(slog.DiscardHandler))
	d2.dir, d2.ctx, d2.mcp, d2.hookBinary = makoHome2, t.Context(), nil, "/bin/makod"
	if err := d2.loadSessions(d2.dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d2.sessions.closeAll)

	proj := t.TempDir()
	s, err := d2.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: proj})
	if err != nil {
		t.Fatal(err)
	}
	waitConversation(t, s)

	// Unsandboxed -> workspace-ssh ratchets up to workspace-ssh.
	if _, err := d2.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{
		SessionId: s.ID(), Agent: "claude", Profile: "ssh",
	}); err != nil {
		t.Fatalf("switch unsandboxed -> workspace-ssh: %v", err)
	}
	saved, _ := d2.savedRecord(s.ID())
	if saved.Def.Sandbox != agentspec.SandboxWorkspaceSSH {
		t.Fatalf("sandbox after switch to ssh = %q, want %q", saved.Def.Sandbox, agentspec.SandboxWorkspaceSSH)
	}
	if len(saved.Conv.Segments) != 1 || !saved.Conv.Segments[0].SandboxKnown || saved.Conv.Segments[0].Sandbox != "" {
		t.Fatalf("segment 0 sandbox metadata = %+v", saved.Conv.Segments)
	}

	// workspace-ssh -> unsandboxed codex stays workspace-ssh (never relaxes to "").
	if _, err := d2.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{
		SessionId: s.ID(), Agent: "codex",
	}); err != nil {
		t.Fatalf("switch workspace-ssh -> unsandboxed: %v", err)
	}
	saved, _ = d2.savedRecord(s.ID())
	if saved.Def.Sandbox != agentspec.SandboxWorkspaceSSH {
		t.Fatalf("sandbox relaxed from workspace-ssh to %q", saved.Def.Sandbox)
	}

	// workspace-ssh -> workspace tightens to workspace.
	if _, err := d2.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{
		SessionId: s.ID(), Agent: "claude", Profile: "strict",
	}); err != nil {
		t.Fatalf("switch workspace-ssh -> workspace: %v", err)
	}
	saved, _ = d2.savedRecord(s.ID())
	if saved.Def.Sandbox != agentspec.SandboxWorkspace {
		t.Fatalf("sandbox after tightening = %q, want %q", saved.Def.Sandbox, agentspec.SandboxWorkspace)
	}

	// workspace -> workspace-ssh stays workspace (never relaxes).
	if _, err := d2.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{
		SessionId: s.ID(), Agent: "claude", Profile: "ssh",
	}); err != nil {
		t.Fatalf("switch workspace -> workspace-ssh: %v", err)
	}
	saved, _ = d2.savedRecord(s.ID())
	if saved.Def.Sandbox != agentspec.SandboxWorkspace {
		t.Fatalf("sandbox relaxed from workspace to %q", saved.Def.Sandbox)
	}
}

func TestSwitchSessionAgentPriorSegmentsCacheAndTruncated(t *testing.T) {
	dir := t.TempDir()
	project := t.TempDir()
	convID := "22222222-2222-4222-8222-222222222222"
	logPath := filepath.Join(dir, convID+".jsonl")
	writeLog := func(path string, n int) {
		t.Helper()
		var sb strings.Builder
		at := time.Now().UTC()
		for i := range n {
			at = at.Add(time.Second)
			b, err := json.Marshal(map[string]any{
				"type":      "user",
				"sessionId": convID,
				"cwd":       project,
				"timestamp": at.Format(time.RFC3339Nano),
				"message":   map[string]any{"role": "user", "content": fmt.Sprintf("archived turn %d", i+1)},
			})
			if err != nil {
				t.Fatal(err)
			}
			sb.Write(b)
			sb.WriteByte('\n')
		}
		if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeLog(logPath, 3)

	d := New(&config.Config{NodeID: "node-cache"}, slog.New(slog.DiscardHandler))
	sid := "sess-cache"
	switchedAt := time.Now().UTC()
	seedTestRecord(t, d, sessionstore.Record{
		ID:    sid,
		Def:   sessionstore.Definition{Agent: "codex"},
		Place: sessionstore.Place{Project: project},
		Conv: sessionstore.Conversation{
			Segments: []sessionstore.TranscriptSegment{{
				Agent:          "claude",
				SandboxKnown:   true,
				ConversationID: convID,
				TranscriptPath: logPath,
				SwitchedAt:     switchedAt,
				TurnCount:      3,
				HandoffTokens:  420,
				HandoffToAgent: "codex",
			}},
		},
	})

	baseChat := &protocol.Chat{
		Supported:    true,
		Conversation: "cur-conv",
		Messages:     []*protocol.ChatMessage{{Role: "user", Text: "post-switch prompt"}},
	}
	first := d.withPriorSegments(t.Context(), sid, baseChat, transcript.Span{})
	second := d.withPriorSegments(t.Context(), sid, baseChat, transcript.Span{})
	if first != second {
		t.Fatal("withPriorSegments did not return cached *protocol.Chat pointer for unchanged baseChat")
	}
	if chatDigests.of(first) != chatDigests.of(second) {
		t.Fatal("chatDigests mismatch on cached pointer")
	}
	if first.GetTruncated() {
		t.Fatal("expected Truncated=false for 3 archived messages")
	}
	// Verify handoff divider Result JSON + English Text fallback.
	if len(first.GetMessages()) != 5 {
		t.Fatalf("expected 3 archived + 1 divider + 1 current = 5 messages, got %d", len(first.GetMessages()))
	}
	div := first.GetMessages()[3]
	wantResult := fmt.Sprintf(`{"segment":0,"conversation_id":%q,"turns":3,"tokens":420}`, convID)
	if div.GetRole() != "handoff" || div.GetResult() != wantResult || !strings.Contains(div.GetText(), "Switched from claude to codex") {
		t.Fatalf("unexpected handoff divider: role=%q text=%q result=%q", div.GetRole(), div.GetText(), div.GetResult())
	}

	// Remove the archived log file from disk: cached prefix must still serve
	// both the same baseChat pointer and a new baseChat pointer without re-reading disk.
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	if third := d.withPriorSegments(t.Context(), sid, baseChat, transcript.Span{}); third != first {
		t.Fatal("expected cached merged pointer even after archived log removed")
	}
	baseChat2 := &protocol.Chat{
		Supported:    true,
		Conversation: "cur-conv",
		Messages:     []*protocol.ChatMessage{{Role: "user", Text: "post-switch prompt"}, {Role: "assistant", Text: "done"}},
	}
	merged2 := d.withPriorSegments(t.Context(), sid, baseChat2, transcript.Span{})
	if len(merged2.GetMessages()) != 6 || merged2.GetMessages()[0].GetText() != "archived turn 1" {
		t.Fatalf("expected cached prefix reused for new baseChat2, got %d msgs", len(merged2.GetMessages()))
	}

	// Invalidation drops the cache (and a >maxPriorChatMessages prefix sets Truncated=true).
	longPath := filepath.Join(dir, "long-"+convID+".jsonl")
	writeLog(longPath, maxPriorChatMessages+15)
	rec := mustTestRecord(t, d, sid)
	rec.Conv.Segments = []sessionstore.TranscriptSegment{{
		Agent:          "claude",
		SandboxKnown:   true,
		ConversationID: convID,
		TranscriptPath: longPath,
		SwitchedAt:     switchedAt.Add(time.Second),
		TurnCount:      maxPriorChatMessages + 15,
		HandoffTokens:  9000,
		HandoffToAgent: "codex",
	}}
	seedTestRecord(t, d, *rec)
	d.invalidatePriorSegments(sid)

	trimmed := d.withPriorSegments(t.Context(), sid, baseChat, transcript.Span{})
	if !trimmed.GetTruncated() {
		t.Fatal("expected Truncated=true when prior segment prefix exceeds maxPriorChatMessages")
	}
	// Prefix was capped at maxPriorChatMessages + 1 current message.
	if len(trimmed.GetMessages()) != maxPriorChatMessages+1 {
		t.Fatalf("trimmed messages = %d, want %d", len(trimmed.GetMessages()), maxPriorChatMessages+1)
	}
}

func TestSwitchSessionAgentChildNoFalseExitNoteAndReattach(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	claudeCmd, claudeRoot := fakeAgent(t, "claude")
	codexCmd, codexRoot := fakeAgent(t, "codex")

	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	cfg := &config.Config{
		NodeID: "node-child-switch",
		Agents: map[string]agentspec.Agent{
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
		},
	}
	cfg.P2P.Disabled = true
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.dir, d.mcp, d.hookBinary = dir, nil, "/bin/makod"
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-errCh
	})
	select {
	case <-d.Ready():
	case err := <-errCh:
		t.Fatalf("daemon exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("daemon not ready")
	}

	project := t.TempDir()
	parent, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	parentClient := projectMCPClient(t, d, parent)
	childSum := callProjectTool[agentSummary](t, parentClient, "spawn_agent", spawnAgentArgs{Prompt: "Investigate bug"})
	child, ok := d.sessions.get(childSum.ID)
	if !ok {
		t.Fatal("spawned child missing")
	}
	waitConversation(t, child)

	// Switch the child in-place from claude -> codex.
	if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{
		SessionId: child.ID(),
		Agent:     "codex",
	}); err != nil {
		t.Fatalf("switch child session: %v", err)
	}

	// Give the old followProjectAgent goroutine ample time to observe live exit.
	time.Sleep(300 * time.Millisecond)
	inbox, _ := d.projectAgents.messages.pending(parent.ID())
	for _, m := range inbox {
		if m.Note && m.From == child.ID() && strings.Contains(m.Text, "exited") {
			t.Fatalf("false exit note sent to parent during child agent switch: %+v", m)
		}
	}

	// Verify the replacement child session IS being followed: closing it
	// directly without reporting MUST notify the parent.
	switchedChild, ok := d.sessions.get(child.ID())
	if !ok || switchedChild == child {
		t.Fatal("replacement child session missing after switch")
	}
	_ = switchedChild.Close()
	waitForWithin(t, 5*time.Second, "replacement child exit note never arrived at parent", func() bool {
		inbox, _ := d.projectAgents.messages.pending(parent.ID())
		for _, m := range inbox {
			if m.Note && m.From == child.ID() && strings.Contains(m.Text, "exited") {
				return true
			}
		}
		return false
	})
}

func TestSwitchSessionAgentCancelsApprovalsAndSaveRollback(t *testing.T) {
	d, s := projectMCPDaemon(t)
	waitConversation(t, s)

	// Register a pending approval on s and verify switch cancels it before closing s.
	p := &pendingApproval{session: s, reply: make(chan *protocol.AnswerApproval, 1)}
	d.approvals.mu.Lock()
	if d.approvals.pending == nil {
		d.approvals.pending = map[string]*pendingApproval{}
	}
	d.approvals.pending["appr-switch"] = p
	d.approvals.mu.Unlock()

	// Make CommitSwitch fail so we also exercise the save rollback path after
	// stopLiveSessionForTransition cancels pending approvals and ends the run.
	d.storeSessions().SetWriteFunc(func(path string, data []byte) error {
		if _, live := d.sessions.get(s.ID()); !live && !d.storeSessions().HasRun(s.ID()) {
			return errors.New("injected switch commit write failure")
		}
		return fsutil.Write(path, data)
	})
	t.Cleanup(func() {
		d.storeSessions().SetWriteFunc(nil)
	})

	if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{
		SessionId: s.ID(),
		Agent:     "claude",
	}); err == nil {
		t.Fatal("expected CommitSwitch failure during switch")
	}

	select {
	case ans := <-p.reply:
		if ans != nil {
			t.Fatalf("expected nil cancelled approval reply, got %+v", ans)
		}
	case <-time.After(time.Second):
		t.Fatal("pending approval was not cancelled before closing live session during switch")
	}

	savedInfo, ok := d.storeSessions().Info(s.ID(), nil)
	if !ok || savedInfo.GetState() != protocol.StateStopped {
		t.Fatalf("expected rolled-back saved session state %q, got %+v", protocol.StateStopped, savedInfo)
	}
}

func TestProjectMCPReadAgentTruncatedTailWindow(t *testing.T) {
	d, caller := projectMCPDaemon(t)
	mcpClient := projectMCPClient(t, d, caller)
	project := caller.Info().GetProject()

	// Create a 220-turn log so ReadBound returns a truncated tail window with Start > 0.
	truncID := "truncated-tail-session"
	truncConv := "33333333-3333-4333-8333-333333333333"
	truncLog := filepath.Join(t.TempDir(), truncConv+".jsonl")
	var sb strings.Builder
	at := time.Now().UTC()
	for i := range 220 {
		at = at.Add(time.Second)
		rec, err := json.Marshal(map[string]any{
			"type":      "user",
			"sessionId": truncConv,
			"cwd":       project,
			"timestamp": at.Format(time.RFC3339Nano),
			"message":   map[string]any{"role": "user", "content": fmt.Sprintf("tail turn %d", i+1)},
		})
		if err != nil {
			t.Fatal(err)
		}
		sb.Write(rec)
		sb.WriteByte('\n')
	}
	if err := os.WriteFile(truncLog, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	seedTestRecord(t, d, sessionstore.Record{
		ID:    truncID,
		Def:   sessionstore.Definition{NodeID: d.config().NodeID, Agent: "claude"},
		Place: sessionstore.Place{Project: project},
		Conv:  sessionstore.Conversation{ConversationID: truncConv, TranscriptPath: truncLog},
	})

	// Default read_agent on a Start > 0 tail window must NOT fabricate 1-based Turn indices.
	got := callProjectTool[readAgentResult](t, mcpClient, "read_agent", readAgentArgs{SessionID: truncID})
	if !got.Truncated {
		t.Fatal("expected Truncated=true on 220-turn tail window")
	}
	if got.TotalTurns != 0 {
		t.Fatalf("TotalTurns = %d on truncated tail window, want 0", got.TotalTurns)
	}
	if len(got.Turns) == 0 {
		t.Fatal("expected turns in tail window")
	}
	for _, tr := range got.Turns {
		if tr.Turn != 0 {
			t.Fatalf("fabricated Turn=%d on truncated Start>0 window: %+v", tr.Turn, tr)
		}
	}

	// Verify requesting from_turn/to_turn on a truncated tail window (Start > 0
	// or Truncated == true, such as a remote session tail read) returns a clear
	// error rather than slicing the tail window with fabricated 1-based indices.
	tailChat := &protocol.Chat{
		Supported:    true,
		Conversation: truncConv,
		Start:        4096,
		Truncated:    true,
		Messages: []*protocol.ChatMessage{
			{Role: "user", Text: "tail turn 200"},
			{Role: "assistant", Text: "reply 200"},
			{Role: "user", Text: "tail turn 201"},
			{Role: "assistant", Text: "reply 201"},
		},
	}
	var tailOut readAgentResult
	if err := populateReadAgentFromChat(&tailOut, tailChat, false, false, 0, 0, 3); err != nil {
		t.Fatalf("populateReadAgentFromChat(non-range): %v", err)
	}
	if !tailOut.Truncated || tailOut.TotalTurns != 0 || len(tailOut.Turns) != 2 {
		t.Fatalf("unexpected tailOut: %+v", tailOut)
	}
	for _, tr := range tailOut.Turns {
		if tr.Turn != 0 {
			t.Fatalf("fabricated Turn=%d on Start>0 chat: %+v", tr.Turn, tr)
		}
	}
	var rangeOut readAgentResult
	if err := populateReadAgentFromChat(&rangeOut, tailChat, false, true, 1, 2, 3); err == nil {
		t.Fatalf("expected error requesting from_turn/to_turn on truncated tail window, got %+v", rangeOut)
	}
}

func TestAgentTurnsFromTranscriptChronologicalParts(t *testing.T) {
	msgs := []*protocol.ChatMessage{
		{Role: "user", Text: "Inspect and fix"},
		{Role: "assistant", Text: "Checking file first."},
		{Role: "tool", Tool: "Read", Kind: "read", Detail: "a.go", Result: "package a"},
		{Role: "assistant", Text: "Found the issue, running tests."},
		{Role: "tool", Tool: "Bash", Kind: "command", Detail: "go test ./...", Result: "PASS"},
		{Role: "assistant", Text: "All green."},
	}
	grouped := transcript.GroupTurns(msgs, transcript.TurnMeta{Agent: "claude"}, 1)
	turns := agentTurnsFromTranscript(grouped, false, true)
	if len(turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(turns))
	}
	parts := turns[0].Parts
	if len(parts) != 5 {
		t.Fatalf("expected 5 chronological parts, got %d: %+v", len(parts), parts)
	}
	wantKinds := []string{partText, partToolCall, partText, partToolCall, partText}
	for i, want := range wantKinds {
		if parts[i].Kind != want {
			t.Fatalf("part[%d].Kind = %q, want %q (all parts: %+v)", i, parts[i].Kind, want, parts)
		}
	}
	if parts[0].Text != "Checking file first." || parts[1].Tool != "Read" ||
		parts[2].Text != "Found the issue, running tests." || parts[3].Tool != "Bash" ||
		parts[4].Text != "All green." {
		t.Fatalf("chronological parts out of order: %+v", parts)
	}

	// Fallback when Turn.Parts is empty (legacy/synthetic Turn).
	legacy := []transcript.Turn{{
		Index:     1,
		Agent:     "codex",
		User:      "legacy turn",
		Tools:     []transcript.TurnTool{{Tool: "Read", Detail: "b.go", Result: "ok"}},
		Assistant: []string{"done"},
	}}
	legacyTurns := agentTurnsFromTranscript(legacy, false, true)
	if len(legacyTurns) != 1 || len(legacyTurns[0].Parts) != 2 ||
		legacyTurns[0].Parts[0].Kind != partToolCall || legacyTurns[0].Parts[1].Kind != partText {
		t.Fatalf("legacy fallback failed: %+v", legacyTurns)
	}
}

func TestSwitchSessionAgentCodexBridgeHandoffDelivery(t *testing.T) {
	var mu sync.Mutex
	var delivered []string
	mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		if method == "thread/queue/add" {
			var p appserver.ThreadQueueAddParams
			_ = json.Unmarshal(params, &p)
			mu.Lock()
			if len(p.Input) > 0 {
				delivered = append(delivered, p.Input[0].Text)
			}
			mu.Unlock()
			reply(map[string]any{
				"id":     id,
				"result": map[string]any{"queuedSubmission": map[string]any{"id": "q-handoff"}},
			})
			reply(map[string]any{"method": "item/started", "params": map[string]any{"threadId": p.ThreadID, "turnId": "t", "item": map[string]any{
				"type": "userMessage", "id": "m", "clientId": p.ClientUserMessageID, "content": p.Input,
			}}})
		}
	})

	wsClient, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsClient.Close() })

	d := New(&config.Config{NodeID: "node-codex-handoff"}, slog.New(slog.DiscardHandler))
	d.ctx = t.Context()
	s, err := session.Start(session.Spec{
		ID:      "codex-handoff-sess",
		NodeID:  "node-codex-handoff",
		Agent:   "codex",
		Project: t.TempDir(),
		Command: testSleepCommand(),
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	exited := make(chan struct{})
	b := codexbridge.NewBridge(t.Context(), s.ID(), wsClient, nil, exited, nil)
	t.Cleanup(b.Close)
	d.codexMgr().Attach(s, b)

	handoffPrompt := "# Handoff Context\nLarge handoff prompt delivered via Codex app-server."
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.deliverCodexOrInitialPrompt(s, b, handoffPrompt)
	}()

	// Simulate the --remote TUI creating its thread shortly after switch.
	time.Sleep(150 * time.Millisecond)
	b.SetThread("thr-handoff-1", true)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("deliverCodexOrInitialPrompt did not finish after thread bound")
	}

	mu.Lock()
	got := append([]string(nil), delivered...)
	mu.Unlock()
	if len(got) != 1 || got[0] != handoffPrompt {
		t.Fatalf("codex app-server delivered = %q, want [%q]", got, handoffPrompt)
	}
}
