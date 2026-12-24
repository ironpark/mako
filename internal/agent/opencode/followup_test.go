package opencode

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestQueueOnEnterLeavesTheKeysOfTheUsersFile(t *testing.T) {
	for _, c := range []struct {
		name, file, text string
		swapped, fails   bool
	}{
		{name: "no file", swapped: true},
		{name: "other keys", file: "cli.json", text: `{"keybinds":{"app.exit":"ctrl+q"}}`, swapped: true},
		{name: "queue key", file: "cli.json", text: "{\n  // mine\n  \"keybinds\": {\"prompt.queue\": \"tab\",},\n}"},
		{name: "submit key", file: "cli.json", text: `{"keybinds":{"input.submit":"ctrl+s"}}`},
		{name: "legacy file", file: "tui.json", text: `{"keybinds":{"prompt_queue":"tab"}}`},
		{name: "unreadable", file: "cli.json", text: `{"keybinds":`, fails: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if c.file != "" {
				if err := os.MkdirAll(filepath.Join(dir, "opencode"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "opencode", c.file), []byte(c.text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			l := agent.Launch{Command: []string{"opencode"}, Env: map[string]string{configPlace.RootEnv: dir, cliConfigEnv: ""}}
			if err := New().WithFollowUp(&l, agent.SubmitQueue); (err != nil) != c.fails {
				t.Fatalf("err = %v", err)
			}
			if got := l.Env[cliConfigEnv] != ""; got != c.swapped {
				t.Fatalf("swapped = %v: %s", got, l.Env[cliConfigEnv])
			}
		})
	}
}

func TestQueueOnEnterKeepsOtherSettings(t *testing.T) {
	t.Setenv(configPlace.RootEnv, t.TempDir())
	l := agent.Launch{Command: []string{"opencode"}, Env: map[string]string{cliConfigEnv: `{"mouse":false,"keybinds":{"app.exit":"ctrl+q"}}`}}
	if err := New().WithFollowUp(&l, agent.SubmitQueue); err != nil {
		t.Fatal(err)
	}
	want := `{"keybinds":{"app.exit":"ctrl+q","input.submit":"\u003cleader\u003ereturn","prompt.queue":"return"},"mouse":false}`
	if l.Env[cliConfigEnv] != want {
		t.Fatalf("config = %s", l.Env[cliConfigEnv])
	}
	own := `{"keybinds":{"prompt.queue":"tab"}}`
	l.Env[cliConfigEnv] = own
	if err := New().WithFollowUp(&l, agent.SubmitQueue); err != nil || l.Env[cliConfigEnv] != own {
		t.Fatalf("config = %s (%v)", l.Env[cliConfigEnv], err)
	}
}
