package agent

import (
	"encoding/json"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// noTools is a driver that knows no tool, as for a tool of an MCP server.
type noTools struct{}

func (noTools) Tool(string, json.RawMessage) (string, map[string]any) { return "", nil }
func (noTools) Output(_, text string) (string, int)                   { return text, -1 }

// Mako's own tools read the same whatever agent calls them and however it
// names its MCP servers' tools; a tool of the same name of another server,
// or the agent's own, is not mako's.
func TestMakosToolsHaveKindsWhateverTheAgentCallsThem(t *testing.T) {
	spawn := json.RawMessage(`{"agent":"codex","profile":"","name":"e2e probe","prompt":"write the probe"}`)
	for _, name := range []string{"mcp__mako__spawn_agent", "mako.spawn_agent", "mako__spawn_agent"} {
		msg := Call(noTools{}, "c1", name, spawn)
		if msg.GetKind() != protocol.ToolSpawn {
			t.Fatalf("%s: kind %q, want %q", name, msg.GetKind(), protocol.ToolSpawn)
		}
		in := Fields(json.RawMessage(msg.GetText()))
		if Str(in, "agent") != "codex" || Str(in, "prompt") != "write the probe" || in["profile"] != nil {
			t.Fatalf("%s: arguments %v", name, in)
		}
		if msg.GetDetail() != "e2e probe" {
			t.Fatalf("%s: detail %q", name, msg.GetDetail())
		}
	}
	msg := ToolCall("c2", "mcp__mako__send_message", json.RawMessage(`{"to":"abc","text":"done: two findings"}`))
	if msg.GetKind() != protocol.ToolMessage || msg.GetDetail() != "done: two findings" {
		t.Fatalf("send_message: kind %q detail %q", msg.GetKind(), msg.GetDetail())
	}
	for _, name := range []string{"spawn_agent", "mcp__other__spawn_agent", "makoish.spawn_agent", "mcp__mako__list_agents"} {
		if msg := ToolCall("c3", name, spawn); msg.GetKind() != "" {
			t.Fatalf("%s: kind %q, want none", name, msg.GetKind())
		}
	}
}
