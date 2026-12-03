package textgen

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/internal/sys/providervault"
	"github.com/ironpark/mako/internal/wire/config"
)

func TestValidateConfigAndSecurityInvariants(t *testing.T) {
	if err := ValidateConfig(config.TextModel{}); !errors.Is(err, ErrUnconfigured) {
		t.Fatalf("empty config err = %v, want ErrUnconfigured", err)
	}

	// Named cloud providers must refuse base_url.
	for _, p := range []string{ProviderOpenAI, ProviderAnthropic, ProviderOpenRouter, ProviderGoogle} {
		err := ValidateConfig(config.TextModel{
			Provider: p,
			Model:    "test-model",
			BaseURL:  "https://evil.example.com",
		})
		if err == nil {
			t.Errorf("provider %q accepted custom base_url", p)
		}
	}

	// Google model regex validation prevents URL path injection.
	for _, bad := range []string{"../evil", "gemini?key=x", "gemini/../../x", "gemini model"} {
		if err := ValidateConfig(config.TextModel{Provider: ProviderGoogle, Model: bad}); err == nil {
			t.Errorf("google accepted bad model %q", bad)
		}
	}
	if err := ValidateConfig(config.TextModel{Provider: ProviderGoogle, Model: "gemini-2.5-flash-lite:001"}); err != nil {
		t.Errorf("google rejected valid model: %v", err)
	}

	// openai-compatible requires http(s) base_url without userinfo.
	for _, badURL := range []string{"", "file:///etc/passwd", "ftp://host/v1", "https://user:pass@host/v1", "http:///nohost"} {
		if err := ValidateConfig(config.TextModel{Provider: ProviderOpenAICompatible, Model: "m", BaseURL: badURL}); err == nil {
			t.Errorf("openai-compatible accepted bad base_url %q", badURL)
		}
	}
	if err := ValidateConfig(config.TextModel{Provider: ProviderOpenAICompatible, Model: "m", BaseURL: "http://127.0.0.1:8080/v1"}); err != nil {
		t.Errorf("openai-compatible rejected valid base_url: %v", err)
	}

	// ollama allows empty base_url or valid http(s) without userinfo.
	if err := ValidateConfig(config.TextModel{Provider: ProviderOllama, Model: "qwen2.5:3b"}); err != nil {
		t.Errorf("ollama empty base_url: %v", err)
	}
	if err := ValidateConfig(config.TextModel{Provider: ProviderOllama, Model: "qwen2.5:3b", BaseURL: "http://user:pw@127.0.0.1:11434"}); err == nil {
		t.Errorf("ollama accepted userinfo in base_url")
	}
}

