package cloud

import (
	"slices"
	"testing"
)

func TestResumedConversationKeepsItsIDAndNotThePrompt(t *testing.T) {
	a := New()
	command, ok := a.Pin(append([]string{"mako-cloud", "--no-context"}, a.PromptArgs("-x Fix it")...), "one")
	if !ok || a.ArgumentID(command) != "one" {
		t.Fatalf("pinned %q as %q", command, a.ArgumentID(command))
	}
	if got, want := a.Resume(command, "one"), []string{"mako-cloud", "--session-id", "one", "--no-context"}; !slices.Equal(got, want) {
		t.Errorf("resumed with %q, want %q", got, want)
	}
}
