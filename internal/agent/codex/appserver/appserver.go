package appserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
)

// IsFastServiceTier reports whether a Codex service tier name corresponds to
// Fast Mode ("fast" or canonical server form "priority").
func IsFastServiceTier(tier string) bool {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "fast", "priority":
		return true
	default:
		return false
	}
}

// ServiceTierForFastMode returns the Codex app-server serviceTier value for
// enabling or disabling Fast Mode on a thread or turn.
func ServiceTierForFastMode(fast bool) string {
	if fast {
		return "fast"
	}
	return "default"
}

// NonOriginatingClientName is Codex's reserved non-originating app-server
// client identity so managed sessions keep Codex's default CLI identity.
const (
	NonOriginatingClientName    = "codex_app_server_daemon"
	NonOriginatingClientTitle   = "Codex App Server Daemon"
	NonOriginatingClientVersion = "0.0.0"
)

// Notification is an unsolicited JSON-RPC notification from codex app-server.
type Notification struct {
	Method      string          `json:"method"`
	Params      json.RawMessage `json:"params,omitempty"`
	EmittedAtMs int64           `json:"emittedAtMs,omitempty"`
}

// InitializeParams negotiates client identity and optional experimental APIs.
type InitializeParams struct {
	ClientInfo   ClientInfo              `json:"clientInfo"`
	Capabilities *InitializeCapabilities `json:"capabilities,omitempty"`
}

type ClientInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

type InitializeCapabilities struct {
	ExperimentalAPI bool `json:"experimentalApi,omitempty"`
}

type InitializeResult struct {
	UserAgent      string `json:"userAgent"`
	CodexHome      string `json:"codexHome"`
	PlatformFamily string `json:"platformFamily"`
	PlatformOS     string `json:"platformOs"`
}

// ThreadStatus describes the server-side execution state of a Codex thread.
type ThreadStatus struct {
	Type        string   `json:"type"`                  // notLoaded, idle, systemError, active
	ActiveFlags []string `json:"activeFlags,omitempty"` // waitingOnApproval, waitingOnUserInput
}

// ThreadTurnSummary is minimal turn metadata returned by thread/read(includeTurns=true).
type ThreadTurnSummary struct {
	ID     string `json:"id"`
	Status string `json:"status,omitempty"`
}

// ThreadInfo is thread metadata returned by thread/start, thread/resume, thread/read, and thread/started.
type ThreadInfo struct {
	ID              string              `json:"id"`
	SessionID       string              `json:"sessionId,omitempty"`
	ParentThreadID  string              `json:"parentThreadId,omitempty"`
	Source          json.RawMessage     `json:"source,omitempty"`
	Path            string              `json:"path,omitempty"`
	Cwd             string              `json:"cwd,omitempty"`
	Model           string              `json:"model,omitempty"`
	ReasoningEffort string              `json:"reasoningEffort,omitempty"`
	Ephemeral       bool                `json:"ephemeral,omitempty"`
	HistoryMode     string              `json:"historyMode,omitempty"` // "legacy" or "paginated"
	Turns           []ThreadTurnSummary `json:"turns,omitempty"`
	Status          ThreadStatus        `json:"status"`
	Goal            *ThreadGoal         `json:"goal,omitempty"`
}

// IsSubagent reports whether this thread belongs to a subagent rather than
// the interactive parent conversation.
func (t ThreadInfo) IsSubagent() bool {
	return t.ParentThreadID != "" || strings.Contains(strings.ToLower(string(t.Source)), "subagent")
}

type ThreadStartParams struct {
	Cwd                   string `json:"cwd,omitempty"`
	Model                 string `json:"model,omitempty"`
	ServiceTier           string `json:"serviceTier,omitempty"`
	ApprovalPolicy        string `json:"approvalPolicy,omitempty"`
	Sandbox               string `json:"sandbox,omitempty"`
	DeveloperInstructions string `json:"developerInstructions,omitempty"`
	Ephemeral             *bool  `json:"ephemeral,omitempty"`
}

type ThreadStartResult struct {
	Thread            ThreadInfo         `json:"thread"`
	Model             string             `json:"model,omitempty"`
	ServiceTier       string             `json:"serviceTier,omitempty"`
	ReasoningEffort   string             `json:"reasoningEffort,omitempty"`
	ApprovalPolicy    json.RawMessage    `json:"approvalPolicy,omitempty"`
	Sandbox           json.RawMessage    `json:"sandbox,omitempty"`
	CollaborationMode *CollaborationMode `json:"collaborationMode,omitempty"`
}