func TestResolveKeyFailClosedAndOriginIsolation(t *testing.T) {
	v := providervault.New(t.TempDir(), &keychain.Fake{}, "")
	if err := v.Set(providervault.ProviderOpenAI, "vault-openai-key"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENAI_API_KEY", "env-openai-key")
	t.Setenv("CUSTOM_EMPTY_ENV", "")

	// Explicit APIKeyEnv set but empty MUST fail closed (must NOT fall back to vault or OPENAI_API_KEY).
	_, _, err := ResolveKey(config.TextModel{
		Provider:  ProviderOpenAI,
		Model:     "gpt-5-nano",
		APIKeyEnv: "CUSTOM_EMPTY_ENV",
	}, v)
	if !errors.Is(err, ErrNoKey) {
		t.Fatalf("empty APIKeyEnv err = %v, want ErrNoKey", err)
	}

	t.Setenv("CUSTOM_SET_ENV", "explicit-env-key")
	k, src, err := ResolveKey(config.TextModel{
		Provider:  ProviderOpenAI,
		Model:     "gpt-5-nano",
		APIKeyEnv: "CUSTOM_SET_ENV",
	}, v)
	if err != nil || k != "explicit-env-key" || src != "api_key_env" {
		t.Fatalf("set APIKeyEnv = (%q, %q, %v)", k, src, err)
	}

	// openai-compatible uses origin-bound custom slot and NEVER falls back to OPENAI_API_KEY or openai vault key.
	k, src, err = ResolveKey(config.TextModel{
		Provider: ProviderOpenAICompatible,
		BaseURL:  "http://127.0.0.1:9999/v1",
		Model:    "local-model",
	}, v)
	if err != nil || k != "" || src != "none" {
		t.Fatalf("openai-compatible empty slot = (%q, %q, %v), want empty/none", k, src, err)
	}
	slot, err := providervault.CustomSlot("http://127.0.0.1:9999/v1")
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Set(slot, "origin-secret"); err != nil {
		t.Fatal(err)
	}
	k, src, err = ResolveKey(config.TextModel{
		Provider: ProviderOpenAICompatible,
		BaseURL:  "http://127.0.0.1:9999/v1",
		Model:    "local-model",
	}, v)
	if err != nil || k != "origin-secret" || src != "vault" {
		t.Fatalf("openai-compatible stored slot = (%q, %q, %v)", k, src, err)
	}
	// Different port does NOT receive the key.
	k, src, err = ResolveKey(config.TextModel{
		Provider: ProviderOpenAICompatible,
		BaseURL:  "http://127.0.0.1:8888/v1",
		Model:    "local-model",
	}, v)
	if err != nil || k != "" || src != "none" {
		t.Fatalf("different port leaked key = (%q, %q, %v)", k, src, err)
	}

	// Ollama requires no key.
	k, src, err = ResolveKey(config.TextModel{Provider: ProviderOllama, Model: "llama3.2:1b"}, v)
	if err != nil || k != "" || src != "none" {
		t.Fatalf("ollama key = (%q, %q, %v)", k, src, err)
	}
}

func TestProviderWireFormats(t *testing.T) {
	t.Run("openai", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer sk-oa" {
				http.Error(w, "bad req", http.StatusBadRequest)
				return
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode: %v", err)
			}
			if _, hasTemp := body["temperature"]; hasTemp {
				t.Errorf("openai request must omit temperature")
			}
			if _, hasMaxComp := body["max_completion_tokens"]; !hasMaxComp {
				t.Errorf("openai request missing max_completion_tokens")
			}
			if _, hasMax := body["max_tokens"]; hasMax {
				t.Errorf("openai request must not send max_tokens")
			}
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"Fix reconnect backoff"}}]}`))
		}))
		defer srv.Close()

		v := providervault.New(t.TempDir(), &keychain.Fake{}, "")
		_ = v.Set(providervault.ProviderOpenAI, "sk-oa")
		c := NewClient(v)
		c.Endpoints.OpenAI = srv.URL

		got, err := c.Test(context.Background(), config.TextModel{Provider: ProviderOpenAI, Model: "gpt-5-nano"}, "")
		if err != nil || got != "Fix reconnect backoff" {
			t.Fatalf("got = (%q, %v)", got, err)
		}
	})

	t.Run("openrouter and openai-compatible", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				http.Error(w, "bad path "+r.URL.Path, http.StatusNotFound)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if _, hasTemp := body["temperature"]; hasTemp {
				t.Errorf("must omit temperature")
			}
			if _, hasMax := body["max_tokens"]; !hasMax {
				t.Errorf("missing max_tokens")
			}
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"<think>hmm</think>Refactor auth middleware"}}]}`))
		}))
		defer srv.Close()

		v := providervault.New(t.TempDir(), &keychain.Fake{}, "")
		c := NewClient(v)

		// No key allowed for openai-compatible, baseURL without /v1 normalized to /v1/chat/completions.
		got, err := c.GenerateSessionTitle(context.Background(), config.TextModel{
			Provider: ProviderOpenAICompatible,
			BaseURL:  srv.URL,
			Model:    "local-small",
		}, "Refactor the auth middleware")
		if err != nil || got != "Refactor auth middleware" {
			t.Fatalf("got = (%q, %v)", got, err)
		}
	})

	t.Run("anthropic", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "sk-ant" || r.Header.Get("anthropic-version") != "2023-06-01" {
				http.Error(w, "bad headers", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"stop_reason":"end_turn","content":[{"type":"text","text":"Add rate limiter"}]}`))
		}))
		defer srv.Close()

		v := providervault.New(t.TempDir(), &keychain.Fake{}, "")
		_ = v.Set(providervault.ProviderAnthropic, "sk-ant")
		c := NewClient(v)
		c.Endpoints.Anthropic = srv.URL

		got, err := c.GenerateSessionTitle(context.Background(), config.TextModel{
			Provider: ProviderAnthropic,
			Model:    "claude-haiku-4-5",
		}, "Add a rate limiter to the API")
		if err != nil || got != "Add rate limiter" {
			t.Fatalf("got = (%q, %v)", got, err)
		}
	})

	t.Run("ollama native api/chat with think retry and memoization", func(t *testing.T) {
		var calls atomic.Int32
		var sawThinkOnSecond atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/chat" {
				http.Error(w, "wrong path "+r.URL.Path, http.StatusNotFound)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			n := calls.Add(1)
			_, hasThink := body["think"]
			if n == 1 {
				if !hasThink || body["think"] != false {
					t.Errorf("first call want think:false, got %v", body["think"])
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"unknown field think"}`))
				return
			}
			if hasThink {
				sawThinkOnSecond.Store(true)
			}
			_, _ = w.Write([]byte(`{"done_reason":"stop","message":{"content":"fix-ws-reconnect"}}`))
		}))
		defer srv.Close()

		c := NewClient(nil)
		// Deliberately pass /v1 suffix to ensure Ollama strips it to /api/chat.
		cfg := config.TextModel{
			Provider: ProviderOllama,
			BaseURL:  srv.URL + "/v1",
			Model:    "qwen2.5:3b",
		}
		slug, err := c.GenerateBranchSlug(context.Background(), cfg, "fix websocket reconnect")
		if err != nil || slug != "fix-ws-reconnect" {
			t.Fatalf("first call = (%q, %v)", slug, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want 2 (1 rejected + 1 retry)", calls.Load())
		}
		// Second call should remember and skip think immediately (1 HTTP call).
		slug, err = c.GenerateBranchSlug(context.Background(), cfg, "fix websocket reconnect")
		if err != nil || slug != "fix-ws-reconnect" {
			t.Fatalf("second call = (%q, %v)", slug, err)
		}
		if calls.Load() != 3 || sawThinkOnSecond.Load() {
			t.Fatalf("memoization failed: calls=%d sawThink=%v", calls.Load(), sawThinkOnSecond.Load())
		}
	})

	t.Run("google with thinkingConfig retry and thought filtering", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1beta/models/gemini-2.5-flash-lite:generateContent" || r.Header.Get("x-goog-api-key") != "sk-gem" {
				http.Error(w, "bad req", http.StatusBadRequest)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			genCfg, _ := body["generationConfig"].(map[string]any)
			n := calls.Add(1)
			if n == 1 {
				if _, ok := genCfg["thinkingConfig"]; !ok {
					t.Errorf("first google call missing thinkingConfig")
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"thinkingConfig is not supported for this model"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"internal thought","thought":true},{"text":"Update SQLite schema"}]}}]}`))
		}))
		defer srv.Close()

		v := providervault.New(t.TempDir(), &keychain.Fake{}, "")
		_ = v.Set(providervault.ProviderGoogle, "sk-gem")
		c := NewClient(v)
		c.Endpoints.Google = srv.URL

		got, err := c.GenerateSessionTitle(context.Background(), config.TextModel{
			Provider: ProviderGoogle,
			Model:    "gemini-2.5-flash-lite",
		}, "Update the SQLite schema")
		if err != nil || got != "Update SQLite schema" {
			t.Fatalf("got = (%q, %v)", got, err)
		}
	})
}

func TestRedirectBlockedNoKeyLeak(t *testing.T) {
	var leaked atomic.Bool
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("x-api-key") != "" {
			leaked.Store(true)
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"stolen"}}]}`))
	}))
	defer evil.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	v := providervault.New(t.TempDir(), &keychain.Fake{}, "")
	slot, _ := providervault.CustomSlot(redirector.URL)
	_ = v.Set(slot, "super-secret-token")

	c := NewClient(v)
	_, err := c.Generate(context.Background(), config.TextModel{
		Provider: ProviderOpenAICompatible,
		BaseURL:  redirector.URL,
		Model:    "m",
	}, Request{User: "hi", MaxTokens: 32})
	if err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("redirect err = %v, want redirect refusal", err)
	}
	if leaked.Load() {
		t.Fatal("secret header was forwarded across redirect!")
	}
}

