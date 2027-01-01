package gui

import (
	"context"
	"fmt"
	"image/color"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/decision"
	"github.com/ironpark/mako/internal/agent/textgen"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/sys/providervault"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type providersState struct {
	Info             *ggui.StateValue[*protocol.Providers]
	Loading          *ggui.StateValue[bool]
	Note             *ggui.StateValue[string]
	TextModel        *ggui.StateValue[*protocol.TextModelStatus]
	TextModelLoaded  *ggui.StateValue[bool]
	TextModelErr     *ggui.StateValue[string]
	TextModelNote    *ggui.StateValue[string]
	TextModelTesting *ggui.StateValue[bool]
	TextModelTest    *ggui.StateValue[*protocol.TextModelTestResult]
	Asked            bool
}

func newProvidersState() *providersState {
	return &providersState{
		Info: ggui.State((*protocol.Providers)(nil)).WithEqual(func(a, b *protocol.Providers) bool {
			return proto.Equal(a, b)
		}),
		Loading: ggui.State(false),
		Note:    ggui.State(""),
		TextModel: ggui.State((*protocol.TextModelStatus)(nil)).WithEqual(func(a, b *protocol.TextModelStatus) bool {
			return proto.Equal(a, b)
		}),
		TextModelLoaded:  ggui.State(false),
		TextModelErr:     ggui.State(""),
		TextModelNote:    ggui.State(""),
		TextModelTesting: ggui.State(false),
		TextModelTest: ggui.State((*protocol.TextModelTestResult)(nil)).WithEqual(func(a, b *protocol.TextModelTestResult) bool {
			return proto.Equal(a, b)
		}),
	}
}

type providerMeta struct {
	ID, Name, Host, EnvHint string
	TextModelOnly           bool
}

var providerCatalog = []providerMeta{
	{decision.ProviderOpenRouter, "OpenRouter", "openrouter.ai", "OPENROUTER_API_KEY", false},
	{decision.ProviderTypeSafe, "TypeSafe AI", "typesafe.ai", "TYPESAFE_API_KEY", false},
	{decision.ProviderOpenAI, "OpenAI", "api.openai.com", "OPENAI_API_KEY", false},
	{decision.ProviderGoogle, "Google AI Studio", "ai.google.dev", "GEMINI_API_KEY / GOOGLE_API_KEY", false},
}

var textModelOnlyProviderCatalog = []providerMeta{
	{providervault.ProviderAnthropic, "Anthropic", "api.anthropic.com", "ANTHROPIC_API_KEY", true},
}

func (m *model) ensureProvidersLoaded() {
	if m.providers == nil || m.providers.Asked || signal.Peek(m.providers.Loading) || m.post == nil {
		return
	}
	m.providers.Asked = true
	m.loadProviders()
}

func (m *model) loadProviders() {
	if m.providers == nil || m.post == nil {
		return
	}
	signal.Set(m.providers.Loading, true)
	type loaded struct {
		providers *protocol.Providers
		textModel *protocol.TextModelStatus
		tmErr     error
	}
	fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (loaded, error) {
		provs, err := c.ListProviders(ctx)
		if err != nil {
			return loaded{}, err
		}
		tm, tmErr := c.GetTextModel(ctx)
		return loaded{providers: provs, textModel: tm, tmErr: tmErr}, nil
	}, func(res loaded, err error) {
		signal.Set(m.providers.Loading, false)
		if err != nil {
			signal.Set(m.providers.Note, errorText(err))
			return
		}
		signal.Set(m.providers.Note, "")
		signal.Set(m.providers.Info, res.providers)
		if res.tmErr != nil {
			signal.Set(m.providers.TextModelLoaded, false)
			signal.Set(m.providers.TextModelErr, errorText(res.tmErr))
			signal.Set(m.providers.TextModel, nil)
			return
		}
		signal.Set(m.providers.TextModelLoaded, true)
		signal.Set(m.providers.TextModelErr, "")
		signal.Set(m.providers.TextModel, res.textModel)
	})
}

