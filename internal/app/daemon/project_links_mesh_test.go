//go:build unix

package daemon

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
)

// linkedNodes are two nodes that know each other, with an agent of project
// web on the one and of project api on the other.
func linkedNodes(t *testing.T) (a, b *Daemon, web, api *session.Session) {
	t.Helper()
	a = meshDaemon(t, "laptop")
	b = meshDaemon(t, "server", p2pAddr(a))
	letIn(t, b, a)
	letIn(t, a, b)
	web, _ = messagingSession(t, a, "web-agent", "web")
	api, _ = messagingSession(t, b, "api-agent", "api")
	waitFor(t, "the two to hear of each other's agents", func() bool {
		return a.meshAgent(api.ID()).GetAgentMessaging() && b.meshAgent(web.ID()).GetAgentMessaging() &&
			a.meshAgent(api.ID()).GetAgentProject().GetKey() == "project:api" && b.meshAgent(web.ID()).GetAgentProject().GetKey() == "project:web"
	})
	return a, b, web, api
}

// takeBackPair takes the two projects back on d, as Settings does.
func takeBackPair(t *testing.T, d *Daemon) {
	t.Helper()
	if _, err := d.workspace.edit(&protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{
		workspace.MessageLink("project:web", "project:api"): {RemovedAt: &protocol.HLC{Logical: 1}},
	}}); err != nil {
		t.Fatal(err)
	}
	d.workspaceChanged()
}

// The user is asked once, on the sender's node; from then on the two agents
// write to each other, until the pair is taken back on either node.
func TestAMessageToAnotherNodesProjectWaitsForTheUser(t *testing.T) {
	for _, option := range []string{"", linkAllowAlways} {
		t.Run("option "+option, func(t *testing.T) {
			a, b, web, api := linkedNodes(t)
			others := a.otherProjects(a.projectAgents.peer(web.ID()), "project:web")
			if len(others) != 1 || others[0].Allowed || len(others[0].Agents) != 1 || others[0].Agents[0].ID != api.ID() || others[0].Agents[0].Node != "server" {
				t.Fatalf("listed %+v", others)
			}
			if msg := writeTo(t, a, web, api, "is it paged?"); msg.State != messageHeld {
				t.Fatalf("sent as %+v", msg)
			}
			if card := web.Info().GetApproval(); !strings.Contains(card.GetInput(), `"node":"server"`) {
				t.Errorf("the card does not say the node: %s", card.GetInput())
			}
			answerCard(t, a, web, protocol.DecisionAllow, option, "")
			texts, _ := inbox(b, api)
			if !slices.Equal(texts, []string{"is it paged?"}) {
				t.Fatalf("delivered %q", texts)
			}
			if _, notes := inbox(a, web); len(notes) != 1 || !strings.Contains(notes[0], "were sent") {
				t.Errorf("the sender is told %q", notes)
			}
			pending, _ := b.projectAgents.messages.pending(api.ID())
			if prompt := b.agentPrompt(pending); !strings.Contains(prompt, "on laptop") || !strings.Contains(prompt, "project") {
				t.Errorf("the prompt does not say where it comes from: %q", prompt)
			}
			if msg := writeTo(t, b, api, web, "by cursor"); msg.State == messageHeld {
				t.Fatal("the answer asks the user again")
			}
			if texts, _ := inbox(a, web); !slices.Equal(texts, []string{"by cursor"}) {
				t.Fatalf("answered %q", texts)
			}

			// Taken back where neither was allowed: both nodes go by it, and
			// what no agent was given yet is withdrawn.
			if option == linkAllowAlways {
				waitFor(t, "Settings to list the pair there", func() bool {
					return workspace.MayMessage(b.workspace.get(false).GetState(), "project:web", "project:api")
				})
			}
			takeBackPair(t, b)
			waitFor(t, "the pair to be taken back on both", func() bool {
				return !a.linked(web.ID(), "project:web", api.ID(), "project:api") && !b.linked(api.ID(), "project:api", web.ID(), "project:web")
			})
			waitFor(t, "the messages to be withdrawn", func() bool {
				toWeb, _ := inbox(a, web)
				toAPI, _ := inbox(b, api)
				return len(toWeb) == 0 && len(toAPI) == 0
			})
			if msg := writeTo(t, b, api, web, "still there?"); msg.State != messageHeld {
				t.Fatalf("sent after the pair was taken back: %+v", msg)
			}
		})
	}
}

