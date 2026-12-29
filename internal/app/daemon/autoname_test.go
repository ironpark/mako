//go:build unix

package daemon

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/skills"
	"github.com/ironpark/mako/internal/agent/textgen"
	"github.com/ironpark/mako/internal/wire/agentcli"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

func TestAutoNameSessionsOptInDeterministicAndTextModelRefinement(t *testing.T) {
	isolateAutoNameTestEnv(t)

	cfg := config.Default()
	cfg.P2P.Disabled = true
	cfg.Agents = map[string]agentspec.Agent{
		"plain": {Command: []string{"/bin/sh", "-c", "sleep 30"}},
	}
	d := New(cfg, nil)
	d.ctx = t.Context()
	workDir := t.TempDir()

	// 1. Opt-out by default: session Name remains empty.
	sOff, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "plain",
		Project: workDir,
		Prompt:  "Refactor WebSocket keepalive timer",
	})
	if err != nil {
		t.Fatalf("openSession(off): %v", err)
	}
	defer sOff.Close()
	if got := sOff.Info().GetName(); got != "" {
		t.Fatalf("opt-out session got Name=%q, want empty", got)
	}

	// 2. Per-session AutoName=true assigns deterministic CleanTitle immediately without text_model.
	sPerSession, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:    "plain",
		Project:  workDir,
		Prompt:   "## Add mako skill setup/status/remove.\nExtra context.",
		AutoName: true,
	})
	if err != nil {
		t.Fatalf("openSession(AutoName): %v", err)
	}
	defer sPerSession.Close()
	if got := sPerSession.Info().GetName(); got != "Add mako skill setup/status/remove" {
		t.Fatalf("per-session AutoName = %q, want %q", got, "Add mako skill setup/status/remove")
	}

	// 3. Explicit user Name is never overwritten by AutoName.
	sExplicit, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:    "plain",
		Project:  workDir,
		Name:     "My Custom Session",
		Prompt:   "Fix database migration ordering",
		AutoName: true,
	})
	if err != nil {
		t.Fatalf("openSession(explicit Name): %v", err)
	}
	defer sExplicit.Close()
	if got := sExplicit.Info().GetName(); got != "My Custom Session" {
		t.Fatalf("explicit Name overwritten: got %q", got)
	}

	// 4. Global cfg.AutoNameSessions=true + interactive sendToSession names once on first prompt,
	// and respects user rename / clear afterwards.
	_ = d.updateConfigFile(func(c *config.Config) { c.AutoNameSessions = true })
	sInteractive, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "plain",
		Project: workDir,
	})
	if err != nil {
		t.Fatalf("openSession(interactive): %v", err)
	}
	defer sInteractive.Close()
	if got := sInteractive.Info().GetName(); got != "" {
		t.Fatalf("before first prompt Name = %q, want empty", got)
	}
	if err := d.sendToSession(t.Context(), sInteractive, "Investigate flaky QUIC handshake timeout", []byte("\r")); err != nil {
		t.Fatalf("sendToSession: %v", err)
	}
	if got := sInteractive.Info().GetName(); got != "Investigate flaky QUIC handshake timeout" {
		t.Fatalf("after first prompt Name = %q, want Investigate flaky QUIC handshake timeout", got)
	}
	// Follow-up prompt must not thrash the session name.
	if err := d.sendToSession(t.Context(), sInteractive, "Now run the benchmarks too", []byte("\r")); err != nil {
		t.Fatalf("sendToSession(second): %v", err)
	}
	if got := sInteractive.Info().GetName(); got != "Investigate flaky QUIC handshake timeout" {
		t.Fatalf("second prompt overwrote auto name: got %q", got)
	}
	// User clearing the name via renameSession("", "") prevents later prompts from re-naming it.
	if _, err := d.renameSession(sInteractive.ID(), ""); err != nil {
		t.Fatalf("renameSession clear: %v", err)
	}
	if err := d.sendToSession(t.Context(), sInteractive, "Another follow-up after user clear", []byte("\r")); err != nil {
		t.Fatalf("sendToSession(after clear): %v", err)
	}
	if got := sInteractive.Info().GetName(); got != "" {
		t.Fatalf("prompt after user clear re-named session to %q", got)
	}

	// 5. With text_model configured, deterministic title upgrades asynchronously to LLM concise title.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"Audit OAuth PKCE flow"}}]}`))
	}))
	defer srv.Close()
	_ = d.updateConfigFile(func(c *config.Config) {
		c.TextModel = config.TextModel{
			Provider: textgen.ProviderOpenAICompatible,
			BaseURL:  srv.URL + "/v1",
			Model:    "mini",
		}
	})
	sRefined, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "plain",
		Project: workDir,
		Prompt:  "Please audit the entire OAuth2 PKCE login flow for state fixation bugs",
	})
	if err != nil {
		t.Fatalf("openSession(refined): %v", err)
	}
	defer sRefined.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if sRefined.Info().GetName() == "Audit OAuth PKCE flow" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := sRefined.Info().GetName(); got != "Audit OAuth PKCE flow" {
		t.Fatalf("text_model refined Name = %q, want Audit OAuth PKCE flow", got)
	}
}