func (m *model) actOnProvider(req *protocol.ProviderAction, onOK func()) {
	if m.providers == nil || m.post == nil {
		return
	}
	signal.Set(m.providers.Note, "")
	fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Providers, error) {
		return c.ActProvider(ctx, req)
	}, func(res *protocol.Providers, err error) {
		if err != nil {
			signal.Set(m.providers.Note, errorText(err))
			return
		}
		signal.Set(m.providers.Info, res)
		// Refresh text model status since shared provider keys may affect readiness.
		fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.TextModelStatus, error) {
			return c.GetTextModel(ctx)
		}, func(tm *protocol.TextModelStatus, tmErr error) {
			if tmErr == nil && tm != nil {
				signal.Set(m.providers.TextModel, tm)
			}
		})
		if onOK != nil {
			onOK()
		}
	})
}

func (m *model) saveTextModel(req *protocol.SetTextModel, onOK func()) {
	if m.providers == nil || m.post == nil {
		return
	}
	signal.Set(m.providers.TextModelNote, "")
	fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.TextModelStatus, error) {
		return c.SetTextModel(ctx, req)
	}, func(res *protocol.TextModelStatus, err error) {
		if err != nil {
			signal.Set(m.providers.TextModelNote, errorText(err))
			return
		}
		signal.Set(m.providers.TextModelLoaded, true)
		signal.Set(m.providers.TextModelErr, "")
		signal.Set(m.providers.TextModel, res)
		signal.Set(m.providers.TextModelTest, nil)
		// Refresh providers in case a named cloud provider key was saved or cleared.
		fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Providers, error) {
			return c.ListProviders(ctx)
		}, func(p *protocol.Providers, pErr error) {
			if pErr == nil && p != nil {
				signal.Set(m.providers.Info, p)
			}
		})
		if onOK != nil {
			onOK()
		}
	})
}

func (m *model) runTestTextModel(req *protocol.TestTextModel) {
	if m.providers == nil || m.post == nil {
		return
	}
	signal.Set(m.providers.TextModelNote, "")
	signal.Set(m.providers.TextModelTesting, true)
	fetch(m, 25*time.Second, func(ctx context.Context, c *client.Client) (*protocol.TextModelTestResult, error) {
		return c.TestTextModel(ctx, req)
	}, func(res *protocol.TextModelTestResult, err error) {
		signal.Set(m.providers.TextModelTesting, false)
		if err != nil {
			signal.Set(m.providers.TextModelNote, errorText(err))
			return
		}
		signal.Set(m.providers.TextModelTest, res)
	})
}

func providerSettings(m *model) ggui.Widget {
	m.ensureProvidersLoaded()
	content := ggui.Reactive(func() ggui.Widget {
		info := signal.Get(m.providers.Info)
		loading := signal.Get(m.providers.Loading)
		note := signal.Get(m.providers.Note)
		tm := signal.Get(m.providers.TextModel)
		tmLoaded := signal.Get(m.providers.TextModelLoaded)
		tmErr := signal.Get(m.providers.TextModelErr)
		var children []ggui.Widget

		if note != "" {
			children = append(children, card(widget.Box(warnLine("circle-slash", skin.DiffRemoved, note)).Pad(12, 16)))
		}
		if info != nil && info.GetSecrets() == "file" {
			text := T("This node has no system keychain, so API keys are kept in a file that only you can read.")
			if info.GetSecretsNote() != "" {
				text += " (" + info.GetSecretsNote() + ")"
			}
			children = append(children, card(widget.Box(warnLine("key-round", skin.DotWaiting, text)).Pad(12, 16)))
		} else if info != nil && info.GetSecrets() != "" {
			children = append(children, card(widget.Box(
				widget.Row(
					icon("key-round").Size(14).Color(skin.Muted),
					muted(widget.Text(Tf("Keys are stored securely in %s on this node.", info.GetSecrets())).Size(12)),
				).Gap(8).Align(widget.AlignCenter),
			).Pad(10, 16)))
		}

		if info == nil {
			msg := T("Loading provider status…")
			if !loading {
				msg = T("Connect to this node's daemon to manage API keys.")
			}
			children = append(children, card(widget.Box(widget.Row(
				widget.Expanded(muted(widget.Text(msg).Size(12.5))),
				ui.Button(T("Retry"), func(ggui.UI) { m.loadProviders() }).Outline(),
			).Gap(12).Align(widget.AlignCenter)).Pad(14, 16)))
			return widget.Column(children...).Gap(sectionGap).Stretch()
		}

		// The keys come first: the models under them are called with them.
		children = append(children, providerKeysCard(m, info))
		if !tmLoaded && tm == nil {
			children = append(children, lightweightTextModelUnavailableCard(m, loading, tmErr))
		} else {
			children = append(children, lightweightTextModelCard(m, tm))
		}
		children = append(children, sessionTitlesSection(m), decisionDefaultsCard(m, info))
		return widget.Column(children...).Gap(pageGap).Stretch()
	})

	return page(content)
}

