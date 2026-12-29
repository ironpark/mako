package agent

// InstructionDelivery describes how a driver delivers composed session
// instructions to its underlying agent.
type InstructionDelivery uint8

const (
	// DeliveryNone falls back to the MCP server Instructions field.
	DeliveryNone InstructionDelivery = iota
	// DeliverySystemAppend appends instructions directly to the agent's
	// system or developer prompt (CLI flag, session file, or API field).
	DeliverySystemAppend
	// DeliverySessionHook injects instructions as a systemMessage via the
	// driver's SessionStart hook.
	DeliverySessionHook
)

// DefaultInstructionDeliveryDetail is the fallback mechanism label used when
// an agent receives Mako instructions via MCP rather than native delivery.
const DefaultInstructionDeliveryDetail = "Mako tools (MCP)"

// String returns the canonical wire/template name for the delivery mechanism
// ("mcp", "system", or "hook").
func (d InstructionDelivery) String() string {
	switch d {
	case DeliverySystemAppend:
		return "system"
	case DeliverySessionHook:
		return "hook"
	default:
		return "mcp"
	}
}

// InstructionMarker prefixes hook-injected system messages so drivers can
// filter Mako's injected instructions out of user-facing chat transcripts.
const InstructionMarker = "<!-- mako:instructions -->"

// InstructionDeliverer is an optional driver capability for natively delivering
// composed session instructions outside the MCP server Instructions field.
type InstructionDeliverer interface {
	InstructionDelivery() InstructionDelivery
	// InstructionDeliveryDetail returns a concise mechanism label for UI badges
	// and previews (e.g. "--append-system-prompt-file",
	// "developer_instructions", "SessionStart hook").
	InstructionDeliveryDetail() string
	// WithInstructions attaches composed instructions to l (CLI flags,
	// session file in dir, or hook payload). Returns true when delivered
	// natively.
	WithInstructions(l *Launch, text, dir string) bool
}

// InstructionRecorder is an optional driver capability for an agent that
// records the instructions a conversation starts with, and keeps to them when
// a later launch continues the conversation with others.
type InstructionRecorder interface {
	// RecordedInstructions reports whether command continues a conversation
	// that keeps its recorded instructions. fresh is the option, and its
	// value, that makes the agent read the launch's instructions instead; nil
	// when it has none. An agent version without that option must be one that
	// does not record instructions.
	RecordedInstructions(command []string) (recorded bool, fresh []string)
}

// InstructionDeliveryOf returns d's native instruction delivery mechanism, or
// DeliveryNone if d is nil or does not implement InstructionDeliverer.
func InstructionDeliveryOf(d Driver) InstructionDelivery {
	if d == nil {
		return DeliveryNone
	}
	if id, ok := d.(InstructionDeliverer); ok {
		return id.InstructionDelivery()
	}
	return DeliveryNone
}

// InstructionDeliveryDetailOf returns a concise mechanism label describing how
// d delivers session instructions natively, or DefaultInstructionDeliveryDetail
// when d is nil or falls back to MCP.
func InstructionDeliveryDetailOf(d Driver) string {
	if d == nil {
		return DefaultInstructionDeliveryDetail
	}
	id, ok := d.(InstructionDeliverer)
	if !ok {
		return DefaultInstructionDeliveryDetail
	}
	switch id.InstructionDelivery() {
	case DeliveryNone:
		return DefaultInstructionDeliveryDetail
	case DeliverySessionHook:
		if detail := id.InstructionDeliveryDetail(); detail != "" {
			return detail
		}
		return "SessionStart hook"
	case DeliverySystemAppend:
		if detail := id.InstructionDeliveryDetail(); detail != "" {
			return detail
		}
		return "system prompt"
	default:
		return DefaultInstructionDeliveryDetail
	}
}

// WaitGuidanceTools names the MCP/Code Mode messaging tools referenced in
// driver-specific wait guidance inside Mako Core instructions.
type WaitGuidanceTools struct {
	Watch       string
	ReadMessage string
	ReadHistory string
}

// WaitGuidanceProvider is an optional driver capability supplying agent-specific
// guidance on how Mako pushes incoming messages and notifications into that
// driver's session.
type WaitGuidanceProvider interface {
	WaitGuidance(tools WaitGuidanceTools) string
}

// WaitGuidanceOf returns d's custom wait guidance when d implements
// WaitGuidanceProvider, or "" so callers fall back to the default guidance.
func WaitGuidanceOf(d Driver, tools WaitGuidanceTools) string {
	if d == nil {
		return ""
	}
	if p, ok := d.(WaitGuidanceProvider); ok {
		return p.WaitGuidance(tools)
	}
	return ""
}
