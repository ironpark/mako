package daemon

import (
	"context"
	"encoding/json"
	"errors"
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
	info, err := d.setSessionParent(id, parent, nil)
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
	if msg := callProjectTool[agentMessage](t, leads, "send_message", sendMessageArgs{To: other.ID(), Text: "still there?"}); msg.State != messageHeld {
		t.Fatalf("send_message reached an agent taken out of the team: %+v", msg)
	}
	stop := sdk.CallToolParams{Name: "stop_agent", Arguments: stopAgentArgs{SessionID: other.ID()}}
	if result, err := leads.CallTool(t.Context(), &stop); err == nil && !result.IsError {
		t.Fatal("stop_agent reached an agent taken out of the team")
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
	if def := mustTestRecord(t, d, joined.ID()).Def; def.ParentID != "" || def.Joined {
		t.Fatalf("a deleted lead still leads: %q, joined %v", def.ParentID, def.Joined)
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
		if _, err := d.setSessionParent(c.id, c.parent, nil); err == nil {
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
	defer func() { _ = ahp.Close() }()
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
	defer func() { _ = conn.Close() }()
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

// A lead brought back leads none of those it led before, one of which may lead
// the one above it by now: they would lead each other.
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
	want := map[string]string{lead.ID(): above.ID(), member.ID(): "", above.ID(): member.ID()}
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
	_ = joined.Close()
	d.waitSessionCleanup(joined)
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

// A message between two projects is in the panel of both, and in the history
// of each agent once it is in no team, as its own end is of its project. The
// recipient is told whose project it comes from.
func TestAMessageBetweenProjectsIsOfBoth(t *testing.T) {
	d, lead := projectMCPDaemon(t)
	folder := t.TempDir()
	other := openClaude(t, d, folder)
	setParent(t, d, other.ID(), lead.ID())
	leads, joins := d.projectAgents.peer(lead.ID()), d.projectAgents.peer(other.ID())
	if _, err := d.sendAgentMessage(t.Context(), joins, lead.ID(), "from the team"); err != nil {
		t.Fatal(err)
	}
	sent, err := d.sendAgentMessage(t.Context(), leads, other.ID(), "from the lead")
	if err != nil {
		t.Fatal(err)
	}
	if prompt := d.agentPrompt([]agentMessage{sent}); !strings.Contains(prompt, " of project "+d.projectName(lead.Info())+". ") {
		t.Errorf("the recipient is not told of the sender's project: %s", prompt)
	}
	for _, path := range []string{lead.Info().GetProject(), folder} {
		got, err := d.readProjectAgents(t.Context(), &protocol.ReadProjectAgents{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		var texts []string
		for _, m := range got.GetMessages() {
			if !m.GetNote() {
				texts = append(texts, m.GetText())
			}
		}
		if !slices.Equal(texts, []string{"from the team", "from the lead"}) {
			t.Errorf("the panel of %s has %q", path, texts)
		}
	}
	setParent(t, d, other.ID(), "")
	for _, peer := range []*agentPeer{leads, joins} {
		got, err := d.readAgentMessages(t.Context(), peer, readMessagesArgs{IncludeSent: true})
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, m := range got.Messages {
			if !m.Note {
				n++
			}
		}
		if n != 2 {
			t.Errorf("%s finds %d of its 2 messages", peer.id, n)
		}
	}
	// One within a project is headed as before.
	near := openClaude(t, d, folder)
	msg, err := d.sendAgentMessage(t.Context(), joins, near.ID(), "hello")
	if err != nil || msg.FromProject != "" {
		t.Errorf("a message within a project: %+v, %v", msg, err)
	}
}

// What Mako notes of an agent is of both its project and its lead's, and the
// lead finds it once awake. A build that kept the sender's project alone left
// messages that a team still reads.
func TestALeadFindsNotesOfItsTeamElsewhere(t *testing.T) {
	d, lead := projectMCPDaemon(t)
	other := openClaude(t, d, t.TempDir())
	setParent(t, d, other.ID(), lead.ID())
	peer := d.projectAgents.peer(lead.ID())
	scope, far := d.projectScope(lead.Info()), d.projectScope(other.Info())
	if err := d.projectAgents.messages.mutate(func() (messageFile, bool, error) {
		next := d.projectAgents.messages.copyLocked()
		next.Next++
		next.History = append(next.History, agentMessageRecord{
			Message: agentMessage{ID: next.Next, From: other.ID(), To: lead.ID(), Text: "of an earlier build", Created: time.Now().UTC()}, Project: far, State: "delivered",
		})
		return next, true, nil
	}); err != nil {
		t.Fatal(err)
	}
	// The lead is stopped while its team goes on.
	d.sessions.remove(lead.ID())
	d.noteParent(other.Info(), lead.ID(), "It waits on the user.")
	d.sessions.add(lead)

	got, err := d.readAgentMessages(t.Context(), peer, readMessagesArgs{IncludeHistory: true})
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, m := range got.Messages {
		texts = append(texts, m.Text)
	}
	if !slices.Contains(texts, "of an earlier build") || !slices.Contains(texts, "It waits on the user.") {
		t.Errorf("the lead finds %q", texts)
	}
	for _, project := range []string{scope, far} {
		if _, seen := d.projectAgents.messages.monitor(project, nil, 50); !slices.ContainsFunc(seen, func(m *protocol.AgentMessage) bool { return m.GetText() == "It waits on the user." }) {
			t.Errorf("the panel of %s lacks the note", project)
		}
	}
}

// The user put an agent in a sandbox in the team of one outside it: that lead
// did not start it, so what the agent writes would have it act out there.
func TestJoiningATeamReachesNoFurtherOutOfTheSandbox(t *testing.T) {
	d := meshDaemon(t, "node")
	for _, rec := range []sessionstore.Record{
		{ID: "lead", Def: sessionstore.Definition{Agent: "claude"}},
		{ID: "starter", Def: sessionstore.Definition{Agent: "claude"}},
		{ID: "chat", Def: sessionstore.Definition{Agent: "claude", Sandbox: agentspec.SandboxWorkspace}},
		{ID: "spawned", Def: sessionstore.Definition{Agent: "claude", ParentID: "starter", Sandbox: agentspec.SandboxWorkspace}},
	} {
		seedTestRecord(t, d, rec)
	}
	setParent(t, d, "chat", "lead")
	setParent(t, d, "spawned", "lead")
	for _, id := range []string{"chat", "spawned"} {
		if err := d.sandboxReach(id, "lead", true); err == nil {
			t.Errorf("%s instructs the lead outside its sandbox", id)
		}
	}
	setParent(t, d, "spawned", "starter")
	if err := d.sandboxReach("spawned", "starter", true); err != nil {
		t.Errorf("an agent back with the one that started it does not report: %v", err)
	}
}

// A lead that stops a chat the user put in its team leaves it to them, stopped
// and in no team, with the agents it started. One it started itself goes for good.
func TestAStoppedChatOfTheUsersStays(t *testing.T) {
	d, lead := projectMCPDaemon(t)
	chat := openClaude(t, d, lead.Info().GetProject())
	peer := d.projectAgents.peer(lead.ID())
	own, err := d.spawnProjectAgent(t.Context(), peer, spawnAgentArgs{Prompt: "review"})
	if err != nil {
		t.Fatal(err)
	}
	helper, err := d.spawnProjectAgent(t.Context(), d.projectAgents.peer(chat.ID()), spawnAgentArgs{Prompt: "help"})
	if err != nil {
		t.Fatal(err)
	}
	setParent(t, d, chat.ID(), lead.ID())
	for _, id := range []string{chat.ID(), own.ID} {
		if got, err := d.stopProjectAgent(t.Context(), peer, id); err != nil || !got.Stopped {
			t.Fatalf("stopping %s: %+v, %v", id, got, err)
		}
	}
	if d.storeSessions().HasRecord(own.ID) {
		t.Error("a stopped agent of the lead's own is kept")
	}
	info, ok := d.storeSessions().Info(chat.ID(), nil)
	if !ok || info.GetState() != protocol.StateStopped || info.GetParentSessionId() != "" {
		t.Fatalf("the user's chat: %v, %+v", ok, info)
	}
	if s, live := d.sessions.get(helper.ID); !live || s.Info().GetState() != protocol.StateRunning || !d.leadsHere(chat.ID(), helper.ID) {
		t.Error("the agent the chat started did not go on in its team")
	}
	if notes := notesTo(d, lead.ID()); slices.ContainsFunc(notes, func(m agentMessage) bool { return strings.Contains(m.Text, "exited") }) {
		t.Errorf("the lead hears of the exit it asked for: %+v", notes)
	}
	if _, err := d.stopProjectAgent(t.Context(), peer, chat.ID()); !errors.Is(err, errNotLed) {
		t.Errorf("stopped again once out of the team: %v", err)
	}
	if s, err := d.resumeSession(t.Context(), chat.ID()); err != nil || s.Info().GetState() != protocol.StateRunning {
		t.Errorf("the user's chat does not go on: %v", err)
	}
}

// A session being closed joins no team, and none joins its.
func TestAClosingSessionChangesNoTeam(t *testing.T) {
	d := meshDaemon(t, "node")
	for _, id := range []string{"one", "other"} {
		seedTestRecord(t, d, sessionstore.Record{ID: id, Def: sessionstore.Definition{Agent: "claude"}})
	}
	lease, err := d.storeSessions().AcquireLease(t.Context(), "one", sessionstore.LeaseClose)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{{"one", "other"}, {"other", "one"}} {
		if _, err := d.setSessionParent(c[0], c[1], nil); err == nil {
			t.Errorf("%s joined %s as one closed", c[0], c[1])
		}
	}
	lease.Release()
	setParent(t, d, "one", "other")
}

// An undo is of the change it was offered for alone.
func TestATeamChangedSinceIsNotUndone(t *testing.T) {
	d := meshDaemon(t, "node")
	for _, id := range []string{"chat", "a", "b"} {
		seedTestRecord(t, d, sessionstore.Record{ID: id, Def: sessionstore.Definition{Agent: "claude"}})
	}
	setParent(t, d, "chat", "b")
	for _, from := range []string{"", "a"} {
		_, err := d.setSessionParent("chat", "", &from)
		if coded, ok := errors.AsType[*protocol.CodedError](err); !ok || coded.Code != protocol.CodeChanged {
			t.Errorf("from %q: %v", from, err)
		}
	}
	from := "b"
	if info, err := d.setSessionParent("chat", "", &from); err != nil || info.GetParentSessionId() != "" {
		t.Errorf("from its lead: %+v, %v", info, err)
	}
}

// The lead of an agent that had exited before it joined is not told of that.
func TestAnExitFromBeforeTheTeamIsNoNews(t *testing.T) {
	d, lead := projectMCPDaemon(t)
	other := openClaude(t, d, lead.Info().GetProject())
	if _, err := other.Write([]byte("\x04")); err != nil {
		t.Fatal(err)
	}
	waitForWithin(t, 5*time.Second, "the agent did not exit", func() bool { return other.Info().GetState() == protocol.StateExited })
	setParent(t, d, other.ID(), lead.ID())
	time.Sleep(200 * time.Millisecond)
	for _, note := range notesTo(d, lead.ID()) {
		if strings.Contains(note.Text, "exited") {
			t.Errorf("the lead heard %q", note.Text)
		}
	}
}

// Those a deleted lead led hear that they report to the user, but not once
// another leads them.
func TestTheTeamHearsThatItsLeadIsGone(t *testing.T) {
	told := func(d *Daemon, id string) bool {
		return slices.ContainsFunc(notesTo(d, id), func(m agentMessage) bool { return strings.Contains(m.Text, "was closed") })
	}
	d, lead := projectMCPDaemon(t)
	joined := openClaude(t, d, lead.Info().GetProject())
	setParent(t, d, joined.ID(), lead.ID())
	if err := d.closeSession(lead.ID()); err != nil {
		t.Fatal(err)
	}
	if !told(d, joined.ID()) {
		t.Error("the agent was not told")
	}

	second := openClaude(t, d, joined.Info().GetProject())
	setParent(t, d, joined.ID(), second.ID())
	d.leadDeleted("gone", []string{joined.ID()})
	if notes := notesTo(d, joined.ID()); slices.ContainsFunc(notes, func(m agentMessage) bool { return m.From == "gone" }) {
		t.Errorf("one another leads by now was told: %+v", notes)
	}
}

// One that comes back without its lead is still known by who started it.
func TestReopenedWithoutItsLeadItKeepsItsStarter(t *testing.T) {
	d, lead := projectMCPDaemon(t)
	own, err := d.spawnProjectAgent(t.Context(), d.projectAgents.peer(lead.ID()), spawnAgentArgs{Prompt: "review"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.closeReopenable(own.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.closeSession(lead.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.reopenSession(t.Context(), own.ID); err != nil {
		t.Fatal(err)
	}
	if def := mustTestRecord(t, d, own.ID).Def; def.ParentID != "" || def.Joined || def.Starter() != lead.ID() {
		t.Errorf("led by %q, joined %v, started by %q", def.ParentID, def.Joined, def.Starter())
	}
}

// A watch rests on the team when the two are of different projects: the lead
// the agent left hears no more of its turns or its output.
func TestAWatchEndsWithTheTeam(t *testing.T) {
	d, lead := projectMCPDaemon(t)
	other := openClaude(t, d, t.TempDir())
	other.SetStatus(protocol.AgentWorking)
	setParent(t, d, other.ID(), lead.ID())
	peer := d.projectAgents.peer(lead.ID())
	watched := make(map[string]string)
	for until, text := range map[string]string{"turn": "", "output": "READY_TOKEN"} {
		got, err := d.watchProjectAgent(peer, watchAgentArgs{SessionID: other.ID(), Until: until, Text: text})
		if err != nil || got.AlreadyMatched {
			t.Fatalf("watching until %s: %+v, %v", until, got, err)
		}
		watched[until] = got.WatchID
	}
	setParent(t, d, other.ID(), "")
	if _, err := other.Write([]byte("READY_TOKEN\r")); err != nil {
		t.Fatal(err)
	}
	other.SetStatus(protocol.AgentIdle)
	waitForWithin(t, 5*time.Second, "the watches did not end", func() bool {
		return !d.projectAgents.waitedOn(lead.ID(), other.ID())
	})
	for _, note := range notesTo(d, lead.ID()) {
		if strings.Contains(note.Text, "turn ended") || strings.Contains(note.Text, "matched") {
			t.Errorf("the lead it left heard %q", note.Text)
		}
	}
}

// Another agent's watch keeps no note from the lead, which hears nothing of
// that watch.
func TestALeadHearsOfAnAgentAnotherWatches(t *testing.T) {
	d, first := projectMCPDaemon(t)
	second := openClaude(t, d, first.Info().GetProject())
	one := openClaude(t, d, first.Info().GetProject())
	setParent(t, d, one.ID(), second.ID())
	defer d.projectAgents.waitOn(first.ID(), one.ID())()
	d.noteExit(one.Info(), second.ID(), time.Now())
	if !slices.ContainsFunc(notesTo(d, second.ID()), func(m agentMessage) bool { return strings.Contains(m.Text, "exited") }) {
		t.Fatal("the lead did not hear that its agent exited")
	}
}

// An agent taken out of the team while its stop, or the close of its lead,
// waits for it is not deleted.
func TestAnAgentThatLeftIsNotClosedWithTheTeam(t *testing.T) {
	for name, closes := range map[string]func(*Daemon, *agentPeer, string) error{
		"stopped by its lead": func(d *Daemon, lead *agentPeer, id string) error {
			_, err := d.stopProjectAgent(d.ctx, lead, id)
			return err
		},
		"its lead closed": func(d *Daemon, lead *agentPeer, _ string) error { return d.closeSession(lead.id) },
	} {
		t.Run(name, func(t *testing.T) {
			d, lead := projectMCPDaemon(t)
			peer := d.projectAgents.peer(lead.ID())
			own, err := d.spawnProjectAgent(t.Context(), peer, spawnAgentArgs{Prompt: "review"})
			if err != nil {
				t.Fatal(err)
			}
			lease, err := d.storeSessions().AcquireLease(t.Context(), own.ID, sessionstore.LeaseResume)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- closes(d, peer, own.ID) }()
			time.Sleep(500 * time.Millisecond) // it waits for the lease by now
			setParent(t, d, own.ID, "")
			lease.Release()
			if err := <-done; name == "its lead closed" && err != nil {
				t.Fatal(err)
			}
			if !d.storeSessions().HasRecord(own.ID) {
				t.Fatal("the agent was deleted though it had left")
			}
		})
	}
}

// Over AHP a change is refused before it is passed on to another node, which
// would take it for the user's.
func TestAHPChangesNoLeadOnAnotherNode(t *testing.T) {
	d := meshDaemon(t, "node")
	ahp, err := client.DialFunc(t.Context(), func(ctx context.Context) (net.Conn, error) { return d.DialAHPConn(ctx, false) })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ahp.Close() }()
	if _, err := ahp.SetSessionParent(t.Context(), &protocol.SetSessionParent{NodeId: "far", SessionId: "c"}); err == nil || !strings.Contains(err.Error(), "only the user") {
		t.Fatalf("over AHP, for another node: %v", err)
	}
}

// A lead that goes into a stricter sandbox while an agent is put in its team
// is refused as one that was in it.
func TestALeadSandboxedMeanwhileIsRefused(t *testing.T) {
	d := meshDaemon(t, "node")
	for _, id := range []string{"lead", "chat"} {
		seedTestRecord(t, d, sessionstore.Record{ID: id, Def: sessionstore.Definition{Agent: "claude"}})
	}
	lease, err := d.storeSessions().AcquireLease(t.Context(), "lead", sessionstore.LeaseSwitch)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	joined := make(chan error, 1)
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		go func() {
			_, err := d.setSessionParent("chat", "lead", nil)
			joined <- err
		}()
		time.Sleep(200 * time.Millisecond) // it waits for this transaction by now
		_, err := tx.BeginRun(lease, sessionstore.Definition{Agent: "claude", Sandbox: agentspec.SandboxWorkspace}, sessionstore.Place{}, sessionstore.ExecState{})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-joined; err == nil {
		t.Fatal("the chat joined a lead in a stricter sandbox")
	}
}

// A lead of another project reads the agent the user gave it. The agent
// reports to that lead, and does not read it.
func TestAnAgentDoesNotReadALeadOfAnotherProject(t *testing.T) {
	d, lead := projectMCPDaemon(t)
	other := openClaude(t, d, t.TempDir())
	setParent(t, d, other.ID(), lead.ID())
	leads, joins := d.projectAgents.peer(lead.ID()), d.projectAgents.peer(other.ID())
	if _, err := d.readProjectAgent(t.Context(), leads, readAgentArgs{SessionID: other.ID()}); err != nil {
		t.Errorf("the lead does not read its agent: %v", err)
	}
	if _, err := d.readProjectAgent(t.Context(), joins, readAgentArgs{SessionID: lead.ID()}); err == nil {
		t.Error("the agent reads its lead")
	}
	if _, err := d.watchProjectAgent(joins, watchAgentArgs{SessionID: lead.ID(), Until: "output", Text: "secret"}); err == nil {
		t.Error("the agent matches what its lead prints")
	}
	if _, err := d.sendAgentMessage(t.Context(), joins, lead.ID(), "done"); err != nil {
		t.Errorf("the agent does not report: %v", err)
	}
}

// The agent itself is told whom it reports to from now on.
func TestTheAgentIsToldOfItsLead(t *testing.T) {
	d, first := projectMCPDaemon(t)
	second := openClaude(t, d, first.Info().GetProject())
	one := openClaude(t, d, first.Info().GetProject())
	for _, c := range []struct{ parent, about, text string }{
		{first.ID(), first.ID(), "put you in its team"},
		{second.ID(), second.ID(), "put you in its team"},
		{"", second.ID(), "took you out of its team"},
	} {
		before := len(notesTo(d, one.ID()))
		setParent(t, d, one.ID(), c.parent)
		setParent(t, d, one.ID(), c.parent)
		got := notesTo(d, one.ID())[before:]
		if len(got) != 1 || got[0].From != c.about || !strings.Contains(got[0].Text, c.text) {
			t.Errorf("under %q the agent heard %+v", c.parent, got)
		}
	}
}