// P0 Finding 2 & P1 Finding 9: 55-60 4-byte emoji/CJK runes (>200 bytes) + ZWJ emoji must clip on rune boundaries and marshal cleanly in proto3 SessionInfo.
func TestAutoNameFourByteEmojiAndCJKProtoMarshal(t *testing.T) {
	isolateAutoNameTestEnv(t)

	// 58 4-byte emojis = 232 bytes (> maxSessionName=200, <= 60 runes)
	emoji58 := strings.Repeat("🚀", 58)
	// 57 4-byte CJK Extension B runes = 228 bytes (> maxSessionName=200, <= 60 runes)
	cjkExtB57 := strings.Repeat("𠀀", 57)
	// LLM output of 56 4-byte emojis = 224 bytes (> maxSessionName=200)
	llmEmoji56 := strings.Repeat("🔥", 56)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resp, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message":       map[string]any{"content": llmEmoji56},
			}},
		})
		_, _ = w.Write(resp)
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.P2P.Disabled = true
	cfg.AutoNameSessions = true
	cfg.Agents = map[string]agentspec.Agent{
		"plain": {Command: []string{"/bin/sh", "-c", "sleep 30"}},
	}
	d := New(cfg, nil)
	d.ctx = t.Context()
	workDir := t.TempDir()

	for _, tc := range []struct {
		name   string
		prompt string
	}{
		{name: "58_four_byte_emojis", prompt: emoji58},
		{name: "57_four_byte_cjk_ext_b", prompt: cjkExtB57},
		{name: "zwj_emoji_cluster", prompt: "\ufeffFix 👨‍💻 pair-programming & 🏳️‍🌈 theme rendering\r\nExtra details"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := d.openSession(t.Context(), &protocol.OpenSession{
				Agent:   "plain",
				Project: workDir,
				Prompt:  tc.prompt,
			})
			if err != nil {
				t.Fatalf("openSession: %v", err)
			}
			defer s.Close()

			info := s.Info()
			got := info.GetName()
			if got == "" {
				t.Fatalf("expected non-empty auto name for %s", tc.name)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("invalid UTF-8 session name: %x", []byte(got))
			}
			if len(got) > maxSessionName {
				t.Fatalf("len(Name) = %d > %d", len(got), maxSessionName)
			}
			if strings.Contains(got, `\u200d`) || strings.Contains(got, `\x0d`) {
				t.Fatalf("escaped ZWJ/CR literal leaked into session Name: %q", got)
			}
			if _, err := proto.Marshal(info); err != nil {
				t.Fatalf("proto.Marshal(SessionInfo) failed for Name=%q: %v", got, err)
			}
		})
	}

	// Now verify LLM refinement returning 56 4-byte emojis (224 bytes) clips safely to 200 bytes (50 runes) and upgrades!
	_ = d.updateConfigFile(func(c *config.Config) {
		c.TextModel = config.TextModel{
			Provider: textgen.ProviderOpenAICompatible,
			BaseURL:  srv.URL + "/v1",
			Model:    "mini",
		}
	})
	sLLM, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "plain",
		Project: workDir,
		Prompt:  "Summarize with emoji title",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sLLM.Close()

	wantLLM := strings.Repeat("🔥", 50) // 50 * 4 = 200 bytes
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if sLLM.Info().GetName() == wantLLM {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	info := sLLM.Info()
	if info.GetName() != wantLLM {
		t.Fatalf("LLM 4-byte emoji title = %q (len=%d), want 50 emojis (200 bytes)", info.GetName(), len(info.GetName()))
	}
	if _, err := proto.Marshal(info); err != nil {
		t.Fatalf("proto.Marshal(SessionInfo) after LLM 4-byte emoji clip failed: %v", err)
	}
}

