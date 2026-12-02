//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/repotrust"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/dev/mcp"
	mcpresolver "github.com/ironpark/mako/internal/dev/mcp/resolver"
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
	t.Setenv("MAKO_HOME", t.TempDir())
	command, root := fakeAgent(t, "claude")
	cfg := &config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{"claude": {Command: []string{command}, Env: map[string]string{"MAKO_FAKE_AGENT": "claude", "MAKO_FAKE_ROOT": root, "CLAUDE_CONFIG_DIR": root}}}}
	d := New(cfg, log)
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
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return d, s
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

func TestProjectMCPSpawnMessageAndStop(t *testing.T) {
	d, parent := projectMCPDaemon(t)
	client := projectMCPClient(t, d, parent)
	tools, err := client.ListTools(t.Context(), nil)
	if err != nil || len(tools.Tools) != 18 {
		t.Fatalf("tools: %v, %v", tools, err)
	}
	if !strings.Contains(client.InitializeResult().Instructions, parent.ID()) {
		t.Fatal("server did not identify the caller")
	}
	childInfo := callProjectTool[agentSummary](t, client, "spawn_agent", spawnAgentArgs{Prompt: "Review the tests", Name: "Reviewer"})
	parent.SetStatus(protocol.AgentDone)
	if parent.Info().GetStatus() != protocol.AgentWorking {
		t.Fatal("spawn returned before the child was included in parent activity")
	}
	if childInfo.ParentID != parent.ID() || childInfo.Name != "Reviewer" || !childInfo.Messaging {
		t.Fatalf("child: %+v", childInfo)
	}
	child, ok := d.sessions.get(childInfo.ID)
	if !ok || child.Info().GetProject() != parent.Info().GetProject() {
		t.Fatal("child left its parent's project")
	}
	d.sessionMu.Lock()
	saved := d.saved[child.ID()]
	d.sessionMu.Unlock()
	if !strings.Contains(strings.Join(saved.Request.GetArgs(), " "), "Review the tests") || saved.ParentID != parent.ID() {
		t.Fatal("task or parent was not saved")
	}
	childClient := projectMCPClient(t, d, child)
	message := callProjectTool[agentMessage](t, client, "send_message", sendMessageArgs{To: child.ID(), Text: "Check cancellation too"})
	read := callProjectTool[readMessagesResult](t, childClient, "read_messages", readMessagesArgs{})
	if len(read.Messages) != 1 || read.Messages[0].ID != message.ID || read.Messages[0].From != parent.ID() {
		t.Fatalf("inbox: %+v", read)
	}
	callProjectTool[agentMessage](t, childClient, "send_message", sendMessageArgs{To: parent.ID(), Text: "Review complete"})
	read = callProjectTool[readMessagesResult](t, client, "read_messages", readMessagesArgs{})
	if len(read.Messages) != 1 || read.Messages[0].Text != "Review complete" {
		t.Fatalf("reply: %+v", read)
	}
	listed := callProjectTool[listAgentsResult](t, client, "list_agents", struct{}{})
	if len(listed.Agents) != 2 || listed.SelfID != parent.ID() || len(listed.Available) == 0 {
		t.Fatalf("list: %+v", listed)
	}
	parent.SetStatus(protocol.AgentDone)
	waitFor(t, "child did not keep its parent working", func() bool { return parent.Info().GetStatus() == protocol.AgentWorking })
	child.SetStatus(protocol.AgentDone)
	waitFor(t, "finished child did not release its parent", func() bool { return parent.Info().GetStatus() == protocol.AgentDone })
	stopped := callProjectTool[stopAgentResult](t, client, "stop_agent", stopAgentArgs{SessionID: child.ID()})
	if !stopped.Stopped {
		t.Fatal("child was not stopped")
	}
	if _, ok := d.sessions.get(child.ID()); ok {
		t.Fatal("child remains registered")
	}
	d.projectAgents.messages.mu.Lock()
	_, retained := d.projectAgents.messages.data.Inboxes[child.ID()]
	d.projectAgents.messages.mu.Unlock()
	if retained {
		t.Fatal("deleted session retained its inbox")
	}
}