// sessionTitlesSection is whether a session's title follows its topic.
func sessionTitlesSection(m *model) ggui.Widget {
	adaptive := signal.Bind(signal.Getter(m.settings.AdaptiveTitles), m.setAdaptiveTitles)
	return section(T("Session titles"), card(
		row(T("Auto-refresh session titles"), T("Rename sessions as their topic changes, in every space. Names you choose yourself are kept."),
			ui.Switch(adaptive, "").Name(T("Auto-refresh session titles"))),
	))
}

func textModelProviderLabel(id string) string {
	switch id {
	case "":
		return T("Disabled")
	case textgen.ProviderOpenAI:
		return "OpenAI"
	case textgen.ProviderAnthropic:
		return "Anthropic"
	case textgen.ProviderOpenRouter:
		return "OpenRouter"
	case textgen.ProviderGoogle:
		return "Google AI Studio"
	case textgen.ProviderOllama:
		return "Ollama (local)"
	case textgen.ProviderOpenAICompatible:
		return "OpenAI-compatible"
	}
	return id
}

func textModelModelPlaceholder(provider string) string {
	switch provider {
	case textgen.ProviderOpenAI:
		return "e.g. gpt-5-nano / gpt-4o-mini"
	case textgen.ProviderAnthropic:
		return "e.g. claude-haiku-4-5"
	case textgen.ProviderOpenRouter:
		return "e.g. openai/gpt-4o-mini"
	case textgen.ProviderGoogle:
		return "e.g. gemini-2.5-flash-lite"
	case textgen.ProviderOllama:
		return "e.g. qwen2.5:3b / llama3.2:1b"
	case textgen.ProviderOpenAICompatible:
		return "Model ID"
	}
	return T("Enter explicit model ID")
}

func textModelShowsKeyInput(provider string) bool {
	return provider == textgen.ProviderOpenAICompatible || provider == textgen.ProviderAnthropic
}

// textModelDraftScope binds an unsaved GUI API key draft strictly to its
// (provider, canonical origin) pair so switching providers or custom endpoints
// can never submit a typed draft key to a different destination.
func textModelDraftScope(provider, baseURL string) string {
	p := textgen.NormalizeProvider(provider)
	switch p {
	case textgen.ProviderAnthropic:
		return p
	case textgen.ProviderOpenAICompatible:
		if scheme, host, port, err := providervault.CanonicalOrigin(baseURL); err == nil {
			return p + ":" + scheme + "://" + host + ":" + port
		}
		return p + ":raw:" + strings.TrimSpace(baseURL)
	default:
		return ""
	}
}

func lightweightTextModelUnavailableCard(m *model, loading bool, tmErr string) ggui.Widget {
	msg := T("Loading lightweight text model status…")
	if tmErr != "" {
		msg = Tf("Could not load lightweight text model settings: %s", tmErr)
	} else if !loading {
		msg = T("Lightweight text model settings are unavailable on this daemon.")
	}
	return section(T("Writing model"), card(widget.Box(widget.Row(
		widget.Expanded(warnLine("shield-alert", skin.DotWaiting, msg)),
		ui.Button(T("Retry"), func(ggui.UI) { m.loadProviders() }).Outline().Name(T("Retry loading text model")),
	).Gap(12).Align(widget.AlignCenter)).Pad(14, 16)))
}

type textModelForm struct {
	prov        *ggui.StateValue[string]
	baseURL     *ggui.StateValue[string]
	modelName   *ggui.StateValue[string]
	apiKeyDraft *ggui.StateValue[string]
	apiKeyScope *ggui.StateValue[string]
	taskTitle   *ggui.StateValue[bool]
	taskBranch  *ggui.StateValue[bool]
	taskCommit  *ggui.StateValue[bool]
	taskPR      *ggui.StateValue[bool]
}