type ThreadResumeParams struct {
	ThreadID              string         `json:"threadId"`
	ExcludeTurns          bool           `json:"excludeTurns,omitempty"`
	Cwd                   string         `json:"cwd,omitempty"`
	Model                 string         `json:"model,omitempty"`
	ServiceTier           string         `json:"serviceTier,omitempty"`
	ApprovalPolicy        string         `json:"approvalPolicy,omitempty"`
	Sandbox               string         `json:"sandbox,omitempty"`
	Config                map[string]any `json:"config,omitempty"`
	DeveloperInstructions string         `json:"developerInstructions,omitempty"`
}

type ThreadResumeResult struct {
	Thread            ThreadInfo         `json:"thread"`
	Model             string             `json:"model,omitempty"`
	ServiceTier       string             `json:"serviceTier,omitempty"`
	ReasoningEffort   string             `json:"reasoningEffort,omitempty"`
	ApprovalPolicy    json.RawMessage    `json:"approvalPolicy,omitempty"`
	Sandbox           json.RawMessage    `json:"sandbox,omitempty"`
	CollaborationMode *CollaborationMode `json:"collaborationMode,omitempty"`
}

type ThreadReadParams struct {
	ThreadID     string `json:"threadId"`
	IncludeTurns bool   `json:"includeTurns"`
}

type ThreadReadResult struct {
	Thread      ThreadInfo `json:"thread"`
	ServiceTier string     `json:"serviceTier,omitempty"`
}

type ThreadLoadedListResult struct {
	Data       []string `json:"data"`
	NextCursor *string  `json:"nextCursor,omitempty"`
}

// ThreadForkParams forks an existing Codex thread, optionally just before beforeTurnId.
type ThreadForkParams struct {
	ThreadID               string         `json:"threadId"`
	BeforeTurnID           string         `json:"beforeTurnId,omitempty"`
	Cwd                    string         `json:"cwd,omitempty"`
	Model                  string         `json:"model,omitempty"`
	ServiceTier            string         `json:"serviceTier,omitempty"`
	ApprovalPolicy         string         `json:"approvalPolicy,omitempty"`
	ApprovalsReviewer      string         `json:"approvalsReviewer,omitempty"`
	Sandbox                string         `json:"sandbox,omitempty"`
	Config                 map[string]any `json:"config,omitempty"`
	DeveloperInstructions  string         `json:"developerInstructions,omitempty"`
	Ephemeral              *bool          `json:"ephemeral,omitempty"`
	ExcludeTurns           bool           `json:"excludeTurns,omitempty"`
	PersistExtendedHistory bool           `json:"persistExtendedHistory,omitempty"`
}

type ThreadForkResult struct {
	Thread ThreadInfo `json:"thread"`
}

type ThreadRollbackParams struct {
	ThreadID string `json:"threadId"`
	NumTurns int    `json:"numTurns"`
}

type ThreadRollbackResult struct {
	Thread ThreadInfo `json:"thread"`
}

// BackgroundTerminal is a live background shell owned by a Codex thread.
type BackgroundTerminal struct {
	ItemID    string `json:"itemId,omitempty"`
	ProcessID string `json:"processId"`
	Command   string `json:"command"`
}

type BackgroundTerminalsListParams struct {
	ThreadID string `json:"threadId"`
	Cursor   string `json:"cursor,omitempty"`
}

type BackgroundTerminalsListResult struct {
	Data       []BackgroundTerminal `json:"data"`
	NextCursor *string              `json:"nextCursor,omitempty"`
}

// UserInput is one element of a user prompt submitted to Codex app-server.
type UserInput struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type ThreadQueueAddParams struct {
	ThreadID            string      `json:"threadId"`
	ClientUserMessageID string      `json:"clientUserMessageId"`
	Input               []UserInput `json:"input"`
}

type ThreadQueueAddResult struct {
	QueuedSubmission struct {
		ID                  string `json:"id"`
		ClientUserMessageID string `json:"clientUserMessageId"`
	} `json:"queuedSubmission"`
}

// CollaborationSettings carries the model, effort, and developer instructions
// override for a Codex collaboration mode ("default" or "plan").
type CollaborationSettings struct {
	Model                 string  `json:"model"`
	ReasoningEffort       *string `json:"reasoning_effort"`
	DeveloperInstructions *string `json:"developer_instructions"`
}

// CollaborationMode selects Codex's collaboration preset ("default" or "plan").
type CollaborationMode struct {
	Mode     string                `json:"mode"`
	Settings CollaborationSettings `json:"settings"`
}