func TestProjectMCPDiscoverAndSpawnDescribedProfile(t *testing.T) {
	d, parent := projectMCPDaemon(t)
	claudeAgent := cloneAgent(d.config().Agents["claude"])
	claudeAgent.Profiles = []agentspec.Profile{
		{Name: "lead", Description: "Coordinator with explicit MCP access", ContextServers: new([]string{"mako"})},
	}
	d.updateConfig(func(c *config.Config) {
		if c.Agents == nil {
			c.Agents = map[string]agentspec.Agent{}
		}
		c.Agents["claude"] = claudeAgent
	})
	d.agentFile.mu.Lock()
	d.agentFile.read = false
	d.agentFile.mu.Unlock()

	lead, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Profile: "lead", Project: parent.Info().GetProject()})
	if err != nil {
		t.Fatal(err)
	}
	client := projectMCPClient(t, d, lead)
	path := filepath.Join(t.TempDir(), "config.json")
	d.FollowAgents(path)
	specialist := cloneAgent(d.config().Agents["claude"])
	profileLogs := t.TempDir()
	specialist.Profiles = []agentspec.Profile{
		{Name: "reviewer", Description: "Go 동시성 검토\n취소와 경쟁 상태 분석", Args: []string{"--model", "review-model"},
			Env: map[string]string{"PROFILE_SECRET": "do-not-advertise", "CODEX_HOME": profileLogs}, ContextServers: new([]string{"mako"})},
		{Name: "isolated", Description: "No MCP tools", ContextServers: new([]string{})},
		{Name: "legacy"}, // Existing profiles without descriptions still work.
	}
	write := func(description string) {
		t.Helper()
		specialist.Profiles[0].Description = description
		cfg := *d.config()
		cfg.Agents = map[string]agentspec.Agent{"claude": claudeAgent, "specialist": specialist}
		cfg.ContextServers = map[string]mcp.Server{"mako": {Enabled: new(false)}}
		body, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(specialist.Profiles[0].Description)
	if d.takesMessages(parent.Info()) {
		t.Fatal("default-profile session remained enabled after node-level mako MCP was disabled")
	}
	if !d.takesMessages(lead.Info()) {
		t.Fatal("profile explicitly selecting mako lost messaging when node-level mako MCP was disabled")
	}
	listed := callProjectTool[listAgentsResult](t, client, "list_agents", struct{}{})
	i := slices.IndexFunc(listed.Available, func(a availableAgent) bool { return a.Name == "specialist" })
	if i < 0 {
		t.Fatalf("no specialist: %+v", listed.Available)
	}
	choice := listed.Available[i]
	if choice.Spawnable || len(choice.Profiles) != 3 || !choice.Profiles[0].Spawnable || choice.Profiles[1].Spawnable || choice.Profiles[2].Spawnable ||
		choice.Profiles[0].Description != specialist.Profiles[0].Description || choice.Profiles[2].Description != "" {
		t.Fatalf("profile discovery: %+v", choice)
	}
	data, err := json.Marshal(listed)
	if err != nil || strings.Contains(string(data), "do-not-advertise") || strings.Contains(string(data), "review-model") {
		t.Fatalf("profile discovery exposed launch configuration: %s (%v)", data, err)
	}
	// The caller selects an agent/profile pair using the returned description.
	childInfo := callProjectTool[agentSummary](t, client, "spawn_agent", spawnAgentArgs{
		Agent: choice.Name, Profile: choice.Profiles[0].Name, Prompt: "Review cancellation", Name: "Concurrency reviewer",
	})
	child, ok := d.sessions.get(childInfo.ID)
	if !ok || childInfo.Agent != "specialist" || childInfo.Profile != "reviewer" || !childInfo.Messaging {
		t.Fatalf("spawned profile: %+v", childInfo)
	}
	if !slices.Contains(child.Info().GetCommand(), "review-model") {
		t.Fatalf("profile flags were not applied: %q", child.Info().GetCommand())
	}
	if child.TranscriptEnv()["CODEX_HOME"] != profileLogs {
		t.Fatal("profile environment was not applied")
	}
	d.sessionMu.Lock()
	saved := d.saved[childInfo.ID]
	d.sessionMu.Unlock()
	if saved.Request.GetProfile() != "reviewer" || saved.ParentID != lead.ID() {
		t.Fatalf("profile not saved for restore: %+v", saved)
	}
	result, err := client.CallTool(t.Context(), &sdk.CallToolParams{Name: "spawn_agent", Arguments: spawnAgentArgs{
		Agent: choice.Name, Profile: "isolated", Prompt: "Cannot communicate",
	}})
	if err == nil && !result.IsError {
		t.Fatal("a non-spawnable profile was accepted")
	}
	write("Frontend accessibility reviews")
	listed = callProjectTool[listAgentsResult](t, client, "list_agents", struct{}{})
	i = slices.IndexFunc(listed.Available, func(a availableAgent) bool { return a.Name == "specialist" })
	if i < 0 || listed.Available[i].Profiles[0].Description != "Frontend accessibility reviews" {
		t.Fatal("profile description did not refresh on an existing MCP connection")
	}
}

