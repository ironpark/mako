//go:build unix

package daemon

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/textgen"
	"github.com/ironpark/mako/internal/wire/agentcli"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func isolateAutoNameTestEnv(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MAKO_HOME", makoHome)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
}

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

func TestExternalShellHookAutoNamesAndTracksStatus(t *testing.T) {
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
	c1, c2 := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.serveHook(t.Context(), c2)
	}()
	payload, _ := json.Marshal(map[string]any{
		"hook_event_name": "UserPromptSubmit",
		"session_id":      "ext-conv-1",
		"prompt":          "Build external skill installer for Claude and Codex",
	})
	msg := agentcli.HookMessage{
		Session:  sShell.ID(),
		Token:    tok,
		Agent:    "claude",
		External: true,
		Seq:      time.Now().UnixNano(),
		Input:    payload,
	}
	if err := json.NewEncoder(c1).Encode(msg); err != nil {
		t.Fatalf("encode hook msg: %v", err)
	}
	_ = c1.Close()
	<-done

	if got := sShell.Info().GetName(); got != "Build external skill installer for Claude and Codex" {
		t.Fatalf("shell session Name from external hook = %q", got)
	}
	if got := sShell.Info().GetStatus(); got != protocol.AgentWorking {
		t.Fatalf("shell session Status = %q, want %q", got, protocol.AgentWorking)
	}
}

func TestProjectMCPRenameSessionToolRespectsUserNames(t *testing.T) {
	isolateAutoNameTestEnv(t)
	d, sess := projectMCPDaemon(t)
	_ = d.updateConfigFile(func(c *config.Config) { c.AutoNameSessions = true })

	client := projectMCPClient(t, d, sess)
	if !strings.Contains(client.InitializeResult().Instructions, "rename_session") {
		t.Fatalf("expected auto-name instructions to mention rename_session:\n%s", client.InitializeResult().Instructions)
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
