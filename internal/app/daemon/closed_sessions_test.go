package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestResumeBringsBackClosedSession(t *testing.T) {
	home, project, bin := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	starts := filepath.Join(project, "starts")
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do case \"$a\" in --help|-h|--version) exit 0;; esac; done\n" +
		"echo \"$UNDO_TEST $*\" >> " + starts + "\n" +
		"exec cat\n"
	claude := filepath.Join(bin, "claude")
	if err := os.WriteFile(claude, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := New(&config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{
		"claude": {Command: []string{claude}},
	}}, nil)
	d.mcp = nil
	if err := d.loadSessions(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.sessions.closeAll)

	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent: "claude", Project: project, Name: "Mine", Env: map[string]string{"UNDO_TEST": "kept"},
	})
	if err != nil {
		t.Fatal(err)
	}
	id, conversation := s.ID(), s.Info().GetConversationId()
	if conversation == "" {
		t.Fatal("no conversation ID")
	}
	s.SetTitle("Fixing the build")
	startsIn(t, starts, 1)

	if err := d.closeSession(id); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.savedRecord(id); ok || len(d.listSessions()) != 0 {
		t.Fatal("the closed session is still listed")
	}

	resumed, err := d.resumeSession(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	got := resumed.Info()
	if got.GetId() != id || got.GetState() != protocol.StateRunning || got.GetProject() != s.Info().GetProject() ||
		got.GetName() != "Mine" || got.GetTitle() != "Fixing the build" || got.GetConversationId() != conversation {
		t.Fatalf("brought back as %+v", got)
	}
	if line := startsIn(t, starts, 2)[1]; !strings.Contains(line, conversation) || !strings.HasPrefix(line, "kept ") {
		t.Fatalf("started again as %q, want conversation %q and its environment", line, conversation)
	}
	if _, ok := d.savedRecord(id); !ok {
		t.Fatal("the session brought back is not saved")
	}

	// Closed again it comes back again, and a session never closed does not.
	if err := d.closeSession(id); err != nil {
		t.Fatal(err)
	}
	if _, err := d.resumeSession(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := d.resumeSession(t.Context(), "missing"); err == nil {
		t.Fatal("resumed a session that never was")
	}
}
