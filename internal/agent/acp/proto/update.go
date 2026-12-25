package proto

import (
	"context"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"fmt"
	"strings"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"

	"github.com/ironpark/mako/internal/agent/acp"
)

// CompactionStatus describes a normalized ACP compaction lifecycle update.
type CompactionStatus string

const (
	CompactionInProgress CompactionStatus = "in_progress"
	CompactionCompleted  CompactionStatus = "completed"
	CompactionFailed     CompactionStatus = "failed"
	CompactionCancelled  CompactionStatus = "cancelled"
)

// SessionUpdate is a version-neutral ACP session/update notification.
type SessionUpdate struct {
	SessionID string
	Version   string // Version1 or Version2
	Body      UpdateBody
}

// UpdateBody is the sealed sum type of normalized ACP session update payloads.
type UpdateBody interface {
	isUpdateBody()
}

// ImageData carries a raw base64-encoded inline image from an ACP update.
type ImageData struct {
	MIMEType string
	Data     string
}

// TurnError describes a terminal turn error reported via v2 StateUpdateIdle.
type TurnError struct {
	Code         int
	Message      string
	AuthRequired bool
}

// IdleState describes the terminal payload of a v2 StateUpdateIdle transition.
type IdleState struct {
	Cancelled bool
	Error     *TurnError
}

type (
	// UserMessageChunk appends a replayed or echoed user text delta.
	UserMessageChunk struct {
		MessageID string
		Text      string
	}
	// UserMessageReplace replaces the current user message text (v2).
	UserMessageReplace struct {
		MessageID string
		Text      string
	}
	// AgentMessageChunk appends a streamed assistant text delta.
	AgentMessageChunk struct {
		MessageID string
		Text      string
	}
	// AgentMessageImage appends a streamed inline assistant image.
	AgentMessageImage struct {
		MessageID string
		MIMEType  string
		Data      string
	}
	// AgentMessageReplace replaces the current assistant message text and images (v2).
	AgentMessageReplace struct {
		MessageID string
		Text      string
		Images    []ImageData
	}
	// AgentThoughtChunk appends a streamed assistant thinking delta.
	AgentThoughtChunk struct {
		Text string
	}
	// AgentThoughtReplace replaces the current assistant thinking text (v2).
	AgentThoughtReplace struct {
		Text string
	}
	// ToolCallUpdate reports creation, progress, content chunk, or completion of a tool call.
	ToolCallUpdate struct {
		ID            string
		Name          string
		Title         string
		Kind          string
		Status        string
		RawInput      []byte
		RawOutput     []byte
		Locations     []string
		ContentText   string
		TermID        string
		AppendContent bool
	}
	// TerminalUpdate reports a v2 terminal output snapshot and/or exit code.
	TerminalUpdate struct {
		TerminalID string
		Output     []byte
		HasOutput  bool
		ExitCode   *int32
	}
	// TerminalOutputChunk appends decoded bytes to a v2 terminal buffer.
	TerminalOutputChunk struct {
		TerminalID string
		Data       []byte
	}
	// StateUpdate reports a v2 session running/idle state transition.
	StateUpdate struct {
		Running bool
		Idle    *IdleState
	}
	// PlanUpdate carries normalized execution plan entries.
	PlanUpdate struct {
		PlanID  string
		Entries []acp.PlanEntry
	}
	// AvailableCommandsUpdate replaces the session's advertised slash commands.
	AvailableCommandsUpdate struct {
		Commands []Command
	}
	// CurrentModeUpdate reports a legacy v1 current mode change.
	CurrentModeUpdate struct {
		ModeID string
	}
	// ConfigOptionsUpdate updates the session's dynamic config options.
	ConfigOptionsUpdate struct {
		Options []ConfigOption
	}
	// SessionInfoUpdate updates session metadata such as auto-title.
	SessionInfoUpdate struct {
		Title string
	}
	// TokenUsage reports the tokens of model calls not reported before.
	// Input leaves out what was read from the prompt cache, as mako counts
	// the two apart.
	TokenUsage struct {
		Input       uint64
		CachedInput uint64
		Output      uint64
	}

	// UsageUpdate reports context window utilization and USD cost.
	UsageUpdate struct {
		Used    uint64
		Size    uint64
		CostUSD float64
	}
	// NoticeUpdate reports an agent notice for display to the user.
	NoticeUpdate struct {
		Title       string
		Description string
	}
	// CompactionUpdate reports compaction progress/completion.
	CompactionUpdate struct {
		Status CompactionStatus
	}
	// PromptSuggestionsUpdate updates or clears the suggested next prompt.
	PromptSuggestionsUpdate struct {
		HasSuggestions bool
		First          string
	}
	// SubagentUpdate reports status/metadata for a spawned subagent session.
	SubagentUpdate struct {
		SessionID   string
		Title       string
		Description string
		Running     *bool
	}
)

