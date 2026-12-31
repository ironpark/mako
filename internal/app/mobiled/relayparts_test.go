package mobiled

import (
	"log/slog"
	"testing"

	"github.com/ironpark/mako/internal/mesh/knownnodes"
	"github.com/ironpark/mako/internal/mesh/meshroute"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A phone linked to two nodes that are linked to each other passes neither's
// sessions to the other, and keeps listing a node's sessions while the way to
// it changes to one that left them out.
func TestThePhoneRelaysWhatIsNeeded(t *testing.T) {
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	h := &p2p.Host{}
	d.p2p = h
	d.p2pPtr.Store(h)
	a, b := testPeerID(t, 8), testPeerID(t, 9)
	linked := []p2p.Peer{{ID: a, Node: "a", Trusts: true, TrustedBy: true}, {ID: b, Node: "b", Trusts: true, TrustedBy: true}}
	d.testHooks = &hostTestHooks{standings: func() []p2p.Peer { return linked }}
	d.known.SetConfigured([]string{a.String()}) // so a may carry requests to b
	for _, p := range linked {
		d.known.Introduce(knownnodes.Peer{ID: p.ID.String(), Node: p.Node, LetsUsIn: true}, func(string) bool { return true })
		d.peers.upsert(&protocol.Node{Id: p.Node, PeerId: p.ID.String(), Name: p.Node, Revision: protocol.Revision})
	}
	d.known.Hear(a.String(), protocol.Revision, []*protocol.Node{{Id: "b", PeerId: b.String()}})
	says := func(node, other string, left bool) {
		d.remote.put(node, meshroute.Report(&protocol.NodeState{
			Sessions: []*protocol.SessionInfo{{Id: "s-" + node, NodeId: node}},
			Peers:    []*protocol.Node{{Id: other, Hops: 1, SessionsLeftOut: left}},
		}, d.config().NodeID))
	}
	says("a", "b", true)
	says("b", "a", true)

	routes := d.routing()
	sessions := d.meshSessions(routes)
	if len(sessions) != 2 {
		t.Fatalf("the phone lists %v", sessions)
	}
	relay := d.relay(routes, sessions)
	for _, p := range linked {
		if part := d.partFor(relay, p); len(part.Sessions) != 0 {
			t.Errorf("%s is sent %v", p.Node, part.Sessions)
		}
	}

	linked = linked[:1]
	d.remote.drop("b")
	if r := d.routing()["b"]; r != (meshroute.Route{Hops: 2, Via: "a"}) {
		t.Fatalf("b is reached by %+v", r)
	}
	if got := d.meshSessions(d.routing()); len(got) != 2 {
		t.Fatalf("with b reached through a, the phone lists %v", got)
	}
}
