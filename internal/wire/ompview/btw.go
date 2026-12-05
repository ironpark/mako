package ompview

type BTWSession struct {
	ConversationID string `json:"conversationId"`
}

type BTWStart struct {
	BTWSession
	Question string `json:"question"`
	TopicID  string `json:"topicId,omitempty"`
	Suggest  bool   `json:"suggest,omitempty"`
}

type BTWCancel struct {
	BTWSession
	TopicID   string `json:"topicId"`
	Turn      int    `json:"turn"`
	CreatedAt int64  `json:"createdAt"`
}

type BTWSnapshotRequest struct {
	BTWSession
	Cursor BTWCursor `json:"cursor"`
}

type BTWCursor struct {
	Epoch   int64  `json:"epoch"`
	Version uint64 `json:"version"`
	Records uint64 `json:"records"`
}

type BTWHistory struct {
	Cursor BTWCursor  `json:"cursor"`
	Topics []BTWTopic `json:"topics"`
}

type BTWSnapshot struct {
	Cursor BTWCursor  `json:"cursor"`
	Change *BTWChange `json:"change,omitempty"`
}

type BTWChange struct {
	TopicID string  `json:"topicId"`
	Index   int     `json:"index"`
	Turn    BTWTurn `json:"turn"`
}

type BTWStatus string

const (
	BTWRunning     BTWStatus = "running"
	BTWComplete    BTWStatus = "complete"
	BTWCancelled   BTWStatus = "cancelled"
	BTWError       BTWStatus = "error"
	BTWInterrupted BTWStatus = "interrupted"
)

type BTWTopic struct {
	ID    string    `json:"id"`
	Turns []BTWTurn `json:"turns"`
}

type BTWTurn struct {
	Question  string    `json:"question"`
	Answer    string    `json:"answer"`
	Injection string    `json:"injection,omitempty"`
	Status    BTWStatus `json:"status"`
	CreatedAt int64     `json:"createdAt"`
	Error     string    `json:"error,omitempty"`
}