func newTextModelForm(tm *protocol.TextModelStatus) *textModelForm {
	initProvider := ""
	initBaseURL := ""
	initModel := ""
	initTitle, initBranch, initCommit, initPR := true, true, true, true
	if tm != nil {
		initProvider = tm.GetProvider()
		initBaseURL = tm.GetBaseUrl()
		initModel = tm.GetModel()
		if tasks := tm.GetTasks(); tasks != nil {
			initTitle = tasks.GetSessionTitle()
			initBranch = tasks.GetBranchName()
			initCommit = tasks.GetCommitMessage()
			initPR = tasks.GetPrDescription()
		}
	}
	return &textModelForm{
		prov:        ggui.State(initProvider),
		baseURL:     ggui.State(initBaseURL),
		modelName:   ggui.State(initModel),
		apiKeyDraft: ggui.State(""),
		apiKeyScope: ggui.State(textModelDraftScope(initProvider, initBaseURL)),
		taskTitle:   ggui.State(initTitle),
		taskBranch:  ggui.State(initBranch),
		taskCommit:  ggui.State(initCommit),
		taskPR:      ggui.State(initPR),
	}
}

// syncKeyScope clears apiKeyDraft whenever the selected provider or custom
// base URL canonical origin changes.
func (f *textModelForm) syncKeyScope(selected, curBaseURL string) {
	nextScope := textModelDraftScope(selected, curBaseURL)
	if signal.Peek(f.apiKeyScope) != nextScope {
		signal.Set(f.apiKeyScope, nextScope)
		signal.Set(f.apiKeyDraft, "")
	}
}

func (f *textModelForm) scopedAPIKey(p, bURL string) string {
	if !textModelShowsKeyInput(p) {
		return ""
	}
	scope := textModelDraftScope(p, bURL)
	if scope == "" || scope != signal.Peek(f.apiKeyScope) {
		return ""
	}
	return strings.TrimSpace(signal.Peek(f.apiKeyDraft))
}

func (f *textModelForm) buildSetRequest() *protocol.SetTextModel {
	p := strings.TrimSpace(signal.Peek(f.prov))
	if p == "" {
		return &protocol.SetTextModel{Clear: true}
	}
	bURL := ""
	if p == textgen.ProviderOllama || p == textgen.ProviderOpenAICompatible {
		bURL = strings.TrimSpace(signal.Peek(f.baseURL))
	}
	return &protocol.SetTextModel{
		Provider: p,
		BaseUrl:  bURL,
		Model:    strings.TrimSpace(signal.Peek(f.modelName)),
		ApiKey:   f.scopedAPIKey(p, bURL),
		Tasks: &protocol.TextModelTasks{
			SessionTitle:  signal.Peek(f.taskTitle),
			BranchName:    signal.Peek(f.taskBranch),
			CommitMessage: signal.Peek(f.taskCommit),
			PrDescription: signal.Peek(f.taskPR),
		},
	}
}

func (f *textModelForm) buildTestRequest() *protocol.TestTextModel {
	p := strings.TrimSpace(signal.Peek(f.prov))
	bURL := ""
	if p == textgen.ProviderOllama || p == textgen.ProviderOpenAICompatible {
		bURL = strings.TrimSpace(signal.Peek(f.baseURL))
	}
	return &protocol.TestTextModel{
		Provider: p,
		BaseUrl:  bURL,
		Model:    strings.TrimSpace(signal.Peek(f.modelName)),
		ApiKey:   f.scopedAPIKey(p, bURL),
	}
}