// SandboxPolicy is a tagged Codex app-server v2 SandboxPolicy union.
type SandboxPolicy struct {
	Type                string   `json:"type"`
	WritableRoots       []string `json:"-"`
	NetworkAccess       bool     `json:"-"`
	ExcludeTmpdirEnvVar bool     `json:"-"`
	ExcludeSlashTmp     bool     `json:"-"`
}

// SandboxModeOf gives the kebab-case name of a sandbox mode that Codex's
// config, rollouts and app-server each spell their own way.
func SandboxModeOf(s string) string {
	switch s = strings.TrimSpace(s); s {
	case "dangerFullAccess":
		return FullAccess
	case "workspaceWrite":
		return "workspace-write"
	case "readOnly":
		return "read-only"
	case "externalSandbox":
		return "external-sandbox"
	}
	return s
}

// PermissionMode says what a thread may do unasked as Claude Code's
// permission modes, which the GUI names, from its approval policy, sandbox
// and collaboration mode; "" when they do not tell.
//
// Only the "untrusted" policy asks before it acts. Every other one asks at
// most to leave the sandbox, so with none to leave, or one that is not
// Codex's, it never asks: that is full access, whatever the policy is
// called.
func PermissionMode(approval, sandbox, collabMode string) string {
	if strings.EqualFold(strings.TrimSpace(collabMode), "plan") {
		return "plan"
	}
	asks := strings.TrimSpace(approval) == "untrusted"
	switch SandboxModeOf(sandbox) {
	case "read-only":
		return "readOnly" // Codex's own, which nothing of Claude's is
	case "workspace-write":
		if asks {
			return "default"
		}
		return "acceptEdits"
	case FullAccess, "external-sandbox":
		if asks {
			return "default"
		}
		return "bypassPermissions"
	}
	return ""
}

// SandboxDangerFullAccess returns the dangerFullAccess sandbox policy.
func SandboxDangerFullAccess() *SandboxPolicy {
	return &SandboxPolicy{Type: "dangerFullAccess"}
}

// SandboxReadOnly returns the readOnly sandbox policy.
func SandboxReadOnly() *SandboxPolicy {
	return &SandboxPolicy{Type: "readOnly"}
}

// SandboxWorkspaceWrite returns the workspaceWrite sandbox policy with roots.
func SandboxWorkspaceWrite(roots []string) *SandboxPolicy {
	if roots == nil {
		roots = []string{}
	}
	return &SandboxPolicy{
		Type:          "workspaceWrite",
		WritableRoots: slices.Clone(roots),
	}
}

// MarshalJSON encodes SandboxPolicy with the exact fields required by each
// variant of Codex's app-server SandboxPolicy schema.
func (p SandboxPolicy) MarshalJSON() ([]byte, error) {
	switch p.Type {
	case "dangerFullAccess":
		return json.Marshal(struct {
			Type string `json:"type"`
		}{Type: "dangerFullAccess"})
	case "readOnly":
		return json.Marshal(struct {
			Type          string `json:"type"`
			NetworkAccess bool   `json:"networkAccess"`
		}{Type: "readOnly", NetworkAccess: p.NetworkAccess})
	case "workspaceWrite":
		roots := p.WritableRoots
		if roots == nil {
			roots = []string{}
		}
		return json.Marshal(struct {
			Type                string   `json:"type"`
			WritableRoots       []string `json:"writableRoots"`
			NetworkAccess       bool     `json:"networkAccess"`
			ExcludeTmpdirEnvVar bool     `json:"excludeTmpdirEnvVar"`
			ExcludeSlashTmp     bool     `json:"excludeSlashTmp"`
		}{
			Type:                "workspaceWrite",
			WritableRoots:       roots,
			NetworkAccess:       p.NetworkAccess,
			ExcludeTmpdirEnvVar: p.ExcludeTmpdirEnvVar,
			ExcludeSlashTmp:     p.ExcludeSlashTmp,
		})
	default:
		return json.Marshal(struct {
			Type string `json:"type"`
		}{Type: p.Type})
	}
}

type TurnStartParams struct {
	ThreadID            string             `json:"threadId"`
	ClientUserMessageID string             `json:"clientUserMessageId,omitempty"`
	Input               []UserInput        `json:"input"`
	Model               string             `json:"model,omitempty"`
	Effort              string             `json:"effort,omitempty"`
	ServiceTier         string             `json:"serviceTier,omitempty"`
	ApprovalPolicy      string             `json:"approvalPolicy,omitempty"`
	SandboxPolicy       *SandboxPolicy     `json:"sandboxPolicy,omitempty"`
	CollaborationMode   *CollaborationMode `json:"collaborationMode,omitempty"`
}