func (UserMessageChunk) isUpdateBody()        {}
func (UserMessageReplace) isUpdateBody()      {}
func (AgentMessageChunk) isUpdateBody()       {}
func (AgentMessageImage) isUpdateBody()       {}
func (AgentMessageReplace) isUpdateBody()     {}
func (AgentThoughtChunk) isUpdateBody()       {}
func (AgentThoughtReplace) isUpdateBody()     {}
func (ToolCallUpdate) isUpdateBody()          {}
func (TerminalUpdate) isUpdateBody()          {}
func (TerminalOutputChunk) isUpdateBody()     {}
func (StateUpdate) isUpdateBody()             {}
func (PlanUpdate) isUpdateBody()              {}
func (AvailableCommandsUpdate) isUpdateBody() {}
func (CurrentModeUpdate) isUpdateBody()       {}
func (ConfigOptionsUpdate) isUpdateBody()     {}
func (SessionInfoUpdate) isUpdateBody()       {}
func (TokenUsage) isUpdateBody()              {}
func (UsageUpdate) isUpdateBody()             {}
func (NoticeUpdate) isUpdateBody()            {}
func (CompactionUpdate) isUpdateBody()        {}
func (PromptSuggestionsUpdate) isUpdateBody() {}
func (SubagentUpdate) isUpdateBody()          {}

// ClientHandler receives version-neutral ACP client callbacks.
type ClientHandler interface {
	OnSessionUpdate(ctx context.Context, update SessionUpdate) error
	OnRequestPermission(ctx context.Context, req PermissionRequest) PermissionDecision
}

// NewV1Client adapts a version-neutral ClientHandler to acp1.Client.
func NewV1Client(h ClientHandler) acp1.Client {
	return &v1ClientAdapter{h: h}
}

// NewV2Client adapts a version-neutral ClientHandler to acp2.Client.
func NewV2Client(h ClientHandler) acp2.Client {
	return &v2ClientAdapter{h: h}
}

type v1ClientAdapter struct{ h ClientHandler }

func (a *v1ClientAdapter) SessionUpdate(ctx context.Context, params *acp1.SessionNotification) error {
	upd, ok := NormalizeV1Update(params)
	if !ok {
		return nil
	}
	return a.h.OnSessionUpdate(ctx, upd)
}

func (a *v1ClientAdapter) RequestPermission(ctx context.Context, params *acp1.RequestPermissionRequest) (*acp1.RequestPermissionResponse, error) {
	return HandleV1Permission(ctx, params, a.h.OnRequestPermission), nil
}

type v2ClientAdapter struct{ h ClientHandler }

func (a *v2ClientAdapter) SessionUpdate(ctx context.Context, params *acp2.UpdateSessionNotification) error {
	upd, ok := NormalizeV2Update(params)
	if !ok {
		return nil
	}
	return a.h.OnSessionUpdate(ctx, upd)
}

func (a *v2ClientAdapter) RequestPermission(ctx context.Context, params *acp2.RequestPermissionRequest) (*acp2.RequestPermissionResponse, error) {
	return HandleV2Permission(ctx, params, a.h.OnRequestPermission), nil
}

