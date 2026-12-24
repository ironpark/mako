package opencode

import (
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestQueueOnEnterKeepsOtherSettings(t *testing.T) {
	l := agent.Launch{Command: []string{"opencode"}, Env: map[string]string{cliConfigEnv: `{"mouse":false,"keybinds":{"app.exit":"ctrl+q"}}`}}
	if err := New().QueueOnEnter(&l); err != nil {
		t.Fatal(err)
	}
	want := `{"keybinds":{"app.exit":"ctrl+q","input.submit":"\u003cleader\u003ereturn","prompt.queue":"return"},"mouse":false}`
	if l.Env[cliConfigEnv] != want {
		t.Fatalf("config = %s", l.Env[cliConfigEnv])
	}
	own := `{"keybinds":{"prompt.queue":"tab"}}`
	l.Env[cliConfigEnv] = own
	if err := New().QueueOnEnter(&l); err != nil || l.Env[cliConfigEnv] != own {
		t.Fatalf("config = %s (%v)", l.Env[cliConfigEnv], err)
	}
}