type TurnInfo struct {
	ID     string `json:"id"`
	Status string `json:"status,omitempty"` // inProgress, completed, interrupted, failed
}

type TurnStartResult struct {
	Turn TurnInfo `json:"turn"`
}

type TurnSteerParams struct {
	ThreadID       string      `json:"threadId"`
	ExpectedTurnID string      `json:"expectedTurnId"`
	Input          []UserInput `json:"input"`
}

type TurnSteerResult struct {
	TurnID string `json:"turnId"`
}

type TurnInterruptParams struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
}

type TurnInterruptResult struct{}

// RateLimitWindow is one metered quota window from account/rateLimits/*.
type RateLimitWindow struct {
	UsedPercent        float64 `json:"usedPercent"`
	WindowDurationMins int64   `json:"windowDurationMins"`
	ResetsAt           int64   `json:"resetsAt"`
}

type RateLimitSnapshot struct {
	LimitID   string           `json:"limitId,omitempty"`
	Primary   *RateLimitWindow `json:"primary,omitempty"`
	Secondary *RateLimitWindow `json:"secondary,omitempty"`
	PlanType  string           `json:"planType,omitempty"`
}

type RateLimitsReadResult struct {
	RateLimits          RateLimitSnapshot            `json:"rateLimits"`
	RateLimitsByLimitID map[string]RateLimitSnapshot `json:"rateLimitsByLimitId,omitempty"`
}

type TokenUsageBreakdown struct {
	InputTokens           int64 `json:"inputTokens"`
	CachedInputTokens     int64 `json:"cachedInputTokens"`
	OutputTokens          int64 `json:"outputTokens"`
	ReasoningOutputTokens int64 `json:"reasoningOutputTokens"`
	TotalTokens           int64 `json:"totalTokens"`
}

type ThreadTokenUsage struct {
	Total              TokenUsageBreakdown `json:"total"`
	Last               TokenUsageBreakdown `json:"last"`
	ModelContextWindow *int64              `json:"modelContextWindow,omitempty"`
}

// Notification payload structures.
type ThreadStartedNotification struct {
	Thread ThreadInfo `json:"thread"`
}

type ThreadStatusChangedNotification struct {
	ThreadID string       `json:"threadId"`
	Status   ThreadStatus `json:"status"`
}

type TurnNotification struct {
	ThreadID string   `json:"threadId"`
	Turn     TurnInfo `json:"turn"`
}

type ThreadItem struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	ProcessID string `json:"processId,omitempty"`
	Status    string `json:"status,omitempty"`
	Text      string `json:"text,omitempty"`
	Command   string `json:"command,omitempty"`
	Tool      string `json:"tool,omitempty"`
	Server    string `json:"server,omitempty"`
	Query     string `json:"query,omitempty"`
	// Of a userMessage: the ID it was given with, which older versions leave
	// out, and what it says.
	ClientID string      `json:"clientId,omitempty"`
	Content  []UserInput `json:"content,omitempty"`
}

type ItemNotification struct {
	ThreadID string     `json:"threadId"`
	TurnID   string     `json:"turnId"`
	Item     ThreadItem `json:"item"`
}

type AgentMessageDeltaNotification struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	ItemID   string `json:"itemId"`
	Delta    string `json:"delta"`
}

type ReasoningDeltaNotification struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	ItemID   string `json:"itemId"`
	Delta    string `json:"delta"`
}

type ThreadTokenUsageNotification struct {
	ThreadID   string           `json:"threadId"`
	TurnID     string           `json:"turnId"`
	TokenUsage ThreadTokenUsage `json:"tokenUsage"`
}

type AccountRateLimitsUpdatedNotification struct {
	RateLimits RateLimitSnapshot `json:"rateLimits"`
}

// ThreadSettings carries the live settings snapshot emitted by thread/settings/updated.
type ThreadSettings struct {
	Model             string             `json:"model,omitempty"`
	Effort            string             `json:"effort,omitempty"`
	ApprovalPolicy    json.RawMessage    `json:"approvalPolicy,omitempty"`
	SandboxPolicy     json.RawMessage    `json:"sandboxPolicy,omitempty"`
	ServiceTier       *string            `json:"serviceTier,omitempty"`
	CollaborationMode *CollaborationMode `json:"collaborationMode,omitempty"`
}