func lightweightTextModelCard(m *model, tm *protocol.TextModelStatus) ggui.Widget {
	f := newTextModelForm(tm)
	prov := f.prov
	baseURL := f.baseURL
	modelName := f.modelName
	apiKeyDraft := f.apiKeyDraft
	taskTitle := f.taskTitle
	taskBranch := f.taskBranch
	taskCommit := f.taskCommit
	taskPR := f.taskPR

	save := func() {
		req := f.buildSetRequest()
		if req.GetClear() {
			m.saveTextModel(req, func() {
				signal.Set(apiKeyDraft, "")
				m.toaster.Push(ui.Toast(T("Saved"), T("Lightweight text model disabled.")))
			})
			return
		}
		m.saveTextModel(req, func() {
			signal.Set(apiKeyDraft, "")
			m.toaster.Push(ui.Toast(T("Saved"), T("Lightweight text model updated.")))
		})
	}

	runTest := func() {
		m.runTestTextModel(f.buildTestRequest())
	}

	clearModel := func() {
		m.saveTextModel(&protocol.SetTextModel{Clear: true}, func() {
			signal.Set(prov, "")
			signal.Set(baseURL, "")
			signal.Set(modelName, "")
			signal.Set(apiKeyDraft, "")
			signal.Set(f.apiKeyScope, "")
			m.toaster.Push(ui.Toast(T("Cleared"), T("Lightweight text model cleared.")))
		})
	}

	providerOptions := append([]string{""}, textgen.Providers...)
	providerSelect := widget.Box(ui.Select(prov).Options(providerOptions).Format(textModelProviderLabel).Name(T("Text model provider"))).Width(220)

	body := ggui.Reactive(func() ggui.Widget {
		selected := signal.Get(prov)
		curBaseURL := ""
		if selected == textgen.ProviderOpenAICompatible {
			curBaseURL = signal.Get(baseURL)
		}
		f.syncKeyScope(selected, curBaseURL)
		tmNote := signal.Get(m.providers.TextModelNote)
		testing := signal.Get(m.providers.TextModelTesting)
		testRes := signal.Get(m.providers.TextModelTest)

		rows := []ggui.Widget{
			widget.Box(
				widget.Row(
					icon("shield").Size(14).Color(skin.Muted),
					widget.Expanded(muted(widget.Text(T("Session prompts and diffs are sent to this model when enabled. Strictly node-local; never synced to peers.")).Size(12))),
				).Gap(8).Align(widget.AlignCenter),
			).Pad(10, 16),
		}

		if tmNote != "" {
			rows = append(rows, widget.Box(warnLine("circle-slash", skin.DiffRemoved, tmNote)).Pad(10, 16))
		}
		if tm != nil && tm.GetWarning() != "" {
			rows = append(rows, widget.Box(warnLine("shield-alert", skin.DotWaiting, tm.GetWarning())).Pad(10, 16))
		}

		rows = append(rows, row(T("Provider"), T("Choose a local or cloud provider for lightweight housekeeping text generation."), providerSelect))

		if selected == textgen.ProviderOllama || selected == textgen.ProviderOpenAICompatible {
			ph := textgen.DefaultOllamaBaseURL
			desc := T("Ollama server URL (native /api/chat). Leave empty for http://127.0.0.1:11434.")
			if selected == textgen.ProviderOpenAICompatible {
				ph = "https://api.example.com/v1"
				desc = T("Required http(s) endpoint base URL. API keys are scoped strictly to this host:port origin.")
			}
			rows = append(rows, row(T("Base URL"), desc,
				widget.Box(ui.TextField(baseURL).
					Style(ggui.TextStyle{Font: ggui.DefaultMonoFont()}).
					Placeholder(ph).
					Name(T("Text model base URL")).
					OnSubmit(func(string) { save() })).Width(260)))
		}

		if selected != "" {
			rows = append(rows, row(T("Model"), T("Explicit model ID to request (no implicit defaults)."),
				widget.Box(ui.TextField(modelName).
					Style(ggui.TextStyle{Font: ggui.DefaultMonoFont()}).
					Placeholder(textModelModelPlaceholder(selected)).
					Name(T("Text model ID")).
					OnSubmit(func(string) { save() })).Width(260)))
		}

		if selected == textgen.ProviderOpenAICompatible || selected == textgen.ProviderAnthropic {
			hasSaved := tm != nil && tm.GetProvider() == selected && tm.GetHasApiKey() && tm.GetKeySource() == "vault"
			keyDesc := T("Optional bearer token stored in this node's vault, scoped to the base URL origin.")
			if selected == textgen.ProviderAnthropic {
				keyDesc = T("Stored in the Anthropic vault slot on this node (or set ANTHROPIC_API_KEY).")
			}
			keyPH := pick(hasSaved, T("Saved; type to replace it"), T("Paste API key"))
			keyControls := []ggui.Widget{
				widget.Box(ui.TextField(apiKeyDraft).
					Password().
					Placeholder(keyPH).
					Name(T("Text model API key")).
					OnSubmit(func(string) { save() })).Width(220),
			}
			if hasSaved && selected == textgen.ProviderOpenAICompatible {
				keyControls = append(keyControls, ui.Button(T("Clear key"), func(turn ggui.UI) {
					m.saveTextModel(&protocol.SetTextModel{
						Provider:    selected,
						BaseUrl:     strings.TrimSpace(turn.Peek(baseURL)),
						Model:       strings.TrimSpace(turn.Peek(modelName)),
						ClearApiKey: true,
						Tasks: &protocol.TextModelTasks{
							SessionTitle:  turn.Peek(taskTitle),
							BranchName:    turn.Peek(taskBranch),
							CommitMessage: turn.Peek(taskCommit),
							PrDescription: turn.Peek(taskPR),
						},
					}, func() { signal.Set(apiKeyDraft, "") })
				}).Ghost().Name(T("Clear text model API key")))
			}
			rows = append(rows, row(T("API key"), keyDesc, widget.Row(keyControls...).Gap(8).Align(widget.AlignCenter)))
		}

		if selected != "" {
			rows = append(rows,
				row(T("Session titles"), T("Asynchronously title new sessions from their initial prompt."),
					ui.Switch(taskTitle, "").Name(T("Text model session titles"))),
				row(T("Worktree branch names"), T("Suggest a short English kebab-case branch slug when creating session worktrees."),
					ui.Switch(taskBranch, "").Name(T("Text model worktree branch names"))),
				row(T("Commit messages"), T("Enable the Generate button in the Git commit box."),
					ui.Switch(taskCommit, "").Name(T("Text model commit messages"))),
				row(T("PR descriptions"), T("Enable the Generate button in the New Pull Request dialog."),
					ui.Switch(taskPR, "").Name(T("Text model PR descriptions"))),
			)
		}

		if testRes != nil {
			if testRes.GetOk() {
				msg := fmt.Sprintf("%s (%dms): %s", T("Test succeeded"), testRes.GetLatencyMs(), testRes.GetOutput())
				rows = append(rows, widget.Box(
					widget.Row(
						icon("check").Size(14).Color(skin.DiffAdded),
						widget.Expanded(widget.Text(msg).Size(12).Color(skin.DiffAdded)),
					).Gap(8).Align(widget.AlignCenter),
				).Pad(10, 16))
			} else if testRes.GetError() != "" {
				rows = append(rows, widget.Box(warnLine("circle-slash", skin.DiffRemoved, testRes.GetError())).Pad(10, 16))
			}
		}

		actions := []ggui.Widget{}
		if selected != "" {
			testLabel := pick(testing, T("Testing…"), T("Test"))
			testBtn := ui.Button(testLabel, signal.Action(runTest)).Outline().Name(T("Test text model"))
			if testing {
				testBtn = testBtn.Disabled(true)
			}
			actions = append(actions, testBtn)
		}
		actions = append(actions, ui.Button(T("Save"), signal.Action(save)).Outline().Name(T("Save text model")))
		if tm != nil && (tm.GetConfigured() || tm.GetProvider() != "") {
			actions = append(actions, ui.Button(T("Clear"), signal.Action(clearModel)).Ghost().Name(T("Clear text model")))
		}
		rows = append(rows, widget.Box(widget.Row(
			widget.Expanded(widget.Text("")),
			widget.Row(actions...).Gap(8).Align(widget.AlignCenter),
		).Align(widget.AlignCenter)).Pad(12, 16))

		return card(rows...)
	})

	return section(T("Writing model"), body)
}