func TestProjectMCPScopeAndOwnership(t *testing.T) {
	d, parent := projectMCPDaemon(t)
	client := projectMCPClient(t, d, parent)
	other, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: parent.Info().GetProject()})
	if err != nil {
		t.Fatal(err)
	}
	listed := callProjectTool[listAgentsResult](t, client, "list_agents", struct{}{})
	if slices.ContainsFunc(listed.Agents, func(a agentSummary) bool { return a.ID == other.ID() }) {
		t.Fatal("another project's session was listed")
	}
	for _, req := range []sdk.CallToolParams{
		{Name: "send_message", Arguments: sendMessageArgs{To: other.ID(), Text: "foreign"}},
		{Name: "stop_agent", Arguments: stopAgentArgs{SessionID: sibling.ID()}},
		{Name: "send_message", Arguments: map[string]any{"to": sibling.ID(), "text": "forged", "from": other.ID()}},
		{Name: "spawn_agent", Arguments: map[string]any{"prompt": "escape", "project": other.Info().GetProject()}},
	} {
		result, err := client.CallTool(t.Context(), &req)
		if err == nil && !result.IsError {
			t.Fatalf("accepted out-of-scope request: %+v", req)
		}
	}
	callProjectTool[agentMessage](t, client, "send_message", sendMessageArgs{To: sibling.ID(), Text: "same project"})
}

func TestProjectMCPRejectsForgedCredentialsAndRevokesExitedSessions(t *testing.T) {
	d, s := projectMCPDaemon(t)
	conn, err := net.Dial("unix", d.projectAgents.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(agentMCPHello{Session: s.ID(), Token: "wrong"}); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if n, err := conn.Read(make([]byte, 1)); n != 0 || err == nil {
		t.Fatal("forged credentials were accepted")
	}
	client := projectMCPClient(t, d, s)
	peer := d.projectAgents.peer(s.ID())
	data, err := os.ReadFile(d.sessionPath)
	if err != nil || strings.Contains(string(data), peer.token) {
		t.Fatal("session credentials were saved with launch history")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "credential was not revoked", func() bool { return peer.ctx.Err() != nil })
	if _, err := client.ListTools(t.Context(), nil); err == nil {
		t.Fatal("exited session retained its MCP connection")
	}
}

func TestProjectMCPRespectsProfilesAndKeepsExternalServers(t *testing.T) {
	d, _ := projectMCPDaemon(t)
	d.updateConfig(func(c *config.Config) {
		c.ContextServers = map[string]mcp.Server{"custom": {Command: &mcp.Command{Path: "/bin/true"}}}
	})
	d.agentFile.mu.Lock()
	d.agentFile.read = false
	d.agentFile.mu.Unlock()
	d.mcp = &mcpresolver.Resolver{}
	run, err := config.RunDir(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name            string
		picks           *[]string
		builtin, custom bool
	}{
		{"default", nil, true, true},
		{"none", new([]string{}), false, false},
		{"builtin", new([]string{"mako"}), true, false},
		{"external", new([]string{"custom"}), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launch := &agentspec.Launch{Command: []string{"claude"}, ContextServers: tc.picks}
			cleanup := d.withContextServers(t.Context(), launch, "config-"+tc.name, "")
			defer cleanup()
			if !tc.builtin && !tc.custom {
				if len(launch.Command) != 1 {
					t.Fatal("disabled MCP was injected")
				}
				return
			}
			body, err := os.ReadFile(filepath.Join(run, "mcp-config-"+tc.name+".json"))
			if err != nil {
				t.Fatal(err)
			}
			var config struct {
				Servers map[string]json.RawMessage `json:"mcpServers"`
			}
			if json.Unmarshal(body, &config) != nil {
				t.Fatal("invalid MCP config")
			}
			if (config.Servers["mako"] != nil) != tc.builtin || (config.Servers["custom"] != nil) != tc.custom {
				t.Fatalf("servers %s", body)
			}
		})
	}
}

func TestProjectMCPStdioBridge(t *testing.T) {
	d, s := projectMCPDaemon(t)
	peer := d.projectAgents.peer(s.ID())
	t.Setenv("MAKO_SESSION", s.ID())
	t.Setenv(agentMCPTokenEnv, peer.token)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() { err := runAgentMCP([]string{d.projectAgents.socket}, inR, outW); outW.Close(); done <- err }()
	t.Cleanup(func() { inW.Close(); outR.Close() })
	client := sdk.NewClient(&sdk.Implementation{Name: "bridge", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), &sdk.IOTransport{Reader: outR, Writer: inW}, nil)
	if err != nil {
		t.Fatal(err)
	}
	listed := callProjectTool[listAgentsResult](t, cs, "list_agents", struct{}{})
	if listed.SelfID != s.ID() {
		t.Fatalf("wrong bridge identity: %+v", listed)
	}
	cs.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("stdio bridge did not stop on EOF")
	}
}

func TestProjectAgentParentSurvivesRestore(t *testing.T) {
	d, s := projectMCPDaemon(t)
	child, err := d.spawnProjectAgent(t.Context(), d.projectAgents.peer(s.ID()), spawnAgentArgs{Prompt: "review"})
	if err != nil {
		t.Fatal(err)
	}
	restored := New(d.config(), slog.New(slog.DiscardHandler))
	if err := restored.loadSessions(d.dir); err != nil {
		t.Fatal(err)
	}
	if restored.saved[child.ID].ParentID != s.ID() {
		t.Fatal("parent was not persisted")
	}
}

