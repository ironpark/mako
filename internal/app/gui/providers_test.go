package gui

import (
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/inspect"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/decision"
	"github.com/ironpark/mako/internal/agent/textgen"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/sys/providervault"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestProviderSettingsRendersAllProvidersAndLightweightTextModelCard(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.providers.Asked = true
	signal.Set(m.providers.Info, &protocol.Providers{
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
	signal.Set(m.providers.TextModel, &protocol.TextModelStatus{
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
		T("Writing model"),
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
	signal.Set(m.providers.TextModel, &protocol.TextModelStatus{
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

func TestTextModelDraftKeyClearedOnProviderOrOriginChange(t *testing.T) {
	f := newTextModelForm(&protocol.TextModelStatus{
		Provider: textgen.ProviderAnthropic,
		Model:    "claude-haiku-4-5",
	})
	// User types an unsaved Anthropic API key.
	signal.Set(f.apiKeyDraft, "sk-ant-unsaved-secret")
	if got := f.buildTestRequest().GetApiKey(); got != "sk-ant-unsaved-secret" {
		t.Fatalf("same-provider test ApiKey = %q, want sk-ant-unsaved-secret", got)
	}

	// Switching Anthropic -> custom endpoint before Test must NOT send Anthropic's draft key.
	signal.Set(f.prov, textgen.ProviderOpenAICompatible)
	signal.Set(f.baseURL, "https://custom.example.com/v1")
	if got := f.buildTestRequest().GetApiKey(); got != "" {
		t.Fatalf("unsaved Anthropic key leaked to custom endpoint Test: %q", got)
	}
	f.syncKeyScope(textgen.ProviderOpenAICompatible, "https://custom.example.com/v1")
	if got := signal.Peek(f.apiKeyDraft); got != "" {
		t.Fatalf("apiKeyDraft was not cleared on provider switch: %q", got)
	}

	// Typing a key for custom endpoint A, then changing origin to custom endpoint B must clear it.
	signal.Set(f.apiKeyDraft, "custom-a-token")
	if got := f.buildSetRequest().GetApiKey(); got != "custom-a-token" {
		t.Fatalf("custom endpoint A ApiKey = %q, want custom-a-token", got)
	}
	// Same origin, different path keeps draft key.
	signal.Set(f.baseURL, "https://custom.example.com/v2")
	f.syncKeyScope(textgen.ProviderOpenAICompatible, "https://custom.example.com/v2")
	if got := f.buildSetRequest().GetApiKey(); got != "custom-a-token" {
		t.Fatalf("same-origin path change cleared draft key: %q", got)
	}
	// Different scheme (http vs https) on same host clears draft key.
	signal.Set(f.baseURL, "http://custom.example.com/v2")
	if got := f.buildTestRequest().GetApiKey(); got != "" {
		t.Fatalf("scheme downgrade leaked custom key: %q", got)
	}
	f.syncKeyScope(textgen.ProviderOpenAICompatible, "http://custom.example.com/v2")
	if got := signal.Peek(f.apiKeyDraft); got != "" {
		t.Fatalf("scheme downgrade did not clear draft key: %q", got)
	}

	// Switching Anthropic -> OpenAI (where key input is hidden) before Save must omit ApiKey.
	signal.Set(f.prov, textgen.ProviderAnthropic)
	f.syncKeyScope(textgen.ProviderAnthropic, "")
	signal.Set(f.apiKeyDraft, "sk-ant-another-secret")
	signal.Set(f.prov, textgen.ProviderOpenAI)
	if got := f.buildSetRequest().GetApiKey(); got != "" {
		t.Fatalf("unsaved Anthropic key leaked to OpenAI Save: %q", got)
	}
}

func TestTextModelLoadFailureRendersRetryCardInsteadOfEditableSave(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.providers.Asked = true
	signal.Set(m.providers.Info, &protocol.Providers{
		Secrets: "file",
	})
	signal.Set(m.providers.TextModelLoaded, false)
	signal.Set(m.providers.TextModelErr, "rpc unsupported")
	signal.Set(m.providers.TextModel, nil)

	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Scroll(providerSettings(m)) }, ggui.Sz(900, 1400))
	defer p.Close()
	p.Frame()

	sem := p.Semantics().String()
	if !strings.Contains(sem, "rpc unsupported") {
		t.Fatalf("expected load error message in provider settings:\n%s", sem)
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Retry loading text model")); !ok {
		t.Fatalf("expected Retry button when GetTextModel failed:\n%s", sem)
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Save text model")); ok {
		t.Fatalf("editable Save text model button must not be shown when GetTextModel failed:\n%s", sem)
	}
}

// Beside a key's field in a 900px window, the line naming the provider's host
// and variable goes on to more lines rather than being cut.
func TestProviderKeyHintIsWhole(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	meta := providerMeta{ID: decision.ProviderOpenRouter, Name: "OpenRouter", Host: "openrouter.ai", EnvHint: "OPENROUTER_API_KEY"}
	at := func(width float64, p *protocol.ProviderInfo) (rect ggui.Rect) {
		probe := ggui.ProbeBuilder(func() ggui.Widget { return providerKeyRow(m, meta, p) }, ggui.Sz(width, 600))
		defer probe.Close()
		probe.OnInspect(func(f *inspect.Frame) {
			f.DescribeAll()
			for _, n := range f.Nodes {
				if n.Name == "Text" && strings.HasPrefix(n.Label, meta.Host) {
					rect = n.Rect
				}
			}
		})
		probe.Frame()
		return rect
	}
	line, narrow := at(1200, nil), at(555, nil)
	if line.Size.H == 0 || narrow.Size.H < 1.5*line.Size.H {
		t.Fatalf("the hint is %v at 555px, and %v where it has room", narrow, line)
	}
	// A key saved leaves it less room, beside Clear, and a model of any
	// length does not stretch the row.
	long := &protocol.ProviderInfo{Set: true, DefaultModel: strings.Repeat("vendor/some-model-", 40)}
	if got := at(555, long); got.Size.H < 1.5*line.Size.H || got.Size.H > (providerHintLines+0.5)*line.Size.H {
		t.Fatalf("with a long model the hint is %v, a line of it %v", got, line)
	}
	// The hint line itself is selectable so the environment variable can be copied.
	probe := ggui.ProbeBuilder(func() ggui.Widget { return providerKeyRow(m, meta, nil) }, ggui.Sz(1200, 300))
	defer probe.Close()
	probe.Frame()
	var hintNode ggui.SemNode
	found := false
	for _, n := range probe.Semantics().All() {
		if n.Role == ggui.RoleText && strings.HasPrefix(n.Name, meta.Host) {
			hintNode, found = n, true
			break
		}
	}
	if !found {
		t.Fatalf("hint text node not found in semantics")
	}
	from := ggui.Pt(hintNode.Rect.Origin.X+2, hintNode.Rect.Center().Y)
	to := ggui.Pt(hintNode.Rect.Origin.X+hintNode.Rect.Size.W-2, hintNode.Rect.Center().Y)
	probe.Press(from)
	probe.Move(to)
	probe.Release(to)
	probe.Frame()
	selected := false
	for _, n := range probe.Semantics().All() {
		if n.Role == ggui.RoleText && strings.HasPrefix(n.Name, meta.Host) && n.SelEnd > n.SelStart {
			selected = true
			break
		}
	}
	if !selected {
		t.Fatalf("dragging across provider hint did not select text")
	}
}