type ThreadSettingsUpdatedNotification struct {
	ThreadID       string         `json:"threadId"`
	ThreadSettings ThreadSettings `json:"threadSettings"`
}

// ThreadSettingsUpdateParams updates sticky thread settings for subsequent turns.
type ThreadSettingsUpdateParams struct {
	ThreadID          string             `json:"threadId"`
	Model             *string            `json:"model,omitempty"`
	Effort            *string            `json:"effort,omitempty"`
	ApprovalPolicy    *string            `json:"approvalPolicy,omitempty"`
	SandboxPolicy     *SandboxPolicy     `json:"sandboxPolicy,omitempty"`
	ServiceTier       *string            `json:"serviceTier,omitempty"`
	CollaborationMode *CollaborationMode `json:"collaborationMode,omitempty"`
}

// ConfigReadResult is the subset of config/read used by Mako.
type ConfigReadResult struct {
	Config struct {
		Model                 string          `json:"model,omitempty"`
		ModelProvider         string          `json:"model_provider,omitempty"`
		ModelReasoningEffort  string          `json:"model_reasoning_effort,omitempty"`
		ApprovalPolicy        json.RawMessage `json:"approval_policy,omitempty"`
		SandboxMode           string          `json:"sandbox_mode,omitempty"`
		ServiceTier           string          `json:"service_tier,omitempty"`
		DeveloperInstructions string          `json:"developer_instructions,omitempty"`
	} `json:"config"`
}

// ThreadGoal is a Codex thread's tracked long-running goal state.
type ThreadGoal struct {
	ThreadID        string `json:"threadId,omitempty"`
	ThreadIDSnake   string `json:"thread_id,omitempty"`
	Objective       string `json:"objective"`
	Status          string `json:"status"` // active, paused, blocked, usageLimited, budgetLimited, complete
	TokenBudget     *int64 `json:"tokenBudget,omitempty"`
	TokensUsed      int64  `json:"tokensUsed,omitempty"`
	TimeUsedSeconds int64  `json:"timeUsedSeconds,omitempty"`
	CreatedAt       int64  `json:"createdAt,omitempty"`
	UpdatedAt       int64  `json:"updatedAt,omitempty"`
}

// ResolvedThreadID returns the thread ID carried on g in either camelCase or snake_case.
func (g *ThreadGoal) ResolvedThreadID() string {
	if g == nil {
		return ""
	}
	if id := strings.TrimSpace(g.ThreadID); id != "" {
		return id
	}
	return strings.TrimSpace(g.ThreadIDSnake)
}

type ThreadGoalUpdatedNotification struct {
	ThreadID      string      `json:"threadId,omitempty"`
	ThreadIDSnake string      `json:"thread_id,omitempty"`
	TurnID        *string     `json:"turnId,omitempty"`
	Goal          *ThreadGoal `json:"goal,omitempty"`
}

// ResolvedThreadID returns the thread ID carried by the notification or its nested goal.
func (n ThreadGoalUpdatedNotification) ResolvedThreadID() string {
	if id := strings.TrimSpace(n.ThreadID); id != "" {
		return id
	}
	if id := strings.TrimSpace(n.ThreadIDSnake); id != "" {
		return id
	}
	return n.Goal.ResolvedThreadID()
}

type ThreadGoalClearedNotification struct {
	ThreadID      string `json:"threadId,omitempty"`
	ThreadIDSnake string `json:"thread_id,omitempty"`
}

// ResolvedThreadID returns the thread ID carried by the cleared notification.
func (n ThreadGoalClearedNotification) ResolvedThreadID() string {
	if id := strings.TrimSpace(n.ThreadID); id != "" {
		return id
	}
	return strings.TrimSpace(n.ThreadIDSnake)
}

type ThreadGoalSetParams struct {
	ThreadID    string  `json:"threadId"`
	Objective   *string `json:"objective,omitempty"`
	Status      *string `json:"status,omitempty"`
	TokenBudget *int64  `json:"tokenBudget,omitempty"`
}

type ThreadGoalSetResult struct {
	Goal *ThreadGoal `json:"goal,omitempty"`
}

type ThreadGoalClearParams struct {
	ThreadID string `json:"threadId"`
}

type ThreadGoalClearResult struct {
	Cleared *bool `json:"cleared,omitempty"`
}

// ModelListParams requests available models from codex app-server.
type ModelListParams struct {
	Cursor        *string `json:"cursor,omitempty"`
	IncludeHidden *bool   `json:"includeHidden,omitempty"`
	Limit         *int    `json:"limit,omitempty"`
}

