package gui

import (
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/decision"
	"github.com/ironpark/mako/internal/agent/textgen"
	"github.com/ironpark/mako/internal/sys/providervault"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestProviderSettingsRendersAllProvidersAndLightweightTextModelCard(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.providers.Asked = true
	m.providers.Info.Set(&protocol.Providers{
		Secrets:         "file",
		SecretsNote:     "test mode",
		DefaultProvider: decision.ProviderTypeSafe,
		DefaultModel:    "jev-latest",
		Providers: []*protocol.ProviderInfo{
			{Id: decision.ProviderOpenRouter, Set: true, DefaultModel: "typesafe/jev-latest"},
			{Id: decision.ProviderTypeSafe, EnvSet: true, DefaultModel: "jev-latest"},
			{Id: decision.ProviderOpenAI, DefaultModel: "gpt-6-luna"},
			{Id: decision.ProviderGoogle, DefaultModel: "gemini-decision-1"},
			{Id: providervault.ProviderAnthropic, Set: true},
		},
	})
	m.providers.TextModel.Set(&protocol.TextModelStatus{
		Provider:   textgen.ProviderOllama,
		BaseUrl:    textgen.DefaultOllamaBaseURL,
		Model:      "qwen2.5:3b",
		Configured: true,
		KeySource:  "none",
		Tasks: &protocol.TextModelTasks{
			SessionTitle:  true,
			BranchName:    true,
			CommitMessage: false,
			PrDescription: true,
		},
	})
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Scroll(providerSettings(m)) }, ggui.Sz(900, 1800))
	defer p.Close()
	p.Frame()

	sem := p.Semantics().String()
	for _, want := range []string{
		T("Lightweight text model"),
		T("Session prompts and diffs are sent to this model when enabled. Strictly node-local; never synced to peers."),
		"OpenRouter", "TypeSafe AI", "OpenAI", "Google AI Studio", "Anthropic",
		"OPENROUTER_API_KEY", "TYPESAFE_API_KEY", "ANTHROPIC_API_KEY",
		"gpt-6-luna", "gemini-decision-1", T("Lightweight text model only"),
	} {
		if !strings.Contains(sem, want) {
			t.Fatalf("missing %q in provider settings:\n%s", want, sem)
		}
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, Tf("Clear %s API key", "OpenRouter")); !ok {
		t.Fatalf("expected Clear button for configured OpenRouter key:\n%s", sem)
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, Tf("Clear %s API key", "Anthropic")); !ok {
		t.Fatalf("expected Clear button for configured Anthropic key:\n%s", sem)
	}
	// Ollama must show Base URL, Test, Save, Clear, and all 4 task toggles.
	for _, name := range []string{
		T("Text model base URL"),
		T("Text model ID"),
		T("Text model session titles"),
		T("Text model worktree branch names"),
		T("Text model commit messages"),
		T("Text model PR descriptions"),
	} {
		if !strings.Contains(sem, name) {
			t.Fatalf("missing control %q in lightweight text model card:\n%s", name, sem)
		}
	}
	for _, btn := range []string{T("Test text model"), T("Save text model"), T("Clear text model")} {
		if _, ok := p.Semantics().Find(ggui.RoleButton, btn); !ok {
			t.Fatalf("missing button %q:\n%s", btn, sem)
		}
	}

	// Switching to a named cloud provider (openai) must hide Base URL.
	m.providers.TextModel.Set(&protocol.TextModelStatus{
		Provider:   textgen.ProviderOpenAI,
		Model:      "gpt-5-nano",
		Configured: true,
		HasApiKey:  true,
		KeySource:  "vault",
		Tasks:      &protocol.TextModelTasks{SessionTitle: true, BranchName: true, CommitMessage: true, PrDescription: true},
	})
	p2 := ggui.ProbeBuilder(func() ggui.Widget { return widget.Scroll(providerSettings(m)) }, ggui.Sz(900, 1800))
	defer p2.Close()
	p2.Frame()
	if strings.Contains(p2.Semantics().String(), T("Text model base URL")) {
		t.Fatalf("Base URL field must not be shown for named cloud provider openai")
	}
}
