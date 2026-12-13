//go:build unix

package daemon

import (
	"context"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// A session's thread is what it sent and was sent, the user's among them,
// from what the front-end has on, as each comes; another pair's messages
// are not in it.
func TestASessionsMessagesFollowItsThread(t *testing.T) {
	d, parent := projectMCPDaemon(t)
	child, err := d.spawnProjectAgent(t.Context(), d.projectAgents.peer(parent.ID()), spawnAgentArgs{Prompt: "review"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := d.spawnProjectAgent(t.Context(), d.projectAgents.peer(parent.ID()), spawnAgentArgs{Prompt: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	scope := d.projectScope(parent.Info())
	before, err := d.projectAgents.messages.send(parent.ID(), child.ID, "Review cancellation", scope)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
	cs := transport.NewStream(clientConn)
	go func() { _ = d.serveStream(ctx, transport.NewStream(serverConn), false) }()
	if err := cs.Send(protocol.TypeHello, "h", &protocol.Hello{Name: "test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.Recv(); err != nil {
		t.Fatal(err)
	}
	if err := cs.Send(protocol.TypeWatchMessages, "w", &protocol.WatchMessages{SessionId: child.ID}); err != nil {
		t.Fatal(err)
	}
	next := func() []*protocol.AgentMessage {
		t.Helper()
		_ = clientConn.SetReadDeadline(time.Now().Add(5 * time.Second))
		env, err := cs.Recv()
		if err != nil {
			t.Fatal(err)
		}
		got, err := protocol.Body[*protocol.SessionMessages](env)
		if err != nil {
			t.Fatal(err)
		}
		return got.GetMessages()
	}
	if got := next(); len(got) != 1 || got[0].GetId() != before.ID {
		t.Fatalf("the thread starts with %v, want the message kept", got)
	}

	if _, err := d.projectAgents.messages.send(parent.ID(), other.ID, "not the child's", scope); err != nil {
		t.Fatal(err)
	}
	sent, err := d.sendUserMessage(false, child.ID, "Check the limit too")
	if err != nil {
		t.Fatal(err)
	}
	got := next()
	if len(got) != 1 || got[0].GetId() != sent.GetId() || got[0].GetFromSessionId() != userSender || got[0].GetText() != "Check the limit too" {
		t.Fatalf("after the user's message the thread has %v", got)
	}
	if prompt := d.agentPrompt([]agentMessage{agentMessageOf(sent)}); !strings.Contains(prompt, "from the user") {
		t.Fatalf("the agent is given %q, not told the user sent it", prompt)
	}

	// Delivered, the user's message is sent again as it stands now.
	if err := d.projectAgents.messages.delivered(child.ID, sent.GetId()); err != nil {
		t.Fatal(err)
	}
	for {
		got = next()
		if i := slices.IndexFunc(got, func(m *protocol.AgentMessage) bool { return m.GetId() == sent.GetId() }); i >= 0 {
			if got[i].GetState() != "delivered" {
				t.Fatalf("the user's message stands %q", got[i].GetState())
			}
			break
		}
	}
}

// The user writes only to an agent that takes messages, and not empty.
func TestTheUserWritesToAnAgentThatTakesMessages(t *testing.T) {
	d, parent := projectMCPDaemon(t)
	if _, err := d.sendUserMessage(false, parent.ID(), "  "); err == nil {
		t.Fatal("an empty message was taken")
	}
	if _, err := d.sendUserMessage(false, "nobody", "hi"); err == nil {
		t.Fatal("a message to no session was taken")
	}
}
