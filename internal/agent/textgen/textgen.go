// Package textgen implements a lightweight, stdlib-only HTTP text-generation
// client for node-local housekeeping tasks (session titles, worktree branch
// slugs, commit messages, and PR descriptions).
package textgen

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/sys/providervault"
	"github.com/ironpark/mako/internal/wire/config"
)

const (
	ProviderOpenAI           = "openai"
	ProviderOpenAICompatible = "openai-compatible"
	ProviderAnthropic        = "anthropic"
	ProviderOpenRouter       = "openrouter"
	ProviderGoogle           = "google"
	ProviderOllama           = "ollama"

	DefaultOllamaBaseURL     = "http://127.0.0.1:11434"
	DefaultOpenAIBaseURL     = "https://api.openai.com"
	DefaultAnthropicBaseURL  = "https://api.anthropic.com"
	DefaultOpenRouterBaseURL = "https://openrouter.ai/api/v1"
	DefaultGoogleBaseURL     = "https://generativelanguage.googleapis.com"

	MaxTokensTitle  = 256
	MaxTokensBranch = 256
	MaxTokensCommit = 512
	MaxTokensPR     = 1024

	TimeoutSessionTitle = 10 * time.Second
	TimeoutBranchName   = 2500 * time.Millisecond
	TimeoutDraft        = 20 * time.Second

	MaxPromptClipBytes  = 2048
	maxResponseBytes    = 1 << 20 // 1 MiB
	maxTitleRunes       = 60
	maxCommitTitleRunes = 72
	maxPRTitleRunes     = 120
	minSlugLen          = 3
	maxSlugLen          = 40
)

// Providers lists all supported lightweight text model providers in display order.
var Providers = []string{
	ProviderOpenAI,
	ProviderAnthropic,
	ProviderOpenRouter,
	ProviderGoogle,
	ProviderOllama,
	ProviderOpenAICompatible,
}

var (
	// ErrUnconfigured is returned when text_model has no provider/model configured.
	ErrUnconfigured = errors.New("lightweight text model is not configured")
	// ErrNoKey is returned when a required provider API key is missing.
	ErrNoKey = errors.New("API key is not configured for the lightweight text model")
	// ErrEmptyOutput is returned when the model produced no usable content.
	ErrEmptyOutput = errors.New("model returned empty output")

	googleModelRe = regexp.MustCompile(`^[a-zA-Z0-9._:-]+$`)
	envVarNameRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// NormalizeProvider maps provider names/aliases to their canonical ID,
// returning "" if unsupported.
func NormalizeProvider(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "openai":
		return ProviderOpenAI
	case "openai-compatible", "openai_compatible":
		return ProviderOpenAICompatible
	case "anthropic":
		return ProviderAnthropic
	case "openrouter":
		return ProviderOpenRouter
	case "google", "gemini":
		return ProviderGoogle
	case "ollama":
		return ProviderOllama
	}
	return ""
}

// IsNamedCloudProvider reports whether provider is one of the fixed-endpoint
// cloud providers that refuse custom base_url overrides.
func IsNamedCloudProvider(provider string) bool {
	switch NormalizeProvider(provider) {
	case ProviderOpenAI, ProviderAnthropic, ProviderOpenRouter, ProviderGoogle:
		return true
	}
	return false
}

// SameOrigin reports whether a and b target the same canonical provider and
// endpoint origin (provider, scheme, host, port). Used to bind APIKeyEnv and
// credentials strictly to their configured endpoint.
func SameOrigin(a, b config.TextModel) bool {
	pa := NormalizeProvider(a.Provider)
	pb := NormalizeProvider(b.Provider)
	if pa == "" || pa != pb {
		return false
	}
	switch pa {
	case ProviderOpenAICompatible:
		sa, ha, portA, errA := providervault.CanonicalOrigin(a.BaseURL)
		sb, hb, portB, errB := providervault.CanonicalOrigin(b.BaseURL)
		return errA == nil && errB == nil && sa == sb && ha == hb && portA == portB
	case ProviderOllama:
		baseA := strings.TrimSpace(a.BaseURL)
		if baseA == "" {
			baseA = DefaultOllamaBaseURL
		}
		baseB := strings.TrimSpace(b.BaseURL)
		if baseB == "" {
			baseB = DefaultOllamaBaseURL
		}
		sa, ha, portA, errA := providervault.CanonicalOrigin(baseA)
		sb, hb, portB, errB := providervault.CanonicalOrigin(baseB)
		return errA == nil && errB == nil && sa == sb && ha == hb && portA == portB
	default:
		return true
	}
}

