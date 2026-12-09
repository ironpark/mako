package agent

// TurnState describes the latest user turn tracked from raw conversation log
// records, including whether the latest logged user turn is definitively
// complete at the record level (accounting for non-chat records such as
// reactive wakeup SYSTEM_MESSAGEs, tool calls, running states, and errors
// that Decoder.Line omits or normalizes).
type TurnState struct {
	LastAssistant string // latest logged assistant message text across turns
	LastUser      string // latest logged user prompt text
	LastUserAt    int64  // byte offset of LastUser's record in the log (-1 for none)
	AwaitingReply bool   // true when a user message was logged after the latest assistant text
	Complete      bool   // true only when the latest logged user turn is definitively finished
}

// TurnStateScanner scans raw conversation log lines in order to track TurnState.
type TurnStateScanner interface {
	Line(line []byte, offset int64)
	State() TurnState
}

// TurnStateDecoder is an optional capability for Logs drivers whose raw log
// records carry turn-completion signals (such as tool calls, record statuses,
// and reactive system wakeup records) not visible from ChatMessage output alone.
type TurnStateDecoder interface {
	NewTurnStateScanner() TurnStateScanner
}