// P1 Finding 8: sendToSession must auto-name PTY sessions when Kitty keyboard protocol (event types / CSI-u) is active.
func TestSendToSessionAutoNamesWithKittyKeyboardProtocol(t *testing.T) {
	isolateAutoNameTestEnv(t)

	cfg := config.Default()
	cfg.P2P.Disabled = true
	cfg.AutoNameSessions = true
	// Program activates Kitty keyboard protocol flags 11 (1|2|8: disambiguate + event types + all keys as codes)
	// so s.EncodeEnter() returns "\x1b[13;1:1u" (not "\r")!
	cfg.Agents = map[string]agentspec.Agent{
		"kitty-agent": {Command: []string{"/bin/sh", "-c", `printf '\033[>11uREADY\n'; sleep 30`}},
	}
	d := New(cfg, nil)
	d.ctx = t.Context()

	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "kitty-agent",
		Project: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("openSession: %v", err)
	}
	defer s.Close()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !bytes.Equal(s.EncodeEnter(), []byte("\r")) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if bytes.Equal(s.EncodeEnter(), []byte("\r")) {
		t.Fatalf("expected Kitty EncodeEnter sequence, still got \\r")
	}

	if err := d.sendToSession(t.Context(), s, "Fix Kitty protocol Enter submission", []byte("\r")); err != nil {
		t.Fatalf("sendToSession: %v", err)
	}
	if got := s.Info().GetName(); got != "Fix Kitty protocol Enter submission" {
		t.Fatalf("Kitty PTY session Name = %q, want %q", got, "Fix Kitty protocol Enter submission")
	}

	// Also test CLI KeyNames: ["Enter"] via sendRequestToSession on a second Kitty PTY session.
	s2, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "kitty-agent",
		Project: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !bytes.Equal(s2.EncodeEnter(), []byte("\r")) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err := d.sendRequestToSession(t.Context(), s2, &protocol.Send{
		Text:     "Handle KeyNames Enter on Kitty PTY",
		KeyNames: []string{"Enter"},
	}); err != nil {
		t.Fatalf("sendRequestToSession: %v", err)
	}
	if got := s2.Info().GetName(); got != "Handle KeyNames Enter on Kitty PTY" {
		t.Fatalf("Kitty PTY KeyNames Enter Name = %q, want %q", got, "Handle KeyNames Enter on Kitty PTY")
	}
}

