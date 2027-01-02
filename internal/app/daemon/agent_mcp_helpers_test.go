package daemon

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func projectMCPDaemon(t *testing.T) (*Daemon, *session.Session) {
	t.Helper()
	return projectMCPDaemonLog(t, slog.New(slog.DiscardHandler))
}

// projectMCPDaemonLog is projectMCPDaemon, logging to log.
func projectMCPDaemonLog(t *testing.T, log *slog.Logger) (*Daemon, *session.Session) {
	t.Helper()
	d := newProjectMCPDaemon(t, log)
	return d, openProjectSession(t, d)
}

// newProjectMCPDaemon is the daemon of projectMCPDaemonLog, with no session
// yet.
func newProjectMCPDaemon(t *testing.T, log *slog.Logger) *Daemon {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	command, root := fakeAgent(t, "claude")
	cfg := &config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{"claude": {Command: []string{command}, Env: map[string]string{"MAKO_FAKE_AGENT": "claude", "MAKO_FAKE_ROOT": root, "CLAUDE_CONFIG_DIR": root}}}}
	d := New(cfg, log)
	ctx, cancel := context.WithCancel(t.Context())
	d.dir, d.ctx, d.mcp, d.hookBinary = t.TempDir(), ctx, nil, "/bin/makod"
	d.program = conversationAgent(t, d)
	if err := d.loadSessions(d.dir); err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := d.projectAgents.messages.load(d.dir); err != nil {
		cancel()
		t.Fatal(err)
	}
	run, err := config.RunDir(d.dir)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := d.listenAgentMCP(ctx, run); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		d.sessions.closeAll()
		d.waitAllSessionCleanups()
		d.projectAgents.closeListeners()
		d.conversations.stopAndWait()
	})
	return d
}

func openProjectSession(t *testing.T, d *Daemon) *session.Session {
	t.Helper()
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func projectMCPClient(t *testing.T, d *Daemon, s *session.Session) *sdk.ClientSession {
	return projectMCPClientVersion(t, d, s, "")
}

func projectMCPClientVersion(t *testing.T, d *Daemon, s *session.Session, version string) *sdk.ClientSession {
	t.Helper()
	peer := d.projectAgents.peer(s.ID())
	if peer == nil {
		t.Fatal("session has no builtin MCP server")
	}
	conn, err := net.Dial("unix", d.projectAgents.socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := json.NewEncoder(conn).Encode(agentMCPHello{Session: s.ID(), Token: peer.token}); err != nil {
		t.Fatal(err)
	}
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), &sdk.IOTransport{Reader: conn, Writer: conn}, &sdk.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func callProjectTool[T any](t *testing.T, cs *sdk.ClientSession, name string, args any) T {
	t.Helper()
	result, err := cs.CallTool(t.Context(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil || result.IsError {
		t.Fatalf("%s: %+v, %v", name, result, err)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out T
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("%s: %s: %v", name, data, err)
	}
	return out
}