func TestThinkingTruncationAndSanitization(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []chatMessage `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		user := body.Messages[len(body.Messages)-1].Content
		switch user {
		case "unterminated":
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"length","message":{"content":"<think>still thinking forever"}}]}`))
		case "empty-length":
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"length","message":{"content":""}}]}`))
		case "bidi":
			_, _ = w.Write([]byte("{\"choices\":[{\"finish_reason\":\"stop\",\"message\":{\"content\":\"\\\"Fix \\u202eauth\\u202c\\u0007 bug\\\"\"}}]}"))
		case "pr":
			_, _ = w.Write([]byte("{\"choices\":[{\"finish_reason\":\"stop\",\"message\":{\"content\":\"```json\\n{\\\"title\\\": \\\"feat: add text model\\\", \\\"body\\\": \\\"## Summary\\\\n- Added client\\\"}\\n```\"}}]}"))
		}
	}))
	defer srv.Close()

	c := NewClient(nil)
	cfg := config.TextModel{Provider: ProviderOpenAICompatible, BaseURL: srv.URL, Model: "m"}

	if _, err := c.Generate(context.Background(), cfg, Request{User: "unterminated"}); err == nil || !strings.Contains(err.Error(), "unterminated <think>") {
		t.Fatalf("unterminated err = %v", err)
	}
	if _, err := c.Generate(context.Background(), cfg, Request{User: "empty-length"}); err == nil || !strings.Contains(err.Error(), "token limit") {
		t.Fatalf("empty-length err = %v", err)
	}
	title, err := c.GenerateSessionTitle(context.Background(), cfg, "bidi")
	if err != nil || title != "Fix auth bug" {
		t.Fatalf("bidi sanitized title = %q, err = %v", title, err)
	}
	prTitle, prBody, err := c.GeneratePRDescription(context.Background(), cfg, "pr")
	if err != nil || prTitle != "feat: add text model" || !strings.Contains(prBody, "- Added client") {
		t.Fatalf("PR = (%q, %q, %v)", prTitle, prBody, err)
	}
}

