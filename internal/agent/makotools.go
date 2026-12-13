package agent

import (
	"encoding/json"
	"strings"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// makoPrefixes are how agents name a tool of mako's MCP server: Claude
// Code's mcp__<server>__<tool>, Codex's <server>.<tool>, and the
// <server>__<tool> of others.
var makoPrefixes = []string{"mcp__mako__", "mako.", "mako__"}

// MakoTool is the name mako's MCP server gives the tool an agent calls
// name, and whether it is one of the server's at all.
func MakoTool(name string) (string, bool) {
	for _, p := range makoPrefixes {
		if rest, ok := strings.CutPrefix(name, p); ok && rest != "" {
			return rest, true
		}
	}
	return "", false
}

// makoCall reads a call of a tool of mako's own that has a kind: what it
// does and its arguments in the kind's form; ok false for any other.
func makoCall(name string, input json.RawMessage) (kind string, canon map[string]any, ok bool) {
	tool, ok := MakoTool(name)
	if !ok {
		return "", nil, false
	}
	in := Fields(input)
	switch tool {
	case "spawn_agent":
		return protocol.ToolSpawn, Canon(map[string]any{
			"agent": Str(in, "agent"), "profile": Str(in, "profile"), "name": Str(in, "name"),
			"node": Str(in, "node"), "prompt": Str(in, "prompt"),
		}), true
	case "send_message":
		return protocol.ToolMessage, Canon(map[string]any{"to": Str(in, "to"), "text": Str(in, "text")}), true
	}
	return "", nil, false
}