// DecodeUpdateJSON unmarshals raw JSON-RPC session/update params for the given
// negotiated protocol version ("v1" or "v2") and normalizes it.
func DecodeUpdateJSON(version string, params []byte) (SessionUpdate, bool, error) {
	switch version {
	case Version1:
		var n acp1.SessionNotification
		if err := jsonv2.Unmarshal(params, &n); err != nil {
			return SessionUpdate{}, false, err
		}
		upd, ok := NormalizeV1Update(&n)
		return upd, ok, nil
	case Version2:
		var n acp2.UpdateSessionNotification
		if err := jsonv2.Unmarshal(params, &n); err != nil {
			return SessionUpdate{}, false, err
		}
		upd, ok := NormalizeV2Update(&n)
		return upd, ok, nil
	default:
		return SessionUpdate{}, false, fmt.Errorf("unknown ACP protocol version %q", version)
	}
}

// NormalizeV1Update translates an ACP v1 SessionNotification into a
// version-neutral SessionUpdate. Returns ok=false if params is nil or carries
// no recognized actionable payload.
func NormalizeV1Update(params *acp1.SessionNotification) (SessionUpdate, bool) {
	if params == nil {
		return SessionUpdate{}, false
	}
	upd := SessionUpdate{
		SessionID: string(params.SessionID),
		Version:   Version1,
	}
	switch u := params.Update.Variant().(type) {
	case acp1.SessionUpdateUserMessageChunk:
		if text, ok := acp1.TextOf(u.Content); ok {
			upd.Body = UserMessageChunk{MessageID: string(u.GetMessageID()), Text: text}
		}
	case acp1.SessionUpdateAgentMessageChunk:
		if text, ok := acp1.TextOf(u.Content); ok {
			upd.Body = AgentMessageChunk{MessageID: string(u.GetMessageID()), Text: text}
		} else if img, ok := u.Content.Variant().(acp1.ContentBlockImage); ok {
			upd.Body = AgentMessageImage{MessageID: string(u.GetMessageID()), MIMEType: img.MIMEType, Data: img.Data}
		}
	case acp1.SessionUpdateAgentThoughtChunk:
		if text, ok := acp1.TextOf(u.Content); ok {
			upd.Body = AgentThoughtChunk{Text: text}
		}
	case acp1.SessionUpdateToolCall:
		locs := make([]string, 0, len(u.Locations))
		for _, loc := range u.Locations {
			locs = append(locs, loc.Path)
		}
		contentText, termID := RenderV1ToolContent(u.Content)
		upd.Body = ToolCallUpdate{
			ID:          string(u.ToolCallID),
			Name:        u.GetName(),
			Title:       u.Title,
			Kind:        string(u.GetKind()),
			Status:      string(u.GetStatus()),
			RawInput:    u.RawInput,
			RawOutput:   u.RawOutput,
			Locations:   locs,
			ContentText: contentText,
			TermID:      termID,
		}
	case acp1.SessionUpdateToolCallUpdate:
		locs := make([]string, 0, len(u.Locations))
		for _, loc := range u.Locations {
			locs = append(locs, loc.Path)
		}
		contentText, termID := RenderV1ToolContent(u.Content)
		upd.Body = ToolCallUpdate{
			ID:          string(u.ToolCallID),
			Name:        u.GetName(),
			Title:       u.GetTitle(),
			Kind:        string(u.GetKind()),
			Status:      string(u.GetStatus()),
			RawInput:    u.RawInput,
			RawOutput:   u.RawOutput,
			Locations:   locs,
			ContentText: contentText,
			TermID:      termID,
		}
	case acp1.SessionUpdatePlan:
		entries := make([]acp.PlanEntry, 0, len(u.Entries))
		for _, e := range u.Entries {
			entries = append(entries, acp.PlanEntry{
				Content:  e.Content,
				Priority: string(e.Priority),
				Status:   string(e.Status),
			})
		}
		upd.Body = PlanUpdate{PlanID: "plan", Entries: entries}
	case acp1.SessionUpdatePlanUpdate:
		switch p := u.Plan.Variant().(type) {
		case acp1.PlanUpdateContentItems:
			entries := make([]acp.PlanEntry, 0, len(p.Entries))
			for _, e := range p.Entries {
				entries = append(entries, acp.PlanEntry{
					Content:  e.Content,
					Priority: string(e.Priority),
					Status:   string(e.Status),
				})
			}
			upd.Body = PlanUpdate{PlanID: string(p.PlanID), Entries: entries}
		case acp1.PlanUpdateContentMarkdown:
			if strings.TrimSpace(p.Content) != "" {
				upd.Body = PlanUpdate{
					PlanID:  string(p.PlanID),
					Entries: []acp.PlanEntry{{Content: p.Content, Status: "in_progress"}},
				}
			}
		}
	case acp1.SessionUpdateAvailableCommandsUpdate:
		upd.Body = AvailableCommandsUpdate{Commands: NormalizeV1Commands(u.AvailableCommands)}
	case acp1.SessionUpdateCurrentModeUpdate:
		upd.Body = CurrentModeUpdate{ModeID: string(u.CurrentModeID)}
	case acp1.SessionUpdateConfigOptionUpdate:
		upd.Body = ConfigOptionsUpdate{Options: NormalizeV1ConfigOptions(u.ConfigOptions)}
	case acp1.SessionUpdateSessionInfoUpdate:
		upd.Body = SessionInfoUpdate{Title: strings.TrimSpace(u.GetTitle())}
	case acp1.SessionUpdateUsageUpdate:
		costUSD := 0.0
		if c := u.GetCost(); c != nil && strings.EqualFold(c.Currency, "USD") {
			costUSD = c.Amount
		}
		upd.Body = UsageUpdate{Used: u.Used, Size: u.Size, CostUSD: costUSD}
	case acp1.SessionUpdateTokenUsage:
		n := u.Usage
		upd.Body = normalizeTokenUsage(n.TotalTokens, n.InputTokens, n.OutputTokens, n.GetCachedReadTokens())
	case acp1.SessionUpdateNotice:
		upd.Body = NoticeUpdate{Title: u.Title, Description: u.GetDescription()}
	case acp1.SessionUpdateCompactionUpdate:
		upd.Body = CompactionUpdate{Status: normalizeCompactionStatus(string(u.Status))}
	case acp1.SessionUpdatePromptSuggestionsUpdate:
		ps := PromptSuggestionsUpdate{HasSuggestions: len(u.Suggestions) > 0}
		if ps.HasSuggestions {
			ps.First = acp1.JoinTexts(u.Suggestions[0].Prompt)
		}
		upd.Body = ps
	case acp1.SessionUpdateSubagentUpdate:
		var running *bool
		if st, ok := u.State.Get(); ok {
			switch st.Variant().(type) {
			case acp1.StateUpdateRunning:
				v := true
				running = &v
			case acp1.StateUpdateIdle:
				v := false
				running = &v
			}
		}
		upd.Body = SubagentUpdate{
			SessionID:   string(u.SessionID),
			Title:       u.GetTitle(),
			Description: u.GetDescription(),
			Running:     running,
		}
	}
	return upd, upd.Body != nil
}

