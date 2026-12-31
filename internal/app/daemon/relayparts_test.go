//go:build unix

package daemon

import (
	"slices"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/ironpark/mako/internal/mesh/knownnodes"
	"github.com/ironpark/mako/internal/mesh/meshroute"
	"github.com/ironpark/mako/internal/mesh/meshstate"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A node does not pass on the sessions of one its peer reaches itself. Once
// the peer no longer does it passes them on, and the peer lists them all the
// while.
func TestSessionsAreRelayedToThoseThatNeedThem(t *testing.T) {
	server := meshDaemon(t, "part-server")
	relay := meshDaemon(t, "part-relay", p2pAddr(server))
	laptop := meshDaemon(t, "part-laptop", p2pAddr(server), p2pAddr(relay))
	for _, pair := range [][2]*Daemon{{server, laptop}, {server, relay}, {relay, laptop}} {
		letIn(t, pair[0], pair[1])
		letIn(t, pair[1], pair[0])
	}
	addSessionOf(t, server, "agent", "claude")
	node, via := server.config().NodeID, relay.config().NodeID
	// said is whether the relay's last state has the server's session, and
	// whether it says it left it out.
	said := func() (sent, left bool) {
		r := laptop.saidMesh()[via]
		return slices.ContainsFunc(r.Sessions, func(s *protocol.SessionInfo) bool { return s.GetId() == "agent" }), r.LeftOut[node]
	}
	listed := func() bool {
		return slices.ContainsFunc(laptop.meshSessions(laptop.routing()), func(s *protocol.SessionInfo) bool { return s.GetId() == "agent" })
	}
	// There is another way once the relay said it reaches the server.
	waitFor(t, "the relay to leave the server's session out", func() bool {
		sent, left := said()
		return !sent && left && laptop.saidMesh()[via].Hops[node] == 1 && listed() && laptop.routing()[node] == meshroute.Route{Hops: 1}
	})

	// The server no longer lets the laptop in itself.
	if _, err := server.p2p.Keys().Remove(ssh.FingerprintSHA256(laptop.p2p.Key())); err != nil {
		t.Fatal(err)
	}
	server.p2p.Reconsider()
	start, through := time.Now(), time.Time{}
	for {
		if !listed() {
			t.Fatalf("the session was not listed %v after its node let go; routes %v", time.Since(start), laptop.routing())
		}
		if through.IsZero() && laptop.routing()[node] == (meshroute.Route{Hops: 2, Via: via}) {
			through = time.Now()
		}
		if sent, left := said(); sent && !left && !through.IsZero() {
			t.Logf("relayed %v after the route changed", time.Since(through))
			break
		}
		if time.Since(start) > 20*time.Second {
			t.Fatalf("the session was never relayed; routes %v", laptop.routing())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// What a node sends one it no longer lets in says nothing of its sessions, not
// that it has none: those it said before are kept until word of that comes.
func TestAStateToOneNotLetInKeepsWhatWasSaid(t *testing.T) {
	d, peer := meshDaemon(t, "kept-here"), meshDaemon(t, "kept-peer")
	addSessionOf(t, peer, "agent", "claude")
	from := p2p.Peer{ID: peer.p2p.ID(), Node: peer.config().NodeID, Trusts: true, TrustedBy: true}
	d.known.Introduce(knownnodes.Peer{ID: from.ID.String(), Node: from.Node, LetsUsIn: true}, func(string) bool { return true })
	for _, letIn := range []bool{true, false} {
		_, told := peer.tellRoutes()
		to := p2p.Peer{Trusts: letIn, TrustedBy: true}
		b, err := meshstate.Unpack(nil, statePayload(to, peer.encodeState(peer.state(), told, false), meshroute.Part{}).Whole())
		if err != nil {
			t.Fatal(err)
		}
		d.takeState(from, b)
		said := d.remote.fresh(func(string) bool { return true })[from.Node]
		if len(said.Sessions) != 1 || said.Seqs[from.Node] == 0 {
			t.Errorf("after a state to one let in: %v, the peer is taken to have said %+v", letIn, said)
		}
	}
}

// A peer of a build before parts is sent everything, and is not told that
// anything is left out.
func TestAnOlderPeerIsSentAllThatIsRelayed(t *testing.T) {
	d := meshDaemon(t, "part-old")
	sessions := []*protocol.SessionInfo{{Id: "s", NodeId: "far"}}
	relay := meshroute.NewRelay(map[string]meshroute.Route{"far": {Hops: 1}, "peer": {Hops: 1}}, sessions,
		map[string]meshroute.PeerReport{"peer": {Hops: map[string]uint32{"far": 1}}})
	for _, c := range []struct {
		revision int64
		sent     int
	}{{protocol.RevisionSessionsLeftOut - 1, 1}, {protocol.RevisionSessionsLeftOut, 0}} {
		d.peers.upsert(&protocol.Node{Id: "peer", Name: "peer", Revision: c.revision})
		part := d.partFor(relay, p2p.Peer{Node: "peer"})
		if len(part.Sessions) != c.sent || part.LeftOut("far") != (c.sent == 0) {
			t.Errorf("revision %d is sent %v, left out: %v", c.revision, part.Sessions, part.LeftOut("far"))
		}
	}
}