func TestProjectMCPReadMessagesIsNonBlockingAndReplacesWaitAgent(t *testing.T) {
	d, s := projectMCPDaemon(t)
	client := projectMCPClient(t, d, s)
	tools, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var hasWatch, hasWait bool
	for _, tool := range tools.Tools {
		if tool.Name == "watch_agent" {
			hasWatch = true
		}
		if tool.Name == "wait_agent" {
			hasWait = true
		}
	}
	if !hasWatch || hasWait {
		t.Fatalf("expected watch_agent registered and wait_agent removed: hasWatch=%v hasWait=%v", hasWatch, hasWait)
	}
	start := time.Now()
	got := callProjectTool[readMessagesResult](t, client, "read_messages", readMessagesArgs{})
	if len(got.Messages) != 0 || time.Since(start) > time.Second {
		t.Fatalf("non-blocking read_messages took %v or returned %+v", time.Since(start), got)
	}
}

func TestProjectMCPNegotiatesLegacyStdioClients(t *testing.T) {
	d, s := projectMCPDaemon(t)
	for _, version := range []string{"2024-11-05", "2025-03-26", "2025-11-25"} {
		t.Run(version, func(t *testing.T) {
			client := projectMCPClientVersion(t, d, s, version)
			if client.InitializeResult().ProtocolVersion != version {
				t.Fatal("unexpected protocol negotiation")
			}
			result, err := client.CallTool(t.Context(), &sdk.CallToolParams{Name: "list_agents"})
			if err != nil || result.IsError || len(result.Content) == 0 {
				t.Fatalf("legacy result: %+v %v", result, err)
			}
			text, ok := result.Content[0].(*sdk.TextContent)
			if !ok {
				t.Fatal("legacy client did not get a text result")
			}
			var listed listAgentsResult
			if json.Unmarshal([]byte(text.Text), &listed) != nil || listed.SelfID != s.ID() {
				t.Fatalf("legacy text: %s", text.Text)
			}
		})
	}
}

func TestProjectMCPStopsAnExitedChild(t *testing.T) {
	d, s := projectMCPDaemon(t)
	client := projectMCPClient(t, d, s)
	child := callProjectTool[agentSummary](t, client, "spawn_agent", spawnAgentArgs{Prompt: "short task"})
	running, _ := d.sessions.get(child.ID)
	if err := running.Close(); err != nil {
		t.Fatal(err)
	}
	stopped := callProjectTool[stopAgentResult](t, client, "stop_agent", stopAgentArgs{SessionID: child.ID})
	if !stopped.Stopped {
		t.Fatal("exited child could not be removed")
	}
}

func TestProjectMCPChildrenShareTheirParentsWorktreeScope(t *testing.T) {
	d, _ := projectMCPDaemon(t)
	repo, worktree := t.TempDir(), t.TempDir()
	parent, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: worktree, Worktree: &protocol.Worktree{Repo: repo, Path: worktree, Branch: "feature"}})
	if err != nil {
		t.Fatal(err)
	}
	peer := d.projectAgents.peer(parent.ID())
	child, err := d.spawnProjectAgent(t.Context(), peer, spawnAgentArgs{Prompt: "review"})
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.projectTarget(d.projectScope(parent.Info()), child.ID)
	if err != nil || d.projectScope(s.Info()) != d.projectScope(parent.Info()) {
		t.Fatalf("worktree scope: %v", err)
	}
	if s.Info().GetProject() != worktree {
		t.Fatal("child changed the working directory")
	}
}

func TestWorktreeSessionWithoutBranchGetsOneNamedAfterRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	d, _ := projectMCPDaemon(t)
	repo := filepath.Join(t.TempDir(), "My Repo")
	for _, args := range [][]string{{"init", "-q", "-b", "main", repo}, {"-C", repo, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "first"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Join(filepath.Dir(repo), "My Repo.worktrees")) })

	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: repo, Worktree: &protocol.Worktree{}})
	if err != nil {
		t.Fatal(err)
	}
	w := s.Info().GetWorktree()
	if !regexp.MustCompile(`^My-Repo-[0-9a-z]{6}$`).MatchString(w.GetBranch()) || filepath.Base(w.GetPath()) != w.GetBranch() ||
		w.GetBase() != "main" || s.Info().GetProject() != w.GetPath() || gitops.Branch(w.GetPath()) != w.GetBranch() {
		t.Fatalf("worktree %+v project %s", w, s.Info().GetProject())
	}
}

// bearer sends a session's token with every request, as Claude Code and
// Codex do with the server mako gives them.
type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func projectMCPHTTPClient(t *testing.T, d *Daemon, token string) (*sdk.ClientSession, error) {
	t.Helper()
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), &sdk.StreamableClientTransport{Endpoint: d.projectAgents.url, HTTPClient: &http.Client{Transport: bearer(token)}}, nil)
	if err == nil {
		t.Cleanup(func() { cs.Close() })
	}
	return cs, err
}