// RedactBaseURL strips any userinfo, query string, and fragment from a URL so
// diagnostics and status snapshots never disclose embedded credentials.
func RedactBaseURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<invalid URL>"
	}
	clean := url.URL{
		Scheme: strings.ToLower(u.Scheme),
		Host:   u.Host,
		Path:   u.Path,
	}
	return clean.String()
}

// IsEmpty reports whether cfg has no text model fields set and no decode error.
func IsEmpty(cfg config.TextModel) bool {
	return cfg.DecodeError() == "" &&
		strings.TrimSpace(cfg.Provider) == "" &&
		strings.TrimSpace(cfg.BaseURL) == "" &&
		strings.TrimSpace(cfg.Model) == "" &&
		strings.TrimSpace(cfg.APIKeyEnv) == ""
}

// ValidateConfig checks cfg for structural and security validity.
// Returns ErrUnconfigured when cfg is completely empty.
func ValidateConfig(cfg config.TextModel) error {
	if derr := cfg.DecodeError(); derr != "" {
		return errors.New(derr)
	}
	if IsEmpty(cfg) {
		return ErrUnconfigured
	}
	p := NormalizeProvider(cfg.Provider)
	if p == "" {
		return fmt.Errorf("unsupported text_model provider %q", cfg.Provider)
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return fmt.Errorf("text_model.model is required for provider %q", p)
	}
	if p == ProviderGoogle && !googleModelRe.MatchString(model) {
		return fmt.Errorf("invalid Google model name %q", model)
	}
	baseURL := strings.TrimSpace(cfg.BaseURL)
	switch p {
	case ProviderOpenAI, ProviderAnthropic, ProviderOpenRouter, ProviderGoogle:
		if baseURL != "" {
			return fmt.Errorf("text_model.base_url is not allowed for provider %q (use openai-compatible for custom endpoints)", p)
		}
	case ProviderOpenAICompatible:
		if baseURL == "" {
			return errors.New("text_model.base_url is required for provider \"openai-compatible\"")
		}
		if err := validateBaseURL(baseURL); err != nil {
			return err
		}
	case ProviderOllama:
		if baseURL != "" {
			if err := validateBaseURL(baseURL); err != nil {
				return err
			}
		}
	}
	if envName := strings.TrimSpace(cfg.APIKeyEnv); envName != "" {
		if !envVarNameRe.MatchString(envName) {
			return fmt.Errorf("invalid text_model.api_key_env %q", envName)
		}
	}
	return nil
}

func validateBaseURL(raw string) error {
	_, _, _, err := providervault.CanonicalOrigin(raw)
	return err
}

// VaultSlot returns the providervault slot name for cfg, or "" when none applies
// (such as ollama or invalid config).
func VaultSlot(cfg config.TextModel) (string, error) {
	p := NormalizeProvider(cfg.Provider)
	switch p {
	case ProviderOpenAI, ProviderAnthropic, ProviderOpenRouter, ProviderGoogle:
		return p, nil
	case ProviderOpenAICompatible:
		return providervault.CustomSlot(cfg.BaseURL)
	case ProviderOllama:
		return "", nil
	default:
		return "", fmt.Errorf("unsupported provider %q", cfg.Provider)
	}
}

// ResolveKey resolves the API key for cfg without a context deadline.
func ResolveKey(cfg config.TextModel, vault *providervault.Vault) (key, source string, err error) {
	return ResolveKeyContext(context.Background(), cfg, vault)
}

