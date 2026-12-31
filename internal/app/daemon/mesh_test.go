package daemon

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/meshstate"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// meshDaemon runs a daemon on loopback with its own configuration folder
// and the peers given, until the test ends.
func meshDaemon(t *testing.T, name string, peers ...string) *Daemon {
	t.Helper()
	return meshDaemonWith(t, name, nil, peers...)
}

// meshDaemonWith is meshDaemon, its configuration changed by configure
// before it starts.
func meshDaemonWith(t *testing.T, name string, configure func(*config.Config), peers ...string) *Daemon {
	t.Helper()
	return meshDaemonPrepared(t, name, configure, nil, peers...)
}

// meshDaemonPrepared is meshDaemonWith with prepare run on the daemon
// before it runs.
func meshDaemonPrepared(t *testing.T, name string, configure func(*config.Config), prepare func(*Daemon), peers ...string) *Daemon {
	t.Helper()
	cfg := config.Default()
	cfg.Name = name
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	cfg.Peers = peers
	if configure != nil {
		configure(cfg)
	}
	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = t.TempDir()
	d.hookBinary = ""
	d.lanOnly = true
	if prepare != nil {
		prepare(d)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-d.Ready():
	case err := <-done:
		t.Fatal(err)
	}
	if d.p2p == nil {
		t.Fatal("no IVNP host")
	}
	return d
}

// letIn has a let b in, by b's own key.
func letIn(t *testing.T, a, b *Daemon) {
	t.Helper()
	if err := a.p2p.Keys().Add(b.p2p.Key(), b.config().Name); err != nil {
		t.Fatal(err)
	}
	a.p2p.Reconsider()
}

// trustedBy reports whether d knows peer is linked and lets d in.
func trustedBy(d, peer *Daemon) bool {
	if _, ok := d.peers.get(peer.config().NodeID); !ok {
		return false
	}
	p, ok := d.p2p.Peer(peer.peerID())
	return ok && p.TrustedBy
}

// p2pAddr is where d listens for local IVNP probes, to give a peer.
func p2pAddr(d *Daemon) string { return d.p2p.HostPort() }

// addSession runs a session on d that lasts the test.
func addSession(t *testing.T, d *Daemon, id string) {
	t.Helper()
	addSessionOf(t, d, id, "shell")
}

