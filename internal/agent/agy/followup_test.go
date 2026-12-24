package agy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

// What Enter does follows Mako's setting unless the user set agy's own, and a
// prompt sent the other way takes the alternate key.
func TestFollowUpsUseTheKeyThatDoesWhatWasAsked(t *testing.T) {
	const enter, altM = "\r", "\x1bm"
	for _, c := range []struct {
		name          string
		mode          agent.SubmitMode
		command       []string
		saved, keys   string // the user's settings.json and keybindings.json
		wantSetting   any    // queuedMessages in --settings
		queue, steers string // the keys that queue and steer; "" for an error
	}{
		{name: "steer", mode: agent.SubmitSteer, command: []string{"agy"},
			wantSetting: "send-immediately", queue: altM, steers: enter},
		{name: "queue", mode: agent.SubmitQueue, command: []string{"agy"},
			wantSetting: "queue", queue: enter, steers: altM},
		{name: "beside other settings", mode: agent.SubmitSteer, command: []string{"agy", "--settings", `{"agentMode":"plan"}`},
			wantSetting: "send-immediately", queue: altM, steers: enter},
		{name: "the user's in --settings", mode: agent.SubmitSteer, command: []string{"agy", `--settings={"queuedMessages":"queue"}`},
			wantSetting: "queue", queue: enter, steers: altM},
		{name: "the user's in settings.json", mode: agent.SubmitQueue, command: []string{"agy"}, saved: "\xef\xbb\xbf" + `{"queuedMessages":"send-immediately"}`,
			queue: altM, steers: enter},
		{name: "a settings.json that does not read", mode: agent.SubmitQueue, command: []string{"agy"}, saved: `{"queuedMessages":`,
			wantSetting: "queue", queue: enter, steers: altM},
		{name: "the alternate key rebound", mode: agent.SubmitSteer, command: []string{"agy"}, keys: `{"prompt.submit_alternate":["ctrl+g"]}`,
			wantSetting: "send-immediately", queue: "\x07", steers: enter},
		{name: "the alternate key unbound", mode: agent.SubmitSteer, command: []string{"agy"}, keys: `{"prompt.submit_alternate":[]}`,
			wantSetting: "send-immediately", steers: enter},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, ".gemini", "antigravity-cli")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			for name, body := range map[string]string{"settings.json": c.saved, "keybindings.json": c.keys} {
				if body == "" {
					continue
				}
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			l := agent.Launch{Command: c.command, Env: map[string]string{"HOME": home}}
			if err := New().WithFollowUp(&l, c.mode); err != nil {
				t.Fatal(err)
			}
			var doc map[string]any
			mergeSettingsFlag(l.Command, l.Env, func(d map[string]any) bool { doc = d; return false })
			if doc["queuedMessages"] != c.wantSetting {
				t.Errorf("command %q sets %v, want %v", l.Command, doc["queuedMessages"], c.wantSetting)
			}
			for mode, want := range map[agent.SubmitMode]string{agent.SubmitDefault: enter, agent.SubmitQueue: c.queue, agent.SubmitSteer: c.steers} {
				got, err := agent.SubmitKeys(New(), mode, agent.KeymapContext{Env: l.Env})
				if string(got) != want || (err != nil) != (want == "") {
					t.Errorf("mode %d types %q (%v), want %q", mode, got, err, want)
				}
			}
		})
	}
}

// The status line and the follow-up setting share one --settings.
func TestHooksAndFollowUpsShareTheSettingsFlag(t *testing.T) {
	l := agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": t.TempDir()}}
	if !New().WithHooks(&l, "/bin/mako hook /run/hooks.sock", "/bin/mako statusline /run/hooks.sock agy", "") {
		t.Fatal("no hooks")
	}
	if err := New().WithFollowUp(&l, agent.SubmitSteer); err != nil {
		t.Fatal(err)
	}
	if len(l.Command) != 3 || l.Command[1] != "--settings" {
		t.Fatalf("command = %q", l.Command)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(l.Command[2]), &doc); err != nil {
		t.Fatal(err)
	}
	if doc["statusLine"] == nil || doc["queuedMessages"] != "send-immediately" {
		t.Fatalf("settings = %v", doc)
	}
}
