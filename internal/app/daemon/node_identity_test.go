package daemon

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// strangerAs links to a host nobody let in that says it is the node of b,
// and that it lets a in. asked hears each stream a opens to it.
func strangerAs(ctx context.Context, t *testing.T, a, b *Daemon) (stranger *p2p.Host, asked chan struct{}) {
	t.Helper()
	stranger, err := p2p.New(ctx, p2p.Config{Dir: t.TempDir(), Host: "127.0.0.1", NoNAT: true, LANOnly: true,
		Node: b.config().NodeID, Name: b.config().Name, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stranger.Close() })
	if err := stranger.Keys().Add(a.p2p.Key(), "a"); err != nil {
		t.Fatal(err)
	}
	asked = make(chan struct{}, 64)
	stranger.HandleStreams(func(s *p2p.Stream) {
		asked <- struct{}{}
		_ = s.Close()
	})
	if err := stranger.Ensure(ctx, a.peerID(), a.p2p.Addrs()); err != nil {
		t.Fatal(err)
	}
	waitForWithin(t, 15*time.Second, "a's record of the stranger", func() bool {
		p, ok := a.p2p.Peer(stranger.ID().String())
		_, recorded := a.peers.get(stranger.ID().String())
		return ok && p.TrustedBy && recorded
	})
	return stranger, asked
}

// takesState has a take in the state st as from the peer id, at once.
func takesState(t *testing.T, a *Daemon, id string, st *protocol.NodeState) {
	t.Helper()
	from, ok := a.p2p.Peer(id)
	if !ok {
		t.Fatalf("%s is not linked", id)
	}
	data, err := proto.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	a.takeState(from, protocol.Compress(data))
}

func running(id, node string) *protocol.SessionInfo {
	return &protocol.SessionInfo{Id: id, NodeId: node, Name: id, State: protocol.StateRunning, StartedAt: timestamppb.Now()}
}

// A host nobody let in that claims the node ID of b, which is let in, gets
// neither b's record nor its requests, lists no session under its name, and
// asks to be let in as itself.
func TestAStrangerDoesNotTakeANodesPlace(t *testing.T) {
	a := meshDaemon(t, "a")
	b := meshDaemon(t, "b", p2pAddr(a))
	letIn(t, a, b)
	letIn(t, b, a)
	addSession(t, b, "on-b")
	c := dialDaemon(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	waitForWithin(t, 20*time.Second, "b on a", func() bool { return lists(ctx, c, "on-b") && trustedBy(a, b) })

	stranger, asked := strangerAs(ctx, t, a, b)
	id, bID := stranger.ID().String(), b.config().NodeID
	check := func() {
		t.Helper()
		n := nodeOf(ctx, t, c, bID)
		if n.GetPeerId() != b.peerID() || n.GetName() != "b" || !n.GetTrusted() {
			t.Fatalf("a's record of b: %v", n)
		}
		if n := nodeOf(ctx, t, c, id); n.GetName() == "b" || !strings.HasPrefix(n.GetName(), "b") || n.GetTrusted() || n.GetTrustsUs() || n.GetHops() != 0 {
			t.Fatalf("a's record of the stranger: %v", n)
		}
		if got := a.nodeOfPeer(id); got != "" {
			t.Fatalf("the stranger's requests count as %q's", got)
		}
		for range 5 {
			if _, err := c.ListDir(ctx, &protocol.ListDir{NodeId: bID, Path: t.TempDir()}); err != nil {
				t.Fatalf("a request for b: %v", err)
			}
		}
	}
	check()

	// What it says of b, of itself as b, and of nodes behind it.
	ghost := &protocol.Node{Id: "ghost", Name: "ghost", PeerId: "x", Hops: 1, LastSeen: timestamppb.Now()}
	for _, self := range []string{bID, id} {
		takesState(t, a, id, &protocol.NodeState{
			Node:     &protocol.Node{Id: self, Name: "b", PeerId: id, Revision: protocol.Revision},
			Sessions: []*protocol.SessionInfo{running("fake", bID), running("fake", "ghost"), running("fake", id)},
			Peers:    []*protocol.Node{ghost, {Id: bID, Name: "b", PeerId: id, Hops: 1, LastSeen: timestamppb.Now()}},
		})
	}
	// Its announcement on the network.
	a.notePeer(&protocol.Node{Id: bID, Name: "b", PeerId: id, Addr: "127.0.0.1:1", Source: "mdns"})
	if lists(ctx, c, "fake") {
		t.Fatal("a session the stranger made up is listed")
	}
	if n := nodeOf(ctx, t, c, "ghost"); n != nil {
		t.Fatalf("a node the stranger made up is listed: %v", n)
	}
	check()

	if _, err := stranger.RequestAccess(ctx, a.peerID(), nil, "it is me, b", ""); err != nil {
		t.Fatal(err)
	}
	info, err := c.Access(ctx, &protocol.Access{})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.GetRequests()) != 1 {
		t.Fatalf("requests: %v", info.GetRequests())
	}
	if n := info.GetRequests()[0].GetNode(); n.GetId() != id || n.GetPeerId() != id || n.GetName() == "b" {
		t.Fatalf("the stranger asks as %v", n)
	}
	select {
	case <-asked:
		t.Fatal("the stranger was asked something")
	default:
	}
}

