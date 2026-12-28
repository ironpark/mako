package sshdirect

import (
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/config"
)

func TestBuildSessionCommandRefusesSecretReferences(t *testing.T) {
	t.Parallel()
	host := config.SSHHost{ID: "h1", Host: "gpu.local"}
	agents := map[string]agentspec.Agent{
		"codex": {
			Command:  []string{"codex"},
			Profiles: []agentspec.Profile{{Name: "keyed", Env: map[string]string{"OPENAI_API_KEY": "op://v/openai/key"}}},
		},
	}
	for name, spec := range map[string]SessionLaunch{
		"request env": {Host: host, Agent: "codex", Env: map[string]string{"TOKEN": "keychain://svc/acct"}, LocalAgents: agents},
		"profile env": {Host: host, Agent: "codex", Profile: "keyed", LocalAgents: agents},
	} {
		argv, _, err := BuildSessionCommand(spec)
		if err == nil || !strings.Contains(err.Error(), "direct-SSH") {
			t.Fatalf("%s: started %v, %v", name, argv, err)
		}
		if strings.Contains(err.Error(), "op://v/") || strings.Contains(err.Error(), "keychain://svc") {
			t.Fatalf("%s: error names the reference: %v", name, err)
		}
	}
	// The agent without the profile reads none, and starts.
	if _, _, err := BuildSessionCommand(SessionLaunch{Host: host, Agent: "codex", LocalAgents: agents}); err != nil {
		t.Fatal(err)
	}
	// A value that only holds a reference's text is no reference.
	if _, _, err := BuildSessionCommand(SessionLaunch{Host: host, Agent: "shell", Env: map[string]string{"NOTE": "see op://v/i/f"}}); err != nil {
		t.Fatal(err)
	}
}