// NormalizeV2Update translates an ACP v2 UpdateSessionNotification into a
// version-neutral SessionUpdate. Returns ok=false if params is nil or carries
// no recognized actionable payload.
func NormalizeV2Update(params *acp2.UpdateSessionNotification) (SessionUpdate, bool) {
	if params == nil {
		return SessionUpdate{}, false
	}
	upd := SessionUpdate{
		SessionID: string(params.SessionID),
		Version:   Version2,
	}
	switch u := params.Update.Variant().(type) {
	case acp2.SessionUpdateUserMessageChunk:
		if text, ok := acp2.TextOf(u.Content); ok {
			upd.Body = UserMessageChunk{MessageID: string(u.MessageID), Text: text}
		}
	case acp2.SessionUpdateUserMessage:
		if blocks, ok := u.Content.Get(); ok {
			upd.Body = UserMessageReplace{MessageID: string(u.MessageID), Text: acp2.JoinTexts(blocks)}
		}
	case acp2.SessionUpdateAgentMessageChunk:
		if text, ok := acp2.TextOf(u.Content); ok {
			upd.Body = AgentMessageChunk{MessageID: string(u.MessageID), Text: text}
		} else if img, ok := u.Content.Variant().(acp2.ContentBlockImage); ok {
			upd.Body = AgentMessageImage{MessageID: string(u.MessageID), MIMEType: string(img.MIMEType), Data: img.Data}
		}
	case acp2.SessionUpdateAgentMessage:
		if blocks, ok := u.Content.Get(); ok {
			var imgs []ImageData
			for _, blk := range blocks {
				if img, ok := blk.Variant().(acp2.ContentBlockImage); ok && img.Data != "" {
					imgs = append(imgs, ImageData{MIMEType: string(img.MIMEType), Data: img.Data})
				}
			}
			upd.Body = AgentMessageReplace{
				MessageID: string(u.MessageID),
				Text:      acp2.JoinTexts(blocks),
				Images:    imgs,
			}
		}
	case acp2.SessionUpdateAgentThoughtChunk:
		if text, ok := acp2.TextOf(u.Content); ok {
			upd.Body = AgentThoughtChunk{Text: text}
		}
	case acp2.SessionUpdateAgentThought:
		if blocks, ok := u.Content.Get(); ok {
			upd.Body = AgentThoughtReplace{Text: acp2.JoinTexts(blocks)}
		}
	case acp2.SessionUpdateStateUpdate:
		if su, ok := normalizeV2StateUpdate(u.Value); ok {
			upd.Body = su
		}
	case acp2.SessionUpdateToolCallUpdate:
		locs := make([]string, 0, len(u.GetLocations()))
		for _, loc := range u.GetLocations() {
			locs = append(locs, string(loc.Path))
		}
		contentText, termID := RenderV2ToolContent(u.GetContent())
		upd.Body = ToolCallUpdate{
			ID:          string(u.ToolCallID),
			Name:        u.GetName(),
			Title:       u.GetTitle(),
			Kind:        string(u.GetKind()),
			Status:      string(u.GetStatus()),
			RawInput:    u.RawInput,
			RawOutput:   u.RawOutput,
			Locations:   locs,
			ContentText: contentText,
			TermID:      termID,
		}
	case acp2.SessionUpdateToolCallContentChunk:
		contentText, termID := RenderV2ToolContent([]acp2.ToolCallContent{u.Content})
		upd.Body = ToolCallUpdate{
			ID:            string(u.ToolCallID),
			ContentText:   contentText,
			TermID:        termID,
			AppendContent: true,
		}
	case acp2.SessionUpdateTerminalUpdate:
		tu := TerminalUpdate{TerminalID: string(u.TerminalID)}
		if out := u.GetOutput(); out != nil && out.Data != "" {
			if raw, err := base64.StdEncoding.DecodeString(out.Data); err == nil {
				tu.Output = raw
				tu.HasOutput = true
			}
		}
		if es := u.GetExitStatus(); es != nil && es.ExitCode != nil {
			v := int32(*es.ExitCode)
			tu.ExitCode = &v
		}
		upd.Body = tu
	case acp2.SessionUpdateTerminalOutputChunk:
		if raw, err := base64.StdEncoding.DecodeString(u.Data); err == nil && len(raw) > 0 {
			upd.Body = TerminalOutputChunk{TerminalID: string(u.TerminalID), Data: raw}
		}
	case acp2.SessionUpdatePlanUpdate:
		switch p := u.Plan.Variant().(type) {
		case acp2.PlanUpdateContentItems:
			entries := make([]acp.PlanEntry, 0, len(p.Entries))
			for _, e := range p.Entries {
				entries = append(entries, acp.PlanEntry{
					Content:  e.Content,
					Priority: string(e.Priority),
					Status:   string(e.Status),
				})
			}
			upd.Body = PlanUpdate{PlanID: string(p.PlanID), Entries: entries}
		case acp2.PlanUpdateContentMarkdown:
			if strings.TrimSpace(p.Content) != "" {
				upd.Body = PlanUpdate{
					PlanID:  string(p.PlanID),
					Entries: []acp.PlanEntry{{Content: p.Content, Status: "in_progress"}},
				}
			}
		}
	case acp2.SessionUpdateAvailableCommandsUpdate:
		upd.Body = AvailableCommandsUpdate{Commands: NormalizeV2Commands(u.AvailableCommands)}
	case acp2.SessionUpdateConfigOptionUpdate:
		upd.Body = ConfigOptionsUpdate{Options: NormalizeV2ConfigOptions(u.ConfigOptions)}
	case acp2.SessionUpdateSessionInfoUpdate:
		upd.Body = SessionInfoUpdate{Title: strings.TrimSpace(u.GetTitle())}
	case acp2.SessionUpdateUsageUpdate:
		costUSD := 0.0
		if cost := u.GetCost(); cost != nil && strings.EqualFold(cost.Currency, "USD") {
			costUSD = cost.Amount
		}
		upd.Body = UsageUpdate{Used: u.GetUsed(), Size: u.GetSize(), CostUSD: costUSD}
	case acp2.SessionUpdateTokenUsage:
		n := u.Usage
		upd.Body = normalizeTokenUsage(n.TotalTokens, n.InputTokens, n.OutputTokens, n.GetCachedReadTokens())
	case acp2.SessionUpdateNotice:
		upd.Body = NoticeUpdate{Title: u.Title, Description: u.GetDescription()}
	case acp2.SessionUpdateCompactionUpdate:
		upd.Body = CompactionUpdate{Status: normalizeCompactionStatus(string(u.GetStatus()))}
	case acp2.SessionUpdatePromptSuggestionsUpdate:
		ps := PromptSuggestionsUpdate{HasSuggestions: len(u.Suggestions) > 0}
		if ps.HasSuggestions {
			ps.First = acp2.JoinTexts(u.Suggestions[0].Prompt)
		}
		upd.Body = ps
	case acp2.SessionUpdateSubagentUpdate:
		var running *bool
		if st, ok := u.State.Get(); ok {
			switch st.Variant().(type) {
			case acp2.StateUpdateRunning:
				v := true
				running = &v
			case acp2.StateUpdateIdle:
				v := false
				running = &v
			}
		}
		upd.Body = SubagentUpdate{
			SessionID:   string(u.SessionID),
			Title:       u.GetTitle(),
			Description: u.GetDescription(),
			Running:     running,
		}
	}
	return upd, upd.Body != nil
}