// P1 Finding 9 & P2 Finding 11d: External shell hooks handle SessionStart/StopFailure/SessionEnd and ignore Mako system envelopes.
func TestExternalShellHookAutoNamesSkipsMakoSystemMessagesAndHandlesLifecycle(t *testing.T) {
	isolateAutoNameTestEnv(t)

	cfg := config.Default()
	cfg.P2P.Disabled = true
	cfg.AutoNameSessions = true
	cfg.Shell = agentspec.Shell{Command: []string{"/bin/sh", "-c", "sleep 30"}}
	d := New(cfg, nil)
	d.ctx = t.Context()

	sShell, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("openSession(shell): %v", err)
	}
	defer sShell.Close()

	tok := d.hookToken(sShell.ID())
	var seq atomic.Int64
	seq.Store(time.Now().UnixNano())
	sendExtHook := func(payload map[string]any) {
		t.Helper()
		c1, c2 := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.serveHook(t.Context(), c2)
		}()
		raw, _ := json.Marshal(payload)
		msg := agentcli.HookMessage{
			Session:  sShell.ID(),
			Token:    tok,
			Agent:    "claude",
			External: true,
			Seq:      seq.Add(1),
			Input:    raw,
		}
		if err := json.NewEncoder(c1).Encode(msg); err != nil {
			t.Fatalf("encode hook msg: %v", err)
		}
		_ = c1.Close()
		<-done
	}

	// 1. SessionStart transitions shell session status to AgentIdle.
	sendExtHook(map[string]any{
		"hook_event_name": "SessionStart",
		"session_id":      "ext-conv-1",
	})
	if got := sShell.Info().GetStatus(); got != protocol.AgentIdle {
		t.Fatalf("after SessionStart Status = %q, want %q", got, protocol.AgentIdle)
	}

	// 2. Mako-injected system prompts must NOT name the session!
	for _, sysPrompt := range []string{
		"[Mako worktree setup] Running repository setup_cmd in /tmp/wt (branch feat).",
		"[Mako worktree promotion] This session moved from main checkout /a to /b.",
		"[Mako message 12 from session ab12 (Reviewer).]\nLooks good.",
		"[Mako note 13 about session cd34, not from it.]\nWaiting on user.",
		"[Mako window event 15: the user acted on a block you show (show_ui).]\n{\"tap\":\"ok\"}",
		"[Mako Agent Handoff: claude -> codex]\nSession: s1 | Project: .",
	} {
		sendExtHook(map[string]any{
			"hook_event_name": "UserPromptSubmit",
			"session_id":      "ext-conv-1",
			"prompt":          sysPrompt,
		})
		if got := sShell.Info().GetName(); got != "" {
			t.Fatalf("Mako system envelope %q named session to %q", sysPrompt, got)
		}
	}

	// 3. Real user prompt names the session and sets status Working.
	sendExtHook(map[string]any{
		"hook_event_name": "UserPromptSubmit",
		"session_id":      "ext-conv-1",
		"prompt":          "Build external skill installer for Claude and Codex",
	})
	if got := sShell.Info().GetName(); got != "Build external skill installer for Claude and Codex" {
		t.Fatalf("shell session Name from external hook = %q", got)
	}
	if got := sShell.Info().GetStatus(); got != protocol.AgentWorking {
		t.Fatalf("shell session Status = %q, want %q", got, protocol.AgentWorking)
	}

	// 4. StopFailure sets AgentIdle + AuthError; next SessionStart clears AuthError; SessionEnd marks idle.
	sendExtHook(map[string]any{
		"hook_event_name": "StopFailure",
		"session_id":      "ext-conv-1",
		"error":           "authentication_failed",
		"error_details":   "Failed to authenticate: OAuth session expired.",
	})
	if got := sShell.Info().GetStatus(); got != protocol.AgentIdle {
		t.Fatalf("after StopFailure Status = %q, want idle", got)
	}
	if sShell.Info().GetAuthError() == nil {
		t.Fatal("expected AuthError surfaced from external StopFailure")
	}
	sendExtHook(map[string]any{
		"hook_event_name": "SessionStart",
		"session_id":      "ext-conv-2",
	})
	if sShell.Info().GetAuthError() != nil {
		t.Fatalf("expected SessionStart to clear AuthError, got %+v", sShell.Info().GetAuthError())
	}
	sendExtHook(map[string]any{
		"hook_event_name": "SessionEnd",
		"session_id":      "ext-conv-2",
	})
	if got := sShell.Info().GetStatus(); got != protocol.AgentIdle {
		t.Fatalf("after SessionEnd Status = %q, want idle", got)
	}
}