// A peer that lets this node in, and that it never let in, cannot say who a
// node let in is, nor have requests for it sent through it.
func TestAPeerNotLetInDoesNotSpeakForOneThatIs(t *testing.T) {
	a := meshDaemon(t, "a")
	b := meshDaemon(t, "b", p2pAddr(a))
	server := meshDaemon(t, "server", p2pAddr(a))
	letIn(t, a, b) // b has not let a in: a cannot reach it itself
	letIn(t, server, a)
	c := dialDaemon(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	bID := b.config().NodeID
	waitForWithin(t, 20*time.Second, "both on a", func() bool {
		p, ok := a.p2p.Peer(b.peerID())
		return ok && p.Trusts && trustedBy(a, server) && nodeOf(ctx, t, c, bID) != nil
	})
	state := func(peer string) *protocol.NodeState {
		return &protocol.NodeState{
			Node:     &protocol.Node{Id: server.config().NodeID, Name: "server", PeerId: server.peerID(), Revision: protocol.Revision},
			Sessions: []*protocol.SessionInfo{running("fake", bID)},
			Peers:    []*protocol.Node{{Id: bID, Name: "b", PeerId: peer, Trusted: true, Hops: 1, LastSeen: timestamppb.New(time.Now().Add(time.Minute))}},
		}
	}
	for _, peer := range []string{b.peerID(), server.peerID(), "x"} {
		takesState(t, a, server.peerID(), state(peer))
		if n := nodeOf(ctx, t, c, bID); n.GetPeerId() != b.peerID() || n.GetHops() != 0 || lists(ctx, c, "fake") {
			t.Fatalf("told that b is %s, a has it as %v", peer, n)
		}
	}
	// Let in, the server is the way to b, of an older build as well.
	letIn(t, a, server)
	older := state(b.peerID())
	older.Node.Revision, older.Peers[0].Trusted = protocol.RevisionAnswersForNodes-1, false
	takesState(t, a, server.peerID(), older)
	if n := nodeOf(ctx, t, c, bID); n.GetHops() != 2 || n.GetVia() != server.config().NodeID {
		t.Fatalf("through a server let in: %v", n)
	}
}

// A node set up anew asks to be let in as itself, and once let in has its
// record, with what was known of its old self gone.
func TestANodeMadeAnewIsLetInAgain(t *testing.T) {
	a := meshDaemon(t, "a")
	b := meshDaemon(t, "b", p2pAddr(a))
	letIn(t, a, b)
	c := dialDaemon(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	bID := b.config().NodeID
	waitForWithin(t, 20*time.Second, "b on a", func() bool { return a.nodeOfPeer(b.peerID()) == bID })
	_ = b.p2p.Close()
	// Should its goodbye be lost, a finds it gone by its silence.
	waitForWithin(t, time.Minute, "b gone from a", func() bool { return !a.p2p.Connected(b.peerID()) })

	anew, _ := strangerAs(ctx, t, a, b)
	id := anew.ID().String()
	if _, err := anew.RequestAccess(ctx, a.peerID(), nil, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Access(ctx, &protocol.Access{Op: "allow", NodeId: id}); err != nil {
		t.Fatal(err)
	}
	waitForWithin(t, 15*time.Second, "b's record to be the new one's", func() bool {
		n := nodeOf(ctx, t, c, bID)
		return n.GetPeerId() == id && n.GetName() == "b" && n.GetTrusted() && nodeOf(ctx, t, c, id) == nil
	})
	info, err := c.Access(ctx, &protocol.Access{})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.GetRequests()) != 0 {
		t.Fatalf("still asking: %v", info.GetRequests())
	}
}

// A request waits under the ID its peer goes by, also once that changed.
func TestARequestFollowsItsPeer(t *testing.T) {
	var a accessRequests
	peer := p2p.Peer{ID: "p", Node: "b", Name: "b"}
	req := &protocol.AccessRequest{Node: &protocol.Node{Id: "b", Name: "b", PeerId: "p"}, At: timestamppb.Now()}
	a.put(accessRequest{peer: peer, req: req})
	peer.Node, peer.Claims, peer.Name = "", "b", "b (different key)"
	a.refile(peer)
	if _, ok := a.get("b"); ok {
		t.Fatal("it still asks as b")
	}
	got := a.list()
	if len(got) != 1 || got[0].GetNode().GetId() != "p" || got[0].GetNode().GetName() != peer.Name || req.GetNode().GetId() != "b" {
		t.Fatalf("requests: %v; the one sent before: %v", got, req)
	}
	a.dropPeer("p")
	if len(a.list()) != 0 {
		t.Fatal("dropped by its peer, it waits on")
	}
}
