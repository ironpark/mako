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
	// WithInstructions attaches composed instructions to l (CLI flags,
	// session file in dir, or hook payload). Returns true when delivered
	// natively.
	WithInstructions(l *Launch, text, dir string) bool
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
