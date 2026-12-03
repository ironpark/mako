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
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/sys/providervault"
	"github.com/ironpark/mako/internal/sys/textutil"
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

	MaxPromptClipBytes = 2048
	maxResponseBytes   = 1 << 20 // 1 MiB
	maxTitleRunes      = 60
	maxPRTitleRunes    = 120
	minSlugLen         = 3
	maxSlugLen         = 40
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

// IsEmpty reports whether cfg has no text model fields set at all.
func IsEmpty(cfg config.TextModel) bool {
	return strings.TrimSpace(cfg.Provider) == "" &&
		strings.TrimSpace(cfg.BaseURL) == "" &&
		strings.TrimSpace(cfg.Model) == "" &&
		strings.TrimSpace(cfg.APIKeyEnv) == ""
}

// ValidateConfig checks cfg for structural and security validity.
// Returns ErrUnconfigured when cfg is completely empty.
func ValidateConfig(cfg config.TextModel) error {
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
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("invalid base_url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("base_url scheme %q must be http or https", u.Scheme)
	}
	if u.User != nil {
		return errors.New("base_url must not contain embedded userinfo")
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return errors.New("base_url must include a host")
	}
	return nil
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

// ResolveKey resolves the API key for cfg according to the security invariants:
//  1. If cfg.APIKeyEnv is set, read os.Getenv(cfg.APIKeyEnv) and fail closed if empty.
//  2. Otherwise consult vault (and named-provider env fallback via vault).
//  3. Empty key is allowed ONLY for ollama and openai-compatible.
func ResolveKey(cfg config.TextModel, vault *providervault.Vault) (key, source string, err error) {
	if err := ValidateConfig(cfg); err != nil {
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
		if vault != nil {
			val, ok, err := vault.Get(slot)
			if err != nil {
				return "", "", err
			}
			if ok && val != "" {
				return val, "vault", nil
			}
		}
		return "", "none", nil
	default:
		if vault != nil {
			val, src, err := vault.ResolveKey(p)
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
		apiKey, _, err = ResolveKey(cfg, c.Vault)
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
		raw, truncated, err = c.callOpenAI(ctx, base+"/v1/chat/completions", apiKey, model, req, true)
	case ProviderOpenRouter:
		base := strings.TrimRight(c.Endpoints.OpenRouter, "/")
		if base == "" {
			base = DefaultOpenRouterBaseURL
		}
		raw, truncated, err = c.callOpenAI(ctx, openAICompatibleEndpoint(base), apiKey, model, req, false)
	case ProviderOpenAICompatible:
		raw, truncated, err = c.callOpenAI(ctx, openAICompatibleEndpoint(cfg.BaseURL), apiKey, model, req, false)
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
		raw, truncated, err = c.callOllama(ctx, ollamaChatEndpoint(base), model, req)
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

func (c *Client) doJSON(ctx context.Context, endpoint string, headers map[string]string, payload any) (int, []byte, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return 0, nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}
	resp, err := c.httpClient().Do(httpReq)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if readErr != nil {
		return resp.StatusCode, nil, readErr
	}
	if len(respBytes) > maxResponseBytes {
		return resp.StatusCode, nil, fmt.Errorf("provider response exceeded %d bytes", maxResponseBytes)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return resp.StatusCode, respBytes, fmt.Errorf("provider returned redirect HTTP %d (redirects are refused to protect API keys)", resp.StatusCode)
	}
	return resp.StatusCode, respBytes, nil
}

func httpError(provider string, status int, body []byte) error {
	msg := extractAPIErrorMessage(body)
	if msg != "" {
		return fmt.Errorf("%s HTTP %d: %s", provider, status, textutil.OneLine(SanitizeText(msg, false), 200))
	}
	return fmt.Errorf("%s HTTP %d", provider, status)
}

func extractAPIErrorMessage(body []byte) string {
	var parsed struct {
		Error any    `json:"error"`
		Msg   string `json:"message"`
	}
	if json.Unmarshal(body, &parsed) == nil {
		switch e := parsed.Error.(type) {
		case string:
			if strings.TrimSpace(e) != "" {
				return e
			}
		case map[string]any:
			if m, ok := e["message"].(string); ok && strings.TrimSpace(m) != "" {
				return m
			}
		}
		if strings.TrimSpace(parsed.Msg) != "" {
			return parsed.Msg
		}
	}
	return strings.TrimSpace(string(body))
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func (c *Client) callOpenAI(ctx context.Context, endpoint, apiKey, model string, req Request, useMaxCompletionTokens bool) (string, bool, error) {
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
		return "", false, httpError("openai", status, body)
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
		return "", false, httpError("anthropic", status, body)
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

func (c *Client) callOllama(ctx context.Context, endpoint, model string, req Request) (string, bool, error) {
	key := endpoint + "\x00" + model
	c.mu.Lock()
	skipThink := c.noOllamaThink[key]
	c.mu.Unlock()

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
		return c.doJSON(ctx, endpoint, nil, payload)
	}

	status, body, err := send(!skipThink)
	if err != nil {
		return "", false, err
	}
	if status == http.StatusBadRequest && !skipThink && rejectsThinkOption(body) {
		c.mu.Lock()
		if c.noOllamaThink == nil {
			c.noOllamaThink = map[string]bool{}
		}
		c.noOllamaThink[key] = true
		c.mu.Unlock()
		status, body, err = send(false)
		if err != nil {
			return "", false, err
		}
	}
	if status < 200 || status >= 300 {
		return "", false, httpError("ollama", status, body)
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

func rejectsThinkOption(body []byte) bool {
	low := strings.ToLower(string(body))
	return strings.Contains(low, "think")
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
	if status == http.StatusBadRequest && !skipThink && rejectsThinkingConfig(body) {
		c.mu.Lock()
		if c.noGoogleThink == nil {
			c.noGoogleThink = map[string]bool{}
		}
		c.noGoogleThink[model] = true
		c.mu.Unlock()
		status, body, err = send(false)
		if err != nil {
			return "", false, err
		}
	}
	if status < 200 || status >= 300 {
		return "", false, httpError("google", status, body)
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
	return strings.Contains(low, "thinking")
}

// stripThinkBlocks removes all complete <think>...</think> blocks.
// An unterminated <think> block is treated as a failure so partial reasoning
// never leaks into titles, branch names, commits, or PR descriptions.
func stripThinkBlocks(s string) (string, error) {
	const openTag = "<think>"
	const closeTag = "</think>"
	out := s
	for {
		low := strings.ToLower(out)
		i := strings.Index(low, openTag)
		if i < 0 {
			return out, nil
		}
		j := strings.Index(low[i+len(openTag):], closeTag)
		if j < 0 {
			return "", errors.New("model output stopped inside an unterminated <think> block (choose a non-reasoning model or disable thinking)")
		}
		end := i + len(openTag) + j + len(closeTag)
		out = out[:i] + out[end:]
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

// ClipUTF8 truncates s to at most maxBytes bytes without splitting a UTF-8 rune.
func ClipUTF8(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut])
}
