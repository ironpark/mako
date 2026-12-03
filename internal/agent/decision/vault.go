// Package decision stores AI provider API keys securely and evaluates
// structured decision-model questions across TypeSafe AI, OpenRouter, OpenAI,
// and Google AI Studio.
package decision

import (
	"fmt"
	"strings"

	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/internal/sys/providervault"
)

const (
	ProviderOpenRouter = providervault.ProviderOpenRouter
	ProviderTypeSafe   = providervault.ProviderTypeSafe
	ProviderOpenAI     = providervault.ProviderOpenAI
	ProviderGoogle     = providervault.ProviderGoogle
)

// Providers lists supported decision model providers in display order.
var Providers = []string{
	ProviderOpenRouter,
	ProviderTypeSafe,
	ProviderOpenAI,
	ProviderGoogle,
}

// DefaultModels names each provider's default decision model.
var DefaultModels = map[string]string{
	ProviderTypeSafe:   "jev-latest",
	ProviderOpenRouter: "typesafe/jev-latest",
	ProviderOpenAI:     "gpt-6-luna",
	ProviderGoogle:     "gemini-decision-1",
}

// NormalizeProvider maps aliases such as "typesafe.ai" or "gemini" to their
// canonical decision provider ID, returning "" when unknown.
func NormalizeProvider(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "openrouter", "openrouter.ai":
		return ProviderOpenRouter
	case "typesafe", "typesafe.ai", "typesafe-ai":
		return ProviderTypeSafe
	case "openai", "api.openai.com":
		return ProviderOpenAI
	case "google", "gemini", "google-ai-studio", "google_ai_studio", "aistudio", "google-ai":
		return ProviderGoogle
	}
	return ""
}

// EnvKey looks up a decision provider's environment-variable API key fallback.
func EnvKey(provider string) (string, bool) {
	p := NormalizeProvider(provider)
	if p == "" {
		return "", false
	}
	return providervault.EnvKey(p)
}

// Vault wraps a shared providervault.Vault scoped to decision providers.
type Vault struct {
	raw *providervault.Vault
}

// NewVault creates a Vault rooted in the daemon's configuration directory.
func NewVault(dir string, kc keychain.Keychain, note string) *Vault {
	return NewVaultWith(providervault.New(dir, kc, note))
}

// NewVaultWith wraps an existing shared providervault.Vault.
func NewVaultWith(raw *providervault.Vault) *Vault {
	return &Vault{raw: raw}
}

// Raw returns the underlying shared providervault.Vault.
func (v *Vault) Raw() *providervault.Vault { return v.raw }

// SecretStore reports which secret backend holds provider keys ("file" or the
// keychain's name) and an optional note when no keychain is available.
func (v *Vault) SecretStore() (string, string) { return v.raw.SecretStore() }

// Has reports whether a key for decision provider is persisted in the vault.
func (v *Vault) Has(provider string) bool {
	p := NormalizeProvider(provider)
	if p == "" {
		return false
	}
	return v.raw.Has(p)
}

// Get reads decision provider's persisted key without consulting environment variables.
func (v *Vault) Get(provider string) (string, bool, error) {
	p := NormalizeProvider(provider)
	if p == "" {
		return "", false, fmt.Errorf("unknown provider %q", provider)
	}
	return v.raw.Get(p)
}

// Set stores or clears decision provider's API key. An empty value removes it.
func (v *Vault) Set(provider, value string) error {
	p := NormalizeProvider(provider)
	if p == "" {
		return fmt.Errorf("unknown provider %q", provider)
	}
	return v.raw.Set(p, value)
}

// Delete removes decision provider's persisted API key.
func (v *Vault) Delete(provider string) error {
	p := NormalizeProvider(provider)
	if p == "" {
		return fmt.Errorf("unknown provider %q", provider)
	}
	return v.raw.Delete(p)
}

// ResolveKey returns the API key for decision provider, preferring the vault
// over environment variables.
func (v *Vault) ResolveKey(provider string) (key, source string, err error) {
	p := NormalizeProvider(provider)
	if p == "" {
		return "", "", fmt.Errorf("unknown provider %q", provider)
	}
	return v.raw.ResolveKey(p)
}

// Status reports whether each provider has a key stored or in the environment.
type Status struct {
	ID           string
	Set          bool
	EnvSet       bool
	DefaultModel string
}

// ListStatuses returns the status of every supported decision provider in display order.
func (v *Vault) ListStatuses(customDefaults map[string]string) []Status {
	out := make([]Status, len(Providers))
	for i, p := range Providers {
		_, envOK := EnvKey(p)
		def := DefaultModels[p]
		if custom := strings.TrimSpace(customDefaults[p]); custom != "" {
			def = custom
		}
		out[i] = Status{
			ID:           p,
			Set:          v.Has(p),
			EnvSet:       envOK,
			DefaultModel: def,
		}
	}
	return out
}
