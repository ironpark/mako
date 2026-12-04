package agentcli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestTokenFileHelpers(t *testing.T) {
	t.Parallel()

	key := TokenFileKey("sess-123")
	if len(key) != 32 {
		t.Fatalf("TokenFileKey length = %d, want 32", len(key))
	}
	if key != TokenFileKey("sess-123") {
		t.Fatal("TokenFileKey is not deterministic")
	}

	dir := t.TempDir()
	hookPath := HookTokenFile(dir, "sess-123")
	agentPath := AgentTokenFile(dir, "sess-123")
	if hookPath != filepath.Join(dir, HookTokenDir, key) {
		t.Fatalf("HookTokenFile = %q", hookPath)
	}
	if agentPath != filepath.Join(dir, AgentTokenDir, key) {
		t.Fatalf("AgentTokenFile = %q", agentPath)
	}

	if got := ReadTokenFile(hookPath); got != "" {
		t.Fatalf("ReadTokenFile missing = %q, want empty", got)
	}
	if err := os.MkdirAll(filepath.Dir(hookPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hookPath, []byte("  tok-abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadHookToken(filepath.Join(dir, HooksSock), "sess-123"); got != "tok-abc" {
		t.Fatalf("ReadHookToken = %q, want tok-abc", got)
	}
	if err := os.MkdirAll(filepath.Dir(agentPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agentPath, []byte("tok-xyz\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadAgentToken(filepath.Join(dir, AgentCLISock), "sess-123"); got != "tok-xyz" {
		t.Fatalf("ReadAgentToken = %q, want tok-xyz", got)
	}
}

func TestToolUsableInScope(t *testing.T) {
	t.Parallel()

	if !ToolUsableInScope("", ScopeContext{}) {
		t.Fatal("empty scope should be usable")
	}
	if !ToolUsableInScope(protocol.ScopeGlobal, ScopeContext{}) {
		t.Fatal("global scope should be usable")
	}
	if ToolUsableInScope(protocol.ScopeSession, ScopeContext{}) {
		t.Fatal("session scope should require SessionID")
	}
	if !ToolUsableInScope(protocol.ScopeSession, ScopeContext{SessionID: "s1"}) {
		t.Fatal("session scope should succeed with SessionID")
	}
	if ToolUsableInScope(protocol.ScopeProject, ScopeContext{}) {
		t.Fatal("project scope should require ProjectID")
	}
	if !ToolUsableInScope(protocol.ScopeProject, ScopeContext{ProjectID: "p1"}) {
		t.Fatal("project scope should succeed with ProjectID")
	}
	if ToolUsableInScope(protocol.ScopeSpace, ScopeContext{}) {
		t.Fatal("space scope should require SpaceID")
	}
	if !ToolUsableInScope(protocol.ScopeSpace, ScopeContext{SpaceID: "sp1"}) {
		t.Fatal("space scope should succeed with SpaceID")
	}
	if ToolUsableInScope("unknown", ScopeContext{SessionID: "s1", ProjectID: "p1", SpaceID: "sp1"}) {
		t.Fatal("unknown scope should be rejected")
	}
}

func TestWireJSONParity(t *testing.T) {
	t.Parallel()

	var reply HookReply
	if err := json.Unmarshal([]byte(`{"retry":true}`), &reply); err != nil {
		t.Fatal(err)
	}
	if !reply.Retry {
		t.Fatal("HookReply.Retry should unmarshal true")
	}

	tool := ContributedTool{
		PluginID:    "git",
		ID:          "status",
		MCPName:     "plugin_git_status",
		Description: "git status",
		Scope:       "project",
		Schema:      map[string]any{"type": "object"},
	}
	raw, err := json.Marshal(tool)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"PluginID", "ID", "MCPName", "Description", "Scope", "Schema"} {
		if _, ok := m[key]; !ok {
			t.Fatalf("ContributedTool JSON missing %q: %s", key, raw)
		}
	}
}