// P1 Finding 6: rename_session MCP tool is hidden and rejected unless auto-naming is enabled, and respects user names when enabled.
func TestProjectMCPRenameSessionGatingAndUserNames(t *testing.T) {
	isolateAutoNameTestEnv(t)
	d, sess := projectMCPDaemon(t)

	// 1. Default opt-out (auto_name_sessions=false, OpenSession.AutoName=false):
	// rename_session must NOT appear in ListTools, must NOT appear in instructions,
	// and direct calls must fail without renaming!
	clientOff := projectMCPClient(t, d, sess)
	if strings.Contains(clientOff.InitializeResult().Instructions, toolRenameSession) {
		t.Fatalf("opt-out instructions should not advertise %s:\n%s", toolRenameSession, clientOff.InitializeResult().Instructions)
	}
	toolsOff, err := clientOff.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools(off): %v", err)
	}
	if slices.ContainsFunc(toolsOff.Tools, func(tl *sdk.Tool) bool { return tl.Name == toolRenameSession }) {
		t.Fatalf("tool %s was exposed while auto-naming is disabled", toolRenameSession)
	}
	resOff, callErr := clientOff.CallTool(t.Context(), &sdk.CallToolParams{
		Name:      toolRenameSession,
		Arguments: renameSessionArgs{Name: "Should Be Rejected"},
	})
	if callErr == nil && (resOff == nil || !resOff.IsError) {
		t.Fatalf("CallTool(%s) succeeded while auto-naming disabled: %+v", toolRenameSession, resOff)
	}
	peer := d.projectAgents.peer(sess.ID())
	if _, directErr := d.renameOwnSessionFromAgent(peer, "Bypass Attempt"); directErr == nil {
		t.Fatal("renameOwnSessionFromAgent succeeded directly while auto-naming disabled")
	}
	if got := sess.Info().GetName(); got != "" {
		t.Fatalf("session was renamed while disabled: %q", got)
	}

	// 2. Enabling auto_name_sessions dynamically exposes rename_session on BOTH existing and new MCP clients!
	_ = d.updateConfigFile(func(c *config.Config) { c.AutoNameSessions = true })
	toolsOn, err := clientOff.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools(dynamically enabled): %v", err)
	}
	if !slices.ContainsFunc(toolsOn.Tools, func(tl *sdk.Tool) bool { return tl.Name == toolRenameSession }) {
		t.Fatalf("expected %s dynamically exposed after enabling AutoNameSessions", toolRenameSession)
	}

	client := projectMCPClient(t, d, sess)
	if !strings.Contains(d.agentInstructions(peer), toolRenameSession) {
		t.Fatalf("expected auto-name instructions to mention rename_session:\n%s", d.agentInstructions(peer))
	}
	launched := d.sessionInstructionRequestForLaunch(sess.ID(), &protocol.OpenSession{Agent: "claude"},
		&agentspec.Launch{}, "", "", false, agent.DeliverySystemAppend)
	if !launched.AutoName {
		t.Fatal("instructions composed at launch leave out rename_session under auto_name_sessions")
	}
	if !strings.Contains(client.InitializeResult().Instructions, "already provided in system instructions") {
		t.Fatalf("expected native-delivered claude MCP instructions to be deduplicated:\n%s", client.InitializeResult().Instructions)
	}

	// Agent names an unnamed session.
	res := callProjectTool[renameSessionResult](t, client, toolRenameSession, renameSessionArgs{
		Name: "Implement session auto-naming",
	})
	if !res.Renamed || res.Name != "Implement session auto-naming" || sess.Info().GetName() != "Implement session auto-naming" {
		t.Fatalf("unexpected rename_session result: %+v (info.Name=%q)", res, sess.Info().GetName())
	}

	// Agent can refine its own auto/agent-assigned name.
	res2 := callProjectTool[renameSessionResult](t, client, toolRenameSession, renameSessionArgs{
		Name: "Add mako skill CLI and auto-naming",
	})
	if !res2.Renamed || sess.Info().GetName() != "Add mako skill CLI and auto-naming" {
		t.Fatalf("expected agent refinement to succeed: %+v", res2)
	}

	// Once user sets a custom name, rename_session preserves it without overwriting.
	if _, err := d.renameSession(sess.ID(), "Pinned By User"); err != nil {
		t.Fatal(err)
	}
	res3 := callProjectTool[renameSessionResult](t, client, toolRenameSession, renameSessionArgs{
		Name: "Agent Attempted Override",
	})
	if res3.Renamed || res3.Name != "Pinned By User" || sess.Info().GetName() != "Pinned By User" {
		t.Fatalf("user-assigned name was not preserved: res=%+v info.Name=%q", res3, sess.Info().GetName())
	}

	// 3. Disabling auto_name_sessions again dynamically hides and rejects rename_session!
	_ = d.updateConfigFile(func(c *config.Config) { c.AutoNameSessions = false })
	toolsDisabledAgain, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(toolsDisabledAgain.Tools, func(tl *sdk.Tool) bool { return tl.Name == toolRenameSession }) {
		t.Fatalf("expected %s hidden after disabling AutoNameSessions", toolRenameSession)
	}
}