// An agent that speaks HTTP reaches its session's server on loopback, with
// no process of its own: as the session its token names, and no longer
// once the session ends. A token that names none is turned away.
func TestProjectMCPOverHTTP(t *testing.T) {
	d, s := projectMCPDaemon(t)
	if !strings.HasPrefix(d.projectAgents.url, "http://127.0.0.1:") {
		t.Fatalf("server at %q", d.projectAgents.url)
	}
	config, err := os.ReadFile(filepath.Join(filepath.Dir(d.projectAgents.socket), "mcp-"+s.ID()+".json"))
	if err != nil {
		t.Fatal(err)
	}
	peer := d.projectAgents.peer(s.ID())
	if !strings.Contains(string(config), `"type": "http"`) || !strings.Contains(string(config), d.projectAgents.url) || !strings.Contains(string(config), "Bearer "+peer.token) {
		t.Fatalf("Claude Code was not given the server over HTTP:\n%s", config)
	}
	if _, err := projectMCPHTTPClient(t, d, "forged"); err == nil {
		t.Fatal("a forged token was accepted")
	}
	cs, err := projectMCPHTTPClient(t, d, peer.token)
	if err != nil {
		t.Fatal(err)
	}
	if got := callProjectTool[listAgentsResult](t, cs, "list_agents", map[string]any{}); got.SelfID != s.ID() {
		t.Fatalf("the server took the agent for %q, not %q", got.SelfID, s.ID())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "credential was not revoked", func() bool { return peer.ctx.Err() != nil })
	if _, err := cs.ListTools(t.Context(), nil); err == nil {
		t.Fatal("an ended session kept its MCP session over HTTP")
	}
	if _, err := projectMCPHTTPClient(t, d, peer.token); err == nil {
		t.Fatal("an ended session's token was accepted")
	}
}

