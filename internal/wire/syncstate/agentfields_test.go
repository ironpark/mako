package syncstate

import (
	"encoding/json"
	"reflect"
	"testing"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
)

// Every setting of an agent and of a profile is synced, but for those named
// here as the node's own: one added to either and forgotten would be lost on
// each node a peer's definition is applied to.
func TestEveryAgentSettingIsSynced(t *testing.T) {
	on, off := true, false
	servers := []string{"mako"}
	claude := agentspec.ClaudeSettings{CommitSignature: &on, AgentsMDFallback: &off, AutoMemory: &off}
	agy := agentspec.AgySettings{OrchestratorPlanner: "planner", OrchestratorExecutor: "executor"}
	profile := agentspec.Profile{
		Name: "client", Description: "For the client", Args: []string{"--strict"}, ReplaceArgs: true,
		Env: map[string]string{"TOKEN": "secret"}, Model: "haiku", Effort: "low", Fast: &on, Permission: "plan", Yolo: &off,
		Sandbox: "workspace", MCPMode: agentspec.MCPModeCode, ContextServers: &servers, AllowAgent: &off, AllowMetaPrompt: &off,
		Claude: claude, Agy: agy, Avatar: agentspec.Avatar{Bot: "cat"},
	}
	agent := agentspec.Agent{
		Command: []string{"claude"}, Args: []string{"--verbose"}, Env: map[string]string{"TOKEN": "secret"},
		Profiles: []agentspec.Profile{profile}, Model: "opus", Effort: "high", Fast: &on, Permission: "yolo", Yolo: true,
		Sandbox: "workspace", MCPMode: agentspec.MCPModeHybrid, Enabled: &on, AllowAgent: &off, AllowMetaPrompt: &off,
		Claude: claude, Agy: agy, Avatar: agentspec.Avatar{Bot: "brain"},
		Protocol: agentspec.ProtocolACP,
		ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2, Transport: agentspec.ACPTransportHTTP, AllowFS: true, AllowTerminal: true, AuthMethod: "login"},
	}
	data, err := MarshalAgent(agent)
	if err != nil {
		t.Fatal(err)
	}
	var synced agentspec.Agent
	if err := json.Unmarshal(data, &synced); err != nil {
		t.Fatal(err)
	}
	synced = MergeLocalAgentEnv(synced, agentspec.Agent{}) // as a peer applies it

	check := func(kind string, sent, got any, own map[string]bool) {
		t.Helper()
		a, b := reflect.ValueOf(sent), reflect.ValueOf(got)
		for i := range a.NumField() {
			name := a.Type().Field(i).Name
			switch {
			case a.Field(i).IsZero():
				t.Errorf("%s.%s is not set by this test: set it, and sync it", kind, name)
			case own[name]:
				if !b.Field(i).IsZero() {
					t.Errorf("%s.%s, the node's own, was synced: %v", kind, name, b.Field(i))
				}
			case !reflect.DeepEqual(a.Field(i).Interface(), b.Field(i).Interface()):
				t.Errorf("%s.%s was sent as %+v and came as %+v", kind, name, a.Field(i), b.Field(i))
			}
		}
	}
	own := map[string]bool{"Env": true}
	check("Profile", profile, synced.Profiles[0], own)
	// The profiles are checked above.
	synced.Profiles, agent.Profiles = []agentspec.Profile{{Name: "client"}}, []agentspec.Profile{{Name: "client"}}
	check("Agent", agent, synced, own)
}

// A peer's edit of another setting leaves the MCP modes as they were.
func TestAPeersEditKeepsTheMCPModes(t *testing.T) {
	local := agentspec.Agent{
		Command: []string{"claude"}, MCPMode: agentspec.MCPModeCode,
		Profiles: []agentspec.Profile{{Name: "client", MCPMode: agentspec.MCPModeHybrid}},
	}
	peer := SanitizeAgent(local)
	peer.Model = "opus"
	got, conflict := ReconcileSyncedAgent("claude", peer, local, true)
	if conflict != nil {
		t.Fatalf("conflict: %+v", conflict)
	}
	if got.Model != "opus" || got.MCPMode != agentspec.MCPModeCode || got.Profiles[0].MCPMode != agentspec.MCPModeHybrid {
		t.Errorf("applied %+v", got)
	}
}

func TestAnMCPModeIsACustomization(t *testing.T) {
	if IsDefaultAgent("claude", agentspec.Agent{MCPMode: agentspec.MCPModeCode}) {
		t.Error("an agent with an MCP mode of its own is untouched")
	}
	for _, raw := range []string{"", " ", "telepathy"} {
		if a := (agentspec.Agent{MCPMode: raw}); !IsDefaultAgent("claude", a) {
			t.Errorf("mode %q, which says nothing, makes an agent customized", raw)
		}
	}
}
