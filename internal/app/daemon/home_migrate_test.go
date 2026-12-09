//go:build unix

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/migrate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestMigrateAgentHomeClaudeAndReverse(t *testing.T) {
	realHome := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("MAKO_HOME", makoHome)
	// Provide a stub `claude` binary on PATH so this test does not require a
	// real Claude CLI installation (e.g. on CI runners).
	stubBin := t.TempDir()
	stubClaude := filepath.Join(stubBin, "claude")
	if err := os.WriteFile(stubClaude, []byte("#!/bin/sh\ncase \"$1\" in --help|-h|plugin|mcp) exit 1 ;; esac\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", stubBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	claudeDefault := filepath.Join(realHome, ".claude")
	claudeProj := filepath.Join(claudeDefault, "projects", "-w-app")
	if err := os.MkdirAll(claudeProj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDefault, "settings.json"), []byte(`{"model":"opus"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDefault, ".credentials.json"), []byte(`{"token":"secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	catDir := filepath.Join(claudeDefault, "cache", "model-catalog")
	if err := os.MkdirAll(catDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(catDir, "x-cc.json"), []byte(`{"catalog":{"config":{"models":[{"id":"claude-opus-5-5","name":"Opus 5.5"}]}}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	makoTranscript := filepath.Join(claudeProj, "conv-mako.jsonl")
	makoSubagent := filepath.Join(claudeProj, "conv-mako", "subagents", "agent-1.jsonl")
	externalTranscript := filepath.Join(claudeProj, "conv-external.jsonl")
	if err := os.WriteFile(makoTranscript, []byte("{\"type\":\"user\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(makoSubagent), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(makoSubagent, []byte("{\"type\":\"assistant\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(externalTranscript, []byte("{\"type\":\"user\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	d := meshDaemon(t, "migrate")
	d.storeSessions().BindPath(filepath.Join(t.TempDir(), "sessions.v2.json"), d.config().NodeID)

	// Add one running claude session and one stopped saved session.
	liveSess, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	seedTestRecord(t, d, sessionstore.Record{
		ID: "saved-1",
		Def: sessionstore.Definition{
			Agent:   "claude",
			Request: &protocol.OpenSession{Agent: "claude"},
		},
		Conv: sessionstore.Conversation{
			ConversationID: "conv-mako",
			TranscriptPath: makoTranscript,
		},
	})

	c := dialDaemon(t, d)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Running session is reported and blocks migration.
	info, err := c.InspectAgentHome(ctx, &protocol.InspectAgentHome{Agent: "claude", Isolate: true})
	if err != nil {
		t.Fatal(err)
	}
	if !info.GetSupported() || info.GetRunningSessions() != 1 || !info.GetHasConfig() {
		t.Fatalf("unexpected inspect info: %+v", info)
	}
	if _, err := c.MigrateAgentHome(ctx, &protocol.MigrateAgentHome{Agent: "claude", Isolate: true, CopyConfig: true, MoveSessions: true}); err == nil {
		t.Fatal("expected migration to fail while session is running")
	}

	// Stop/close the running session so only saved-1 remains.
	if err := d.closeSession(liveSess.ID()); err != nil {
		t.Fatal(err)
	}

	res, err := c.MigrateAgentHome(ctx, &protocol.MigrateAgentHome{
		Agent: "claude", Isolate: true, CopyConfig: true, MoveSessions: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.GetCopiedConfig() || res.GetMovedSessions() != 1 {
		t.Fatalf("unexpected migrate result: %+v", res)
	}

	isoRoot := filepath.Join(makoHome, "home", "claude")
	// Config copied and preserved in original.
	if _, err := os.Stat(filepath.Join(claudeDefault, "settings.json")); err != nil {
		t.Fatalf("original settings.json should be kept: %v", err)
	}
	if credInfo, err := os.Stat(filepath.Join(isoRoot, ".credentials.json")); err != nil || credInfo.Mode().Perm() != 0o600 {
		t.Fatalf("isolated credentials missing or wrong mode: %v %v", credInfo, err)
	}
	if _, err := os.Stat(filepath.Join(isoRoot, "cache", "model-catalog", "x-cc.json")); err != nil {
		t.Fatalf("model catalog cache was not copied: %v", err)
	}

	// Mako session + subagents moved; external session stayed in ~/.claude.
	wantMovedTranscript := filepath.Join(isoRoot, "projects", "-w-app", "conv-mako.jsonl")
	if _, err := os.Stat(wantMovedTranscript); err != nil {
		t.Fatalf("moved transcript missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(isoRoot, "projects", "-w-app", "conv-mako", "subagents", "agent-1.jsonl")); err != nil {
		t.Fatalf("moved subagent log missing: %v", err)
	}
	if _, err := os.Stat(makoTranscript); !os.IsNotExist(err) {
		t.Fatalf("original mako transcript still exists: %v", err)
	}
	if _, err := os.Stat(externalTranscript); err != nil {
		t.Fatalf("external transcript should NOT be moved: %v", err)
	}

	updatedPath := mustTestRecord(t, d, "saved-1").Conv.TranscriptPath
	if updatedPath != wantMovedTranscript {
		t.Fatalf("saved TranscriptPath = %q, want %q", updatedPath, wantMovedTranscript)
	}

	// Reverse migration back to default home.
	rev, err := c.MigrateAgentHome(ctx, &protocol.MigrateAgentHome{
		Agent: "claude", Isolate: false, CopyConfig: false, MoveSessions: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rev.GetMovedSessions() != 1 {
		t.Fatalf("reverse moved = %d, want 1", rev.GetMovedSessions())
	}
	if _, err := os.Stat(makoTranscript); err != nil {
		t.Fatalf("transcript should be back at %s: %v", makoTranscript, err)
	}
	restoredPath := mustTestRecord(t, d, "saved-1").Conv.TranscriptPath
	if restoredPath != makoTranscript {
		t.Fatalf("restored TranscriptPath = %q, want %q", restoredPath, makoTranscript)
	}
}

func TestMigrateAgentHomeAgyHistoryAndSymlinks(t *testing.T) {
	realHome := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("MAKO_HOME", makoHome)

	if err := os.WriteFile(filepath.Join(realHome, ".gitconfig"), []byte("[user]\nname = Mako\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	agyDefault := filepath.Join(realHome, ".gemini", "antigravity-cli")
	agyCfgDir := filepath.Join(realHome, ".gemini", "config")
	if err := os.MkdirAll(agyDefault, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(agyCfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyDefault, "settings.json"), []byte(`{"theme":"dark"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyCfgDir, "hooks.json"), []byte(`{"user":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	makoLog := filepath.Join(agyDefault, "brain", "conv-1", ".system_generated", "logs", "transcript_full.jsonl")
	extLog := filepath.Join(agyDefault, "brain", "conv-ext", ".system_generated", "logs", "transcript_full.jsonl")
	for _, p := range []string{makoLog, extLog} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(`{"step_index":0}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	historyBody := `{"display":"external","conversationId":"conv-ext"}` + "\n" +
		`{"display":"mako task","conversationId":"conv-1"}` + "\n"
	if err := os.WriteFile(filepath.Join(agyDefault, "history.jsonl"), []byte(historyBody), 0o644); err != nil {
		t.Fatal(err)
	}

	d := meshDaemon(t, "agy-mig")
	d.storeSessions().BindPath(filepath.Join(t.TempDir(), "sessions.v2.json"), d.config().NodeID)
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-agy",
		Def: sessionstore.Definition{
			Agent:   "agy",
			Request: &protocol.OpenSession{Agent: "agy"},
		},
		Conv: sessionstore.Conversation{
			ConversationID: "conv-1",
			TranscriptPath: makoLog,
		},
	})

	c := dialDaemon(t, d)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	res, err := c.MigrateAgentHome(ctx, &protocol.MigrateAgentHome{
		Agent: "agy", Isolate: true, CopyConfig: true, MoveSessions: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.GetCopiedConfig() || res.GetMovedSessions() != 1 {
		t.Fatalf("unexpected migrate result: %+v", res)
	}

	isoHome := filepath.Join(makoHome, "home", "agy")
	isoData := filepath.Join(isoHome, ".gemini", "antigravity-cli")
	// Symlink to .gitconfig exists.
	if target, err := os.Readlink(filepath.Join(isoHome, ".gitconfig")); err != nil || target != filepath.Join(realHome, ".gitconfig") {
		t.Fatalf(".gitconfig symlink = %q err=%v", target, err)
	}
	// Config & hooks copied.
	if _, err := os.Stat(filepath.Join(isoData, "settings.json")); err != nil {
		t.Fatalf("settings.json missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(isoHome, ".gemini", "config", "hooks.json")); err != nil {
		t.Fatalf("hooks.json missing: %v", err)
	}
	// Mako brain moved; external brain kept.
	wantLog := filepath.Join(isoData, "brain", "conv-1", ".system_generated", "logs", "transcript_full.jsonl")
	if _, err := os.Stat(wantLog); err != nil {
		t.Fatalf("moved agy transcript missing: %v", err)
	}
	if _, err := os.Stat(extLog); err != nil {
		t.Fatalf("external agy transcript should stay: %v", err)
	}
	// history.jsonl split accurately.
	srcHist, _ := os.ReadFile(filepath.Join(agyDefault, "history.jsonl"))
	dstHist, _ := os.ReadFile(filepath.Join(isoData, "history.jsonl"))
	if strings.Contains(string(srcHist), "conv-1") || !strings.Contains(string(srcHist), "conv-ext") {
		t.Fatalf("unexpected source history.jsonl: %s", srcHist)
	}
	if !strings.Contains(string(dstHist), "conv-1") || strings.Contains(string(dstHist), "conv-ext") {
		t.Fatalf("unexpected target history.jsonl: %s", dstHist)
	}
}

func TestListAgentModelsRPC(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", t.TempDir())

	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "models_cache.json"), []byte(`{"models":[{"slug":"gpt-6.2-sol","display_name":"GPT-6.2-Sol","visibility":"list","supported_reasoning_levels":[{"effort":"low"},{"effort":"high"}]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	d := meshDaemon(t, "models")
	c := dialDaemon(t, d)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	got, err := c.ListAgentModels(ctx, &protocol.ListAgentModels{Agent: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.GetModels()) != 1 || got.GetModels()[0].GetId() != "gpt-6.2-sol" {
		t.Fatalf("unexpected codex models: %+v", got.GetModels())
	}
}

func TestAgyDynamicModelsSeedAndConfigureAgent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", t.TempDir())
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("SSH_CLIENT", "")
	t.Setenv("SSH_TTY", "")

	binDir := t.TempDir()
	catalogFile := filepath.Join(binDir, "models.tsv")
	initialCatalog := "" +
		"gemini-4-neon-low\tGemini 4 Neon (Low)\n" +
		"gemini-4-neon-medium\tGemini 4 Neon (Medium)\n" +
		"gemini-4-neon-high\tGemini 4 Neon (High)\n" +
		"gemini-4-neon-xhigh\tGemini 4 Neon (XHigh)\n" +
		"gemini-4-carbon-low\tGemini 4 Carbon (Low)\n" +
		"gemini-4-carbon-medium\tGemini 4 Carbon (Medium)\n" +
		"gemini-4-carbon-high\tGemini 4 Carbon (High)\n" +
		"gemini-pro-orchestrator-neon\tOrchestrator (Neon)\n" +
		"gpt-oss-120b-medium\tGPT-OSS 120B (Medium)\n"
	if err := os.WriteFile(catalogFile, []byte(initialCatalog), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeAgy := filepath.Join(binDir, "agy")
	script := "#!/bin/sh\nif [ \"$1\" = \"models\" ]; then\n  cat " + catalogFile + "\n  exit 0\nfi\nexit 1\n"
	if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	d := meshDaemon(t, "agy-dyn")
	c := dialDaemon(t, d)

	projDir := t.TempDir()
	ptyCapture := filepath.Join(projDir, "pty.log")
	s, err := session.Start(session.Spec{
		ID:       "agy-sess",
		NodeID:   d.config().NodeID,
		Agent:    "agy",
		Project:  projDir,
		Command:  []string{"sh", "-c", "stty raw -echo; cat > " + ptyCapture},
		OnChange: d.pokeStatus,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d.sessions.add(s)
	seedTestRecord(t, d, sessionstore.Record{
		ID: s.ID(),
		Def: sessionstore.Definition{
			NodeID: d.config().NodeID,
			Agent:  "agy",
		},
		Place: sessionstore.Place{Project: projDir},
	})

	// 1. seedDynamicModels populates Controls.Models asynchronously/immediately.
	d.seedDynamicModels(s)
	wantModels := []string{"gemini-4-neon", "gemini-4-carbon", "gemini-pro-orchestrator-neon", "gpt-oss-120b-medium"}
	waitFor(t, "agy dynamic models not seeded", func() bool {
		return slices.Equal(s.Info().GetControls().GetModels(), wantModels)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	// 2. ConfigureAgent accepts catalog base model ID and writes `/model gemini-4-neon\r`.
	info, err := c.ConfigureAgent(ctx, &protocol.ConfigureAgent{
		SessionId: s.ID(),
		Model:     "gemini-4-neon",
	})
	if err != nil {
		t.Fatalf("ConfigureAgent(base model): %v", err)
	}
	if !slices.Equal(info.GetControls().GetModels(), wantModels) {
		t.Fatalf("SessionInfo.Controls.Models = %v, want %v", info.GetControls().GetModels(), wantModels)
	}
	waitFor(t, "PTY did not receive /model gemini-4-neon", func() bool {
		b, _ := os.ReadFile(ptyCapture)
		return strings.Contains(string(b), "/model gemini-4-neon\r")
	})

	// 3. ConfigureAgent accepts valid <base>-<tier> variant ID.
	if _, err := c.ConfigureAgent(ctx, &protocol.ConfigureAgent{
		SessionId: s.ID(),
		Model:     "gemini-4-neon-high",
	}); err != nil {
		t.Fatalf("ConfigureAgent(variant model): %v", err)
	}
	waitFor(t, "PTY did not receive /model gemini-4-neon-high", func() bool {
		b, _ := os.ReadFile(ptyCapture)
		return strings.Contains(string(b), "/model gemini-4-neon-high\r")
	})

	// 4. ConfigureAgent rejects unsupported tier variant (carbon has no xhigh).
	if _, err := c.ConfigureAgent(ctx, &protocol.ConfigureAgent{
		SessionId: s.ID(),
		Model:     "gemini-4-carbon-xhigh",
	}); err == nil {
		t.Fatal("ConfigureAgent accepted unsupported tier variant gemini-4-carbon-xhigh")
	}

	// 5. ConfigureAgent retries with refresh=true when a newly available model isn't in cache yet.
	updatedCatalog := initialCatalog + "gemini-5-new\tGemini 5 New\n"
	if err := os.WriteFile(catalogFile, []byte(updatedCatalog), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err = c.ConfigureAgent(ctx, &protocol.ConfigureAgent{
		SessionId: s.ID(),
		Model:     "gemini-5-new",
	})
	if err != nil {
		t.Fatalf("ConfigureAgent(refreshed model): %v", err)
	}
	if !slices.Contains(info.GetControls().GetModels(), "gemini-5-new") {
		t.Fatalf("refreshed Controls.Models missing gemini-5-new: %v", info.GetControls().GetModels())
	}
	waitFor(t, "PTY did not receive /model gemini-5-new", func() bool {
		b, _ := os.ReadFile(ptyCapture)
		return strings.Contains(string(b), "/model gemini-5-new\r")
	})
}

func TestMigrateGlobalHomeMigratesAllAgentsTogether(t *testing.T) {
	realHome := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("MAKO_HOME", makoHome)

	claudeProj := filepath.Join(realHome, ".claude", "projects", "-w-app")
	codexSessDir := filepath.Join(realHome, ".codex", "sessions", "2026", "11", "19")
	for _, dir := range []string{claudeProj, codexSessDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(realHome, ".claude", "settings.json"), []byte(`{}`), 0o644)
	_ = os.WriteFile(filepath.Join(realHome, ".codex", "config.toml"), []byte("model = \"gpt-6.2-sol\"\n"), 0o644)
	claudeLog := filepath.Join(claudeProj, "c-1.jsonl")
	codexLog := filepath.Join(codexSessDir, "rollout-2026-c-2.jsonl")
	_ = os.WriteFile(claudeLog, []byte("{}\n"), 0o644)
	_ = os.WriteFile(codexLog, []byte("{}\n"), 0o644)

	d := meshDaemon(t, "global-mig")
	d.storeSessions().BindPath(filepath.Join(t.TempDir(), "sessions.v2.json"), d.config().NodeID)
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s1",
		Def: sessionstore.Definition{
			Agent:   "claude",
			Request: &protocol.OpenSession{Agent: "claude"},
		},
		Conv: sessionstore.Conversation{
			ConversationID: "c-1",
			TranscriptPath: claudeLog,
		},
	})
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s2",
		Def: sessionstore.Definition{
			Agent:   "codex",
			Request: &protocol.OpenSession{Agent: "codex"},
		},
		Conv: sessionstore.Conversation{
			ConversationID: "c-2",
			TranscriptPath: codexLog,
		},
	})

	c := dialDaemon(t, d)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Empty agent inspects globally across all isolatable agents.
	info, err := c.InspectAgentHome(ctx, &protocol.InspectAgentHome{Isolate: true})
	if err != nil {
		t.Fatal(err)
	}
	if !info.GetSupported() || info.GetSavedSessions() != 2 || !info.GetHasConfig() {
		t.Fatalf("unexpected global inspect: %+v", info)
	}
	res, err := c.MigrateAgentHome(ctx, &protocol.MigrateAgentHome{Isolate: true, CopyConfig: true, MoveSessions: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.GetCopiedConfig() || res.GetMovedSessions() != 2 {
		t.Fatalf("unexpected global migrate: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(makoHome, "home", "claude", "projects", "-w-app", "c-1.jsonl")); err != nil {
		t.Fatalf("claude session not moved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(makoHome, "home", "codex", "sessions", "2026", "11", "19", "rollout-2026-c-2.jsonl")); err != nil {
		t.Fatalf("codex session not moved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(makoHome, "home", "codex", "config.toml")); err != nil {
		t.Fatalf("codex config not copied: %v", err)
	}
}

func TestMigrateRollbackOnSaveSessionsFailure(t *testing.T) {
	realHome := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("MAKO_HOME", makoHome)

	agyDefault := filepath.Join(realHome, ".gemini", "antigravity-cli")
	agyLog := filepath.Join(agyDefault, "brain", "conv-rb1", ".system_generated", "logs", "transcript_full.jsonl")
	claudeLog := filepath.Join(realHome, ".claude", "projects", "-w-rb", "c-rb2.jsonl")
	claudeSub := filepath.Join(realHome, ".claude", "projects", "-w-rb", "c-rb2", "agent-a1.jsonl")
	for _, p := range []string{agyLog, claudeLog, claudeSub} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	origHist := `{"display":"keep","conversationId":"conv-ext"}` + "\n" +
		`{"display":"move","conversationId":"conv-rb1"}` + "\n"
	srcHistPath := filepath.Join(agyDefault, "history.jsonl")
	if err := os.WriteFile(srcHistPath, []byte(origHist), 0o644); err != nil {
		t.Fatal(err)
	}

	d := meshDaemon(t, "rb-save")
	// Point sessionstore inside a regular file so Commit fails deterministically.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	liveSess, err := session.Start(session.Spec{
		ID: "s-claude", NodeID: d.config().NodeID, Agent: "claude", Project: t.TempDir(),
		Command: []string{"/bin/sh", "-c", "sleep 30"}, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = liveSess.Close() })
	liveSess.SetConversation("c-rb2", claudeLog)

	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-agy",
		Def: sessionstore.Definition{
			Agent:   "agy",
			Request: &protocol.OpenSession{Agent: "agy"},
		},
		Conv: sessionstore.Conversation{
			ConversationID: "conv-rb1",
			TranscriptPath: agyLog,
		},
	})
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-claude",
		Def: sessionstore.Definition{
			Agent:   "claude",
			Request: &protocol.OpenSession{Agent: "claude"},
		},
		Conv: sessionstore.Conversation{
			ConversationID: "c-rb2",
			TranscriptPath: claudeLog,
		},
	})
	d.storeSessions().BindPath(filepath.Join(blocker, "sessions.v2.json"), d.config().NodeID)

	if _, err := migrate.Run(homeMigrateHost{d}, migrate.Options{Isolate: true, MoveSessions: true}); err == nil {
		t.Fatal("expected migrate.Run to fail when sessionstore commit fails")
	}

	// Verify all files and history.jsonl rolled back to their original paths and contents.
	for _, p := range []string{agyLog, claudeLog, claudeSub} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected rolled-back file at %s: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(makoHome, "home", "agy", ".gemini", "antigravity-cli", "brain", "conv-rb1")); !os.IsNotExist(err) {
		t.Fatalf("unexpected leftover agy brain dir after rollback: %v", err)
	}
	if _, err := os.Stat(filepath.Join(makoHome, "home", "claude", "projects", "-w-rb", "c-rb2.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("unexpected leftover claude log after rollback: %v", err)
	}
	gotHist, err := os.ReadFile(srcHistPath)
	if err != nil || string(gotHist) != origHist {
		t.Fatalf("history.jsonl after rollback = %q (%v), want %q", gotHist, err, origHist)
	}
	if _, err := os.Stat(filepath.Join(makoHome, "home", "agy", ".gemini", "antigravity-cli", "history.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("unexpected destination history.jsonl after rollback: %v", err)
	}
	agySaved := mustTestRecord(t, d, "s-agy").Conv.TranscriptPath
	claudeSaved := mustTestRecord(t, d, "s-claude").Conv.TranscriptPath
	if agySaved != agyLog || claudeSaved != claudeLog {
		t.Fatalf("saved transcript paths not rolled back: agy=%q claude=%q", agySaved, claudeSaved)
	}
	if gotLive := liveSess.TranscriptPath(); gotLive != claudeLog {
		t.Fatalf("live session transcript path = %q, want %q", gotLive, claudeLog)
	}
}

func TestMigrateGlobalHomeRollbackAcrossAgents(t *testing.T) {
	realHome := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("MAKO_HOME", makoHome)

	agyDefault := filepath.Join(realHome, ".gemini", "antigravity-cli")
	agyLog := filepath.Join(agyDefault, "brain", "conv-x1", ".system_generated", "logs", "transcript_full.jsonl")
	claudeLog := filepath.Join(realHome, ".claude", "projects", "-w-x", "c-x2.jsonl")
	claudeSub := filepath.Join(realHome, ".claude", "projects", "-w-x", "c-x2", "agent-a1.jsonl")
	for _, p := range []string{agyLog, claudeLog, claudeSub} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Make the destination parent directory for claude a regular file so moving claude's
	// transcript fails after agy already moved!
	conflictParent := filepath.Join(makoHome, "home", "claude", "projects", "-w-x")
	if err := os.MkdirAll(filepath.Dir(conflictParent), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(conflictParent, []byte("conflict"), 0o644); err != nil {
		t.Fatal(err)
	}
	origHist := `{"display":"keep","conversationId":"conv-ext"}` + "\n" +
		`{"display":"move","conversationId":"conv-x1"}` + "\n"
	srcHistPath := filepath.Join(agyDefault, "history.jsonl")
	if err := os.WriteFile(srcHistPath, []byte(origHist), 0o644); err != nil {
		t.Fatal(err)
	}

	d := meshDaemon(t, "rb-cross")
	d.storeSessions().BindPath(filepath.Join(t.TempDir(), "sessions.v2.json"), d.config().NodeID)
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-agy",
		Def: sessionstore.Definition{
			Agent:   "agy",
			Request: &protocol.OpenSession{Agent: "agy"},
		},
		Conv: sessionstore.Conversation{
			ConversationID: "conv-x1",
			TranscriptPath: agyLog,
		},
	})
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-claude",
		Def: sessionstore.Definition{
			Agent:   "claude",
			Request: &protocol.OpenSession{Agent: "claude"},
		},
		Conv: sessionstore.Conversation{
			ConversationID: "c-x2",
			TranscriptPath: claudeLog,
		},
	})

	if _, err := migrate.Run(homeMigrateHost{d}, migrate.Options{Isolate: true, MoveSessions: true}); err == nil {
		t.Fatal("expected migrate.Run to fail on claude subagents conflict")
	}

	// Agent 1 (agy) and Agent 2's transcript must both be rolled back to src.
	for _, p := range []string{agyLog, claudeLog, claudeSub} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected rolled-back file at %s: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(makoHome, "home", "agy", ".gemini", "antigravity-cli", "brain", "conv-x1")); !os.IsNotExist(err) {
		t.Fatalf("agy brain should have been rolled back: %v", err)
	}
	gotHist, err := os.ReadFile(srcHistPath)
	if err != nil || string(gotHist) != origHist {
		t.Fatalf("agy history.jsonl after cross-agent rollback = %q (%v), want %q", gotHist, err, origHist)
	}
}

func TestMigrateGlobalHomeRollbackPreservesPreExistingDstAndCleansCopiedConfig(t *testing.T) {
	realHome := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("MAKO_HOME", makoHome)

	if err := os.WriteFile(filepath.Join(realHome, ".gitconfig"), []byte("[user]\nname = Mako\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	agyDefault := filepath.Join(realHome, ".gemini", "antigravity-cli")
	agyCfgDir := filepath.Join(realHome, ".gemini", "config")
	if err := os.MkdirAll(agyCfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agyLog := filepath.Join(agyDefault, "brain", "conv-1", ".system_generated", "logs", "transcript_full.jsonl")
	claudeLog := filepath.Join(realHome, ".claude", "projects", "-w-x", "c-2.jsonl")
	claudeSub := filepath.Join(realHome, ".claude", "projects", "-w-x", "c-2", "agent-a1.jsonl")
	for _, p := range []string{agyLog, claudeLog, claudeSub} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{\"src\":true}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(agyDefault, "settings.json"), []byte(`{"theme":"dark"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyCfgDir, "hooks.json"), []byte(`{"user":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	origHist := `{"display":"keep","conversationId":"conv-ext"}` + "\n" +
		`{"display":"move","conversationId":"conv-1"}` + "\n"
	srcHistPath := filepath.Join(agyDefault, "history.jsonl")
	if err := os.WriteFile(srcHistPath, []byte(origHist), 0o644); err != nil {
		t.Fatal(err)
	}

	// Pre-existing file inside destination brain/conv-1 that MUST survive rollback untouched.
	isoAgyRoot := filepath.Join(makoHome, "home", "agy")
	isoAgyData := filepath.Join(isoAgyRoot, ".gemini", "antigravity-cli")
	dstBrain := filepath.Join(isoAgyData, "brain", "conv-1")
	if err := os.MkdirAll(dstBrain, 0o755); err != nil {
		t.Fatal(err)
	}
	preexistingPath := filepath.Join(dstBrain, "preexisting.txt")
	if err := os.WriteFile(preexistingPath, []byte("PRESERVE_ME"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Force agent #2 (claude) to fail after agy has copied config and moved brain/history.
	conflictParent := filepath.Join(makoHome, "home", "claude", "projects", "-w-x")
	if err := os.MkdirAll(filepath.Dir(conflictParent), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(conflictParent, []byte("conflict"), 0o644); err != nil {
		t.Fatal(err)
	}

	d := meshDaemon(t, "rb-probe1")
	d.storeSessions().BindPath(filepath.Join(t.TempDir(), "sessions.v2.json"), d.config().NodeID)
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-agy",
		Def: sessionstore.Definition{
			Agent:   "agy",
			Request: &protocol.OpenSession{Agent: "agy"},
		},
		Conv: sessionstore.Conversation{
			ConversationID: "conv-1",
			TranscriptPath: agyLog,
		},
	})
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-claude",
		Def: sessionstore.Definition{
			Agent:   "claude",
			Request: &protocol.OpenSession{Agent: "claude"},
		},
		Conv: sessionstore.Conversation{
			ConversationID: "c-2",
			TranscriptPath: claudeLog,
		},
	})

	c := dialDaemon(t, d)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := c.MigrateAgentHome(ctx, &protocol.MigrateAgentHome{
		Isolate: true, CopyConfig: true, MoveSessions: true,
	}); err == nil {
		t.Fatal("expected MigrateAgentHome to fail on claude destination conflict")
	}

	// Pre-existing destination file must remain intact in dst and must NOT be stolen into src.
	gotPre, err := os.ReadFile(preexistingPath)
	if err != nil || string(gotPre) != "PRESERVE_ME" {
		t.Fatalf("preexisting.txt in dst = %q (%v), want PRESERVE_ME", gotPre, err)
	}
	if _, err := os.Stat(filepath.Join(agyDefault, "brain", "conv-1", "preexisting.txt")); !os.IsNotExist(err) {
		t.Fatalf("preexisting.txt was stolen into src: %v", err)
	}

	// All src files and history.jsonl must be restored.
	for _, p := range []string{agyLog, claudeLog, claudeSub} {
		got, err := os.ReadFile(p)
		if err != nil || string(got) != "{\"src\":true}\n" {
			t.Fatalf("restored src file %s = %q (%v)", p, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dstBrain, ".system_generated")); !os.IsNotExist(err) {
		t.Fatalf("moved agy subdir left behind in dst: %v", err)
	}
	gotHist, err := os.ReadFile(srcHistPath)
	if err != nil || string(gotHist) != origHist {
		t.Fatalf("history.jsonl = %q (%v), want %q", gotHist, err, origHist)
	}

	// Copied config & isolated-home symlinks/dirs created during failed migration must be removed.
	for _, leftover := range []string{
		filepath.Join(isoAgyData, "settings.json"),
		filepath.Join(isoAgyRoot, ".gemini", "config", "hooks.json"),
		filepath.Join(isoAgyRoot, ".gemini", "config", "skills"),
		filepath.Join(isoAgyRoot, ".gemini", "config"),
		filepath.Join(isoAgyRoot, ".gitconfig"),
		filepath.Join(isoAgyData, "history.jsonl"),
	} {
		if _, err := os.Lstat(leftover); !os.IsNotExist(err) {
			t.Fatalf("unexpected leftover artifact %s after rollback: %v", leftover, err)
		}
	}
}