type ReasoningEffortOption struct {
	ReasoningEffort string `json:"reasoningEffort"`
	Description     string `json:"description,omitempty"`
}

type ModelServiceTier struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

type ModelListEntry struct {
	ID                        string                  `json:"id"`
	Model                     string                  `json:"model"`
	DisplayName               string                  `json:"displayName"`
	Hidden                    bool                    `json:"hidden"`
	SupportedReasoningEfforts []ReasoningEffortOption `json:"supportedReasoningEfforts"`
	DefaultReasoningEffort    string                  `json:"defaultReasoningEffort,omitempty"`
	ServiceTiers              []ModelServiceTier      `json:"serviceTiers,omitempty"`
	DefaultServiceTier        string                  `json:"defaultServiceTier,omitempty"`
	AdditionalSpeedTiers      []string                `json:"additionalSpeedTiers,omitempty"`
	IsDefault                 bool                    `json:"isDefault,omitempty"`
}

type ModelListResult struct {
	Data       []ModelListEntry `json:"data"`
	NextCursor *string          `json:"nextCursor,omitempty"`
}

// Initialize performs the initialize request + initialized notification handshake.
func (c *AppServerClient) Initialize(ctx context.Context, name, version string, experimentalAPI bool) (InitializeResult, error) {
	clientName := cmp.Or(name, "mako")
	title := "Mako"
	ver := cmp.Or(version, "0.1.0")
	if clientName == NonOriginatingClientName {
		title = NonOriginatingClientTitle
		ver = cmp.Or(version, NonOriginatingClientVersion)
	}
	params := InitializeParams{
		ClientInfo: ClientInfo{
			Name:    clientName,
			Title:   title,
			Version: ver,
		},
		Capabilities: &InitializeCapabilities{ExperimentalAPI: experimentalAPI},
	}
	return c.initialize(ctx, params)
}

// initialize performs the handshake with caller-built params, so the one-shot
// stdio entry points send exactly the identity they need.
func (c *AppServerClient) initialize(ctx context.Context, params InitializeParams) (InitializeResult, error) {
	var res InitializeResult
	if err := c.Call(ctx, "initialize", params, &res); err != nil {
		return res, err
	}
	if err := c.Notify("initialized", nil); err != nil {
		return res, err
	}
	return res, nil
}

func (c *AppServerClient) ThreadStart(ctx context.Context, params ThreadStartParams) (ThreadStartResult, error) {
	var res ThreadStartResult
	err := c.Call(ctx, "thread/start", params, &res)
	return res, err
}

func (c *AppServerClient) ThreadResume(ctx context.Context, params ThreadResumeParams) (ThreadResumeResult, error) {
	var res ThreadResumeResult
	err := c.Call(ctx, "thread/resume", params, &res)
	return res, err
}

func (c *AppServerClient) ThreadRead(ctx context.Context, threadID string, includeTurns bool) (ThreadReadResult, error) {
	var res ThreadReadResult
	err := c.Call(ctx, "thread/read", ThreadReadParams{ThreadID: threadID, IncludeTurns: includeTurns}, &res)
	return res, err
}

func (c *AppServerClient) ThreadLoadedList(ctx context.Context) (ThreadLoadedListResult, error) {
	var res ThreadLoadedListResult
	err := c.Call(ctx, "thread/loaded/list", struct{}{}, &res)
	return res, err
}

func (c *AppServerClient) ThreadUnarchive(ctx context.Context, threadID string) error {
	return c.Call(ctx, "thread/unarchive", struct {
		ThreadID string `json:"threadId"`
	}{ThreadID: threadID}, nil)
}

func (c *AppServerClient) ThreadFork(ctx context.Context, params ThreadForkParams) (ThreadForkResult, error) {
	var res ThreadForkResult
	err := c.Call(ctx, "thread/fork", params, &res)
	return res, err
}

func (c *AppServerClient) ThreadUnsubscribe(ctx context.Context, threadID string) error {
	return c.Call(ctx, "thread/unsubscribe", struct {
		ThreadID string `json:"threadId"`
	}{ThreadID: threadID}, nil)
}

func (c *AppServerClient) ThreadRollback(ctx context.Context, threadID string, numTurns int) (ThreadRollbackResult, error) {
	var res ThreadRollbackResult
	err := c.Call(ctx, "thread/rollback", ThreadRollbackParams{ThreadID: threadID, NumTurns: numTurns}, &res)
	return res, err
}