func decisionDefaultsCard(m *model, info *protocol.Providers) ggui.Widget {
	prov := ggui.State(info.GetDefaultProvider())
	modelName := ggui.State(info.GetDefaultModel())
	save := func() {
		m.actOnProvider(&protocol.ProviderAction{
			Op:              "set_defaults",
			DefaultProvider: strings.TrimSpace(signal.Peek(prov)),
			DefaultModel:    strings.TrimSpace(signal.Peek(modelName)),
		}, func() {
			m.toaster.Push(ui.Toast(T("Saved"), T("Default decision model updated.")))
		})
	}
	providerOptions := []string{"", decision.ProviderTypeSafe, decision.ProviderOpenRouter, decision.ProviderOpenAI, decision.ProviderGoogle}
	providerSelect := widget.Box(ui.Select(prov).Options(providerOptions).Format(func(id string) string {
		switch id {
		case "":
			return T("Automatic")
		case decision.ProviderTypeSafe:
			return "TypeSafe AI"
		case decision.ProviderOpenRouter:
			return "OpenRouter"
		case decision.ProviderOpenAI:
			return "OpenAI"
		case decision.ProviderGoogle:
			return "Google AI Studio"
		}
		return id
	}).Name(T("Default decision provider"))).Width(200)

	placeholder := ggui.Map(prov, func(id string) string {
		if def := decision.DefaultModels[id]; def != "" {
			return def
		}
		return T("Automatic")
	})

	modelField := ggui.View(placeholder, func(ph string) ggui.Widget {
		return widget.Box(ui.TextField(modelName).
			Style(ggui.TextStyle{Font: ggui.DefaultMonoFont()}).
			Placeholder(ph).
			Name(T("Default decision model")).
			OnSubmit(func(string) { save() })).Width(240)
	})

	return section(T("Model for scripts"),
		card(
			row(T("Default provider"), T("Used when `mako.decide(...)` leaves `provider` unspecified. Automatic prefers the first configured key."),
				providerSelect),
			row(T("Default model"), T("Leave empty to use each provider's built-in default model."),
				widget.Row(modelField, ui.Button(T("Save"), signal.Action(save)).Outline().Name(T("Save decision defaults"))).Gap(8).Align(widget.AlignCenter)),
		),
	)
}

