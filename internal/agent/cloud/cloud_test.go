package cloud

import (
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestResumedConversationKeepsItsIDAndNotThePrompt(t *testing.T) {
	a := New()
	l := agent.Launch{Command: []string{"mako-cloud", "--no-context"}}
	a.ConfigureLaunch(&l, agent.LaunchOptions{Permission: "auto"})
	command, ok := a.Pin(append(l.Command, a.PromptArgs("-x Fix it")...), "one")
	if !ok || a.ArgumentID(command) != "one" {
		t.Fatalf("pinned %q as %q", command, a.ArgumentID(command))
	}
	if got, want := a.Resume(command, "one"), []string{"mako-cloud", "--session-id", "one", "--no-context", "--permission-mode", "auto"}; !slices.Equal(got, want) {
		t.Errorf("resumed with %q, want %q", got, want)
	}
}
