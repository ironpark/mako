package daemon

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func openClaude(t *testing.T, d *Daemon, project string) *session.Session {
	t.Helper()
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func setParent(t *testing.T, d *Daemon, id, parent string) *protocol.SessionInfo {
	t.Helper()
	info, err := d.setSessionParent(id, parent)
	if err != nil {
		t.Fatal(err)
	}
	if info.GetParentSessionId() != parent {
		t.Fatalf("%s is led by %q, want %q", id, info.GetParentSessionId(), parent)
	}
	return info
}

func notesTo(d *Daemon, id string) []agentMessage {
	inbox, _ := d.projectAgents.messages.pending(id)
	return slices.DeleteFunc(inbox, func(m agentMessage) bool { return !m.Note })
}

// A chat of another project the user puts in an agent's team is that agent's
// to list, message, read, watch and stop, and it goes on as it ran.
func TestTheLeadWorksWithAnAgentTheUserPutInItsTeam(t *testing.T) {
	d, lead := projectMCPDaemon(t)
	other := openClaude(t, d, t.TempDir())
	leads := projectMCPClient(t, d, lead)
	lists := func() bool {
		listed := callProjectTool[listAgentsResult](t, leads, "list_agents", struct{}{})
		return slices.ContainsFunc(listed.Agents, func(a agentSummary) bool { return a.ID == other.ID() && a.ParentID == lead.ID() })
	}
	if lists() {
		t.Fatal("another project's agent was listed")
	}
	info := setParent(t, d, other.ID(), lead.ID())
	if !info.GetJoined() {
		t.Fatal("an agent the user put in a team reads as spawned there")
	}
	if now, ok := d.sessions.get(other.ID()); !ok || now != other || other.Info().GetState() != protocol.StateRunning {
		t.Fatal("joining restarted the agent")
	}
	if !lists() {
		t.Fatal("the lead does not list the agent")
	}
	callProjectTool[agentMessage](t, leads, "send_message", sendMessageArgs{To: other.ID(), Text: "hello"})
	callProjectTool[watchAgentResult](t, leads, "watch_agent", watchAgentArgs{SessionID: other.ID()})
	callProjectTool[agentMessage](t, projectMCPClient(t, d, other), "send_message", sendMessageArgs{To: lead.ID(), Text: "hi"})

	setParent(t, d, other.ID(), "")
	for _, req := range []sdk.CallToolParams{
		{Name: "send_message", Arguments: sendMessageArgs{To: other.ID(), Text: "still there?"}},
		{Name: "stop_agent", Arguments: stopAgentArgs{SessionID: other.ID()}},
	} {
		if result, err := leads.CallTool(t.Context(), &req); err == nil && !result.IsError {
			t.Fatalf("%s reached an agent taken out of the team", req.Name)
		}
	}
	setParent(t, d, other.ID(), lead.ID())
	if got := callProjectTool[stopAgentResult](t, leads, "stop_agent", stopAgentArgs{SessionID: other.ID()}); !got.Stopped {
		t.Fatal("the lead could not stop the agent")
	}
}

// Each change is told once to the lead it concerns, and a repeat to none.
func TestLeadsAreToldOfTheirTeamOnce(t *testing.T) {
	d, first := projectMCPDaemon(t)
	second := openClaude(t, d, first.Info().GetProject())
	one := openClaude(t, d, first.Info().GetProject())
	if _, err := d.renameSession(one.ID(), "Fix the login"); err != nil {
		t.Fatal(err)
	}
	setParent(t, d, one.ID(), first.ID())
	setParent(t, d, one.ID(), first.ID())
	setParent(t, d, one.ID(), second.ID())
	to1, to2 := notesTo(d, first.ID()), notesTo(d, second.ID())
	if len(to1) != 2 || !strings.Contains(to1[0].Text, "put it in your team") || !strings.Contains(to1[1].Text, "took it out of your team") {
		t.Fatalf("the first lead heard %+v", to1)
	}
	if len(to2) != 1 || !strings.Contains(to2[0].Text, "put it in your team") {
		t.Fatalf("the second lead heard %+v", to2)
	}
	if prompt := d.agentPrompt(to2); !strings.Contains(prompt, one.ID()) || !strings.Contains(prompt, "Fix the login") {
		t.Fatalf("the note does not name the agent: %q", prompt)
	}
	if got := notesTo(d, one.ID()); len(got) != 0 {
		t.Fatalf("the agent itself heard %+v", got)
	}
}

// The turns of an agent count for the lead it has now, not the one it left.
func TestAnAgentAtWorkCountsForItsLead(t *testing.T) {
	d, first := projectMCPDaemon(t)
	second := openClaude(t, d, first.Info().GetProject())
	one := openClaude(t, d, first.Info().GetProject())
	one.SetStatus(protocol.AgentWorking)
	setParent(t, d, one.ID(), first.ID())
	waitForWithin(t, 5*time.Second, "the lead does not count the agent as at work", first.SubagentsWorking)
	setParent(t, d, one.ID(), second.ID())
	if first.SubagentsWorking() {
		t.Fatal("the lead it left still counts it")
	}
	waitForWithin(t, 5*time.Second, "the new lead does not count the agent as at work", second.SubagentsWorking)
	_ = one.Close()
	waitForWithin(t, 5*time.Second, "the new lead did not hear that the agent exited", func() bool {
		return slices.ContainsFunc(notesTo(d, second.ID()), func(m agentMessage) bool { return strings.Contains(m.Text, "exited") })
	})
	if slices.ContainsFunc(notesTo(d, first.ID()), func(m agentMessage) bool { return strings.Contains(m.Text, "exited") }) {
		t.Fatal("the lead it left heard that the agent exited")
	}
}

func TestATeamIsKeptThroughARestartAndASwitch(t *testing.T) {
	d, lead := projectMCPDaemon(t)
	joined := openClaude(t, d, lead.Info().GetProject())
	spawned, err := d.spawnProjectAgent(t.Context(), d.projectAgents.peer(lead.ID()), spawnAgentArgs{Prompt: "review"})
	if err != nil {
		t.Fatal(err)
	}
	setParent(t, d, joined.ID(), lead.ID())
	setParent(t, d, spawned.ID, "")

	restored := New(d.config(), slog.New(slog.DiscardHandler))
	if err := restored.loadSessions(d.dir); err != nil {
		t.Fatal(err)
	}
	check := func(d *Daemon) {
		t.Helper()
		if def := mustTestRecord(t, d, joined.ID()).Def; def.ParentID != lead.ID() || !def.Joined {
			t.Fatalf("the joined agent is led by %q, joined %v", def.ParentID, def.Joined)
		}
		if def := mustTestRecord(t, d, spawned.ID).Def; def.ParentID != "" || def.Starter() != lead.ID() {
			t.Fatalf("the agent taken out is led by %q, started by %q", def.ParentID, def.Starter())
		}
	}
	check(restored)

	// A start or switch under way, that read the lead it had, keeps the new one.
	for id, stale := range map[string]string{joined.ID(): "", spawned.ID: lead.ID()} {
		lease, err := d.storeSessions().AcquireLease(t.Context(), id, sessionstore.LeaseSwitch)
		if err != nil {
			t.Fatal(err)
		}
		def := mustTestRecord(t, d, id).Def
		def.ParentID, def.Joined, def.StartedBy = stale, false, ""
		if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			_, err := tx.CommitSwitch(lease, sessionstore.SwitchOpts{Def: def})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		lease.Release()
	}
	check(d)
}

// Closing a lead deletes the agents it spawned, not a chat of the user's.
func TestAJoinedAgentOutlivesItsLead(t *testing.T) {
	d, lead := projectMCPDaemon(t)
	joined := openClaude(t, d, lead.Info().GetProject())
	peer := d.projectAgents.peer(lead.ID())
	kept, err := d.spawnProjectAgent(t.Context(), peer, spawnAgentArgs{Prompt: "review"})
	if err != nil {
		t.Fatal(err)
	}
	back, err := d.spawnProjectAgent(t.Context(), peer, spawnAgentArgs{Prompt: "test"})
	if err != nil {
		t.Fatal(err)
	}
	setParent(t, d, joined.ID(), lead.ID())
	setParent(t, d, kept.ID, "")
	setParent(t, d, back.ID, "")
	if setParent(t, d, back.ID, lead.ID()).GetJoined() {
		t.Fatal("putting a spawned agent back reads as joining")
	}
	if err := d.closeSession(lead.ID()); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{joined.ID(): true, kept.ID: true, back.ID: false} {
		if got := d.storeSessions().HasRecord(id); got != want {
			t.Errorf("%s kept %v, want %v", id, got, want)
		}
	}
	if s, ok := d.sessions.get(joined.ID()); !ok || s.Info().GetState() != protocol.StateRunning {
		t.Fatal("the joined agent does not run on")
	}
}

func TestSetSessionParentRefuses(t *testing.T) {
	d := meshDaemon(t, "node")
	addSessionOf(t, d, "live", "claude")
	for _, rec := range []sessionstore.Record{
		{ID: "a", Def: sessionstore.Definition{Agent: "claude"}},
		{ID: "b", Def: sessionstore.Definition{Agent: "claude", ParentID: "a"}},
		{ID: "c", Def: sessionstore.Definition{Agent: "claude", ParentID: "b"}},
		{ID: "shell", Def: sessionstore.Definition{Agent: agentspec.ShellName}},
		{ID: "far", Def: sessionstore.Definition{Agent: "claude", ParentID: "x", ParentNodeID: "elsewhere"}},
		{ID: "boxed", Def: sessionstore.Definition{Agent: "claude", Sandbox: agentspec.SandboxWorkspace}},
		{ID: "plugins", Def: sessionstore.Definition{Agent: "claude", ParentID: plugin.ParentOf("p")}},
	} {
		seedTestRecord(t, d, rec)
	}
	for _, c := range []struct{ id, parent, why string }{
		{"a", "a", "itself"},
		{"a", "b", "its own"},
		{"a", "c", "its own, two deep"},
		{"shell", "a", "a shell joining"},
		{"a", "shell", "a shell leading"},
		{"far", "", "one led from another node"},
		{"a", "boxed", "a stricter sandbox"},
		{"a", "gone", "no such lead"},
		{"gone", "a", "no such agent"},
		{"", "a", "no agent"},
	} {
		if _, err := d.setSessionParent(c.id, c.parent); err == nil {
			t.Errorf("%s: %q was put under %q", c.why, c.id, c.parent)
		}
	}
	if got := mustTestRecord(t, d, "a").Def.ParentID; got != "" {
		t.Fatalf("a refused change led a to %q", got)
	}
	// A plugin still stops an agent it started, in whichever team that is.
	setParent(t, d, "boxed", "a")
	setParent(t, d, "plugins", "a")
	if !isPluginOwned(mustTestRecord(t, d, "plugins"), "p", 0) {
		t.Fatal("joining a team took the agent from its plugin")
	}

	ahp, err := client.DialFunc(t.Context(), func(ctx context.Context) (net.Conn, error) { return d.DialAHPConn(ctx, true) })
	if err != nil {
		t.Fatal(err)
	}
	defer ahp.Close()
	if _, err := ahp.SetSessionParent(t.Context(), &protocol.SetSessionParent{SessionId: "c"}); err == nil || !strings.Contains(err.Error(), "only the user") {
		t.Fatalf("over AHP: %v", err)
	}
}

// An agent's token opens the agents' sockets, whose requests and tools have
// none that changes a lead.
func TestAnAgentsTokenChangesNoLead(t *testing.T) {
	d, lead := projectMCPDaemon(t)
	other := openClaude(t, d, lead.Info().GetProject())
	peer := d.projectAgents.peer(lead.ID())
	conn, err := net.Dial("unix", d.projectAgents.cliSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(map[string]any{
		"session": peer.id, "token": peer.token, "op": string(protocol.TypeSetSessionParent),
		"session_id": other.ID(), "parent_session_id": lead.ID(),
	}); err != nil {
		t.Fatal(err)
	}
	var resp agentCLIResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil || !strings.Contains(resp.Error, "unknown op") {
		t.Fatalf("the agents' socket answered %+v, %v", resp, err)
	}
	tools, err := projectMCPClient(t, d, lead).ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		schema, _ := json.Marshal(tool.InputSchema)
		if strings.Contains(string(schema), "parent_session") || strings.Contains(tool.Name, "parent") {
			t.Errorf("tool %s takes a lead", tool.Name)
		}
	}
	if got := mustTestRecord(t, d, other.ID()).Def.ParentID; got != "" {
		t.Fatalf("an agent's token put %s under %q", other.ID(), got)
	}
}

// A lead brought back does not go under one that joined its team while it was
// gone: the two would lead each other.
func TestALeadBroughtBackMakesNoRing(t *testing.T) {
	d, lead := projectMCPDaemon(t)
	member := openClaude(t, d, lead.Info().GetProject())
	above := openClaude(t, d, lead.Info().GetProject())
	setParent(t, d, lead.ID(), above.ID())
	setParent(t, d, member.ID(), lead.ID())
	if err := d.closeReopenable(lead.ID()); err != nil {
		t.Fatal(err)
	}
	setParent(t, d, above.ID(), member.ID())
	if _, err := d.reopenSession(t.Context(), lead.ID()); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{lead.ID(): "", member.ID(): lead.ID(), above.ID(): member.ID()}
	for id, parent := range want {
		if def := mustTestRecord(t, d, id).Def; def.ParentID != parent || def.Joined != (parent != "") {
			t.Errorf("%s is led by %q (joined %v), want %q", id, def.ParentID, def.Joined, parent)
		}
	}
}

// An agent whose lead was deleted is on its own: it is not told to report to
// the one that is gone, for which no messages are left either.
func TestAJoinedAgentIsOnItsOwnOnceItsLeadIsDeleted(t *testing.T) {
	d, lead := projectMCPDaemon(t)
	joined := openClaude(t, d, lead.Info().GetProject())
	setParent(t, d, joined.ID(), lead.ID())
	peer := d.projectAgents.peer(joined.ID())
	if got := d.agentInstructions(peer); !strings.Contains(got, "Parent session: "+lead.ID()) {
		t.Fatalf("the agent is not told of its lead: %s", got)
	}
	if err := d.closeSession(lead.ID()); err != nil {
		t.Fatal(err)
	}
	if got := d.agentInstructions(peer); strings.Contains(got, lead.ID()) || !strings.Contains(got, "mode=main") {
		t.Errorf("the agent is told of a lead that is gone: %s", got)
	}
	d.noteExit(joined.Info(), lead.ID(), time.Time{})
	if got := notesTo(d, lead.ID()); len(got) != 0 {
		t.Errorf("notes wait for a deleted agent: %+v", got)
	}
}

// The messages of a lead of another project are in the agent's history too.
func TestHistoryHasTheMessagesOfALeadOfAnotherProject(t *testing.T) {
	d, lead := projectMCPDaemon(t)
	other := openClaude(t, d, t.TempDir())
	setParent(t, d, other.ID(), lead.ID())
	leads, joins := projectMCPClient(t, d, lead), projectMCPClient(t, d, other)
	callProjectTool[agentMessage](t, leads, "send_message", sendMessageArgs{To: other.ID(), Text: "from the lead"})
	callProjectTool[agentMessage](t, joins, "send_message", sendMessageArgs{To: lead.ID(), Text: "from the team"})
	for who, c := range map[string]struct {
		client *sdk.ClientSession
		text   string
	}{"the lead": {leads, "from the team"}, "the agent": {joins, "from the lead"}} {
		got := callProjectTool[readMessagesResult](t, c.client, "read_messages", readMessagesArgs{IncludeHistory: true})
		if !slices.ContainsFunc(got.Messages, func(m agentMessage) bool { return m.Text == c.text }) {
			t.Errorf("%s does not find %q in its history: %+v", who, c.text, got.Messages)
		}
	}
}