// A node takes no message for another of its projects but by a permission that
// holds still, between the projects the two are in.
func TestARelayedPermissionIsChecked(t *testing.T) {
	_, b, web, api := linkedNodes(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	good := func() *protocol.RelayAgentMessage {
		return &protocol.RelayAgentMessage{
			FromSessionId: web.ID(), ToSessionId: api.ID(), Text: "hello",
			Scope: "project:web", ToProject: "project:api",
		}
	}
	for name, spoil := range map[string]func(*protocol.RelayAgentMessage){
		"no permission":       func(r *protocol.RelayAgentMessage) { r.ToProject = "" },
		"unknown sender":      func(r *protocol.RelayAgentMessage) { r.FromSessionId = "nobody" },
		"sender elsewhere":    func(r *protocol.RelayAgentMessage) { r.Scope = "project:other" },
		"recipient elsewhere": func(r *protocol.RelayAgentMessage) { r.ToProject = "project:other" },
	} {
		req := good()
		spoil(req)
		if _, err := b.takeRelayedMessage(ctx, req); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	if grants := b.links.get().Grants; len(grants) != 0 {
		t.Fatalf("a refused message left %+v", grants)
	}
	if _, err := b.takeRelayedMessage(ctx, good()); err != nil {
		t.Fatal(err)
	}
	takeBackPair(t, b)
	if _, err := b.takeRelayedMessage(ctx, good()); err == nil {
		t.Error("taken by a permission older than the pair's removal")
	}
	// A node that says it knows of a removal to come does not keep the user from
	// taking the pair back.
	ahead := good()
	ahead.SeenRemoval = &protocol.HLC{WallTime: physNow() + (1000 * time.Hour).Milliseconds()}
	if _, err := b.takeRelayedMessage(ctx, ahead); err != nil {
		t.Fatal(err)
	}
	takeBackPair(t, b)
	if b.linked(api.ID(), "project:api", web.ID(), "project:web") {
		t.Error("a permission outlasts the pair's removal")
	}
}

// Of other nodes' sessions only the grants last used are kept; this node's stay.
func TestRelayedGrantsAreBounded(t *testing.T) {
	var f linksFile
	f.grant(linkGrant{Session: "own"})
	used := linkGrant{Session: "busy", Node: "n"}
	for i := range maxRelayedGrants + 10 {
		f.grantRelayed(used)
		f.grantRelayed(linkGrant{Session: "far", Project: string(rune('a' + i)), Node: "n"})
	}
	if len(f.Grants) != maxRelayedGrants+1 || f.Grants[0].Session != "own" || f.Grants[1].Project != string(rune('a'+11)) || !slices.ContainsFunc(f.Grants, used.same) {
		t.Fatalf("%d kept, from %+v", len(f.Grants), f.Grants[:2])
	}
}

// relayOf is a message from web to api as web's node passes it on.
func relayOf(web, api *session.Session, text string) *protocol.RelayAgentMessage {
	return &protocol.RelayAgentMessage{FromSessionId: web.ID(), ToSessionId: api.ID(), Text: text, Scope: "project:web", ToProject: "project:api"}
}

// A message that is not taken leaves no permission behind, and one that is
// taken is on disk before its sender's node is told so.
func TestARelayedMessageIsKeptBeforeItsPermission(t *testing.T) {
	_, b, web, api := linkedNodes(t)
	for range maxAgentInbox {
		if _, err := b.projectAgents.messages.add(agentMessage{From: userSender, To: api.ID(), Text: "x"}, "project:api"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.takeRelayedMessage(t.Context(), relayOf(web, api, "hello")); err == nil {
		t.Fatal("taken into a full inbox")
	}
	if grants := b.links.get().Grants; len(grants) != 0 {
		t.Fatalf("a message not taken left %+v", grants)
	}
	pending, _ := b.projectAgents.messages.pending(api.ID())
	if err := b.projectAgents.messages.ackMessages(api.ID(), pending[len(pending)-1].ID); err != nil {
		t.Fatal(err)
	}
	req := relayOf(web, api, "hello")
	req.HoldId = "ask/0"
	for range 2 { // again, by a daemon that ended before it heard the first was taken
		if _, err := b.takeRelayedMessage(t.Context(), req); err != nil {
			t.Fatal(err)
		}
	}
	b.projectAgents.messages.mu.Lock()
	dirty := b.projectAgents.messages.dirty
	b.projectAgents.messages.mu.Unlock()
	if texts, _ := inbox(b, api); dirty || !slices.Equal(texts, []string{"hello"}) {
		t.Errorf("kept %q, unsaved %v", texts, dirty)
	}
	if !b.linked(api.ID(), "project:api", web.ID(), "project:web") {
		t.Error("the recipient may not answer")
	}
}

// The user took the pair back and then allowed a message, and the recipient's
// node hears of the message first. The removal ends neither it nor its
// permission as it arrives, and one made later does, there as well.
func TestARelayedPermissionOutlivesTheRemovalBeforeIt(t *testing.T) {
	_, b, web, api := linkedNodes(t)
	key := workspace.MessageLink("project:web", "project:api")
	if _, err := b.takeRelayedMessage(t.Context(), relayOf(web, api, "before")); err != nil {
		t.Fatal(err)
	}
	// As far ahead as a node's clock may be.
	seen := &protocol.HLC{WallTime: physNow() + 30_000, NodeId: "laptop"}
	req := relayOf(web, api, "after")
	req.SeenRemoval = seen
	if _, err := b.takeRelayedMessage(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	b.mergeWorkspace("laptop", &protocol.Workspace{State: &protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{key: {RemovedAt: seen}}}})
	if texts, _ := inbox(b, api); !slices.Equal(texts, []string{"after"}) {
		t.Errorf("waiting are %q", texts)
	}
	if !b.linked(api.ID(), "project:api", web.ID(), "project:web") {
		t.Error("the permission ended with the removal it came after")
	}
	takeBackPair(t, b)
	if texts, _ := inbox(b, api); len(texts) != 0 || b.linked(api.ID(), "project:api", web.ID(), "project:web") {
		t.Errorf("taken back later, and %q wait", texts)
	}
}

// What the user let the recipient alone write is no permission for its project.
func TestARelayedMessageWidensNoPermission(t *testing.T) {
	_, b, web, api := linkedNodes(t)
	if err := b.links.change(func(f *linksFile) error {
		f.grant(linkGrant{Session: api.ID(), Project: "project:api", Other: "project:web"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.takeRelayedMessage(t.Context(), relayOf(web, api, "an answer")); err != nil {
		t.Fatal(err)
	}
	if b.linked("another", "project:api", web.ID(), "project:web") {
		t.Error("the whole project may write to the sender")
	}
}

// The user let a message into the project they were shown. It goes nowhere
// else, even where the sender may write, and waits for no node for long.
func TestAHeldMessageGoesWhereTheUserWasTold(t *testing.T) {
	a, b, web, api := linkedNodes(t)
	if _, err := a.workspace.edit(&protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{
		workspace.MessageLink("project:web", "project:api"): {AddedAt: &protocol.HLC{Logical: 1}},
	}}); err != nil {
		t.Fatal(err)
	}
	ask := linkAsk{ID: "ask", Session: web.ID(), Project: "project:web", Other: "project:before"}
	late, cancel := context.WithCancel(t.Context())
	cancel()
	if err := a.passMessage(t.Context(), late, ask, heldMessage{To: api.ID(), Node: "server", Text: "hello"}); !errors.Is(err, errRecipientMoved) {
		t.Errorf("sent to one that moved: %v", err)
	}
	if err := a.passMessage(t.Context(), late, ask, heldMessage{To: "gone", Node: "server", Text: "hello"}); !errors.Is(err, errUnheard) {
		t.Errorf("sent to one not heard of: %v", err)
	}
	if texts, _ := inbox(b, api); len(texts) != 0 {
		t.Errorf("delivered %q", texts)
	}
}

// A node that does not share its workspace would not hear of a permission
// taken back. It tells of no agents to those of other projects, as one from
// before they could write does not, and takes nothing from them.
func TestANodeThatSharesNoWorkspaceLinksNoProjects(t *testing.T) {
	a := meshDaemon(t, "laptop")
	b := meshDaemonWith(t, "server", func(c *config.Config) { c.Workspace.Sync = new(false) }, p2pAddr(a))
	letIn(t, b, a)
	letIn(t, a, b)
	web, peer := messagingSession(t, a, "web-agent", "web")
	api, _ := messagingSession(t, b, "api-agent", "api")
	waitFor(t, "the two to hear of each other's agents", func() bool {
		return sessionIn(a, api.ID()).GetAgentMessaging() && sessionIn(b, web.ID()).GetAgentMessaging()
	})
	if others := a.otherProjects(peer, "project:web"); len(others) != 0 {
		t.Errorf("listed %+v", others)
	}
	if _, err := a.sendAgentMessage(t.Context(), peer, api.ID(), "hello"); !errors.Is(err, errNotInProject) {
		t.Errorf("sent: %v", err)
	}
	if _, err := b.takeRelayedMessage(t.Context(), relayOf(web, api, "hello")); err == nil {
		t.Error("taken")
	}
}

func sessionIn(d *Daemon, id string) *protocol.SessionInfo {
	for _, info := range d.meshSessions(d.routing()) {
		if info.GetId() == id {
			return info
		}
	}
	return nil
}

// Agents in folders no project holds write to each other as those of projects
// do, and are told a name only when the user gave it.
func TestAgentsOfPlainFoldersMessageAcrossNodes(t *testing.T) {
	a := meshDaemon(t, "laptop")
	b := meshDaemon(t, "server", p2pAddr(a))
	letIn(t, b, a)
	letIn(t, a, b)
	web, _ := messagingSession(t, a, "web-agent", "web")
	api, _ := messagingSession(t, b, "api-agent", "api")
	a.projects.set(nil)
	b.projects.set(nil)
	waitFor(t, "the two to hear of each other's folders", func() bool {
		return strings.HasPrefix(a.meshAgent(api.ID()).GetAgentProject().GetKey(), folderKeyPrefix+b.config().NodeID+":") &&
			strings.HasPrefix(b.meshAgent(web.ID()).GetAgentProject().GetKey(), folderKeyPrefix+a.config().NodeID+":")
	})
	if info := a.meshAgent(api.ID()); info.GetAgentProject().GetNamed() || a.nameToOthers(info) != "" {
		t.Errorf("told the name %q, which the user did not give", info.GetName())
	}
	if msg := writeTo(t, a, web, api, "hello"); msg.State != messageHeld {
		t.Fatalf("sent as %+v", msg)
	}
	answerCard(t, a, web, protocol.DecisionAllow, "", "")
	if texts, _ := inbox(b, api); !slices.Equal(texts, []string{"hello"}) {
		t.Fatalf("delivered %q", texts)
	}
	if msg := writeTo(t, b, api, web, "hi"); msg.State == messageHeld {
		t.Error("the answer asks the user again")
	}
}
