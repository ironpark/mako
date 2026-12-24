package codex

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
)

func TestQueueOnEnterSwapsKeys(t *testing.T) {
	dir := t.TempDir()
	l := agent.Launch{Command: []string{"codex", "resume", "x"}, Env: map[string]string{place.RootEnv: dir}}
	if err := New().WithFollowUp(&l, agent.SubmitQueue); err != nil {
		t.Fatal(err)
	}
	want := []string{"-c", `tui.keymap.composer.submit="tab"`, "-c", `tui.keymap.composer.queue="enter"`}
	if !slices.Equal(l.Command[1:5], want) || l.Command[5] != "resume" {
		t.Fatalf("command = %q", l.Command)
	}
	for mode, key := range map[agent.SubmitMode]string{agent.SubmitQueue: "\r", agent.SubmitSteer: "\t"} {
		got, err := agent.SubmitKeys(New(), mode, agent.KeymapContext{Env: l.Env})
		if err != nil || string(got) != key {
			t.Errorf("mode %d types %q (%v), want %q", mode, got, err, key)
		}
	}
	// A Codex behind an app server reads its keys in the terminal's process.
	split := appserver.SplitRemoteLaunch(l.Command)
	if !slices.Equal(split.TUIArgs[:4], want) || slices.Contains(split.ServerArgs, want[1]) {
		t.Fatalf("TUI %q, server %q", split.TUIArgs, split.ServerArgs)
	}
}

func TestQueueOnEnterLeavesTheUsersKeys(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[tui.keymap.composer]\nqueue = \"ctrl-q\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := agent.Launch{Command: []string{"codex"}, Env: map[string]string{place.RootEnv: dir}}
	if err := New().WithFollowUp(&l, agent.SubmitQueue); err != nil {
		t.Fatal(err)
	}
	if len(l.Command) != 1 || l.Env[agent.OnEnterEnv] != "" {
		t.Fatalf("launch = %+v", l)
	}
}
