//go:build unix

package daemon

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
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

// Of other nodes' sessions only the latest grants are kept; this node's stay.
func TestRelayedGrantsAreBounded(t *testing.T) {
	var f linksFile
	f.grant(linkGrant{Session: "own"})
	for i := range maxRelayedGrants + 10 {
		f.grantRelayed(linkGrant{Session: "far", Project: string(rune('a' + i)), Node: "n"})
	}
	if len(f.Grants) != maxRelayedGrants+1 || f.Grants[0].Session != "own" || f.Grants[1].Project != string(rune('a'+10)) {
		t.Fatalf("%d kept, from %+v", len(f.Grants), f.Grants[:2])
	}
}