// P1 Finding 7: Concurrent race between manual renameSession (Store.Commit) and auto/MCP naming.
func TestManualRenameAndAutoNameConcurrentConsistency(t *testing.T) {
	isolateAutoNameTestEnv(t)
	d, sess := projectMCPDaemon(t)
	_ = d.updateConfigFile(func(c *config.Config) { c.AutoNameSessions = true })
	peer := d.projectAgents.peer(sess.ID())

	// Part 1: Deterministic pause mid-Commit while user rename is writing to disk.
	pauseNextWrite := make(chan struct{}, 1)
	enteredWrite := make(chan struct{})
	releaseWrite := make(chan struct{})
	var interceptOnce sync.Once

	d.storeSessions().SetWriteFunc(func(path string, data []byte) error {
		select {
		case <-pauseNextWrite:
			interceptOnce.Do(func() {
				close(enteredWrite)
				<-releaseWrite
			})
		default:
		}
		return fsutil.Write(path, data)
	})
	defer d.storeSessions().SetWriteFunc(nil)

	pauseNextWrite <- struct{}{}

	manualErrCh := make(chan error, 1)
	go func() {
		_, err := d.renameSession(sess.ID(), "Manual User Name")
		manualErrCh <- err
	}()

	// Wait until renameSession is paused inside Store.Commit right at disk write (commitMu held, Store.mu unlocked).
	<-enteredWrite

	// Fire concurrent auto-name and MCP rename_session calls that race against the in-flight manual rename!
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		d.setAutoSessionNameIfAllowed(sess.ID(), "Stale Auto Name", "")
	}()
	go func() {
		defer wg.Done()
		_, _ = d.renameOwnSessionFromAgent(peer, "Stale Agent MCP Name")
	}()

	// Give concurrent callers time to hit commitMu, then release the manual write.
	time.Sleep(15 * time.Millisecond)
	close(releaseWrite)

	if err := <-manualErrCh; err != nil {
		t.Fatalf("renameSession: %v", err)
	}
	wg.Wait()

	rec, ok := d.storeSessions().Get(sess.ID())
	if !ok {
		t.Fatal("missing session record")
	}
	if !rec.Meta.UserNamed || rec.Meta.Name != "Manual User Name" {
		t.Fatalf("persisted Meta = %+v, want UserNamed=true Name=%q", rec.Meta, "Manual User Name")
	}
	if got := sess.Info().GetName(); got != "Manual User Name" {
		t.Fatalf("live SessionInfo.Name = %q diverged from persisted Record.Meta.Name = %q", got, rec.Meta.Name)
	}

	// Part 2: High-concurrency stress race across multiple fresh sessions.
	for i := range 8 {
		s, err := d.openSession(t.Context(), &protocol.OpenSession{
			Agent:    "claude",
			Project:  t.TempDir(),
			AutoName: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		p := d.projectAgents.peer(s.ID())
		wantManual := "Pinned Manual " + string(rune('A'+i))

		var raceWG sync.WaitGroup
		start := make(chan struct{})
		for g := range 4 {
			raceWG.Add(1)
			go func(g int) {
				defer raceWG.Done()
				<-start
				d.setAutoSessionNameIfAllowed(s.ID(), "Auto Candidate", "")
				d.setAutoSessionNameIfAllowed(s.ID(), "Refined Auto", "Auto Candidate")
				if p != nil {
					_, _ = d.renameOwnSessionFromAgent(p, "MCP Candidate")
				}
			}(g)
		}
		raceWG.Add(1)
		go func() {
			defer raceWG.Done()
			<-start
			if _, err := d.renameSession(s.ID(), wantManual); err != nil {
				t.Errorf("renameSession(%s): %v", s.ID(), err)
			}
		}()
		close(start)
		raceWG.Wait()

		r, ok := d.storeSessions().Get(s.ID())
		if !ok || !r.Meta.UserNamed || r.Meta.Name != wantManual {
			t.Fatalf("iter %d: persisted Meta = %+v, want %q", i, r.Meta, wantManual)
		}
		if liveGot := s.Info().GetName(); liveGot != wantManual {
			t.Fatalf("iter %d: live Name = %q != persisted Name = %q", i, liveGot, r.Meta.Name)
		}
		_ = s.Close()
	}
}

// P1 Finding 10 (daemon integration): makod's syncBuiltinSkills with isolate_home=false respects `mako skill remove` opt-out and modified files.
func TestDaemonSyncBuiltinSkillsRespectsSkillRemoveOptOut(t *testing.T) {
	isolateAutoNameTestEnv(t)
	claudeDir := os.Getenv("CLAUDE_CONFIG_DIR")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.P2P.Disabled = true
	cfg.IsolateHome = false
	d := New(cfg, nil)
	d.dir = os.Getenv("MAKO_HOME")
	d.ctx = t.Context()

	// 1. Initial daemon sync installs skill files cleanly; StatusExternal reports SkillStatus=installed (no missing manifest error).
	d.syncBuiltinSkills(t.Context())
	st, err := skills.StatusExternal(skills.ExternalOptions{
		Agents:     []string{"claude"},
		HookBinary: "/bin/mako-core",
		HooksSock:  "/tmp/hooks.sock",
	})
	if err != nil {
		t.Fatal(err)
	}
	if st[0].SkillStatus != skills.StatusInstalled {
		t.Fatalf("after syncBuiltinSkills: SkillStatus = %q (details=%v), want installed", st[0].SkillStatus, st[0].Details)
	}

	// 2. User runs `mako skill remove`; subsequent daemon restart syncBuiltinSkills MUST NOT resurrect it.
	if _, err := skills.RemoveExternal(skills.ExternalOptions{
		Agents:     []string{"claude"},
		HookBinary: "/bin/mako-core",
		HooksSock:  "/tmp/hooks.sock",
	}); err != nil {
		t.Fatal(err)
	}
	d.syncBuiltinSkills(t.Context())
	if _, err := os.Stat(filepath.Join(claudeDir, "skills", "mako")); !os.IsNotExist(err) {
		t.Fatalf("syncBuiltinSkills reverted `mako skill remove`: stat err=%v", err)
	}
}

// The tool is part of automatic naming, which is opt-in: with it off an agent
// does not name its session.
func TestRenameSessionToolNeedsAutoNaming(t *testing.T) {
	isolateAutoNameTestEnv(t)
	d, sess := projectMCPDaemon(t)
	client := projectMCPClient(t, d, sess)
	result, err := client.CallTool(t.Context(), &sdk.CallToolParams{Name: toolRenameSession, Arguments: renameSessionArgs{Name: "Named by the agent"}})
	if err == nil && !result.IsError {
		t.Fatalf("rename_session named the session with automatic naming off: %+v", result)
	}
	if got := sess.Info().GetName(); got == "Named by the agent" {
		t.Fatalf("session was renamed to %q", got)
	}
}
