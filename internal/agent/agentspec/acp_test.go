package agentspec

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveACPAgent(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "my-acp-agent")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := `{
		"protocol": "acp",
		"command": ["` + filepath.ToSlash(bin) + `", "--acp"],
		"model": "gpt-5",
		"effort": "high",
		"permission": "plan",
		"sandbox": "workspace",
		"acp": {"version": "v2", "allow_fs": true, "allow_terminal": false, "auth_method": "oauth"}
	}`
	var a Agent
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		t.Fatal(err)
	}
	if !a.IsACP() {
		t.Fatal("expected IsACP() == true")
	}
	if err := a.ValidateProtocol(); err != nil {
		t.Fatalf("ValidateProtocol: %v", err)
	}
	launch, err := Resolve("custom-acp", "", nil, nil, map[string]Agent{"custom-acp": a})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !launch.IsACP() || launch.Model != "gpt-5" || launch.Effort != "high" || launch.Permission != "plan" || launch.Sandbox != SandboxWorkspace {
		t.Fatalf("unexpected launch: %+v", launch)
	}
	if launch.ACP == nil || launch.ACP.Version != "v2" || !launch.ACP.AllowFS || launch.ACP.AllowTerminal || launch.ACP.AuthMethod != "oauth" {
		t.Fatalf("unexpected launch.ACP: %+v", launch.ACP)
	}

	// Unknown protocol and unknown acp.version are rejected.
	badProto := Agent{Command: []string{bin}, Protocol: "bogus"}
	if _, err := Resolve("bad", "", nil, nil, map[string]Agent{"bad": badProto}); err == nil {
		t.Fatal("expected error for unknown protocol")
	}
	badVer := Agent{Command: []string{bin}, Protocol: "acp", ACP: &ACPSettings{Version: "v99"}}
	if _, err := Resolve("badv", "", nil, nil, map[string]Agent{"badv": badVer}); err == nil {
		t.Fatal("expected error for unknown acp.version")
	}
}
