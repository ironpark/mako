//go:build unix

package daemon

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/agentcli"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestCloudToolRunsTheHelperWithItsState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "with space")
	if err := writeCloudTool(dir, "/opt/mako-core"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "bin", agentcli.CloudProgram)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "exec /opt/mako-core cloud '" + filepath.Join(dir, "cloud-sessions") + "' \"$@\"\n"; !strings.HasSuffix(string(b), want) {
		t.Errorf("script %q, want it to end %q", b, want)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm()&0o100 == 0 {
		t.Error("not executable")
	}
}

// The cloud is offered with Claude Code installed, which it runs.
func TestCloudNeedsClaude(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	t.Setenv("MAKO_HOME", home)
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin)
	if err := writeCloudTool(home, "/opt/mako-core"); err != nil {
		t.Fatal(err)
	}
	if agentspec.On(agentcli.CloudAgent, nil) {
		t.Error("offered without claude")
	}
	other := t.TempDir() // another PATH, as what is installed is remembered
	if err := os.WriteFile(filepath.Join(other, "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", other)
	if !agentspec.On(agentcli.CloudAgent, nil) {
		t.Error("not offered with claude")
	}
}

// An agent spawns a cloud session and messages it as any other, but the
// session, which has none of Mako's tools, gets the bare text of both. What
// it answers is read from the log its program keeps.
func TestAgentUsesACloudSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", t.TempDir())
	claudeCmd, claudeRoot := fakeAgent(t, "claude")
	got := filepath.Join(t.TempDir(), "got")
	program := filepath.Join(t.TempDir(), agentcli.CloudProgram)
	script := `#!/bin/sh
printf '%s\n' "$@" > '` + got + `'
while [ "$1" != ` + agentcli.CloudSessionFlag + ` ]; do shift; done
mkdir -p "$HOME/` + agentcli.CloudLogs + `"
printf '{"type":"assistant","uuid":"a1","sessionId":"%s","cwd":"%s","timestamp":"2026-01-02T03:04:05Z","message":{"role":"assistant","content":[{"type":"text","text":"Parser fixed."}]}}\n' "$2" "$PWD" > "$HOME/` + agentcli.CloudLogs + `/$2.jsonl"
printf '\033]7501;state=idle\033\\'
exec cat >> '` + got + `'
`
	if err := os.WriteFile(program, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := New(&config.Config{
		NodeID: "node",
		Agents: map[string]agentspec.Agent{
			"claude":            {Command: []string{claudeCmd}, Env: map[string]string{"MAKO_FAKE_AGENT": "claude", "MAKO_FAKE_ROOT": claudeRoot, "CLAUDE_CONFIG_DIR": claudeRoot}},
			agentcli.CloudAgent: {Command: []string{program}, Enabled: new(true), Permission: "auto"},
		},
	}, slog.New(slog.DiscardHandler))
	d.dir, d.ctx, d.mcp, d.hookBinary = t.TempDir(), t.Context(), nil, "/bin/makod"
	if err := d.loadSessions(d.dir); err != nil {
		t.Fatal(err)
	}
	if err := d.projectAgents.messages.load(d.dir); err != nil {
		t.Fatal(err)
	}
	run, err := config.RunDir(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.listenAgentMCP(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.sessions.closeAll)
	parent, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	client := projectMCPClient(t, d, parent)

	child := callProjectTool[agentSummary](t, client, "spawn_agent", spawnAgentArgs{Agent: agentcli.CloudAgent, Prompt: "Fix the parser"})
	if !child.Messaging || !strings.Contains(child.Hint, "cloud session") {
		t.Fatalf("spawned %+v", child)
	}
	callProjectTool[map[string]any](t, client, "send_message", sendMessageArgs{To: child.ID, Text: "Add a test"})
	var text string
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		b, _ := os.ReadFile(got)
		if text = string(b); strings.Contains(text, "Add a test") {
			break
		}
	}
	if !strings.HasPrefix(text, agentcli.CloudPermissionFlag+"\nauto\n"+agentcli.CloudPromptFlag+"=Fix the parser\n") || !strings.Contains(text, "Add a test") {
		t.Errorf("the session got %q", text)
	}
	if strings.Contains(text, "[Mako") || strings.Contains(text, "send_message") {
		t.Errorf("told of tools it does not have: %q", text)
	}
	var read []byte
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline) && !strings.Contains(string(read), "Parser fixed."); time.Sleep(100 * time.Millisecond) {
		all := callProjectTool[map[string]json.RawMessage](t, client, "read_agent", map[string]any{"session_id": child.ID})
		read, _ = json.Marshal(all)
	}
	if !strings.Contains(string(read), "Parser fixed.") {
		t.Errorf("read_agent gave %s", read)
	}
}
