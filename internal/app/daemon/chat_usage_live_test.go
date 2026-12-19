//go:build unix

package daemon

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestReadChatOverlaysLiveModelAndEffortAfterTranscriptTurn verifies that live
// model/effort/mode changes (from Chat UI ConfigureAgent, statusLine hooks, or
// terminal screen updates) override historical transcript usage in ReadChat,
// wake WatchChat followers, and still advance when a genuinely new transcript
// turn later writes a different model.
func TestReadChatOverlaysLiveModelAndEffortAfterTranscriptTurn(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	proj := t.TempDir()
	logDir := t.TempDir()
	logPath := filepath.Join(logDir, "conv-1.jsonl")

	projJSON, _ := json.Marshal(proj)
	turn1 := `{"type":"user","sessionId":"conv-1","cwd":` + string(projJSON) + `,"permissionMode":"default","message":{"role":"user","content":"hi"}}` + "\n" +
		`{"type":"assistant","sessionId":"conv-1","cwd":` + string(projJSON) + `,"effort":"medium","message":{"id":"m1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"hello"}],"usage":{"input_tokens":120,"output_tokens":30}}}` + "\n"
	if err := os.WriteFile(logPath, []byte(turn1), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.NodeID = "local"
	d := New(cfg, slog.New(slog.DiscardHandler))

	id := "sess-live-usage"
	s, err := session.StartHeadless(session.Spec{
		ID:                id,
		NodeID:            "local",
		Agent:             "claude",
		Project:           proj,
		OnReportedChanged: func(controlsChanged bool) { d.onSessionReportedChanged(id, controlsChanged) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetConversation("conv-1", logPath)
	d.sessions.add(s)

	// Initial ReadChat establishes the transcript baseline (Sonnet + medium + default).
	chat1, err := d.readChatLocal(t.Context(), &protocol.ReadChat{SessionId: id})
	if err != nil {
		t.Fatalf("initial readChatLocal: %v", err)
	}
	if u := chat1.GetUsage(); u.GetModel() != "claude-sonnet-4-6" || u.GetEffort() != "medium" || u.GetPermissionMode() != "default" || u.GetInput() != 120 {
		t.Fatalf("initial usage = %+v", u)
	}

	// Follow live chat updates before mutating model/effort.
	feed, stop := d.live.follow(liveKey(id, ""), func() int64 { return 0 })
	defer stop()
	<-feed // drain initial frame

	// Live change via ConfigureAgent / statusLine / terminal screen overrides
	// historical transcript fields AND wakes WatchChat with Logged=true.
	s.Report(&protocol.Usage{Model: "opus", Effort: "high", PermissionMode: "plan"})
	select {
	case ev := <-feed:
		if !ev.GetLogged() {
			t.Fatalf("expected Logged=true wakeup on Report, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WatchChat wakeup after Report")
	}

	chat2, err := d.readChatLocal(t.Context(), &protocol.ReadChat{SessionId: id, Seen: chat1.GetDigest()})
	if err != nil {
		t.Fatalf("readChatLocal after Report: %v", err)
	}
	if chat2.GetUnchanged() {
		t.Fatal("expected updated chat after model/effort change, got Unchanged=true")
	}
	if u := chat2.GetUsage(); u.GetModel() != "opus" || u.GetEffort() != "high" || u.GetPermissionMode() != "plan" || u.GetInput() != 120 {
		t.Fatalf("usage after Report = %+v, want opus/high/plan with input=120", u)
	}

	// A second read without transcript change keeps the live override intact.
	chat2Again, err := d.readChatLocal(t.Context(), &protocol.ReadChat{SessionId: id})
	if err != nil {
		t.Fatalf("second readChatLocal: %v", err)
	}
	if u := chat2Again.GetUsage(); u.GetModel() != "opus" || u.GetEffort() != "high" {
		t.Fatalf("live override lost on repeat read: %+v", u)
	}

	// When a genuinely new transcript turn later runs on a different model,
	// SyncTranscriptUsage advances the live model cleanly.
	turn2 := `{"type":"assistant","sessionId":"conv-1","cwd":` + string(projJSON) + `,"effort":"max","message":{"id":"m2","role":"assistant","model":"claude-haiku-4-5","content":[{"type":"text","text":"next"}],"usage":{"input_tokens":50,"output_tokens":10}}}` + "\n"
	if err := os.WriteFile(logPath, []byte(turn1+turn2), 0o600); err != nil {
		t.Fatal(err)
	}
	chat3, err := d.readChatLocal(t.Context(), &protocol.ReadChat{SessionId: id})
	if err != nil {
		t.Fatalf("readChatLocal after turn 2: %v", err)
	}
	if u := chat3.GetUsage(); u.GetModel() != "claude-haiku-4-5" || u.GetEffort() != "max" {
		t.Fatalf("usage after turn 2 = %+v, want claude-haiku-4-5/max", u)
	}
}

// TestAgentInfoReflectsNativeDefaultModelChanges verifies that changing the
// default model/effort in native agent settings (~/.claude/settings.json,
// ~/.codex/config.toml, ~/.gemini/antigravity-cli/settings.json) or in Mako
// config is reflected immediately in AgentInfo for new sessions.
func TestAgentInfoReflectsNativeDefaultModelChanges(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")

	claudeSettings := filepath.Join(home, ".claude", "settings.json")
	codexConfig := filepath.Join(home, ".codex", "config.toml")
	agySettings := filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
	for _, p := range []string{claudeSettings, codexConfig, agySettings} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(claudeSettings, []byte(`{"model":"opus","effortLevel":"high"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexConfig, []byte("model = \"gpt-6.3-astra\"\nmodel_reasoning_effort = \"high\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agySettings, []byte(`{"model":"Gemini Neon (High)"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.IsolateHome = false
	cfg.Agents = map[string]agentspec.Agent{
		"claude": {Enabled: new(true), Command: []string{"claude"}},
		"codex":  {Enabled: new(true), Command: []string{"codex"}},
		"agy":    {Enabled: new(true), Command: []string{"agy"}},
	}
	d := New(cfg, slog.New(slog.DiscardHandler))

	find := func(name string) *protocol.AgentInfo {
		for _, a := range d.agentInfo() {
			if a.GetName() == name {
				return a
			}
		}
		return nil
	}

	if a := find("claude"); a == nil || a.GetModel() != "opus" || a.GetEffort() != "high" {
		t.Fatalf("claude AgentInfo = %+v, want opus/high", a)
	}
	if a := find("codex"); a == nil || a.GetModel() != "gpt-6.3-astra" || a.GetEffort() != "high" {
		t.Fatalf("codex AgentInfo = %+v, want gpt-6.3-astra/high", a)
	}
	if a := find("agy"); a == nil || a.GetModel() != "Gemini Neon (High)" || a.GetEffort() != "high" {
		t.Fatalf("agy AgentInfo = %+v, want Gemini Neon (High)/high", a)
	}

	// Update native defaults on disk: AgentInfo picks them up immediately without restart.
	if err := os.WriteFile(claudeSettings, []byte(`{"model":"sonnet","effortLevel":"medium"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexConfig, []byte("model = \"gpt-6.5\"\nmodel_reasoning_effort = \"xhigh\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if a := find("claude"); a == nil || a.GetModel() != "sonnet" || a.GetEffort() != "medium" {
		t.Fatalf("updated claude AgentInfo = %+v, want sonnet/medium", a)
	}
	if a := find("codex"); a == nil || a.GetModel() != "gpt-6.5" || a.GetEffort() != "xhigh" {
		t.Fatalf("updated codex AgentInfo = %+v, want gpt-6.5/xhigh", a)
	}

	// Explicit Mako config agent model/effort overrides native settings.
	d.updateConfig(func(c *config.Config) {
		cl := c.Agents["claude"]
		cl.Model = "haiku"
		cl.Effort = "low"
		c.Agents["claude"] = cl
	})
	d.agentFile.mu.Lock()
	d.agentFile.read = false
	d.agentFile.mu.Unlock()
	if a := find("claude"); a == nil || a.GetModel() != "haiku" || a.GetEffort() != "low" {
		t.Fatalf("mako-overridden claude AgentInfo = %+v, want haiku/low", a)
	}
}
