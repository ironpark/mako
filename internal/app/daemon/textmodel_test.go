//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/textgen"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/internal/sys/providervault"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// newLightTextModelDaemon creates an in-process Daemon with its own temp dir,
// file-backed provider vault, and followed config.json — no P2P/IVNP host and
// no plugin runtime — so config/draft tests never flake on mesh/plugin teardown.
func newLightTextModelDaemon(t *testing.T, name string) (*Daemon, string) {
	t.Helper()
	cfg := config.Default()
	cfg.Name = name
	cfg.P2P.Disabled = true
	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = t.TempDir()
	d.ctx = t.Context()
	d.initDecisionStore(d.dir, nil, "test")
	cfgPath := filepath.Join(d.dir, "config.json")
	d.FollowAgents(cfgPath)
	return d, cfgPath
}

// startTextModelSocketDaemon serves local Unix-socket RPCs on a lightweight
// daemon without P2P/IVNP or plugins.
func startTextModelSocketDaemon(t *testing.T, name string) (*Daemon, string) {
	t.Helper()
	d, cfgPath := newLightTextModelDaemon(t, name)
	sockDir, err := os.MkdirTemp("", "mako-tm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "mako.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	d.ln = ln
	d.socket = sockPath
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		<-done
	})
	return d, cfgPath
}

func TestTextModelRPCsAndOriginSlotCleanup(t *testing.T) {
	d, _ := startTextModelSocketDaemon(t, "tm")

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

	d, cfgPath := newLightTextModelDaemon(t, "draft")

	// Hot-reload text_model via config.json on disk (clone before mutating to avoid racing live daemon config).
	off := false
	on := true
	rawCfg := cloneConfig(d.config())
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
	res, err := gh.DraftText(t.Context(), plugin.GitTarget{Path: repo}, plugin.GitDraftRequest{Kind: "commit"})
	if err != nil {
		t.Fatalf("DraftText(commit): %v", err)
	}
	if !res.Available || res.Error != "" || res.Title != "feat: update handler" {
		t.Fatalf("DraftText(commit) = %+v", res)
	}

	// PR drafting is disabled by task toggle -> Available: false.
	prDisabled, err := gh.DraftText(t.Context(), plugin.GitTarget{Path: repo}, plugin.GitDraftRequest{Kind: "pr", Base: "main"})
	if err != nil || prDisabled.Available {
		t.Fatalf("DraftText(pr disabled) = (%+v, %v), want Available=false", prDisabled, err)
	}

	// Enable PR drafting and commit on a feature branch -> succeeds and returns ResolvedBase.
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
	prRes, err := gh.DraftText(t.Context(), plugin.GitTarget{Path: repo}, plugin.GitDraftRequest{Kind: "pr", Base: "main"})
	if err != nil {
		t.Fatalf("DraftText(pr): %v", err)
	}
	if !prRes.Available || prRes.Error != "" || prRes.Title != "feat: add feature" || !strings.Contains(prRes.Body, "Adds feature") || prRes.ResolvedBase != "main" {
		t.Fatalf("DraftText(pr) = %+v", prRes)
	}
}