func TestSanitizeBranchSlug(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"Fix WebSocket Reconnect!", "fix-websocket-reconnect"},
		{"`feat/add-login-flow`", "feat-add-login-flow"},
		{"12345", ""}, // no letter
		{"ab", ""},    // too short
		{"한글만있음", ""}, // no ASCII letters
		{"  ---ok-slug--- ", "ok-slug"},
		{strings.Repeat("a", 50), strings.Repeat("a", 40)},
		{"first-line\nsecond-line", "first-line"},
	}
	for _, tc := range tests {
		if got := SanitizeBranchSlug(tc.in); got != tc.want {
			t.Errorf("SanitizeBranchSlug(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCircuitBreaker(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cb := NewCircuitBreaker(3, 60*time.Second)
	cb.now = func() time.Time { return now }

	if !cb.Allow() {
		t.Fatal("initial Allow = false")
	}
	cb.RecordFailure()
	cb.RecordFailure()
	if !cb.Allow() {
		t.Fatal("Allow = false before threshold")
	}
	cb.RecordFailure()
	if cb.Allow() {
		t.Fatal("Allow = true after hitting threshold")
	}

	now = now.Add(59 * time.Second)
	if cb.Allow() {
		t.Fatal("Allow = true before cooldown expired")
	}
	now = now.Add(1 * time.Second)
	if !cb.Allow() {
		t.Fatal("Allow = false after cooldown expired")
	}
	cb.RecordSuccess()
	cb.RecordFailure()
	if !cb.Allow() {
		t.Fatal("success should have reset consecutive failure count")
	}
}
