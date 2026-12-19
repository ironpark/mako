package agent

import (
	"context"
	"encoding/json"
	"errors"
)

// DefaultSettingsReader is an optional capability for agents whose effective
// default model and reasoning effort can be read from the launch command/env
// or from the agent's native configuration file (e.g. Claude's settings.json,
// Codex's config.toml, agy's settings.json) without launching a subprocess.
type DefaultSettingsReader interface {
	DefaultModelEffort(l Launch) (model, effort string)
}

// Orchestrator is an optional capability for agents whose Orchestrator mode
// pairs a configurable Planner model with an Executor model (e.g. agy).
type Orchestrator interface {
	IsOrchestratorModel(model string) bool
	DefaultOrchestrator(l Launch) (planner, executor string)
	SetOrchestrator(env map[string]string, planner, executor string) error
}

// Models is an agent whose model and effort commands typed at its prompt
// set: Models and Efforts are those offered, by the names the commands
// take, which ModelCommand and EffortCommand are. An agent may ask before
// it switches, as Claude Code does of a conversation cached for the model
// it leaves: ConfirmKeys is what is typed to say yes to the screen shown,
// nil for a screen that asks nothing of the sort.
type Models interface {
	Models() []string
	Efforts() []string
	ModelCommand(model string) string
	EffortCommand(effort string) string
	ConfirmKeys(screen string) []byte
}

// ModelInfo describes one model offered by an agent's catalog.
type ModelInfo struct {
	ID       string   `json:"id"`
	Name     string   `json:"name,omitempty"`
	Efforts  []string `json:"efforts,omitempty"`
	Overflow bool     `json:"overflow,omitempty"`
}

// CatalogRequest is what a ModelCatalog discovers models with.
type CatalogRequest struct {
	// Program is the agent executable the user configured, which a catalog
	// that asks the agent itself runs. Empty uses the driver's own program.
	Program string
	// Env points the agent at its settings (e.g. CLAUDE_CONFIG_DIR,
	// CODEX_HOME, HOME).
	Env map[string]string
	// Mode is how far the catalog goes for the models: as far as its cache
	// (the zero Mode), or running the agent.
	Mode CatalogMode
}

// ModelCatalog dynamically discovers the models and supported effort levels
// an agent offers.
type ModelCatalog interface {
	Catalog(ctx context.Context, req CatalogRequest) ([]ModelInfo, error)
}

// A CatalogMode is how far a model catalog goes for an agent's models. The
// zero Mode runs nothing: a request has the agent run only by asking.
type CatalogMode uint8

const (
	// CatalogCacheOnly lists the models the catalog knows, and runs
	// nothing: none, when it knows none. A caller in a sandbox has it, an
	// agent run for which would run outside the sandbox.
	CatalogCacheOnly CatalogMode = iota
	// CatalogCached lists the models the catalog knows, and asks the agent
	// (running it) when it knows none.
	CatalogCached
	// CatalogRefresh asks the agent afresh.
	CatalogRefresh
)

// CatalogModeOf is the mode of a request that does, or does not, refresh.
func CatalogModeOf(refresh bool) CatalogMode {
	if refresh {
		return CatalogRefresh
	}
	return CatalogCached
}

// FastMode is an agent whose fast mode can be toggled in a running session
// via a slash command submitted at its prompt (such as Claude Code's /fast)
// and whose initial fast mode state can be read from a resolved launch.
type FastMode interface {
	FastModeCommand(enabled bool) string
	InitialFastMode(l Launch) (enabled, ok bool)
}

// GoalCommands is an agent whose long-running goal can be managed through
// slash commands submitted at its prompt (such as Claude Code's or agy's
// `/goal <objective>`). GoalEditCommand and GoalClearCommand return "" when
// the agent does not support in-place editing or clearing.
type GoalCommands interface {
	// GoalCommandName returns the bare command name without a leading `/`
	// (e.g. "goal").
	GoalCommandName() string
	// GoalSetCommand returns the full slash command line to start a goal
	// (e.g. "/goal <objective>").
	GoalSetCommand(objective string) string
	// GoalEditCommand returns the slash command to edit an active goal, or ""
	// when in-place editing is unsupported.
	GoalEditCommand(objective string) string
	// GoalClearCommand returns the slash command to clear an active goal, or
	// "" when clearing is unsupported.
	GoalClearCommand() string
}

// ErrDeliveryUncertain marks a native message delivery failure after request
// bytes or a delivery subprocess already started, where the backend may have
// accepted the message before the acknowledgment was lost or timed out.
var ErrDeliveryUncertain = errors.New("delivery uncertain: prompt was sent but acknowledgment was lost; check the conversation before resending")

// ErrDeliveryUnsupported marks a native message delivery attempt that cannot
// reach the target session's runtime (for example, missing language-server
// credentials, mismatched runtime/home, or a conversation not hosted by the
// target language server), so the daemon should keep messages pending or fall
// back to PTY delivery without treating the attempt as a transport error.
var ErrDeliveryUnsupported = errors.New("native message delivery unsupported for this session")

// MessageDeliverer is an agent that can receive incoming messages natively
// without typing into its PTY (for example, via agy's agentapi send-message).
type MessageDeliverer interface {
	DeliverMessage(ctx context.Context, conversationID, title, text string, env map[string]string) error
}

// Tools names what an agent's tools do.
type Tools interface {
	// Tool is what a call of the tool name does, one of protocol's Tool
	// kinds, and its arguments in the form protocol gives that kind; nil
	// arguments for a tool whose arguments stay as they are.
	Tool(name string, args json.RawMessage) (kind string, canon map[string]any)
	// Output is what a call of kind gave back without what the agent wraps
	// it in, and the exit code it reports, -1 for none.
	Output(kind, text string) (out string, exit int)
}

// SignInDiagnoser is an optional capability for drivers whose sign-in store
// varies with environment (e.g., SSH token file vs local OS keyring).
type SignInDiagnoser interface {
	SignInDiagnostic(env map[string]string) string
}