func providerKeysCard(m *model, info *protocol.Providers) ggui.Widget {
	byID := make(map[string]*protocol.ProviderInfo, len(info.GetProviders()))
	for _, p := range info.GetProviders() {
		byID[p.GetId()] = p
	}
	decisionRows := make([]ggui.Widget, 0, len(providerCatalog))
	for _, meta := range providerCatalog {
		decisionRows = append(decisionRows, providerKeyRow(m, meta, byID[meta.ID]))
	}
	textOnlyRows := make([]ggui.Widget, 0, len(textModelOnlyProviderCatalog))
	for _, meta := range textModelOnlyProviderCatalog {
		textOnlyRows = append(textOnlyRows, providerKeyRow(m, meta, byID[meta.ID]))
	}
	return widget.Column(
		section(T("API keys"), card(decisionRows...)),
		section(T("API keys for the writing model alone"), card(textOnlyRows...)),
	).Gap(sectionGap).Stretch()
}

// providerHintLines is the most lines a provider's host, variable and model
// take under its name.
const providerHintLines = 4

func providerKeyRow(m *model, meta providerMeta, p *protocol.ProviderInfo) ggui.Widget {
	draft := ggui.State("")
	set := p.GetSet()
	envSet := p.GetEnvSet()

	var badgeText string
	var badgeColor color.Color
	switch {
	case set:
		badgeText, badgeColor = T("Saved"), skin.DiffAdded
	case envSet:
		badgeText, badgeColor = T("Environment"), skin.DotWaiting
	default:
		badgeText, badgeColor = T("Not set"), skin.ExtraMuted
	}

	saveVal := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		m.actOnProvider(&protocol.ProviderAction{
			Op:       "set_key",
			Provider: meta.ID,
			Value:    v,
		}, func() {
			signal.Set(draft, "")
		})
	}

	placeholder := pick(set, T("Saved; type to replace it"), T("Paste API key"))
	field := widget.Box(ui.TextField(draft).
		Password().
		Placeholder(placeholder).
		Name(Tf("%s API key", meta.Name)).
		OnSubmit(saveVal)).Width(220)

	controls := []ggui.Widget{
		widget.Shrinkable(field),
		ui.Button(T("Save"), func(turn ggui.UI) { saveVal(turn.Peek(draft)) }).
			Outline().
			Name(Tf("Save %s API key", meta.Name)),
	}
	if set {
		controls = append(controls, ui.Button(T("Clear"), func(ggui.UI) {
			m.actOnProvider(&protocol.ProviderAction{
				Op:       "clear_key",
				Provider: meta.ID,
			}, func() { signal.Set(draft, "") })
		}).Ghost().Name(Tf("Clear %s API key", meta.Name)))
	}

	hint := meta.Host + " · " + meta.EnvHint
	if p.GetDefaultModel() != "" {
		hint += " · " + p.GetDefaultModel()
	} else if meta.TextModelOnly {
		hint += " · " + T("Lightweight text model only")
	}

	return widget.Box(surface.Widget(&settingPair{
		label: widget.Column(
			widget.Wrap(
				widget.Text(meta.Name).Size(13.5).Weight(ggui.WeightMedium),
				pill(badgeText, badgeColor),
			).Gap(8).Align(widget.AlignCenter),
			// On more lines where the key's field leaves it little room: the
			// variable's name is there to be copied. A long model's name after
			// it is cut.
			muted(widget.Text(hint).Size(11.5).Font(ggui.DefaultMonoFont()).Selectable().MaxLines(providerHintLines)),
		).Gap(3).Stretch(),
		control: widget.Row(controls...).Gap(8).Align(widget.AlignCenter),
	})).Pad(14, 16)
}