func TestTextModelOriginIsolationForAPIKeyEnvAndRedactedStatus(t *testing.T) {
	t.Setenv("CUSTOM_ORIGIN_SECRET_ENV", "super-secret-env-key")

	var authA, authB atomic.Value
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authA.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"Endpoint A title"}}]}`))
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authB.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"Endpoint B title"}}]}`))
	}))
	defer srvB.Close()

	d, cfgPath := startTextModelSocketDaemon(t, "origin-env")

	// Save endpoint A with api_key_env in config.json.
	if err := d.setTextModelConfig(config.TextModel{
		Provider:  textgen.ProviderOpenAICompatible,
		BaseURL:   srvA.URL + "/v1",
		Model:     "mini-a",
		APIKeyEnv: "CUSTOM_ORIGIN_SECRET_ENV",
	}); err != nil {
		t.Fatal(err)
	}

	c := dialDaemon(t, d)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Testing the SAME origin sends the saved env key.
	resA, err := c.TestTextModel(ctx, &protocol.TestTextModel{
		Provider: textgen.ProviderOpenAICompatible,
		BaseUrl:  srvA.URL + "/v1",
		Model:    "mini-a",
	})
	if err != nil || !resA.GetOk() {
		t.Fatalf("TestTextModel(A) = (%+v, %v)", resA, err)
	}
	if got, _ := authA.Load().(string); got != "Bearer super-secret-env-key" {
		t.Fatalf("endpoint A auth = %q, want Bearer super-secret-env-key", got)
	}

	// Testing a DIFFERENT unsaved custom origin must NOT send endpoint A's env key!
	resB, err := c.TestTextModel(ctx, &protocol.TestTextModel{
		Provider: textgen.ProviderOpenAICompatible,
		BaseUrl:  srvB.URL + "/v1",
		Model:    "mini-b",
	})
	if err != nil || !resB.GetOk() {
		t.Fatalf("TestTextModel(B) = (%+v, %v)", resB, err)
	}
	if got, _ := authB.Load().(string); got != "" {
		t.Fatalf("endpoint B received leaked env Authorization header %q", got)
	}

	// Hand-edited base_url with userinfo & query must be redacted in GetTextModel status.
	bad := cloneConfig(d.config())
	bad.TextModel = config.TextModel{
		Provider: textgen.ProviderOpenAICompatible,
		BaseURL:  "https://alice:top-secret-pass@api.example.com/v1?api_key=leak-query",
		Model:    "mini",
	}
	raw, _ := json.MarshalIndent(bad, "", "  ")
	if err := os.WriteFile(cfgPath, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := c.GetTextModel(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(st.GetBaseUrl(), "top-secret-pass") || strings.Contains(st.GetBaseUrl(), "leak-query") {
		t.Fatalf("status leaked credentials in base_url: %q", st.GetBaseUrl())
	}
	if st.GetConfigured() || st.GetWarning() == "" {
		t.Fatalf("expected unconfigured with warning for invalid base_url, got %+v", st)
	}
}

type mockKeychain struct {
	mu      sync.Mutex
	entries map[string]string
	setErr  error
	delErr  error
}

func (m *mockKeychain) Name() string { return "mock-keychain" }

func (m *mockKeychain) Get(service, account string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.entries[service+"\x00"+account]
	if !ok {
		return "", keychain.ErrNotFound
	}
	return v, nil
}

func (m *mockKeychain) Set(service, account, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.setErr != nil {
		return m.setErr
	}
	if m.entries == nil {
		m.entries = map[string]string{}
	}
	m.entries[service+"\x00"+account] = value
	return nil
}

func (m *mockKeychain) Delete(service, account string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.delErr != nil {
		return m.delErr
	}
	delete(m.entries, service+"\x00"+account)
	return nil
}

func TestSetTextModelAtomicVaultAndConfigRollback(t *testing.T) {
	d, cfgPath := startTextModelSocketDaemon(t, "atomic-tm")

	kc := &mockKeychain{}
	d.decisionsMu.Lock()
	d.vault = providervault.New(d.dir, kc, "")
	d.decisionsMu.Unlock()

	c := dialDaemon(t, d)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Seed endpoint A with key-a.
	_, err := c.SetTextModel(ctx, &protocol.SetTextModel{
		Provider: textgen.ProviderOpenAICompatible,
		BaseUrl:  "http://127.0.0.1:18081/v1",
		Model:    "m-a",
		ApiKey:   "key-a",
	})
	if err != nil {
		t.Fatalf("seed SetTextModel: %v", err)
	}
	slotA, _ := providervault.CustomSlot("http://127.0.0.1:18081/v1")
	slotB, _ := providervault.CustomSlot("http://127.0.0.1:18082/v1")

	// 1. Keychain Set failure must leave config and old key untouched.
	kc.mu.Lock()
	kc.setErr = errors.New("keychain locked")
	kc.mu.Unlock()
	if _, err := c.SetTextModel(ctx, &protocol.SetTextModel{
		Provider: textgen.ProviderOpenAICompatible,
		BaseUrl:  "http://127.0.0.1:18082/v1",
		Model:    "m-b",
		ApiKey:   "key-b",
	}); err == nil {
		t.Fatal("expected error on keychain Set failure")
	}
	if got := d.textModelConfig(); got.Model != "m-a" || got.BaseURL != "http://127.0.0.1:18081/v1" {
		t.Fatalf("config mutated after keychain failure: %+v", got)
	}
	if !d.providerVault().Has(slotA) {
		t.Fatal("old slotA was deleted despite keychain failure")
	}
	kc.mu.Lock()
	kc.setErr = nil
	kc.mu.Unlock()

	// 2. Config save failure must roll back the newly written vault key and preserve old slotA.
	// Corrupt config.json so updateConfigFile fails cleanly on parse without overwriting.
	origBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("{corrupt json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SetTextModel(ctx, &protocol.SetTextModel{
		Provider: textgen.ProviderOpenAICompatible,
		BaseUrl:  "http://127.0.0.1:18082/v1",
		Model:    "m-b",
		ApiKey:   "key-b",
	}); err == nil {
		t.Fatal("expected error when config.json is corrupt")
	}
	if d.providerVault().Has(slotB) {
		t.Fatal("new slotB was NOT rolled back after config save failure")
	}
	if !d.providerVault().Has(slotA) {
		t.Fatal("old slotA was deleted before config save succeeded")
	}
	// Restore valid config.json.
	if err := os.WriteFile(cfgPath, origBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Old-slot cleanup failure after config save surfaces an error cleanly.
	kc.mu.Lock()
	kc.delErr = errors.New("delete failed")
	kc.mu.Unlock()
	if _, err := c.SetTextModel(ctx, &protocol.SetTextModel{
		Provider: textgen.ProviderOpenAICompatible,
		BaseUrl:  "http://127.0.0.1:18082/v1",
		Model:    "m-b",
		ApiKey:   "key-b",
	}); err == nil || !strings.Contains(err.Error(), "previous endpoint API key") {
		t.Fatalf("expected surfaced cleanup error, got %v", err)
	}
	kc.mu.Lock()
	kc.delErr = nil
	kc.mu.Unlock()

	// 4. Overlapping SetTextModel calls serialize without race or corruption.
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _ = c.SetTextModel(ctx, &protocol.SetTextModel{
				Provider: textgen.ProviderOllama,
				Model:    "llama3.2",
				BaseUrl:  "http://127.0.0.1:11434",
			})
			_ = i
		}(i)
	}
	wg.Wait()
	if got := d.textModelConfig(); got.Provider != textgen.ProviderOllama || got.Model != "llama3.2" {
		t.Fatalf("post-concurrent SetTextModel config = %+v", got)
	}
}