// ResolveKeyContext resolves the API key for cfg respecting ctx cancellation
// (so a slow or locked system keychain never exceeds caller deadlines):
//  1. If cfg.APIKeyEnv is set, read os.Getenv(cfg.APIKeyEnv) and fail closed if empty.
//  2. Otherwise consult vault (and named-provider env fallback via vault).
//  3. Empty key is allowed ONLY for ollama and openai-compatible.
func ResolveKeyContext(ctx context.Context, cfg config.TextModel, vault *providervault.Vault) (key, source string, err error) {
	if err := ValidateConfig(cfg); err != nil {
		return "", "", err
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	p := NormalizeProvider(cfg.Provider)
	if envName := strings.TrimSpace(cfg.APIKeyEnv); envName != "" {
		v := strings.TrimSpace(os.Getenv(envName))
		if v == "" {
			return "", "api_key_env", fmt.Errorf("%w: environment variable %s is empty or unset", ErrNoKey, envName)
		}
		return v, "api_key_env", nil
	}
	switch p {
	case ProviderOllama:
		return "", "none", nil
	case ProviderOpenAICompatible:
		slot, err := providervault.CustomSlot(cfg.BaseURL)
		if err != nil {
			return "", "", err
		}
		if vault == nil {
			return "", "none", nil
		}
		val, ok, err := vaultLookupWithContext(ctx, func() (string, string, error) {
			v, exists, e := vault.Get(slot)
			if !exists {
				return "", "none", e
			}
			return v, "vault", e
		})
		if err != nil {
			return "", "", err
		}
		if ok == "vault" && val != "" {
			return val, "vault", nil
		}
		return "", "none", nil
	default:
		if vault != nil {
			val, src, err := vaultLookupWithContext(ctx, func() (string, string, error) {
				return vault.ResolveKey(p)
			})
			if err != nil {
				return "", "", err
			}
			if val != "" {
				return val, src, nil
			}
		} else if val, ok := providervault.EnvKey(p); ok {
			return val, "env", nil
		}
		return "", "", fmt.Errorf("%w for provider %q", ErrNoKey, p)
	}
}

func vaultLookupWithContext(ctx context.Context, fn func() (string, string, error)) (string, string, error) {
	if ctx.Done() == nil {
		return fn()
	}
	type res struct {
		key string
		src string
		err error
	}
	ch := make(chan res, 1)
	go func() {
		k, s, e := fn()
		ch <- res{key: k, src: s, err: e}
	}()
	select {
	case r := <-ch:
		return r.key, r.src, r.err
	case <-ctx.Done():
		return "", "", fmt.Errorf("provider key lookup timed out: %w", ctx.Err())
	}
}

// Endpoints holds fixed cloud provider base URLs, overridable only in tests.
type Endpoints struct {
	OpenAI     string
	Anthropic  string
	OpenRouter string
	Google     string
}

func defaultEndpoints() Endpoints {
	return Endpoints{
		OpenAI:     DefaultOpenAIBaseURL,
		Anthropic:  DefaultAnthropicBaseURL,
		OpenRouter: DefaultOpenRouterBaseURL,
		Google:     DefaultGoogleBaseURL,
	}
}

// Request is one non-streaming text generation request.
type Request struct {
	System    string
	User      string
	MaxTokens int
}

// Client executes lightweight text generation calls against configured providers.
type Client struct {
	Vault     *providervault.Vault
	HTTP      *http.Client
	Endpoints Endpoints

	mu            sync.Mutex
	noOllamaThink map[string]bool
	noGoogleThink map[string]bool
}

// NewClient creates a Client backed by vault with a redirect-blocking HTTP client.
func NewClient(vault *providervault.Vault) *Client {
	return &Client{
		Vault: vault,
		HTTP: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		Endpoints:     defaultEndpoints(),
		noOllamaThink: map[string]bool{},
		noGoogleThink: map[string]bool{},
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Generate sends req to the provider configured in cfg, returning sanitized raw
// text with any <think>...</think> blocks stripped.
func (c *Client) Generate(ctx context.Context, cfg config.TextModel, req Request) (string, error) {
	return c.GenerateWithKey(ctx, cfg, "", req)
}

// GenerateWithKey is like Generate, optionally using explicitKey (when non-empty)
// instead of vault/env lookup (used by TestTextModel for unsaved draft keys).
func (c *Client) GenerateWithKey(ctx context.Context, cfg config.TextModel, explicitKey string, req Request) (string, error) {
	if err := ValidateConfig(cfg); err != nil {
		return "", err
	}
	apiKey := strings.TrimSpace(explicitKey)
	if apiKey == "" {
		var err error
		apiKey, _, err = ResolveKeyContext(ctx, cfg, c.Vault)
		if err != nil {
			return "", err
		}
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = MaxTokensTitle
	}
	req.MaxTokens = maxTokens

	p := NormalizeProvider(cfg.Provider)
	model := strings.TrimSpace(cfg.Model)

	var (
		raw       string
		truncated bool
		err       error
	)
	switch p {
	case ProviderOpenAI:
		base := strings.TrimRight(c.Endpoints.OpenAI, "/")
		if base == "" {
			base = DefaultOpenAIBaseURL
		}
		raw, truncated, err = c.callOpenAI(ctx, "openai", base+"/v1/chat/completions", apiKey, model, req, true)
	case ProviderOpenRouter:
		base := strings.TrimRight(c.Endpoints.OpenRouter, "/")
		if base == "" {
			base = DefaultOpenRouterBaseURL
		}
		raw, truncated, err = c.callOpenAI(ctx, "openrouter", openAICompatibleEndpoint(base), apiKey, model, req, false)
	case ProviderOpenAICompatible:
		raw, truncated, err = c.callOpenAI(ctx, "openai-compatible", openAICompatibleEndpoint(cfg.BaseURL), apiKey, model, req, false)
	case ProviderAnthropic:
		base := strings.TrimRight(c.Endpoints.Anthropic, "/")
		if base == "" {
			base = DefaultAnthropicBaseURL
		}
		raw, truncated, err = c.callAnthropic(ctx, base+"/v1/messages", apiKey, model, req)
	case ProviderOllama:
		base := strings.TrimSpace(cfg.BaseURL)
		if base == "" {
			base = DefaultOllamaBaseURL
		}
		raw, truncated, err = c.callOllama(ctx, ollamaChatEndpoint(base), apiKey, model, req)
	case ProviderGoogle:
		base := strings.TrimRight(c.Endpoints.Google, "/")
		if base == "" {
			base = DefaultGoogleBaseURL
		}
		raw, truncated, err = c.callGoogle(ctx, base, apiKey, model, req)
	default:
		return "", fmt.Errorf("unsupported provider %q", cfg.Provider)
	}
	if err != nil {
		return "", err
	}
	cleaned, err := stripThinkBlocks(raw)
	if err != nil {
		return "", err
	}
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		if truncated {
			return "", fmt.Errorf("%w (output hit token limit before producing final text; if using a reasoning model, choose a fast non-reasoning model)", ErrEmptyOutput)
		}
		return "", ErrEmptyOutput
	}
	return cleaned, nil
}

func openAICompatibleEndpoint(baseURL string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(b, "/chat/completions") {
		return b
	}
	if u, err := url.Parse(b); err == nil && (u.Path == "" || u.Path == "/") {
		return b + "/v1/chat/completions"
	}
	return b + "/chat/completions"
}

func ollamaChatEndpoint(baseURL string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	b = strings.TrimSuffix(b, "/api/chat")
	b = strings.TrimSuffix(b, "/v1")
	b = strings.TrimRight(b, "/")
	return b + "/api/chat"
}

func sanitizeTransportErr(endpoint string, err error) error {
	if err == nil {
		return nil
	}
	safeEndpoint := RedactBaseURL(endpoint)
	if uerr, ok := errors.AsType[*url.Error](err); ok {
		return fmt.Errorf("request to %s failed: %w", safeEndpoint, uerr.Err)
	}
	return fmt.Errorf("request to %s failed", safeEndpoint)
}

func (c *Client) doJSON(ctx context.Context, endpoint string, headers map[string]string, payload any) (int, []byte, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return 0, nil, sanitizeTransportErr(endpoint, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}
	resp, err := c.httpClient().Do(httpReq)
	if err != nil {
		return 0, nil, sanitizeTransportErr(endpoint, err)
	}
	defer resp.Body.Close()

	respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if readErr != nil {
		return resp.StatusCode, nil, fmt.Errorf("read response from %s: %w", RedactBaseURL(endpoint), readErr)
	}
	if len(respBytes) > maxResponseBytes {
		return resp.StatusCode, nil, fmt.Errorf("provider response exceeded %d bytes", maxResponseBytes)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return resp.StatusCode, respBytes, fmt.Errorf("provider returned redirect HTTP %d (redirects are refused to protect API keys)", resp.StatusCode)
	}
	return resp.StatusCode, respBytes, nil
}

// httpError returns a bounded allowlisted diagnostic based strictly on HTTP
// status code/class, never forwarding raw provider response bodies (which may
// echo auth headers, tokens, or prompt fragments).
func httpError(provider string, status int) error {
	switch status {
	case http.StatusBadRequest:
		return fmt.Errorf("%s HTTP 400 (bad request; verify model ID and endpoint)", provider)
	case http.StatusUnauthorized:
		return fmt.Errorf("%s HTTP 401 (unauthorized; check API key)", provider)
	case http.StatusForbidden:
		return fmt.Errorf("%s HTTP 403 (forbidden; check API key permissions)", provider)
	case http.StatusNotFound:
		return fmt.Errorf("%s HTTP 404 (model or endpoint not found)", provider)
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return fmt.Errorf("%s HTTP %d (request timed out)", provider, status)
	case http.StatusTooManyRequests:
		return fmt.Errorf("%s HTTP 429 (rate limited)", provider)
	}
	if status >= 500 && status < 600 {
		return fmt.Errorf("%s HTTP %d (provider server error)", provider, status)
	}
	return fmt.Errorf("%s HTTP %d (request failed)", provider, status)
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func (c *Client) callOpenAI(ctx context.Context, providerLabel, endpoint, apiKey, model string, req Request, useMaxCompletionTokens bool) (string, bool, error) {
	msgs := make([]chatMessage, 0, 2)
	if strings.TrimSpace(req.System) != "" {
		msgs = append(msgs, chatMessage{Role: "system", Content: req.System})
	}
	msgs = append(msgs, chatMessage{Role: "user", Content: req.User})

	payload := map[string]any{
		"model":    model,
		"messages": msgs,
		"stream":   false,
	}
	if useMaxCompletionTokens {
		payload["max_completion_tokens"] = req.MaxTokens
	} else {
		payload["max_tokens"] = req.MaxTokens
	}
	headers := map[string]string{}
	if apiKey != "" {
		headers["Authorization"] = "Bearer " + apiKey
	}
	status, body, err := c.doJSON(ctx, endpoint, headers, payload)
	if err != nil {
		return "", false, err
	}
	if status < 200 || status >= 300 {
		return "", false, httpError(providerLabel, status)
	}
	var parsed struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", false, fmt.Errorf("parse chat completions response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", false, ErrEmptyOutput
	}
	choice := parsed.Choices[0]
	return choice.Message.Content, choice.FinishReason == "length", nil
}

func (c *Client) callAnthropic(ctx context.Context, endpoint, apiKey, model string, req Request) (string, bool, error) {
	payload := map[string]any{
		"model":      model,
		"max_tokens": req.MaxTokens,
		"messages": []chatMessage{
			{Role: "user", Content: req.User},
		},
	}
	if strings.TrimSpace(req.System) != "" {
		payload["system"] = req.System
	}
	headers := map[string]string{
		"x-api-key":         apiKey,
		"anthropic-version": "2023-06-01",
	}
	status, body, err := c.doJSON(ctx, endpoint, headers, payload)
	if err != nil {
		return "", false, err
	}
	if status < 200 || status >= 300 {
		return "", false, httpError("anthropic", status)
	}
	var parsed struct {
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", false, fmt.Errorf("parse anthropic response: %w", err)
	}
	var b strings.Builder
	for _, part := range parsed.Content {
		if part.Type == "text" {
			b.WriteString(part.Text)
		}
	}
	return b.String(), parsed.StopReason == "max_tokens", nil
}

func (c *Client) callOllama(ctx context.Context, endpoint, apiKey, model string, req Request) (string, bool, error) {
	key := endpoint + "\x00" + model
	c.mu.Lock()
	skipThink := c.noOllamaThink[key]
	c.mu.Unlock()

	headers := map[string]string{}
	if apiKey != "" {
		headers["Authorization"] = "Bearer " + apiKey
	}

	send := func(withThink bool) (int, []byte, error) {
		msgs := make([]chatMessage, 0, 2)
		if strings.TrimSpace(req.System) != "" {
			msgs = append(msgs, chatMessage{Role: "system", Content: req.System})
		}
		msgs = append(msgs, chatMessage{Role: "user", Content: req.User})
		payload := map[string]any{
			"model":    model,
			"messages": msgs,
			"stream":   false,
			"options": map[string]any{
				"num_predict": req.MaxTokens,
			},
		}
		if withThink {
			payload["think"] = false
		}
		return c.doJSON(ctx, endpoint, headers, payload)
	}

	status, body, err := send(!skipThink)
	if err != nil {
		return "", false, err
	}
	retriedWithoutThink := false
	if status == http.StatusBadRequest && !skipThink && rejectsThinkOption(body) {
		retriedWithoutThink = true
		status, body, err = send(false)
		if err != nil {
			return "", false, err
		}
	}
	if status < 200 || status >= 300 {
		return "", false, httpError("ollama", status)
	}
	if retriedWithoutThink {
		// Cache thinking-option omission ONLY after the fallback succeeds.
		c.mu.Lock()
		if c.noOllamaThink == nil {
			c.noOllamaThink = map[string]bool{}
		}
		c.noOllamaThink[key] = true
		c.mu.Unlock()
	}
	var parsed struct {
		DoneReason string `json:"done_reason"`
		Message    struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", false, fmt.Errorf("parse ollama response: %w", err)
	}
	return parsed.Message.Content, parsed.DoneReason == "length", nil
}

func hasUnsupportedOptionCue(low string) bool {
	return strings.Contains(low, "unknown") ||
		strings.Contains(low, "unrecognized") ||
		strings.Contains(low, "unsupported") ||
		strings.Contains(low, "not supported") ||
		strings.Contains(low, "does not support") ||
		strings.Contains(low, "invalid") ||
		strings.Contains(low, "cannot unmarshal") ||
		strings.Contains(low, "unexpected field")
}

func rejectsThinkOption(body []byte) bool {
	low := strings.ToLower(string(body))
	if !hasUnsupportedOptionCue(low) {
		return false
	}
	return strings.Contains(low, `"think"`) ||
		strings.Contains(low, "'think'") ||
		strings.Contains(low, "field think") ||
		strings.Contains(low, "option think") ||
		strings.Contains(low, "thinking")
}

func (c *Client) callGoogle(ctx context.Context, baseURL, apiKey, model string, req Request) (string, bool, error) {
	if !googleModelRe.MatchString(model) {
		return "", false, fmt.Errorf("invalid Google model name %q", model)
	}
	endpoint := baseURL + "/v1beta/models/" + model + ":generateContent"

	c.mu.Lock()
	skipThink := c.noGoogleThink[model]
	c.mu.Unlock()

	send := func(withThinkingConfig bool) (int, []byte, error) {
		genCfg := map[string]any{
			"maxOutputTokens": req.MaxTokens,
		}
		if withThinkingConfig {
			genCfg["thinkingConfig"] = map[string]any{
				"thinkingBudget": 0,
			}
		}
		payload := map[string]any{
			"contents": []map[string]any{
				{
					"role":  "user",
					"parts": []map[string]string{{"text": req.User}},
				},
			},
			"generationConfig": genCfg,
		}
		if strings.TrimSpace(req.System) != "" {
			payload["systemInstruction"] = map[string]any{
				"parts": []map[string]string{{"text": req.System}},
			}
		}
		headers := map[string]string{
			"x-goog-api-key": apiKey,
		}
		return c.doJSON(ctx, endpoint, headers, payload)
	}

	status, body, err := send(!skipThink)
	if err != nil {
		return "", false, err
	}
	retriedWithoutThink := false
	if status == http.StatusBadRequest && !skipThink && rejectsThinkingConfig(body) {
		retriedWithoutThink = true
		status, body, err = send(false)
		if err != nil {
			return "", false, err
		}
	}
	if status < 200 || status >= 300 {
		return "", false, httpError("google", status)
	}
	if retriedWithoutThink {
		// Cache thinkingConfig omission ONLY after the fallback succeeds.
		c.mu.Lock()
		if c.noGoogleThink == nil {
			c.noGoogleThink = map[string]bool{}
		}
		c.noGoogleThink[model] = true
		c.mu.Unlock()
	}
	var parsed struct {
		Candidates []struct {
			FinishReason string `json:"finishReason"`
			Content      struct {
				Parts []struct {
					Text    string `json:"text"`
					Thought bool   `json:"thought"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", false, fmt.Errorf("parse google response: %w", err)
	}
	if len(parsed.Candidates) == 0 {
		return "", false, ErrEmptyOutput
	}
	cand := parsed.Candidates[0]
	var b strings.Builder
	for _, part := range cand.Content.Parts {
		if part.Thought {
			continue
		}
		b.WriteString(part.Text)
	}
	return b.String(), cand.FinishReason == "MAX_TOKENS", nil
}

func rejectsThinkingConfig(body []byte) bool {
	low := strings.ToLower(string(body))
	if !hasUnsupportedOptionCue(low) {
		return false
	}
	return strings.Contains(low, "thinkingconfig") ||
		strings.Contains(low, "thinking_config") ||
		strings.Contains(low, "thinkingbudget") ||
		strings.Contains(low, "thinking_budget") ||
		strings.Contains(low, "thinking")
}

// indexASCIICaseFold locates lowercase ASCII needle inside s[start:] without
// allocating or transforming non-ASCII Unicode characters (whose byte length
// can change under strings.ToLower, e.g. 'İ' U+0130 or 'K' U+212A).
func indexASCIICaseFold(s, needle string, start int) int {
	n := len(needle)
	if n == 0 || start < 0 || start+n > len(s) {
		return -1
	}
	for i := start; i <= len(s)-n; i++ {
		match := true
		for j := range n {
			b := s[i+j]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// stripThinkBlocks removes all complete <think>...</think> blocks in a single
// pass over the original UTF-8 bytes. An unterminated <think> block is treated
// as a failure so partial reasoning never leaks into output.
func stripThinkBlocks(s string) (string, error) {
	const openTag = "<think>"
	const closeTag = "</think>"
	var out strings.Builder
	pos := 0
	for {
		i := indexASCIICaseFold(s, openTag, pos)
		if i < 0 {
			if pos == 0 {
				return s, nil
			}
			out.WriteString(s[pos:])
			return out.String(), nil
		}
		out.WriteString(s[pos:i])
		j := indexASCIICaseFold(s, closeTag, i+len(openTag))
		if j < 0 {
			return "", errors.New("model output stopped inside an unterminated <think> block (choose a non-reasoning model or disable thinking)")
		}
		pos = j + len(closeTag)
	}
}

// SanitizeText strips control characters and Unicode bidi override characters.
// When preserveNewlines is true, '\n' and '\t' are kept; otherwise they are
// converted to spaces.
func SanitizeText(s string, preserveNewlines bool) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if isBidiOverride(r) {
			continue
		}
		if r == '\n' {
			if preserveNewlines {
				b.WriteRune('\n')
			} else {
				b.WriteByte(' ')
			}
			continue
		}
		if r == '\t' {
			if preserveNewlines {
				b.WriteByte('\t')
			} else {
				b.WriteByte(' ')
			}
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isBidiOverride(r rune) bool {
	return (r >= 0x202A && r <= 0x202E) ||
		(r >= 0x2066 && r <= 0x2069) ||
		r == 0x200E || r == 0x200F || r == 0x061C
}

// ClipUTF8 truncates s to at most maxBytes bytes without splitting a UTF-8 rune,
// sanitizing any invalid UTF-8 sequences first.
func ClipUTF8(s string, maxBytes int) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	s = strings.TrimSpace(s)
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimRightFunc(strings.TrimSpace(s[:cut]), func(r rune) bool {
		return unicode.IsSpace(r) || r == '\u200d'
	})
}
