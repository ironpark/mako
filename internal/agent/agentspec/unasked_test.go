package agentspec

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// However an agent is told not to ask the user, it is seen to.
func TestRunsUnasked(t *testing.T) {
	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".claude", "settings.json"), []byte(`{"permissions":{"defaultMode":"bypassPermissions"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Programs by the agents' names, which need not be installed.
	bin := t.TempDir()
	program := func(agent string) string {
		name := agent
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		return filepath.Join(bin, name)
	}
	for _, agent := range []string{"claude", "codex"} {
		if err := os.WriteFile(program(agent), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		agent string
		dir   string
		args  []string
		perm  string
		want  bool
	}{
		{agent: "claude"},
		{agent: "claude", perm: PermissionYOLO, want: true},
		{agent: "claude", perm: "acceptEdits"},
		{agent: "claude", args: []string{"--permission-mode", "bypassPermissions"}, want: true},
		{agent: "claude", args: []string{"--permission-mode=bypassPermissions"}, want: true},
		{agent: "claude", args: []string{"--append-system-prompt", "--permission-mode=bypassPermissions"}},
		{agent: "claude", args: []string{"--settings", `{"permissions":{"defaultMode":"bypassPermissions"}}`}, want: true},
		{agent: "claude", dir: project, want: true},
		{agent: "claude", dir: project, perm: "acceptEdits"},
		{agent: "claude", dir: project, args: []string{"--settings", `{"permissions":{"defaultMode":"plan"}}`}},
		{agent: "codex"},
		{agent: "codex", perm: "acceptEdits"},
		{agent: "codex", args: []string{"--yolo"}, want: true},
		{agent: "codex", args: []string{"-a", "never"}, want: true},
		{agent: "codex", args: []string{"-c", `approval_policy="never"`}, want: true},
		{agent: "codex", args: []string{"-c", `approval_policy="never"`, "-a", "untrusted"}},
		{agent: "codex", args: []string{"-anever"}, want: true},
		{agent: "codex", args: []string{"exec", "-a", "never"}, want: true},
		{agent: "codex", args: []string{"--worktree", "-s", "danger-full-access"}, want: true},
		{agent: "codex", args: []string{"-s", "danger-full-access"}, want: true},
		{agent: "codex", args: []string{"-c", `sandbox_mode="danger-full-access"`}, want: true},
	} {
		home := t.TempDir()
		env := map[string]string{"HOME": home, "CLAUDE_CONFIG_DIR": home}
		agents := map[string]Agent{c.agent: {Command: []string{program(c.agent)}, Args: c.args, Permission: c.perm}}
		l, err := ResolveWith(c.agent, "", nil, env, ResolveOptions{WorkDir: c.dir}, agents)
		if err != nil {
			t.Fatal(err)
		}
		if c.perm == "" && l.RunsUnasked("mine") != c.want {
			t.Errorf("%s %q, called another name: %v", c.agent, c.args, !c.want)
		}
		if got := l.RunsUnasked(c.agent); got != c.want {
			t.Errorf("%s %q, permission %q, in %q: %v (runs %q)", c.agent, c.args, c.perm, c.dir, got, l.Command)
		}
	}
}
