//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/textgen"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/sys/providervault"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestTextModelRPCsAndOriginSlotCleanup(t *testing.T) {
	d := meshDaemon(t, "tm")
	cfgPath := filepath.Join(d.dir, "config.json")
	d.FollowAgents(cfgPath)

	var lastAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"Fix reconnect backoff"}}]}`))
	}))
	defer srv.Close()

	c := dialDaemon(t, d)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Initial status is unconfigured with all tasks defaulting to enabled.
	st, err := c.GetTextModel(ctx)
	if err != nil {
		t.Fatalf("GetTextModel: %v", err)
	}
	if st.GetConfigured() || !st.GetTasks().GetSessionTitle() || !st.GetTasks().GetBranchName() {
		t.Fatalf("initial status = %+v", st)
	}

	// Reject base_url on named cloud providers.
	if _, err := c.SetTextModel(ctx, &protocol.SetTextModel{
		Provider: textgen.ProviderOpenAI,
		BaseUrl:  "https://evil.example.com",
		Model:    "gpt-5-nano",
	}); err == nil {
		t.Fatal("expected base_url on openai to be rejected")
	}

	// Configure openai-compatible with API key stored in origin-bound vault slot.
	st, err = c.SetTextModel(ctx, &protocol.SetTextModel{
		Provider: textgen.ProviderOpenAICompatible,
		BaseUrl:  srv.URL + "/v1",
		Model:    "small-fast",
		ApiKey:   "origin-a-key",
		Tasks: &protocol.TextModelTasks{
			SessionTitle:  true,
			BranchName:    true,
			CommitMessage: false,
			PrDescription: true,
		},
	})
	if err != nil {
		t.Fatalf("SetTextModel: %v", err)
	}
	if !st.GetConfigured() || !st.GetHasApiKey() || st.GetKeySource() != "vault" || st.GetTasks().GetCommitMessage() {
		t.Fatalf("configured status = %+v", st)
	}
	slotA, _ := providervault.CustomSlot(srv.URL + "/v1")
	if !d.providerVault().Has(slotA) {
		t.Fatalf("expected origin slot %q to be persisted in vault", slotA)
	}

	// TestTextModel executes the real session-title prompt and returns latency + output.
	res, err := c.TestTextModel(ctx, &protocol.TestTextModel{})
	if err != nil {
		t.Fatalf("TestTextModel: %v", err)
	}
	if !res.GetOk() || res.GetOutput() != "Fix reconnect backoff" {
		t.Fatalf("TestTextModel = %+v", res)
	}
	if gotAuth, _ := lastAuth.Load().(string); gotAuth != "Bearer origin-a-key" {
		t.Fatalf("auth header = %q, want Bearer origin-a-key", gotAuth)
	}

	// Changing base_url origin clears the previous origin-bound vault slot.
	st, err = c.SetTextModel(ctx, &protocol.SetTextModel{
		Provider: textgen.ProviderOpenAICompatible,
		BaseUrl:  "http://127.0.0.1:19999/v1",
		Model:    "small-fast",
	})
	if err != nil {
		t.Fatalf("SetTextModel origin change: %v", err)
	}
	if d.providerVault().Has(slotA) {
		t.Fatalf("old origin slot %q was not cleared after base_url origin change", slotA)
	}
	if st.GetHasApiKey() {
		t.Fatalf("new origin should not inherit old origin key: %+v", st)
	}

	// Clear config.
	cleared, err := c.SetTextModel(ctx, &protocol.SetTextModel{Clear: true})
	if err != nil {
		t.Fatalf("SetTextModel clear: %v", err)
	}
	if cleared.GetConfigured() || cleared.GetProvider() != "" {
		t.Fatalf("cleared status = %+v", cleared)
	}

	// Peer callers are refused on all text-model RPCs.
	if err := d.handleGetTextModel(t.Context(), nil, &protocol.Envelope{Id: "1"}, true); err == nil {
		t.Fatal("GetTextModel fromPeer allowed")
	}
	if err := d.handleSetTextModel(t.Context(), nil, &protocol.Envelope{Id: "1"}, true); err == nil {
		t.Fatal("SetTextModel fromPeer allowed")
	}
	if err := d.handleTestTextModel(t.Context(), nil, &protocol.Envelope{Id: "1"}, true); err == nil {
		t.Fatal("TestTextModel fromPeer allowed")
	}
}

func TestOpenSessionAutoTitleAndWorktreeBranchSlug(t *testing.T) {
	var titleCalls, branchCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sys := ""
		if len(body.Messages) > 0 {
			sys = body.Messages[0].Content
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(sys, "git branch slug") {
			branchCalls.Add(1)
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"fix-oauth-refresh"}}]}`))
			return
		}
		titleCalls.Add(1)
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"Fix OAuth token refresh"}}]}`))
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.P2P.Disabled = true
	cfg.Agents = map[string]agentspec.Agent{
		"plain": {Command: []string{"/bin/sh", "-c", "sleep 30"}},
	}
	cfg.TextModel = config.TextModel{
		Provider: textgen.ProviderOpenAICompatible,
		BaseURL:  srv.URL + "/v1",
		Model:    "mini",
	}
	d := New(cfg, nil)
	d.ctx = t.Context()

	// Initialize a git repo for worktree branch slug testing.
	repo := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=t@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hello\n"), 0o644)
	runGit("add", "a.txt")
	runGit("commit", "-q", "-m", "init")

	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:    "plain",
		Project:  repo,
		Prompt:   "Fix OAuth token refresh race condition",
		Worktree: &protocol.Worktree{},
	})
	if err != nil {
		t.Fatalf("openSession: %v", err)
	}
	defer s.Close()

	// Worktree branch should use the LLM-generated slug.
	if gotBranch := s.Info().GetWorktree().GetBranch(); gotBranch != "fix-oauth-refresh" {
		t.Fatalf("worktree branch = %q, want fix-oauth-refresh", gotBranch)
	}

	// Wait for async session auto_title to arrive.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if s.Info().GetAutoTitle() == "Fix OAuth token refresh" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := s.Info().GetAutoTitle(); got != "Fix OAuth token refresh" {
		t.Fatalf("auto_title = %q, want Fix OAuth token refresh", got)
	}

	// ACP SessionInfoUpdate supersedes LLM auto_title, and clearing user Name restores auto_title.
	d.setSessionAutoTitle(s.ID(), "ACP Official Title")
	if got := s.Info().GetAutoTitle(); got != "ACP Official Title" {
		t.Fatalf("auto_title after ACP update = %q, want ACP Official Title", got)
	}
	if _, err := d.renameSession(s.ID(), "User Custom Name"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.renameSession(s.ID(), ""); err != nil {
		t.Fatal(err)
	}
	if got := s.Info().GetAutoTitle(); got != "ACP Official Title" || s.Info().GetName() != "" {
		t.Fatalf("after clearing Name: name=%q auto_title=%q", s.Info().GetName(), got)
	}

	// Peer-originated session MUST NOT spend local text_model key.
	beforeBranch, beforeTitle := branchCalls.Load(), titleCalls.Load()
	peerCtx := withPeer(t.Context(), "remote-peer-id")
	sPeer, err := d.openSession(peerCtx, &protocol.OpenSession{
		Agent:    "plain",
		Project:  repo,
		Prompt:   "Peer task should not use local key",
		Worktree: &protocol.Worktree{},
	})
	if err != nil {
		t.Fatalf("openSession(peer): %v", err)
	}
	defer sPeer.Close()
	time.Sleep(100 * time.Millisecond)
	if branchCalls.Load() != beforeBranch || titleCalls.Load() != beforeTitle {
		t.Fatalf("peer session called text_model! branch=%d->%d title=%d->%d", beforeBranch, branchCalls.Load(), beforeTitle, titleCalls.Load())
	}
}

func TestDaemonGitHostDraftTextAndHotReload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		user := ""
		if len(body.Messages) > 1 {
			user = body.Messages[1].Content
		}
		if strings.Contains(user, "SECRET_MUST_NOT_LEAK") {
			http.Error(w, "secret leaked into prompt!", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body.Messages[0].Content, "pull request") {
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"{\"title\":\"feat: add feature\",\"body\":\"## Summary\\n- Adds feature\"}"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"feat: update handler\n\n- Adds handler logic"}}]}`))
	}))
	defer srv.Close()

	d := meshDaemon(t, "draft")
	cfgPath := filepath.Join(d.dir, "config.json")
	d.FollowAgents(cfgPath)

	// Hot-reload text_model via config.json on disk.
	off := false
	on := true
	rawCfg := d.config()
	rawCfg.TextModel = config.TextModel{
		Provider: textgen.ProviderOpenAICompatible,
		BaseURL:  srv.URL + "/v1",
		Model:    "fast-mini",
		Tasks: config.TextModelTasks{
			CommitMessage: &on,
			PRDescription: &off,
		},
	}
	b, _ := json.MarshalIndent(rawCfg, "", "  ")
	if err := os.WriteFile(cfgPath, append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := d.textModelConfig(); got.Model != "fast-mini" || !got.Tasks.CommitMessageEnabled() || got.Tasks.PRDescriptionEnabled() {
		t.Fatalf("hot-reloaded text_model = %+v", got)
	}
	if snap := d.followedSnapshot(); snap.textModel.Model != "fast-mini" {
		t.Fatalf("followedSnapshot().textModel = %+v", snap.textModel)
	}

	// Build a local git repo with a normal change and a sensitive .env change.
	repo := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=t@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "handler.go"), []byte("package app\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, ".env"), []byte("KEY=old\n"), 0o644)
	runGit("add", ".")
	runGit("commit", "-q", "-m", "chore: init")

	_ = os.WriteFile(filepath.Join(repo, "handler.go"), []byte("package app\nfunc Handle() {}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, ".env"), []byte("KEY=SECRET_MUST_NOT_LEAK\n"), 0o644)

	gh := daemonGitHost{d}
	res, err := gh.DraftText(t.Context(), plugin.GitTarget{Path: repo}, "commit", "")
	if err != nil {
		t.Fatalf("DraftText(commit): %v", err)
	}
	if !res.Available || res.Error != "" || res.Title != "feat: update handler" {
		t.Fatalf("DraftText(commit) = %+v", res)
	}

	// PR drafting is disabled by task toggle -> Available: false.
	prDisabled, err := gh.DraftText(t.Context(), plugin.GitTarget{Path: repo}, "pr", "main")
	if err != nil || prDisabled.Available {
		t.Fatalf("DraftText(pr disabled) = (%+v, %v), want Available=false", prDisabled, err)
	}

	// Enable PR drafting and commit on a feature branch -> succeeds.
	runGit("switch", "-c", "feat-handler")
	runGit("add", "handler.go")
	runGit("commit", "-q", "-m", "feat: add handler")
	if err := d.setTextModelConfig(config.TextModel{
		Provider: textgen.ProviderOpenAICompatible,
		BaseURL:  srv.URL + "/v1",
		Model:    "fast-mini",
	}); err != nil {
		t.Fatal(err)
	}
	prRes, err := gh.DraftText(t.Context(), plugin.GitTarget{Path: repo}, "pr", "main")
	if err != nil {
		t.Fatalf("DraftText(pr): %v", err)
	}
	if !prRes.Available || prRes.Error != "" || prRes.Title != "feat: add feature" || !strings.Contains(prRes.Body, "Adds feature") {
		t.Fatalf("DraftText(pr) = %+v", prRes)
	}
}