func (c *AppServerClient) ThreadBackgroundTerminalsList(ctx context.Context, threadID string) ([]BackgroundTerminal, error) {
	var out []BackgroundTerminal
	var cursor string
	for range 16 {
		var res BackgroundTerminalsListResult
		if err := c.Call(ctx, "thread/backgroundTerminals/list", BackgroundTerminalsListParams{
			ThreadID: threadID,
			Cursor:   cursor,
		}, &res); err != nil {
			return nil, err
		}
		out = append(out, res.Data...)
		if res.NextCursor == nil || *res.NextCursor == "" {
			break
		}
		cursor = *res.NextCursor
	}
	return out, nil
}

func (c *AppServerClient) beginInterrupt() {
	c.interruptMu.Lock()
	if c.interruptCount == 0 {
		c.interruptDone = make(chan struct{})
	}
	c.interruptCount++
	c.interruptMu.Unlock()
}

func (c *AppServerClient) endInterrupt() {
	c.interruptMu.Lock()
	c.interruptCount--
	if c.interruptCount == 0 && c.interruptDone != nil {
		close(c.interruptDone)
		c.interruptDone = nil
	}
	c.interruptMu.Unlock()
}

// WaitPendingInterrupt blocks until any in-flight TurnInterrupt RPC finishes
// (or ctx is cancelled), preventing a stale turn/interrupt from racing ahead
// and aborting a subsequently started turn.
func (c *AppServerClient) WaitPendingInterrupt(ctx context.Context) error {
	for {
		c.interruptMu.Lock()
		done := c.interruptDone
		c.interruptMu.Unlock()
		if done == nil {
			return nil
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *AppServerClient) ThreadQueueAdd(ctx context.Context, params ThreadQueueAddParams) (ThreadQueueAddResult, error) {
	if err := c.WaitPendingInterrupt(ctx); err != nil {
		return ThreadQueueAddResult{}, err
	}
	var res ThreadQueueAddResult
	err := c.Call(ctx, "thread/queue/add", params, &res)
	return res, err
}

// ThreadQueueDelete takes a submission out of the queue of a thread, and reports
// whether it was still in it: if not, a turn has begun with it.
func (c *AppServerClient) ThreadQueueDelete(ctx context.Context, threadID, submissionID string) (bool, error) {
	var res struct {
		Deleted bool `json:"deleted"`
	}
	err := c.Call(ctx, "thread/queue/delete", struct {
		ThreadID           string `json:"threadId"`
		QueuedSubmissionID string `json:"queuedSubmissionId"`
	}{threadID, submissionID}, &res)
	return res.Deleted, err
}

func (c *AppServerClient) TurnStart(ctx context.Context, params TurnStartParams) (TurnStartResult, error) {
	if err := c.WaitPendingInterrupt(ctx); err != nil {
		return TurnStartResult{}, err
	}
	var res TurnStartResult
	err := c.Call(ctx, "turn/start", params, &res)
	return res, err
}

func (c *AppServerClient) TurnSteer(ctx context.Context, params TurnSteerParams) (TurnSteerResult, error) {
	if err := c.WaitPendingInterrupt(ctx); err != nil {
		return TurnSteerResult{}, err
	}
	var res TurnSteerResult
	err := c.Call(ctx, "turn/steer", params, &res)
	return res, err
}

// StartTurnInterrupt registers the pending interrupt synchronously before
// dispatching JSON-RPC `turn/interrupt` asynchronously, returning a channel
// that receives the RPC result. Because registration happens before return,
// subsequent TurnStart / ThreadQueueAdd / TurnSteer calls on this client are
// guaranteed to serialize behind the interrupt even before the RPC goroutine
// is scheduled.
func (c *AppServerClient) StartTurnInterrupt(ctx context.Context, params TurnInterruptParams) <-chan error {
	done := make(chan error, 1)
	if params.ThreadID == "" || params.TurnID == "" {
		done <- nil
		close(done)
		return done
	}
	c.beginInterrupt()
	go func() {
		defer c.endInterrupt()
		done <- c.Call(ctx, "turn/interrupt", params, nil)
		close(done)
	}()
	return done
}

// TurnInterrupt requests cancellation of an active Codex turn via JSON-RPC
// `turn/interrupt`. While in flight, subsequent TurnStart / ThreadQueueAdd /
// TurnSteer calls on this client wait for TurnInterrupt to settle first.
func (c *AppServerClient) TurnInterrupt(ctx context.Context, params TurnInterruptParams) error {
	return <-c.StartTurnInterrupt(ctx, params)
}

func (c *AppServerClient) RateLimitsRead(ctx context.Context) (RateLimitsReadResult, error) {
	var res RateLimitsReadResult
	err := c.Call(ctx, "account/rateLimits/read", struct{}{}, &res)
	return res, err
}

func (c *AppServerClient) ConfigRead(ctx context.Context) (ConfigReadResult, error) {
	var res ConfigReadResult
	err := c.Call(ctx, "config/read", struct{}{}, &res)
	return res, err
}

func (c *AppServerClient) ModelList(ctx context.Context, params ModelListParams) (ModelListResult, error) {
	var res ModelListResult
	err := c.Call(ctx, "model/list", params, &res)
	return res, err
}

// ListAllModels paginates `model/list` (excluding hidden models) and returns
// deduplicated entries in server order.
func (c *AppServerClient) ListAllModels(ctx context.Context) ([]ModelListEntry, error) {
	includeHidden := false
	var cursor *string
	var out []ModelListEntry
	seen := map[string]bool{}
	for range 20 {
		res, err := c.ModelList(ctx, ModelListParams{
			Cursor:        cursor,
			IncludeHidden: &includeHidden,
		})
		if err != nil {
			return nil, err
		}
		for _, m := range res.Data {
			id := cmp.Or(m.ID, m.Model)
			if id == "" || m.Hidden || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, m)
		}
		if res.NextCursor == nil || *res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	return out, nil
}

// ModelEntriesToInfos converts ModelListEntry rows into Mako's ModelInfo slice
// and returns the catalog's default model ID and default reasoning effort.
func ModelEntriesToInfos(entries []ModelListEntry) (models []agent.ModelInfo, defaultModel, defaultEffort string) {
	models = make([]agent.ModelInfo, 0, len(entries))
	seen := map[string]bool{}
	for _, m := range entries {
		id := cmp.Or(m.ID, m.Model)
		if id == "" || m.Hidden || seen[id] {
			continue
		}
		seen[id] = true
		efforts := make([]string, 0, len(m.SupportedReasoningEfforts))
		for _, r := range m.SupportedReasoningEfforts {
			if r.ReasoningEffort != "" && !slices.Contains(efforts, r.ReasoningEffort) {
				efforts = append(efforts, r.ReasoningEffort)
			}
		}
		models = append(models, agent.ModelInfo{
			ID:      id,
			Name:    cmp.Or(m.DisplayName, id),
			Efforts: efforts,
		})
		if m.IsDefault && defaultModel == "" {
			defaultModel = id
			defaultEffort = m.DefaultReasoningEffort
		}
	}
	return models, defaultModel, defaultEffort
}

func (c *AppServerClient) ThreadSettingsUpdate(ctx context.Context, params ThreadSettingsUpdateParams) error {
	return c.Call(ctx, "thread/settings/update", params, nil)
}

func (c *AppServerClient) ThreadGoalSet(ctx context.Context, params ThreadGoalSetParams) (ThreadGoalSetResult, error) {
	var res ThreadGoalSetResult
	err := c.Call(ctx, "thread/goal/set", params, &res)
	return res, err
}

func (c *AppServerClient) ThreadGoalClear(ctx context.Context, threadID string) (ThreadGoalClearResult, error) {
	var res ThreadGoalClearResult
	err := c.Call(ctx, "thread/goal/clear", ThreadGoalClearParams{ThreadID: threadID}, &res)
	return res, err
}

// QueryModelsStdio runs a short-lived `codex app-server --stdio` subprocess,
// handshakes over NDJSON, paginates `model/list`, and converts non-hidden models.
func QueryModelsStdio(ctx context.Context, program string, env map[string]string) ([]agent.ModelInfo, error) {
	if program == "" {
		return nil, errors.New("codex: empty program")
	}
	c, err := spawnStdio(ctx, []string{program, "app-server", "--stdio"}, env)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return queryModels(ctx, c)
}

func queryModels(ctx context.Context, c *AppServerClient) ([]agent.ModelInfo, error) {
	if _, err := c.initialize(ctx, InitializeParams{
		ClientInfo: ClientInfo{Name: "mako", Title: "Mako", Version: "1"},
	}); err != nil {
		return nil, err
	}
	return c.visibleModels(ctx)
}

// visibleModels lists every non-hidden model (ListAllModels) as ModelInfo;
// the first occurrence of an ID wins.
func (c *AppServerClient) visibleModels(ctx context.Context) ([]agent.ModelInfo, error) {
	entries, err := c.ListAllModels(ctx)
	if err != nil {
		return nil, err
	}
	models, _, _ := ModelEntriesToInfos(entries)
	return models, nil
}