func TestProjectMCPSettingsReflectLiveAcrossSessions(t *testing.T) {
	d, httpSess := projectMCPDaemon(t)
	stdioSess, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: httpSess.Info().GetProject()})
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	writeConfig := func(desc string, makoEnabled bool) {
		t.Helper()
		claudeAgent := cloneAgent(d.config().Agents["claude"])
		claudeAgent.Profiles = []agentspec.Profile{
			{Name: "reviewer", Description: desc},
		}
		cfg := *d.config()
		cfg.Agents = map[string]agentspec.Agent{"claude": claudeAgent}
		cfg.ContextServers = map[string]mcp.Server{"mako": {Enabled: &makoEnabled}}
		body, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig("Initial security review", true)
	d.FollowAgents(cfgPath)

	httpPeer := d.projectAgents.peer(httpSess.ID())
	httpClient, err := projectMCPHTTPClient(t, d, httpPeer.token)
	if err != nil {
		t.Fatal(err)
	}

	toolChanged := make(chan struct{}, 8)
	stdioPeer := d.projectAgents.peer(stdioSess.ID())
	conn, err := net.Dial("unix", d.projectAgents.socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := json.NewEncoder(conn).Encode(agentMCPHello{Session: stdioSess.ID(), Token: stdioPeer.token}); err != nil {
		t.Fatal(err)
	}
	stdioSDK := sdk.NewClient(&sdk.Implementation{Name: "test-stdio", Version: "1"}, &sdk.ClientOptions{
		ToolListChangedHandler: func(context.Context, *sdk.ToolListChangedRequest) {
			select {
			case toolChanged <- struct{}{}:
			default:
			}
		},
	})
	stdioClient, err := stdioSDK.Connect(t.Context(), &sdk.IOTransport{Reader: conn, Writer: conn}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stdioClient.Close() })

	// 1. Update profile description without touching mtime; existing MCP connections update live.
	writeConfig("Updated race detection", true)
	_ = d.agents()
	select {
	case <-toolChanged:
	case <-time.After(2 * time.Second):
		t.Fatal("existing stdio MCP connection did not receive tools/list_changed on config reload")
	}
	tools, err := httpClient.ListTools(t.Context(), nil)
	if err != nil || len(tools.Tools) != 18 {
		t.Fatalf("http tools before disable: %+v, %v", tools, err)
	}
	findAvail := func(list []availableAgent, name string) (availableAgent, bool) {
		i := slices.IndexFunc(list, func(a availableAgent) bool { return a.Name == name })
		if i < 0 {
			return availableAgent{}, false
		}
		return list[i], true
	}
	listed := callProjectTool[listAgentsResult](t, httpClient, "list_agents", struct{}{})
	if cl, ok := findAvail(listed.Available, "claude"); !ok || len(cl.Profiles) == 0 || cl.Profiles[0].Description != "Updated race detection" {
		t.Fatalf("http session did not reflect live profile edit: %+v", listed.Available)
	}
	for _, tl := range tools.Tools {
		if (tl.Name == "list_agents" || tl.Name == "list_agent_profiles") && !strings.Contains(tl.Description, "Updated race detection") {
			t.Fatalf("%s schema description stayed stale: %q", tl.Name, tl.Description)
		}
	}

	// 2. Disable built-in mako MCP at node level; both running sessions reflect it immediately.
	for len(toolChanged) > 0 {
		<-toolChanged
	}
	writeConfig("Updated race detection", false)
	if d.takesMessages(httpSess.Info()) || d.takesMessages(stdioSess.Info()) {
		t.Fatal("running sessions still accepted messages after mako MCP was disabled")
	}
	select {
	case <-toolChanged:
	case <-time.After(2 * time.Second):
		t.Fatal("existing stdio MCP connection did not receive tools/list_changed when disabled")
	}
	if gotTools, err := stdioClient.ListTools(t.Context(), nil); err != nil || len(gotTools.Tools) != 0 {
		t.Fatalf("stdio tools after disable = %d (err=%v), want 0", len(gotTools.Tools), err)
	}
	if gotTools, err := httpClient.ListTools(t.Context(), nil); err != nil || len(gotTools.Tools) != 0 {
		t.Fatalf("http tools after disable = %d (err=%v), want 0", len(gotTools.Tools), err)
	}
	if res, err := httpClient.CallTool(t.Context(), &sdk.CallToolParams{Name: "list_agents"}); err == nil && !res.IsError {
		t.Fatal("http client called tool while mako MCP was disabled")
	}
	runDir := filepath.Dir(d.projectAgents.socket)
	mcpCfgBody, err := os.ReadFile(filepath.Join(runDir, "mcp-"+httpSess.ID()+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var mcpFile struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(mcpCfgBody, &mcpFile); err != nil {
		t.Fatal(err)
	}
	if mcpFile.Servers["mako"] != nil {
		t.Fatalf("mcp-%s.json retained mako after disable: %s", httpSess.ID(), mcpCfgBody)
	}

	// 3. Re-enable built-in mako MCP; existing sessions recover all 18 tools and config without restart.
	for len(toolChanged) > 0 {
		<-toolChanged
	}
	writeConfig("Re-enabled specialist", true)
	if !d.takesMessages(httpSess.Info()) || !d.takesMessages(stdioSess.Info()) {
		t.Fatal("running sessions did not recover messaging after mako MCP was re-enabled")
	}
	select {
	case <-toolChanged:
	case <-time.After(2 * time.Second):
		t.Fatal("existing stdio MCP connection did not receive tools/list_changed when re-enabled")
	}
	if gotTools, err := httpClient.ListTools(t.Context(), nil); err != nil || len(gotTools.Tools) != 18 {
		t.Fatalf("http tools after re-enable = %d (err=%v), want 18", len(gotTools.Tools), err)
	}
	if res := callProjectTool[listAgentsResult](t, stdioClient, "list_agents", struct{}{}); func() bool {
		cl, ok := findAvail(res.Available, "claude")
		return !ok || len(cl.Profiles) == 0 || cl.Profiles[0].Description != "Re-enabled specialist"
	}() {
		t.Fatalf("stdio session did not recover updated state: %+v", res.Available)
	}
	mcpCfgBody, err = os.ReadFile(filepath.Join(runDir, "mcp-"+httpSess.ID()+".json"))
	if err != nil || !strings.Contains(string(mcpCfgBody), `"mako"`) {
		t.Fatalf("mcp-%s.json did not restore mako on re-enable: %s (%v)", httpSess.ID(), mcpCfgBody, err)
	}
}

func TestProjectMCPListAgentProfilesAndSpawnAgy(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	agyHome := t.TempDir()
	agyCmd, agyRoot := fakeAgent(t, "agy")
	claudeCmd, claudeRoot := fakeAgent(t, "claude")
	cfg := &config.Config{
		NodeID: "node",
		Agents: map[string]agentspec.Agent{
			"agy": {
				Command: []string{agyCmd},
				Yolo:    true,
				Env:     map[string]string{"MAKO_FAKE_AGENT": "agy", "MAKO_FAKE_ROOT": agyRoot, "HOME": agyHome},
				Profiles: []agentspec.Profile{
					{
						Name:        "fast",
						Description: "Fast Gemini Neon worker",
						Model:       "gemini-4-neon-medium",
						Effort:      "medium",
						Args:        []string{"--secret-flag"},
						Env:         map[string]string{"API_SECRET": "do-not-expose"},
					},
					{
						Name:           "no-mcp",
						Description:    "Isolated without Mako MCP",
						ContextServers: new([]string{}),
					},
				},
			},
			"claude": {
				Command: []string{claudeCmd},
				Env:     map[string]string{"MAKO_FAKE_AGENT": "claude", "MAKO_FAKE_ROOT": claudeRoot, "CLAUDE_CONFIG_DIR": claudeRoot},
				Profiles: []agentspec.Profile{
					{
						Name:        "careful",
						Description: "Careful reviewer",
						Model:       "opus",
						Effort:      "high",
						Yolo:        new(false),
					},
				},
			},
		},
	}
	d := New(cfg, slog.New(slog.DiscardHandler))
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

	parent, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "agy", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	client := projectMCPClient(t, d, parent)

	// Verify list_agent_profiles returns only spawnable defaults and profile presets.
	profiles := callProjectTool[listAgentProfilesResult](t, client, "list_agent_profiles", struct{}{})
	data, _ := json.Marshal(profiles)
	if strings.Contains(string(data), "no-mcp") {
		t.Fatalf("non-spawnable profile leaked into list_agent_profiles: %s", data)
	}
	if strings.Contains(string(data), "do-not-expose") || strings.Contains(string(data), "--secret-flag") {
		t.Fatalf("raw args/env leaked into list_agent_profiles: %s", data)
	}
	findPreset := func(target string) (spawnablePreset, bool) {
		i := slices.IndexFunc(profiles.Presets, func(p spawnablePreset) bool { return p.Target == target })
		if i < 0 {
			return spawnablePreset{}, false
		}
		return profiles.Presets[i], true
	}
	agyDefault, ok := findPreset("agy")
	if !ok || !agyDefault.Yolo || agyDefault.Profile != "" {
		t.Fatalf("missing or wrong agy default preset: %+v (%v)", agyDefault, ok)
	}
	agyFast, ok := findPreset("agy:fast")
	if !ok || agyFast.Agent != "agy" || agyFast.Profile != "fast" || agyFast.Model != "gemini-4-neon-medium" || agyFast.Effort != "medium" || !agyFast.Yolo || agyFast.Description != "Fast Gemini Neon worker" {
		t.Fatalf("unexpected agy:fast preset: %+v (%v)", agyFast, ok)
	}
	claudeCareful, ok := findPreset("claude:careful")
	if !ok || claudeCareful.Model != "opus" || claudeCareful.Effort != "high" || claudeCareful.Yolo {
		t.Fatalf("unexpected claude:careful preset: %+v (%v)", claudeCareful, ok)
	}

	// Verify spawning an agy child agent works via MCP and writes mcp_config.json.
	childInfo := callProjectTool[agentSummary](t, client, "spawn_agent", spawnAgentArgs{
		Agent: "agy", Profile: "fast", Prompt: "Check the build", Name: "Agy Fast",
	})
	if childInfo.Agent != "agy" || childInfo.Profile != "fast" || !childInfo.Messaging || childInfo.ParentID != parent.ID() {
		t.Fatalf("unexpected spawned agy child: %+v", childInfo)
	}
	mcpPath := filepath.Join(agyHome, ".gemini", "config", "mcp_config.json")
	mcpBody, err := os.ReadFile(mcpPath)
	if err != nil || !strings.Contains(string(mcpBody), `"mako"`) {
		t.Fatalf("expected agy mcp_config.json with mako server at %s: %s (%v)", mcpPath, mcpBody, err)
	}
}

func TestProfileAllowAgentSwitch(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	claudeCmd, claudeRoot := fakeAgent(t, "claude")
	cfg := &config.Config{
		NodeID: "node",
		Agents: map[string]agentspec.Agent{
			"claude": {
				Command:    []string{claudeCmd},
				AllowAgent: new(false),
				Env:        map[string]string{"MAKO_FAKE_AGENT": "claude", "MAKO_FAKE_ROOT": claudeRoot, "CLAUDE_CONFIG_DIR": claudeRoot},
				Profiles: []agentspec.Profile{
					{Name: "allowed", Description: "Allowed for agents"},
					{Name: "manual-only", Description: "Manual only", AllowAgent: new(false)},
				},
			},
		},
	}
	d := New(cfg, slog.New(slog.DiscardHandler))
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

	// list_agent_profiles omits both manual-only profile and bare claude default, keeping claude:allowed.
	profiles := callProjectTool[listAgentProfilesResult](t, client, "list_agent_profiles", struct{}{})
	data, _ := json.Marshal(profiles)
	if strings.Contains(string(data), "manual-only") || !strings.Contains(string(data), "claude:allowed") {
		t.Fatalf("unexpected profiles: %s", data)
	}
	for _, p := range profiles.Presets {
		if p.Target == "claude" {
			t.Fatalf("disallowed bare agent default leaked into list_agent_profiles: %+v", profiles.Presets)
		}
	}

	// list_agents marks bare claude and manual-only spawnable=false, allowed=true.
	listed := callProjectTool[listAgentsResult](t, client, "list_agents", struct{}{})
	var sawManual, sawAllowed bool
	for _, av := range listed.Available {
		if av.Name != "claude" {
			continue
		}
		if av.Spawnable {
			t.Fatalf("bare claude default should not be spawnable: %+v", av)
		}
		for _, p := range av.Profiles {
			if p.Name == "manual-only" {
				sawManual = true
				if p.Spawnable {
					t.Fatalf("manual-only should not be spawnable: %+v", p)
				}
			}
			if p.Name == "allowed" {
				sawAllowed = true
				if !p.Spawnable {
					t.Fatalf("allowed should be spawnable: %+v", p)
				}
			}
		}
	}
	if !sawManual || !sawAllowed {
		t.Fatalf("missing expected profiles in list_agents: %+v", listed.Available)
	}

	// spawn_agent rejects bare default and manual-only.
	bareRes, err := client.CallTool(t.Context(), &sdk.CallToolParams{
		Name:      "spawn_agent",
		Arguments: spawnAgentArgs{Agent: "claude", Prompt: "hello"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rawBare, _ := json.Marshal(bareRes.Content)
	if !bareRes.IsError || !strings.Contains(string(rawBare), "not enabled for agent spawning") {
		t.Fatalf("expected error spawning disallowed bare default, got isError=%v content=%s", bareRes.IsError, rawBare)
	}

	res, err := client.CallTool(t.Context(), &sdk.CallToolParams{
		Name:      "spawn_agent",
		Arguments: spawnAgentArgs{Agent: "claude", Profile: "manual-only", Prompt: "hello"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rawRes, _ := json.Marshal(res.Content)
	if !res.IsError || !strings.Contains(string(rawRes), "not enabled for agent spawning") {
		t.Fatalf("expected error spawning disallowed profile, got isError=%v content=%s", res.IsError, rawRes)
	}
}

func TestSpawnAgentWithWorktreeIsolation(t *testing.T) {
	d, _ := projectMCPDaemon(t)
	repo := filepath.Join(t.TempDir(), "demo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "init")

	parent, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: repo})
	if err != nil {
		t.Fatal(err)
	}
	client := projectMCPClient(t, d, parent)
	child := callProjectTool[agentSummary](t, client, "spawn_agent", spawnAgentArgs{
		Prompt:   "Implement feature in isolation",
		Name:     "Worker",
		Worktree: true,
		Branch:   "feat/isolated-worker",
	})
	if child.Branch != "feat/isolated-worker" {
		t.Fatalf("child.Branch = %q, want feat/isolated-worker", child.Branch)
	}
	if child.Worktree == "" || child.Worktree == repo {
		t.Fatalf("child.Worktree = %q, expected separate worktree path", child.Worktree)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(child.Worktree)) })
	if got := gitops.Branch(child.Worktree); got != "feat/isolated-worker" {
		t.Fatalf("worktree branch = %q, want feat/isolated-worker", got)
	}
}

// A worktree spawn_agent makes runs its repository's setup_cmd only while
// the user trusts .mako/worktree.toml as it reads; otherwise the child
// starts without it, and the spawning agent is told what the user can run.
func TestSpawnAgentWorktreeSetupNeedsTrust(t *testing.T) {
	d, _ := projectMCPDaemon(t)
	d.repoTrust = repotrust.Open(t.TempDir())
	repo := filepath.Join(t.TempDir(), "demo")
	if err := os.MkdirAll(filepath.Join(repo, ".mako"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q", "-b", "main")
	config := []byte("setup_cmd = \"touch setup.marker\"\n")
	if err := os.WriteFile(filepath.Join(repo, ".mako", "worktree.toml"), config, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("setup.marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "init")
	t.Cleanup(func() { os.RemoveAll(repo + ".worktrees") })

	parent, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: repo})
	if err != nil {
		t.Fatal(err)
	}
	client := projectMCPClient(t, d, parent)
	child := callProjectTool[agentSummary](t, client, "spawn_agent", spawnAgentArgs{Prompt: "work", Worktree: true})
	if _, err := os.Stat(filepath.Join(child.Worktree, "setup.marker")); err == nil {
		t.Fatal("untrusted setup_cmd ran")
	}
	if !strings.Contains(child.Hint, "did not run") || !strings.Contains(child.Hint, "mako repo-trust allow ") || !strings.Contains(child.Hint, filepath.Join("demo", ".mako", "worktree.toml")) {
		t.Fatalf("hint does not say setup_cmd was skipped: %q", child.Hint)
	}

	if _, err := d.repoTrust.Trust(repo, ".mako/worktree.toml", repotrust.Hash(config)); err != nil {
		t.Fatal(err)
	}
	child = callProjectTool[agentSummary](t, client, "spawn_agent", spawnAgentArgs{Prompt: "work", Worktree: true})
	if _, err := os.Stat(filepath.Join(child.Worktree, "setup.marker")); err != nil {
		t.Fatalf("trusted setup_cmd did not run: %v", err)
	}
	if strings.Contains(child.Hint, "did not run") {
		t.Fatalf("hint says a trusted setup_cmd was skipped: %q", child.Hint)
	}
}