func TestDaemonHotReloadMalformedTextModelAndDiskRemoval(t *testing.T) {
	d, cfgPath := newLightTextModelDaemon(t, "reload-tm")

	// Start with a valid text_model and api_key_env.
	if err := d.setTextModelConfig(config.TextModel{
		Provider:  textgen.ProviderOpenAI,
		Model:     "gpt-5-nano",
		APIKeyEnv: "OPENAI_API_KEY",
	}); err != nil {
		t.Fatal(err)
	}

	// Write a config.json with a structurally malformed text_model but valid decision section.
	malformed := `{
  "node_id": "` + d.config().NodeID + `",
  "name": "` + d.config().Name + `",
  "decision": { "provider": "openai", "model": "gpt-4o-mini" },
  "text_model": { "provider": 12345 }
}
`
	if err := os.WriteFile(cfgPath, []byte(malformed), 0o600); err != nil {
		t.Fatal(err)
	}

	// Reload must disable text_model (NOT keep stale gpt-5-nano) while preserving ordinary decision config!
	if _, ok := d.activeTextModel(); ok {
		t.Fatal("expected activeTextModel() to be false after malformed text_model reload")
	}
	st := d.textModelStatus()
	if st.GetConfigured() || st.GetWarning() == "" {
		t.Fatalf("expected unconfigured status with warning on malformed text_model, got %+v", st)
	}
	if gotDec := d.decisionConfig(); gotDec.Model != "gpt-4o-mini" {
		t.Fatalf("ordinary decision config lost on malformed text_model reload: %+v", gotDec)
	}

	readDiskCfg := func(t *testing.T) *config.Config {
		t.Helper()
		b, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		c := config.Default()
		if err := json.Unmarshal(b, c); err != nil {
			t.Fatal(err)
		}
		return c
	}

	// Remove one nested field (api_key_env) on disk, then save decision -> api_key_env must NOT resurrect (#18).
	if err := d.setTextModelConfig(config.TextModel{
		Provider:  textgen.ProviderOpenAI,
		Model:     "gpt-5-nano",
		APIKeyEnv: "CUSTOM_KEY_ENV",
	}); err != nil {
		t.Fatal(err)
	}
	withoutEnv := `{
  "node_id": "` + d.config().NodeID + `",
  "name": "` + d.config().Name + `",
  "text_model": { "provider": "openai", "model": "gpt-5-nano" }
}
`
	if err := os.WriteFile(cfgPath, []byte(withoutEnv), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.setDecisionConfig(config.Decision{Provider: "openai", Model: "gpt-4o-mini"}); err != nil {
		t.Fatal(err)
	}
	reloaded := readDiskCfg(t)
	if reloaded.TextModel.APIKeyEnv != "" {
		t.Fatalf("removed api_key_env was resurrected on disk merge: %q", reloaded.TextModel.APIKeyEnv)
	}

	// Remove the entire text_model section on disk, then save decision -> text_model must NOT resurrect (#18).
	withoutTM := `{
  "node_id": "` + d.config().NodeID + `",
  "name": "` + d.config().Name + `"
}
`
	if err := os.WriteFile(cfgPath, []byte(withoutTM), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.setDecisionConfig(config.Decision{Provider: "openai", Model: "gpt-5-mini"}); err != nil {
		t.Fatal(err)
	}
	reloaded = readDiskCfg(t)
	if !textgen.IsEmpty(reloaded.TextModel) {
		t.Fatalf("removed text_model section was resurrected on disk merge: %+v", reloaded.TextModel)
	}
}

func TestDaemonGitHostDraftTextSubfolderScope(t *testing.T) {
	var lastPrompt atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Messages) > 1 {
			lastPrompt.Store(body.Messages[1].Content)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"feat(pkg): update pkg"}}]}`))
	}))
	defer srv.Close()

	d, _ := newLightTextModelDaemon(t, "subdir-draft")
	if err := d.setTextModelConfig(config.TextModel{
		Provider: textgen.ProviderOpenAICompatible,
		BaseURL:  srv.URL + "/v1",
		Model:    "fast-mini",
	}); err != nil {
		t.Fatal(err)
	}

	repo := t.TempDir()
	pkgDir := filepath.Join(repo, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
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
	_ = os.WriteFile(filepath.Join(repo, "root-secret.txt"), []byte("v1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(pkgDir, "lib.go"), []byte("package pkg\n"), 0o644)
	runGit("add", ".")
	runGit("commit", "-q", "-m", "init")

	_ = os.WriteFile(filepath.Join(repo, "root-secret.txt"), []byte("ROOT_OUTSIDE_SUBFOLDER\n"), 0o644)
	_ = os.WriteFile(filepath.Join(pkgDir, "lib.go"), []byte("package pkg\nfunc Work() {}\n"), 0o644)

	// Target only pkgDir (repo root is NOT registered as a project/session, so Allowed(repo) is false).
	gh := daemonGitHost{d}
	res, err := gh.DraftText(t.Context(), plugin.GitTarget{Path: pkgDir}, plugin.GitDraftRequest{Kind: "commit"})
	if err != nil {
		t.Fatalf("DraftText(pkgDir): %v", err)
	}
	if !res.Available || res.Error != "" {
		t.Fatalf("DraftText(pkgDir) = %+v", res)
	}
	prompt, _ := lastPrompt.Load().(string)
	if !strings.Contains(prompt, "pkg/lib.go") {
		t.Fatalf("expected pkg/lib.go in prompt, got:\n%s", prompt)
	}
	if strings.Contains(prompt, "ROOT_OUTSIDE_SUBFOLDER") || strings.Contains(prompt, "root-secret.txt") {
		t.Fatalf("subfolder DraftText leaked parent repo changes:\n%s", prompt)
	}

	// Explicitly requesting a path outside pkgDir must be refused.
	badRes, err := gh.DraftText(t.Context(), plugin.GitTarget{Path: pkgDir}, plugin.GitDraftRequest{
		Kind:  "commit",
		Paths: []string{"root-secret.txt"},
	})
	if err != nil {
		t.Fatalf("DraftText outside path err: %v", err)
	}
	if badRes.Error == "" || !strings.Contains(badRes.Error, "outside") {
		t.Fatalf("expected outside target folder error, got %+v", badRes)
	}
}