// addSessionOf adds a session named for agent, which runs a sleep.
func addSessionOf(t *testing.T, d *Daemon, id, agent string) {
	t.Helper()
	s, err := session.Start(session.Spec{
		ID: id, NodeID: d.config().NodeID, Agent: agent, Project: t.TempDir(),
		Command: []string{"sh", "-c", "sleep 30"}, Cols: 40, Rows: 6,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	d.sessions.add(s)
	info := s.Info()
	seedTestRecord(t, d, sessionstore.Record{
		ID:    id,
		Def:   sessionstore.Definition{NodeID: info.GetNodeId(), Agent: info.GetAgent()},
		Place: sessionstore.Place{Project: info.GetProject()},
	})
}

func dialDaemon(t *testing.T, d *Daemon) *client.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := client.Dial(ctx, d.Socket())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// lists reports whether the front-end c lists session id.
func lists(ctx context.Context, c *client.Client, id string) bool {
	list, err := c.Sessions(ctx)
	return err == nil && slices.ContainsFunc(list, func(s *protocol.SessionInfo) bool { return s.GetId() == id })
}

// nodeOf is c's daemon's record of the node id.
func nodeOf(ctx context.Context, t *testing.T, c *client.Client, id string) *protocol.Node {
	t.Helper()
	nodes, err := c.Nodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		if n.GetId() == id {
			return n
		}
	}
	return nil
}

// Two daemons that let each other in share their state: each lists the
// other's sessions from what it sent, forwards requests to it, and tells
// a watching front-end at once of a session started on the other.
func TestDaemonsThatLetEachOtherInShareTheirState(t *testing.T) {
	a := meshDaemon(t, "a")
	b := meshDaemon(t, "b", p2pAddr(a))
	letIn(t, a, b)
	letIn(t, b, a)
	addSession(t, b, "on-b")
	c := dialDaemon(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	waitFor(t, "b's session on a", func() bool {
		_, sent := a.remote.fresh(a.liveReport)[b.config().NodeID]
		return sent && lists(ctx, c, "on-b")
	})
	node := nodeOf(ctx, t, c, b.config().NodeID)
	if node.GetPeerId() != b.p2p.ID().String() || node.GetName() != "b" || !node.GetTrusted() || !node.GetTrustsUs() || node.GetKey() == "" {
		t.Fatalf("a's record of b: %v", node)
	}
	if _, err := c.ListDir(ctx, &protocol.ListDir{NodeId: b.config().NodeID, Path: t.TempDir()}); err != nil {
		t.Fatalf("a request forwarded to b: %v", err)
	}

	changes := make(chan *protocol.Changed, 16)
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	go func() { _ = c.Watch(watchCtx, func(ch *protocol.Changed) { changes <- ch }) }()
	select {
	case <-changes: // the first, at once
	case <-ctx.Done():
		t.Fatal("the watch did not start")
	}
	addSession(t, b, "later-on-b")
	for {
		select {
		case ch := <-changes:
			if ch.GetSessions() && lists(ctx, c, "later-on-b") {
				return
			}
		case <-ctx.Done():
			t.Fatal("the watching front-end did not hear of b's new session")
		}
	}
}

// A session with text protobuf refuses does not keep the node's others, nor
// the node itself, from its peers.
func TestASessionThatCannotBeEncodedHidesNoOther(t *testing.T) {
	a := meshDaemon(t, "a")
	b := meshDaemon(t, "b", p2pAddr(a))
	letIn(t, b, a)
	addSession(t, b, "garbled")
	garbled, _ := b.sessions.get("garbled")
	garbled.SetName("caf\xe9")
	addSession(t, b, "on-b")
	c := dialDaemon(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	waitFor(t, "b's sessions on a", func() bool { return lists(ctx, c, "on-b") && lists(ctx, c, "garbled") })
}

// Trust runs one way: a server that lets a laptop in is driven from the
// laptop, and the server's front-end sees nothing of the laptop's.
func TestTrustRunsOneWayAcrossTheMesh(t *testing.T) {
	server := meshDaemon(t, "server")
	laptop := meshDaemon(t, "laptop", p2pAddr(server))
	letIn(t, server, laptop)
	addSession(t, server, "on-server")
	addSession(t, laptop, "on-laptop")
	fromLaptop, fromServer := dialDaemon(t, laptop), dialDaemon(t, server)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	waitFor(t, "the server's session on the laptop", func() bool { return lists(ctx, fromLaptop, "on-server") })
	if _, err := fromLaptop.ListDir(ctx, &protocol.ListDir{NodeId: server.config().NodeID, Path: t.TempDir()}); err != nil {
		t.Fatalf("the laptop asking the server: %v", err)
	}
	if lists(ctx, fromServer, "on-laptop") {
		t.Fatal("the server lists the laptop's session")
	}
	_, err := fromServer.ListDir(ctx, &protocol.ListDir{NodeId: laptop.config().NodeID, Path: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "has not let this node in") {
		t.Fatalf("the server asking the laptop: %v", err)
	}
	if n := nodeOf(ctx, t, fromServer, laptop.config().NodeID); n == nil || !n.GetTrusted() || n.GetTrustsUs() {
		t.Fatalf("the server's record of the laptop: %v", n)
	}
}

// Trust carries along a chain: a laptop let in by a server, which a build
// box lets in, which a runner lets in, drives the runner through the
// others, sees its sessions, and is cut off when a link of the chain
// lets go. Nothing runs back up the chain.
func TestTrustCarriesAlongAChain(t *testing.T) {
	laptop := meshDaemon(t, "laptop")
	server := meshDaemon(t, "server", p2pAddr(laptop))
	box := meshDaemon(t, "box", p2pAddr(server))
	runner := meshDaemon(t, "runner", p2pAddr(box))
	letIn(t, server, laptop)
	letIn(t, box, server)
	letIn(t, runner, box)
	addSession(t, runner, "on-runner")
	addSession(t, laptop, "on-laptop")
	fromLaptop, fromRunner := dialDaemon(t, laptop), dialDaemon(t, runner)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	waitFor(t, "the runner's session on the laptop", func() bool { return lists(ctx, fromLaptop, "on-runner") })
	n := nodeOf(ctx, t, fromLaptop, runner.config().NodeID)
	if n.GetHops() != 3 || n.GetVia() != server.config().NodeID || n.Standing() != protocol.StandingVia {
		t.Fatalf("the laptop's record of the runner: hops %d via %q, %s", n.GetHops(), n.GetVia(), n.Standing())
	}
	if _, err := fromLaptop.ListDir(ctx, &protocol.ListDir{NodeId: runner.config().NodeID, Path: t.TempDir()}); err != nil {
		t.Fatalf("the laptop asking the runner: %v", err)
	}
	// A file large enough to go compressed comes whole down the chain.
	text := strings.Repeat("a line of the runner's source\n", 1<<15)
	path := filepath.Join(t.TempDir(), "big.txt")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if f, err := fromLaptop.ReadFile(ctx, &protocol.ReadFile{NodeId: runner.config().NodeID, Path: path}); err != nil || string(f.GetData()) != text {
		t.Fatalf("the laptop reading the runner's file: %d bytes, %v", len(f.GetData()), err)
	}
	info, err := fromLaptop.Rename(ctx, &protocol.RenameSession{NodeId: runner.config().NodeID, SessionId: "on-runner", Name: "renamed"})
	if err != nil || info.GetName() != "renamed" {
		t.Fatalf("the laptop renaming the runner's session: %v %v", info, err)
	}

	if lists(ctx, fromRunner, "on-laptop") {
		t.Fatal("the runner lists the laptop's session")
	}
	if _, err := fromRunner.ListDir(ctx, &protocol.ListDir{NodeId: laptop.config().NodeID, Path: t.TempDir()}); err == nil {
		t.Fatal("the runner reached the laptop")
	}
	// What a node runs on is told to every node it links to, let in or not.
	waitFor(t, "the runner's record of the laptop", func() bool {
		n := nodeOf(ctx, t, fromRunner, laptop.config().NodeID)
		return n != nil && n.GetOs() == runtime.GOOS && n.GetArch() == runtime.GOARCH
	})

	// The box letting the server go cuts the laptop off.
	if _, err := box.p2p.Keys().Remove(ssh.FingerprintSHA256(server.p2p.Key())); err != nil {
		t.Fatal(err)
	}
	box.p2p.Reconsider()
	waitFor(t, "the laptop to be cut off from the runner", func() bool {
		probeCtx, probeCancel := context.WithTimeout(ctx, time.Second)
		defer probeCancel()
		_, err := fromLaptop.ListDir(probeCtx, &protocol.ListDir{NodeId: runner.config().NodeID, Path: t.TempDir()})
		return err != nil && probeCtx.Err() == nil
	})
}

// A route that goes stale in a ring of nodes that let each other in
// ends: a request for the node it led to fails, rather than going round,
// and the ring forgets the route.
func TestAStaleRouteEnds(t *testing.T) {
	a := meshDaemon(t, "a")
	b := meshDaemon(t, "b", p2pAddr(a))
	d := meshDaemon(t, "d", p2pAddr(a), p2pAddr(b))
	c := meshDaemon(t, "c", p2pAddr(b))
	for _, pair := range [][2]*Daemon{{a, b}, {b, d}, {d, a}} {
		letIn(t, pair[0], pair[1])
		letIn(t, pair[1], pair[0])
	}
	letIn(t, c, b)
	fromA := dialDaemon(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	waitFor(t, "a to reach c", func() bool {
		n := nodeOf(ctx, t, fromA, c.config().NodeID)
		return n.GetHops() == 2 && n.GetVia() == b.config().NodeID
	})

	if _, err := c.p2p.Keys().Remove(ssh.FingerprintSHA256(b.p2p.Key())); err != nil {
		t.Fatal(err)
	}
	c.p2p.Reconsider()
	waitFor(t, "b to lose c", func() bool { return b.routing()[c.config().NodeID].Hops == 0 })
	if _, err := fromA.ListDir(ctx, &protocol.ListDir{NodeId: c.config().NodeID, Path: t.TempDir()}); err == nil {
		t.Fatal("a reached c through the ring")
	}
	// It is not passed round it a hop longer each time.
	waitForWithin(t, 3*time.Second, "a and d to lose c", func() bool {
		return a.routing()[c.config().NodeID].Hops == 0 && d.routing()[c.config().NodeID].Hops == 0
	})
}

// A node that is not let in asks to be; the other's front-end sees the
// request and allows it, after which the first drives the second.
func TestANodeAsksToBeLetIn(t *testing.T) {
	server := meshDaemon(t, "server")
	laptop := meshDaemon(t, "laptop", p2pAddr(server))
	addSession(t, server, "on-server")
	fromLaptop, fromServer := dialDaemon(t, laptop), dialDaemon(t, server)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	waitFor(t, "the laptop to know the server", func() bool { return nodeOf(ctx, t, fromLaptop, server.config().NodeID) != nil })
	if lists(ctx, fromLaptop, "on-server") {
		t.Fatal("the laptop lists a session of a server that has not let it in")
	}
	if _, err := fromLaptop.Access(ctx, &protocol.Access{Op: "request", NodeId: server.config().NodeID, Note: "my laptop"}); err != nil {
		t.Fatal(err)
	}
	info, err := fromServer.Access(ctx, &protocol.Access{})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.GetRequests()) != 1 || info.GetRequests()[0].GetNode().GetId() != laptop.config().NodeID || info.GetRequests()[0].GetNote() != "my laptop" {
		t.Fatalf("requests on the server: %v", info.GetRequests())
	}
	if got, want := info.GetRequests()[0].GetKey().GetFingerprint(), laptop.keyPrint; got != want {
		t.Fatalf("the request's key %s, want the laptop's %s", got, want)
	}
	info, err = fromServer.Access(ctx, &protocol.Access{Op: "allow", NodeId: laptop.config().NodeID})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.GetRequests()) != 0 || len(info.GetKeys()) != 1 {
		t.Fatalf("after allowing: %v", info)
	}
	waitFor(t, "the server's session on the laptop", func() bool { return lists(ctx, fromLaptop, "on-server") })

	// Revoked, the laptop is out again.
	if _, err := fromServer.Access(ctx, &protocol.Access{Op: "revoke", Key: laptop.keyPrint}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the laptop to be let out", func() bool { return !lists(ctx, fromLaptop, "on-server") })
}

// A daemon says its revision in its state, which a peer that neither lets
// in nor is let in gets none of: linked so, a daemon of this build is not
// known to be out of date, and reads as up to date once it is let in.
func TestALinkedNodeNotLetInIsNotKnownToBeOutdated(t *testing.T) {
	server := meshDaemon(t, "server")
	laptop := meshDaemon(t, "laptop", p2pAddr(server))
	fromLaptop, fromServer := dialDaemon(t, laptop), dialDaemon(t, server)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var n *protocol.Node
	waitFor(t, "the laptop to link to the server", func() bool {
		n = nodeOf(ctx, t, fromLaptop, server.config().NodeID)
		return n != nil && n.GetLink() == protocol.LinkUp
	})
	if n.Standing() != protocol.StandingNone || n.GetRevision() != 0 {
		t.Fatalf("a server that has not let the laptop in: standing %s, revision %d", n.Standing(), n.GetRevision())
	}
	if n.Outdated() {
		t.Fatal("a node of this build that sent no state reads as out of date")
	}

	if _, err := fromLaptop.Access(ctx, &protocol.Access{Op: "request", NodeId: server.config().NodeID}); err != nil {
		t.Fatal(err)
	}
	if _, err := fromServer.Access(ctx, &protocol.Access{Op: "allow", NodeId: laptop.config().NodeID}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the server's revision on the laptop", func() bool {
		n = nodeOf(ctx, t, fromLaptop, server.config().NodeID)
		return n.GetRevision() == protocol.Revision
	})
	if n.Outdated() {
		t.Fatal("a node of this build reads as out of date")
	}
	n.Revision = protocol.Revision - 1
	if !n.Outdated() {
		t.Fatal("a node of an older revision does not read as out of date")
	}
}

// A node that reads another's pairing code is let in at once, keeps the
// address it reached it at, and the code is used up.
func TestANodeJoinsByPairingCode(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir()) // the peers it keeps are of the settings
	server, phone := meshDaemon(t, "server"), meshDaemon(t, "phone")
	addSession(t, server, "on-server")
	fromPhone, fromServer := dialDaemon(t, phone), dialDaemon(t, server)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	info, err := fromServer.Access(ctx, &protocol.Access{Op: "pair"})
	if err != nil {
		t.Fatal(err)
	}
	link := info.GetPairing().GetLink()
	if link == "" {
		t.Fatalf("no pairing code: %v", info)
	}
	if _, err := fromPhone.Access(ctx, &protocol.Access{Op: "join", Key: strings.Replace(link, "t=", "t=x", 1)}); err != nil {
		t.Fatal(err)
	}
	info, err = fromServer.Access(ctx, &protocol.Access{})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.GetKeys()) != 0 || len(info.GetRequests()) != 1 {
		t.Fatalf("a wrong token let the phone in, or was not kept as a request: %v", info)
	}

	joined, err := fromPhone.Access(ctx, &protocol.Access{Op: "join", Key: link})
	if err != nil {
		t.Fatal(err)
	}
	if joined.GetJoined() != "server" {
		t.Fatalf("joined %q", joined.GetJoined())
	}
	waitFor(t, "the server's session on the phone", func() bool { return lists(ctx, fromPhone, "on-server") })
	info, err = fromServer.Access(ctx, &protocol.Access{})
	if err != nil {
		t.Fatal(err)
	}
	if info.GetPairing() != nil || len(info.GetRequests()) != 0 {
		t.Fatalf("after the phone joined: %v", info)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	wantPeer := server.peerID()
	if hp := server.p2p.HostPort(); hp != "" {
		wantPeer = server.peerID() + "@" + hp
	}
	if len(cfg.Peers) != 1 || cfg.Peers[0] != wantPeer {
		t.Fatalf("kept peers %v, want [%s]", cfg.Peers, wantPeer)
	}
	if gotID, gotHint, ok := p2p.ParsePeerSpec(cfg.Peers[0]); !ok || gotID.String() != server.peerID() || gotHint != server.p2p.HostPort() {
		t.Fatalf("ParsePeerSpec(%q) = (%q, %q, %v)", cfg.Peers[0], gotID, gotHint, ok)
	}
}

// Only this user reaches the daemon's socket; a daemon given another's
// host and port finds it there by a probe of its IVNP port; and a peer
// may not change who is let in.
func TestTheSocketIsTheUsersAndPeersAreFoundByProbe(t *testing.T) {
	d := meshDaemon(t, "d")
	info, err := os.Stat(d.Socket())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the socket: %v %v", info.Mode(), err)
	}

	other := meshDaemon(t, "other", d.p2p.HostPort())
	letIn(t, d, other)
	waitFor(t, "other to find d by its host and port", func() bool {
		p, ok := other.linkedPeer(&protocol.Node{PeerId: d.peerID()})
		return ok && p.TrustedBy
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := other.peerStream(ctx, &protocol.Node{Id: d.config().NodeID, Name: "d", PeerId: d.peerID(), Multiaddrs: d.multiaddrs()})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if _, err := transport.Call[*protocol.AccessInfo](stream, protocol.TypeAccess, &protocol.Access{Op: "add", Key: other.accessInfo().GetKey().GetLine()}); err == nil {
		t.Fatal("a peer changed who is let in")
	}
}

// An attach to another node's session reaches the front-end in plain
// frames, though the node sends its output packed as one stream.
func TestAnAttachAcrossTheMeshComesPlain(t *testing.T) {
	laptop := meshDaemon(t, "laptop")
	server := meshDaemon(t, "server", p2pAddr(laptop))
	letIn(t, server, laptop)
	loudSession(t, server)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fromLaptop := dialDaemon(t, laptop)
	waitFor(t, "the server's session on the laptop", func() bool { return lists(ctx, fromLaptop, "loud") })

	stream, _, err := transport.Dial(ctx, laptop.Socket(), &protocol.Hello{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if err := stream.Send(protocol.TypeAttach, "", &protocol.Attach{SessionId: "loud", NodeId: server.config().NodeID, Replay: true}); err != nil {
		t.Fatal(err)
	}
	_ = stream.SetReadDeadline(time.Now().Add(20 * time.Second))
	var out []byte
	for len(out) < 64<<10 {
		var hdr [4]byte
		if _, err := io.ReadFull(stream, hdr[:]); err != nil {
			t.Fatalf("after %d bytes of output: %v", len(out), err)
		}
		n := binary.BigEndian.Uint32(hdr[:])
		if n&(3<<30) != 0 {
			t.Fatal("a compressed frame reached the socket")
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(stream, body); err != nil {
			t.Fatal(err)
		}
		env := &protocol.Envelope{}
		if err := proto.Unmarshal(body, env); err != nil {
			t.Fatal(err)
		}
		out = append(out, env.GetOutput().GetData()...)
	}
	checkLoud(t, out)
}

// An attach a daemon asks of a peer packed as one stream comes so, and
// unpacks to the session's output.
func TestAnAttachPacksAsOneStreamWhenAsked(t *testing.T) {
	laptop := meshDaemon(t, "laptop")
	server := meshDaemon(t, "server", p2pAddr(laptop))
	letIn(t, server, laptop)
	loudSession(t, server)
	waitFor(t, "the server to let the laptop in", func() bool { return trustedBy(laptop, server) })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := laptop.peerStream(ctx, &protocol.Node{Id: server.config().NodeID, Name: "server", PeerId: server.peerID(), Multiaddrs: server.multiaddrs()})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if err := stream.Send(protocol.TypeAttach, "", &protocol.Attach{SessionId: "loud", NodeId: server.config().NodeID, Replay: true, PackStream: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Welcomed(); err != nil {
		t.Fatal(err)
	}
	_ = stream.SetReadDeadline(time.Now().Add(20 * time.Second))
	// The frames are kept as they came, then unpacked in order. A
	// streamed frame starts with the size of its envelope.
	var wire bytes.Buffer
	var size, streamed int
	for frames := 0; size < 64<<10; frames++ {
		var hdr [4]byte
		if _, err := io.ReadFull(stream, hdr[:]); err != nil {
			t.Fatalf("after %d frames: %v", frames, err)
		}
		n := binary.BigEndian.Uint32(hdr[:])
		body := make([]byte, n&^(3<<30))
		if _, err := io.ReadFull(stream, body); err != nil {
			t.Fatal(err)
		}
		plain := len(body)
		if n&(1<<30) != 0 {
			streamed++
			u, _ := binary.Uvarint(body)
			plain = int(u)
		}
		wire.Write(hdr[:])
		wire.Write(body)
		size += plain
	}
	if streamed == 0 {
		t.Fatal("no frame came streamed")
	}
	var plain bytes.Buffer
	if err := protocol.UnpackFrames(&plain, &wire); err != nil {
		t.Fatal(err)
	}
	var out []byte
	for plain.Len() > 0 {
		env, err := protocol.ReadFrame(&plain)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, env.GetOutput().GetData()...)
	}
	checkLoud(t, out)
}

// loudSession keeps printing after attachment, even if peer discovery takes
// longer than the first burst of output and the replay only holds its tail.
func loudSession(t *testing.T, d *Daemon) {
	t.Helper()
	s, err := session.Start(session.Spec{
		ID: "loud", NodeID: d.config().NodeID, Agent: "shell", Project: t.TempDir(),
		Command: []string{"sh", "-c", "while :; do i=0; while [ $i -lt 3000 ]; do echo a line the session printed; i=$((i+1)); done; sleep 1; done"}, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	d.sessions.add(s)
}

// checkLoud fails unless out is mostly the line loudSession prints.
func checkLoud(t *testing.T, out []byte) {
	t.Helper()
	line := []byte("a line the session printed\r\n")
	if lines := bytes.Count(out, line); lines < len(out)/len(line)/2 {
		t.Fatalf("%d of the lines in %d bytes of output", lines, len(out))
	}
}

func TestSessionsAreTheSameAsAnAgentsSpinnerTurns(t *testing.T) {
	at := func(title string, out time.Time) []*protocol.SessionInfo {
		return []*protocol.SessionInfo{{Id: "a", State: protocol.StateRunning, Title: title, LastOutput: protocol.Time(out)}}
	}
	now := time.Now()
	if !sameSessions(at("◐ Claude Code", now), at("◑ Claude Code", now.Add(time.Second))) {
		t.Error("a turn of the spinner and new output read as a change")
	}
	if sameSessions(at("◐ Claude Code", now), at("◑ Fix the login", now)) {
		t.Error("a new title read as no change")
	}
	stopped := at("◐ Claude Code", now)
	stopped[0].State = protocol.StateExited
	if sameSessions(at("◑ Claude Code", now), stopped) {
		t.Error("a session that exited read as no change")
	}
}

func TestStateSendersCoalesceDropAndShutdown(t *testing.T) {
	pidA := p2p.PeerID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.b32.i2p")
	pidB := p2p.PeerID("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.b32.i2p")
	pA := p2p.Peer{ID: pidA, Node: "node-a", Name: "A", Trusts: true, TrustedBy: true}
	pB := p2p.Peer{ID: pidB, Node: "node-b", Name: "B", Trusts: true, TrustedBy: true}

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var mu sync.Mutex
	var gotA []string
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	peerBCanceled := make(chan struct{})

	var s stateSenders
	s.sendFn = func(ctx context.Context, p p2p.Peer, data *meshstate.State) {
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		if p.ID == pidA {
			val := string(data.Data())
			mu.Lock()
			gotA = append(gotA, val)
			isFirst := len(gotA) == 1
			mu.Unlock()
			if isFirst {
				close(firstStarted)
				<-releaseFirst
			}
			return
		}
		<-ctx.Done()
		select {
		case <-peerBCanceled:
		default:
			close(peerBCanceled)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// 1. Coalescing & ordered delivery: v1 runs, v2/v3 are overwritten by v4.
	s.enqueue(ctx, pA, meshstate.New([]byte("v1")), nil)
	<-firstStarted
	s.enqueue(ctx, pA, meshstate.New([]byte("v2")), nil)
	s.enqueue(ctx, pA, meshstate.New([]byte("v3")), nil)
	s.enqueue(ctx, pA, meshstate.New([]byte("v4")), nil)
	close(releaseFirst)

	waitForWithin(t, 2*time.Second, "coalesced v4 not delivered", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(gotA) == 2 && gotA[1] == "v4"
	})
	mu.Lock()
	if !slices.Equal(gotA, []string{"v1", "v4"}) {
		t.Fatalf("coalesced delivery = %v, want [v1 v4]", gotA)
	}
	mu.Unlock()
	if maxInFlight.Load() != 1 {
		t.Fatalf("max concurrent sends for single peer = %d, want 1", maxInFlight.Load())
	}

	// 2. Peer drop cancels stalled in-flight send immediately.
	s.enqueue(ctx, pB, meshstate.New([]byte("b1")), nil)
	time.Sleep(30 * time.Millisecond)
	s.drop(pidB.String())
	select {
	case <-peerBCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("drop did not cancel in-flight peer send")
	}

	// 3. closeAndWait drains all workers cleanly and makes subsequent enqueues no-ops.
	s.closeAndWait()
	s.enqueue(ctx, pA, meshstate.New([]byte("after-close")), nil)
	mu.Lock()
	if len(gotA) != 2 {
		t.Fatalf("enqueue after closeAndWait delivered %v", gotA)
	}
	mu.Unlock()
}

func TestStartP2PClosesOwnerCloserOnNewFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix SSH_AUTH_SOCK test")
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	kr := agent.NewKeyring()
	if err := kr.Add(agent.AddedKey{PrivateKey: priv}); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	pubPath := filepath.Join(dir, "id_ed25519.pub")
	if err := os.WriteFile(pubPath, ssh.MarshalAuthorizedKey(signer.PublicKey()), 0o600); err != nil {
		t.Fatal(err)
	}

	runDir, err := config.RunDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	sock := filepath.Join(runDir, "a.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	connAccepted := make(chan struct{})
	connClosed := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		close(connAccepted)
		defer conn.Close()
		_ = agent.ServeAgent(kr, conn)
		close(connClosed)
	}()

	// Pre-create a regular file where p2p.New creates its "ivnp" persistence
	// directory so HostPort() and LoadSigner() succeed and p2p.New fails
	// deterministically after connecting to the SSH agent.
	if err := os.WriteFile(filepath.Join(dir, "ivnp"), []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("SSH_AUTH_SOCK", sock)
	cfg := config.Default()
	cfg.SSHKey = pubPath
	cfg.P2P.Listen = "127.0.0.1:0"
	lanDisabled := false
	cfg.P2P.LAN = &lanDisabled
	d := New(cfg, slog.New(slog.DiscardHandler))

	if err := d.startP2P(t.Context(), dir); err == nil {
		t.Fatal("expected startP2P to fail when ivnp persistence dir is a regular file")
	}
	select {
	case <-connAccepted:
	case <-time.After(2 * time.Second):
		t.Fatal("startP2P failed before LoadSigner connected to the SSH agent")
	}
	select {
	case <-connClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("SSH agent connection leaked when p2p.New failed")
	}
}

func TestVerifiedPairHint(t *testing.T) {
	tests := []struct {
		name      string
		peerAddr  string
		codeAddrs []string
		want      string
	}{
		{
			name:      "verified loopback peerAddr accepted",
			peerAddr:  "127.0.0.1:4243",
			codeAddrs: []string{"192.168.1.10:4243"},
			want:      "127.0.0.1:4243",
		},
		{
			name:     "verified ipv6 loopback peerAddr accepted",
			peerAddr: "[::1]:4243",
			want:     "[::1]:4243",
		},
		{
			name:     "verified private peerAddr accepted",
			peerAddr: " 192.168.1.25:4243 ",
			want:     "192.168.1.25:4243",
		},
		{
			name:      "invalid peerAddr falls back to first private codeAddr",
			peerAddr:  "ivnp_net",
			codeAddrs: []string{"127.0.0.1:4243", "169.254.169.254:80", "8.8.8.8:4243", "evil.example:4243", "192.168.1.50:4243"},
			want:      "192.168.1.50:4243",
		},
		{
			name:      "cgnat codeAddr accepted",
			peerAddr:  "",
			codeAddrs: []string{"100.64.10.2:4243"},
			want:      "100.64.10.2:4243",
		},
		{
			name:      "ula ipv6 codeAddr accepted",
			peerAddr:  "",
			codeAddrs: []string{"[fd00::1234]:4243"},
			want:      "[fd00::1234]:4243",
		},
		{
			name:      "rejects loopback link-local public hostname and invalid ports in codeAddrs",
			peerAddr:  "8.8.8.8:4243",
			codeAddrs: []string{"127.0.0.1:4243", "[::1]:4243", "169.254.169.254:80", "[fe80::1]:4243", "[fe80::1%en0]:4243", "1.1.1.1:4243", "[2606:4700::1]:4243", "evil.example:4243", "localhost:4243", "0.0.0.0:4243", "224.0.0.1:4243", "192.168.1.5:0", "192.168.1.5:70000"},
			want:      "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := verifiedPairHint(tc.peerAddr, tc.codeAddrs); got != tc.want {
				t.Fatalf("verifiedPairHint(%q, %v) = %q, want %q", tc.peerAddr, tc.codeAddrs, got, tc.want)
			}
		})
	}
}

func TestStaticPeerRespectsRelayedOnly(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var dials atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			_ = conn.Close()
		}
	}()

	d := meshDaemonWith(t, "relayed", func(cfg *config.Config) {
		cfg.P2P.RelayedOnly = true
	})

	fakePeer := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.b32.i2p"
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	d.keepStatic(ctx, fakePeer+"@"+ln.Addr().String())
	if got := dials.Load(); got != 0 {
		t.Fatalf("keepStatic dialed pinned hint %d times in relayed_only mode, want 0", got)
	}

	if _, _, err := d.resolveStatic(ctx, ln.Addr().String()); err == nil {
		t.Fatal("expected raw host:port resolveStatic to fail in relayed_only mode")
	}
	if got := dials.Load(); got != 0 {
		t.Fatalf("resolveStatic dialed raw host:port %d times in relayed_only mode, want 0", got)
	}
}

func TestKeepAddrUpdatesHintAndCurrentStaticPeer(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)

	peerID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.b32.i2p"
	cfg := config.Default()
	cfg.Peers = []string{peerID}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}

	d := New(cfg, slog.New(slog.DiscardHandler))
	d.ctx = t.Context()

	updated := peerID + "@192.168.1.42:4243"
	d.keepAddr(updated)

	if got := d.currentStaticPeer(peerID); got != updated {
		t.Fatalf("currentStaticPeer = %q, want %q", got, updated)
	}
	if peers := d.config().Peers; len(peers) != 1 || peers[0] != updated {
		t.Fatalf("in-memory Peers = %v, want [%s]", peers, updated)
	}
	saved, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Peers) != 1 || saved.Peers[0] != updated {
		t.Fatalf("saved Peers = %v, want [%s]", saved.Peers, updated)
	}

	// Upgrading a raw host:port entry to ID@sameHostPort must replace in place
	// rather than leaving duplicate config entries or spawning a second keepStatic.
	rawHost := "10.20.30.40:4243"
	cfg2 := config.Default()
	cfg2.Peers = []string{rawHost}
	if err := config.Save(cfg2); err != nil {
		t.Fatal(err)
	}
	d2 := New(cfg2, slog.New(slog.DiscardHandler))
	d2.ctx = t.Context()
	upgraded := peerID + "@" + rawHost
	d2.keepAddr(upgraded)
	if got := d2.currentStaticPeer(rawHost); got != upgraded {
		t.Fatalf("currentStaticPeer(%q) = %q, want %q", rawHost, got, upgraded)
	}
	if peers := d2.config().Peers; len(peers) != 1 || peers[0] != upgraded {
		t.Fatalf("in-memory Peers after raw upgrade = %v, want [%s]", peers, upgraded)
	}
	saved2, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(saved2.Peers) != 1 || saved2.Peers[0] != upgraded {
		t.Fatalf("saved Peers after raw upgrade = %v, want [%s]", saved2.Peers, upgraded)
	}

	// Legacy duplicate [rawHost, ID@rawHost] must collapse into a single ID@rawHost.
	cfg3 := config.Default()
	cfg3.Peers = []string{rawHost, upgraded}
	if err := config.Save(cfg3); err != nil {
		t.Fatal(err)
	}
	d3 := New(cfg3, slog.New(slog.DiscardHandler))
	d3.ctx = t.Context()
	d3.keepAddr(upgraded)
	if peers := d3.config().Peers; len(peers) != 1 || peers[0] != upgraded {
		t.Fatalf("in-memory Peers after legacy dedupe = %v, want [%s]", peers, upgraded)
	}
	saved3, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(saved3.Peers) != 1 || saved3.Peers[0] != upgraded {
		t.Fatalf("saved Peers after legacy dedupe = %v, want [%s]", saved3.Peers, upgraded)
	}
}

func TestEvictedPeerCleansStateWorkerAndMeshRecord(t *testing.T) {
	cfg := config.Default()
	cfg.NodeID = "local-node"
	cfg.Name = "local"
	d := New(cfg, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d.ctx = ctx
	defer d.stateSenders.closeAndWait()

	pid := p2p.PeerID("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.b32.i2p")
	workerStarted := make(chan struct{})
	workerCanceled := make(chan struct{})
	d.stateSenders.sendFn = func(sctx context.Context, _ p2p.Peer, _ *meshstate.State) {
		close(workerStarted)
		<-sctx.Done()
		close(workerCanceled)
	}

	// Simulate an unauthenticated one-way inbound Sybil settling via onPeer.
	d.onPeer(p2p.Peer{ID: pid, Node: "sybil-node", Name: "sybil", Trusts: false, TrustedBy: true})
	<-workerStarted
	if _, ok := d.peers.get("sybil-node"); !ok {
		t.Fatal("expected sybil-node in peer table before eviction")
	}

	// Eviction must cancel & remove its stateSenders worker AND drop the
	// transient "mesh" peer record so maintain() cannot dial it back outbound.
	d.onEvict(pid.String())

	select {
	case <-workerCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("onEvict did not cancel stateSenders worker")
	}
	d.stateSenders.mu.Lock()
	_, workerRemains := d.stateSenders.workers[pid.String()]
	d.stateSenders.mu.Unlock()
	if workerRemains {
		t.Fatal("stateSenders worker remained after onEvict")
	}
	if _, ok := d.peers.get("sybil-node"); ok {
		t.Fatal("transient mesh peer remained in d.peers after onEvict")
	}

	// Defense-in-depth: stateSenders.prune removes workers absent from active set.
	otherPID := p2p.PeerID("cccccccccccccccccccccccccccccccccccccccccccccccccccc.b32.i2p")
	d.stateSenders.sendFn = func(sctx context.Context, _ p2p.Peer, _ *meshstate.State) { <-sctx.Done() }
	d.stateSenders.enqueue(ctx, p2p.Peer{ID: otherPID, Trusts: true}, meshstate.New([]byte("x")), nil)
	d.stateSenders.prune(map[string]bool{})
	d.stateSenders.mu.Lock()
	remaining := len(d.stateSenders.workers)
	d.stateSenders.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("stateSenders.prune left %d workers, want 0", remaining)
	}
}

// Hosts introduce themselves more than once as they link. Each time says how
// the two stand, mostly as before, and what is on its way must go on: started
// over, it leaves the peer waiting on the stream given up.
func TestStandingSaidAgainKeepsStateOnItsWay(t *testing.T) {
	cfg := config.Default()
	cfg.NodeID, cfg.Name = "local-node", "local"
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.ctx = t.Context()
	defer d.stateSenders.closeAndWait()

	started, release := make(chan struct{}), make(chan struct{})
	sent := make(chan error, 8)
	first := true // sends to one peer go one at a time
	d.stateSenders.sendFn = func(ctx context.Context, _ p2p.Peer, _ *meshstate.State) {
		if first {
			first = false
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		sent <- ctx.Err()
	}

	peer := p2p.Peer{ID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.b32.i2p", Node: "remote-node", Name: "remote", TrustedBy: true}
	d.onPeer(peer)
	<-started
	d.onPeer(peer)
	peer.Trusts = true // and one let in meanwhile is sent more after
	d.onPeer(peer)
	close(release)
	for range 2 {
		if err := <-sent; err != nil {
			t.Fatalf("a state on its way was given up: %v", err)
		}
	}
}

func TestTrustDemotionCancelsAndBlocksStalePrivateState(t *testing.T) {
	t.Run("onPeer cancels in-flight private worker on Trusts revocation", func(t *testing.T) {
		cfg := config.Default()
		cfg.NodeID = "local-node"
		cfg.Name = "local"
		d := New(cfg, slog.New(slog.DiscardHandler))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		d.ctx = ctx
		defer d.stateSenders.closeAndWait()

		addSession(t, d, "secret-session")

		pid := p2p.PeerID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.b32.i2p")
		trustedPeer := p2p.Peer{ID: pid, Node: "remote-node", Name: "remote", Trusts: true, TrustedBy: true}
		demotedPeer := p2p.Peer{ID: pid, Node: "remote-node", Name: "remote", Trusts: false, TrustedBy: true}

		firstStarted := make(chan struct{})
		firstCanceled := make(chan struct{})
		nextPayloads := make(chan []byte, 4)
		var calls atomic.Int32

		d.stateSenders.sendFn = func(sctx context.Context, p p2p.Peer, data *meshstate.State) {
			if calls.Add(1) == 1 {
				close(firstStarted)
				<-sctx.Done()
				close(firstCanceled)
				return
			}
			nextPayloads <- slices.Clone(data.Data())
		}

		d.stateSenders.enqueue(ctx, trustedPeer, meshstate.New([]byte("private-payload")), nil)
		<-firstStarted

		// Revoking Trusts while TrustedBy stays true must cancel the in-flight
		// private send immediately and send only public state thereafter.
		d.onPeer(demotedPeer)

		select {
		case <-firstCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("onPeer with Trusts:false did not cancel in-flight private state send")
		}

		var got []byte
		select {
		case got = <-nextPayloads:
		case <-time.After(2 * time.Second):
			t.Fatal("expected downgraded public state payload after demotion")
		}
		st := &protocol.NodeState{}
		if err := proto.Unmarshal(got, st); err != nil {
			t.Fatalf("unmarshal downgraded state: %v", err)
		}
		if len(st.GetSessions()) != 0 || st.GetWorkspace() != nil {
			t.Fatalf("downgraded state leaked private data: sessions=%d workspace=%v", len(st.GetSessions()), st.GetWorkspace() != nil)
		}
	})

	t.Run("sendStatePayload aborts stale private send after live trust revocation", func(t *testing.T) {
		server := meshDaemon(t, "server")
		laptop := meshDaemon(t, "laptop", p2pAddr(server))
		letIn(t, server, laptop)
		letIn(t, laptop, server)

		var stalePeer p2p.Peer
		waitFor(t, "mutual trust on server", func() bool {
			p, ok := server.p2p.Peer(laptop.peerID())
			if ok && p.Trusts && p.TrustedBy {
				stalePeer = p
				return true
			}
			return false
		})

		if _, err := server.p2p.Keys().Remove(laptop.keyPrint); err != nil {
			t.Fatal(err)
		}
		server.p2p.Reconsider()

		waitFor(t, "server to revoke laptop trust", func() bool {
			cur, ok := server.p2p.Peer(laptop.peerID())
			return ok && !cur.Trusts && cur.TrustedBy
		})

		// Attempt to deliver a private payload using the stale peer snapshot
		// captured before revocation; sendStatePayload must re-check live trust
		// and refuse to send it.
		leaked := &protocol.NodeState{
			Node: server.Self(),
			Sessions: []*protocol.SessionInfo{
				{Id: "leaked-after-revoke", NodeId: server.config().NodeID, State: protocol.StateRunning},
			},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		server.sendStatePayload(ctx, stalePeer, server.stateEncoder.Encode(meshstate.Full, leaked))

		// Give any erroneous async delivery a moment to land, then confirm
		// laptop never learned the revoked session.
		time.Sleep(150 * time.Millisecond)
		fromLaptop := dialDaemon(t, laptop)
		if lists(ctx, fromLaptop, "leaked-after-revoke") {
			t.Fatal("sendStatePayload delivered private state after live trust revocation")
		}
	})
}

// A dedicated mesh that cannot be read keeps the daemon off IVNP: it does
// not start on the public overlays an exclusive mesh is there to keep it
// off.
func TestAnUnreadableMeshKeepsTheDaemonOffIVNP(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.SSHKey = ""
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: true, Floodfills: []string{"neither-a-file-nor-base64"}}
	d := New(cfg, slog.New(slog.DiscardHandler))
	if err := d.startP2P(t.Context(), dir); err == nil {
		d.p2p.Close()
		t.Fatal("startP2P started with a floodfill it cannot read")
	}
	if d.p2p != nil {
		t.Fatal("startP2P left a host behind")
	}
	if _, err := os.Stat(filepath.Join(dir, "ivnp")); !os.IsNotExist(err) {
		t.Fatalf("startP2P got as far as the router's state: %v", err)
	}
}

// A daemon off IVNP is on no mesh: it takes away a mesh-router.json left
// from one, so that no one is handed a router gone.
func TestADaemonOffIVNPRemovesItsMeshRouterFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, config.MeshRouterFile)
	if err := os.WriteFile(path, []byte(`{"net_id": 42}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.SSHKey = ""
	cfg.P2P.Disabled = true
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.dir = dir
	d.hookBinary = ""
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- d.Run(ctx) }()
	select {
	case <-d.Ready():
	case err := <-runDone:
		t.Fatalf("Daemon.Run exited early: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("%s outlived a daemon off IVNP: %v", config.MeshRouterFile, err)
	}
	cancel()
	<-runDone
}

// A daemon removes its mesh-router.json when its configuration leaves the
// mesh or IVNP, or moves to another mesh: one that fails to start on its
// own mesh keeps it for when it is back, and one that fails to start on a
// new mesh does not leave the old mesh's record to be handed out as the
// new one's.
func TestMeshRecordStale(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, config.MeshRouterFile), []byte(`{"net_id": 42, "router_hash": "h"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		p2p   config.P2P
		stale bool
	}{
		{"same mesh", config.P2P{Mesh: config.Mesh{NetID: 42}}, false},
		{"another mesh", config.P2P{Mesh: config.Mesh{NetID: 43}}, true},
		{"mesh off", config.P2P{}, true},
		{"p2p off", config.P2P{Disabled: true, Mesh: config.Mesh{NetID: 42}}, true},
		{"net_id no mesh's", config.P2P{Mesh: config.Mesh{NetID: -42}}, false},
		{"net_id past 255", config.P2P{Mesh: config.Mesh{NetID: 300}}, false},
		{"net_id reserved", config.P2P{Mesh: config.Mesh{NetID: 105}}, false},
	} {
		if got := meshRecordStale(tc.p2p, dir); got != tc.stale {
			t.Errorf("%s: stale %v, want %v", tc.name, got, tc.stale)
		}
	}
	if meshRecordStale(config.P2P{Mesh: config.Mesh{NetID: 42}}, t.TempDir()) {
		t.Error("no record is stale")
	}
}

// A mesh whose router fails to start, as on a damaged key, does not take
// lan and the public overlays with it unless the mesh is exclusive.
func TestAMeshRouterThatFailsLeavesTheRestUp(t *testing.T) {
	for _, exclusive := range []bool{false, true} {
		dir := t.TempDir()
		keys := filepath.Join(dir, "ivnp", config.Mesh{NetID: 42}.NetworkName())
		if err := os.MkdirAll(keys, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(keys, "router.keys"), []byte("damaged"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := config.Default()
		cfg.SSHKey = ""
		cfg.P2P.Listen = "127.0.0.1:0"
		off := false
		cfg.P2P.LAN, cfg.P2P.I2PFallback = &off, &off
		cfg.P2P.Mesh = config.Mesh{NetID: 42, Exclusive: exclusive}
		d := New(cfg, slog.New(slog.DiscardHandler))
		err := d.startP2P(t.Context(), dir)
		if exclusive {
			if err == nil {
				d.p2p.Close()
				t.Fatal("an exclusive mesh whose router fails started IVNP")
			}
			continue
		}
		if err != nil {
			t.Fatalf("a mesh whose router fails took IVNP down: %v", err)
		}
		if _, _, err := d.p2p.MeshRouterInfo(); err == nil {
			t.Error("the host started on the mesh it failed on")
		}
		d.p2p.Close()
	}
}

// A mesh beside the public overlays that cannot be read leaves IVNP to
// start without it.
func TestAnUnreadableMeshBesideThePublicOverlays(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.SSHKey = ""
	cfg.P2P.Listen = "127.0.0.1:0"
	off := false
	cfg.P2P.LAN, cfg.P2P.I2PFallback = &off, &off
	cfg.P2P.Mesh = config.Mesh{NetID: 42, Floodfills: []string{"neither-a-file-nor-base64"}}
	d := New(cfg, slog.New(slog.DiscardHandler))
	if err := d.startP2P(t.Context(), dir); err != nil {
		t.Fatalf("a mesh beside the public overlays took IVNP down: %v", err)
	}
	defer d.p2p.Close()
	if _, _, err := d.p2p.MeshRouterInfo(); err == nil {
		t.Error("the host started on a mesh it could not read")
	}
}

// A save of the decision settings writes back the mesh config.json holds:
// one left there is not brought back from the running daemon, and one
// written in two p2p blocks stays written twice.
func TestSetDecisionConfigKeepsTheMeshOnDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	running := &config.Config{NodeID: "n1", P2P: config.P2P{Mesh: config.Mesh{NetID: 42, Exclusive: true}}}
	for _, tc := range []struct {
		disk  string
		check func(config.Mesh) bool
	}{
		{`{"node_id":"n1","p2p":{"listen":"0.0.0.0:4243"}}`, func(m config.Mesh) bool { return !m.Enabled() }},
		{`{"node_id":"n1"}`, func(m config.Mesh) bool { return !m.Enabled() }},
		{`{"node_id":"n1","p2p":{"mesh":{"net_id":42,"exclusive":true}},"P2P":{"mesh":{"net_id":43}}}`,
			func(m config.Mesh) bool { return m.DecodeError() != nil && m.ExclusiveEffective() }},
	} {
		if err := os.WriteFile(path, []byte(tc.disk), 0o600); err != nil {
			t.Fatal(err)
		}
		d := New(running, nil)
		d.FollowAgents(path)
		if err := d.setDecisionConfig(config.Decision{Provider: "openai", Model: "gpt-5"}); err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var got config.Config
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if !tc.check(got.P2P.Mesh) {
			t.Errorf("%s written back as\n%s", tc.disk, body)
		}
	}
}

// A mesh that did not read, its net_id written once as a whole number, has
// left the mesh of a record of another: the record goes. One whose net_id is
// written twice, or not as a number, keeps it.
func TestMeshRecordStaleBesideAMeshThatDoesNotRead(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, config.MeshRouterFile), []byte(`{"net_id": 42, "router_hash": "h"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for body, stale := range map[string]bool{
		`{"mesh": {"net_id": 43, "floodfills": "/srv/ff.json"}}`:               true,
		`{"mesh": {"net_id": 42, "floodfills": "/srv/ff.json"}}`:               false,
		`{"mesh": {"net_id": 43, "NET_ID": 44, "floodfills": "/srv/ff.json"}}`: false,
		`{"mesh": {"net_id": "43", "floodfills": "/srv/ff.json"}}`:             false,
		`{"mesh": {"net_id": 43}, "Mesh": {"net_id": 43}}`:                     false,
	} {
		var p config.P2P
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatal(err)
		}
		if p.Mesh.DecodeError() == nil {
			t.Fatalf("%s read", body)
		}
		if got := meshRecordStale(p, dir); got != stale {
			t.Errorf("%s: stale %v, want %v", body, got, stale)
		}
	}
}

// A save of the decision settings writes back the p2p config.json holds:
// IVNP turned on there, disabled left out, is not turned off again from the
// daemon's, read when it was off.
func TestSetDecisionConfigKeepsTheP2POnDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"node_id":"n1","p2p":{"mesh":{"net_id":42,"exclusive":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d := New(&config.Config{NodeID: "n1", P2P: config.P2P{Disabled: true}}, nil)
	d.FollowAgents(path)
	if err := d.setDecisionConfig(config.Decision{Provider: "openai", Model: "gpt-5"}); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got config.Config
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.P2P.Disabled || got.P2P.Mesh.NetID != 42 {
		t.Fatalf("written back as\n%s", body)
	}
}