// normalizeTokenUsage reads the counts of a token_usage update, of which an
// agent need send the total alone: one of input and output it leaves out is
// the rest of the total, and with neither the total counts as input.
func normalizeTokenUsage(total uint64, input, output *uint64, cached uint64) TokenUsage {
	var in, out uint64
	switch {
	case input != nil && output != nil:
		in, out = *input, *output
	case input != nil:
		in = *input
		out = total - min(in, total)
	case output != nil:
		out = *output
		in = total - min(out, total)
	default:
		in = total
	}
	cached = min(cached, in)
	return TokenUsage{Input: in - cached, CachedInput: cached, Output: out}
}

func normalizeCompactionStatus(raw string) CompactionStatus {
	switch CompactionStatus(raw) {
	case CompactionInProgress, CompactionCompleted, CompactionFailed, CompactionCancelled:
		return CompactionStatus(raw)
	default:
		return CompactionStatus(raw)
	}
}

func normalizeV2StateUpdate(st acp2.StateUpdate) (StateUpdate, bool) {
	switch v := st.Variant().(type) {
	case acp2.StateUpdateRunning:
		return StateUpdate{Running: true}, true
	case acp2.StateUpdateIdle:
		idle := &IdleState{}
		var errObj *acp2.Error
		switch iv := v.Value.Variant().(type) {
		case acp2.IdleStateUpdateCancelled:
			idle.Cancelled = true
		case acp2.IdleStateUpdateError:
			errObj = iv.GetError()
		}
		if errObj != nil {
			idle.Error = &TurnError{
				Code:         int(errObj.Code),
				Message:      errObj.Message,
				AuthRequired: errObj.Code == acp2.ErrorCodeAuthenticationRequired,
			}
		}
		return StateUpdate{Idle: idle}, true
	default:
		return StateUpdate{}, false
	}
}
