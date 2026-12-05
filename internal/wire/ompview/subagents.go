package ompview

import "github.com/ironpark/mako/internal/wire/protocol"

type SubagentStatus string

const (
	SubagentPending   SubagentStatus = "pending"
	SubagentRunning   SubagentStatus = "running"
	SubagentCompleted SubagentStatus = "completed"
	SubagentFailed    SubagentStatus = "failed"
	SubagentAborted   SubagentStatus = "aborted"
)

func (s SubagentStatus) Active() bool { return s == SubagentPending || s == SubagentRunning }

type SubagentRef struct {
	ID  string `json:"id"`
	Run string `json:"run"`
}

type Subagent struct {
	SubagentRef
	Kind        string         `json:"kind,omitempty"`
	Description string         `json:"description,omitempty"`
	Status      SubagentStatus `json:"status"`
	ToolCalls   int32          `json:"toolCalls,omitempty"`
	Tool        string         `json:"tool,omitempty"`
	Detail      string         `json:"detail,omitempty"`
	Transcript  bool           `json:"transcript,omitempty"`
}

type SubagentMessagesRequest struct {
	SubagentRef
	FromByte int64 `json:"fromByte,omitempty"`
}

type SubagentMessages struct {
	NextByte int64                   `json:"nextByte"`
	Reset    bool                    `json:"reset,omitempty"`
	Messages []*protocol.ChatMessage `json:"messages,omitempty"`
}

type SubagentSteerRequest struct {
	SubagentRef
	Message string `json:"message"`
}

type SubagentCancelResult struct {
	Cancelled bool `json:"cancelled"`
}
