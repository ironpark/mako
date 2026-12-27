package knownnodes

import (
	"bytes"
	"crypto/ed25519"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/ironpark/mako/internal/mesh/meshroute"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// world is a book and what stands around it: whom the daemon lets in, and
// who is linked.
type world struct {
	*Book
	letIn  map[string]bool // by the wire form of the key
	linked map[string]bool
}

func newWorld(dir string) *world {
	w := &world{Book: New(slog.New(slog.DiscardHandler)), letIn: map[string]bool{}, linked: map[string]bool{}}
	w.SetSelf("self-peer", "self", "me")
	w.SetLetsIn(func(key, owner ssh.PublicKey) bool {
		return key != nil && w.letIn[string(key.Marshal())] || owner != nil && w.letIn[string(owner.Marshal())]
	})
	if dir != "" {
		w.Open(dir)
	}
	return w
}

func (w *world) isLinked(id string) bool { return w.linked[id] }

func (w *world) introduce(p Peer) string { return w.Introduce(p, w.isLinked) }

// peerOf is the peer that goes by the node ID, "" for none.
func (w *world) peerOf(node string, among ...Peer) string {
	for _, p := range among {
		if got, _ := w.Identify(p.ID, node, p.Name); got != "" {
			return p.ID
		}
	}
	return ""
}

func key(n byte) ssh.PublicKey {
	seed := bytes.Repeat([]byte{n}, ed25519.SeedSize)
	k, err := ssh.NewPublicKey(ed25519.NewKeyFromSeed(seed).Public())
	if err != nil {
		panic(err)
	}
	return k
}

func peer(n byte, node string) Peer {
	return Peer{ID: fmt.Sprint("peer-", n), Node: node, Name: node, Key: key(n)}
}

func (w *world) let(p Peer, in bool) { w.letIn[string(p.Key.Marshal())] = in }

// A node ID goes to another peer only on better grounds than it is held on,
// and of two let in, to the one linked.
func TestANodeIDPassesOnlyOnBetterGrounds(t *testing.T) {
	const (
		stranger = iota // nobody approved it
		asked           // the user asked it to let this node in
		coded           // the user joined it by its pairing code
		let             // the user let it in
	)
	for _, tc := range []struct {
		name          string
		held, claimed int
		linked        bool // the one that holds it
		passes        bool
	}{
		{"a stranger from a stranger", stranger, stranger, false, false},
		{"a stranger from one asked", asked, stranger, false, false},
		{"a stranger from one let in", let, stranger, false, false},
		{"one asked from a stranger", stranger, asked, true, true},
		{"one asked from one asked", asked, asked, false, false},
		{"one joined by code from one asked, gone", asked, coded, false, true},
		{"one joined by code from one asked, linked", asked, coded, true, false},
		{"one joined by code from one let in", let, coded, false, false},
		{"one let in from a stranger", stranger, let, true, true},
		{"one let in from one asked", asked, let, true, true},
		{"one let in from one let in, gone", let, let, false, true},
		{"one let in from one let in, linked", let, let, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld("")
			holder, claimant := peer(1, "node"), peer(2, "node")
			enter := func(p Peer, as int) {
				w.let(p, as == let)
				w.introduce(p)
				if as == asked || as == coded {
					_, _ = w.Choose(p, as == coded, w.isLinked)
				}
			}
			enter(holder, tc.held)
			w.linked[holder.ID] = tc.linked
			enter(claimant, tc.claimed)
			want := holder.ID
			if tc.passes {
				want = claimant.ID
			}
			if got := w.peerOf("node", holder, claimant); got != want {
				t.Fatalf("the ID is %q's, want %q", got, want)
			}
		})
	}
}

// Some IDs no peer may go by, whoever let it in.
func TestReservedIDsAreRefused(t *testing.T) {
	w := newWorld("")
	for i, node := range []string{"", "self", config.SSHNodePrefix + "box", "abc.b32.i2p", "ABC.B32.I2P"} {
		p := peer(byte(i+1), node)
		w.let(p, true)
		w.introduce(p)
		if got, _ := w.Identify(p.ID, node, "x"); got != "" {
			t.Errorf("a peer goes by %q", node)
		}
		if node != "" && w.Admit(&protocol.Node{Id: node, PeerId: p.ID, Source: "mdns"}) {
			t.Errorf("a sighting of %q is taken", node)
		}
	}
}

// Nothing a peer nobody approved tells of moves a node that is known, by
// gossip or by an announcement on the network, nor has requests for it
// carried through that peer.
func TestWhatAStrangerTellsMovesNoKnownNode(t *testing.T) {
	w := newWorld("")
	b, stranger := peer(1, "b"), peer(2, "stranger")
	w.let(b, true)
	w.introduce(b)
	stranger.LetsUsIn = true
	w.introduce(stranger)

	told := []*protocol.Node{{Id: "b", PeerId: "peer-9", Name: "b", Trusted: true}, {Id: "c", PeerId: b.ID}, {Id: "new", PeerId: "peer-8", Name: "new"}}
	if got := w.Hear(stranger.ID, protocol.Revision, told); len(got) != 1 || got[0].GetId() != "new" {
		t.Fatalf("believed %v", got)
	}
	for _, n := range []*protocol.Node{{Id: "b", PeerId: "peer-9", Source: "mdns"}, {Id: "c", PeerId: b.ID, Source: "mdns"}} {
		if w.Admit(n) {
			t.Fatalf("the sighting %v is taken", n)
		}
	}
	report := func() map[string]uint32 {
		return w.Carried(map[string]meshroute.PeerReport{"stranger": {Hops: map[string]uint32{"b": 1, "new": 1, "unheard": 1}}})["stranger"].Hops
	}
	if got := report(); len(got) != 1 || got["new"] != 1 {
		t.Fatalf("the stranger carries to %v, want to the node it told of alone", got)
	}
	w.let(stranger, true)
	if got := report(); len(got) != 3 {
		t.Fatalf("let in, it carries to %v", got)
	}
}

// A peer the user let in answers for the nodes it let in itself.
func TestAnApprovedPeerAnswersForItsNodes(t *testing.T) {
	w := newWorld("")
	server, stranger := peer(1, "server"), peer(2, "box")
	w.introduce(stranger)
	w.let(server, true)
	w.introduce(server)
	box := &protocol.Node{Id: "box", PeerId: "peer-3", Name: "box", Trusted: true}
	// An older build passes on what a peer nobody approved told it.
	if got := w.Hear(server.ID, protocol.RevisionAnswersForNodes-1, []*protocol.Node{box}); len(got) != 0 {
		t.Fatal("what an older build passes on counts as its own word")
	}
	if got := w.Hear(server.ID, protocol.Revision, []*protocol.Node{box}); len(got) != 1 {
		t.Fatal("the server's word is not taken over a stranger's")
	}
	if got := w.peerOf("box", stranger); got != "" {
		t.Fatal("the stranger still goes by box")
	}
	// The box made anew: the server says so.
	box.PeerId = "peer-4"
	if got := w.Hear(server.ID, protocol.Revision, []*protocol.Node{box}); len(got) != 1 {
		t.Fatal("the server's own word cannot be renewed")
	}
}

// A peer nobody approved does not pass for a node that is, or for this one,
// by its name.
func TestANameThatIsTakenIsMarked(t *testing.T) {
	w := newWorld("")
	b := peer(1, "b")
	b.Name = "Build Box"
	w.let(b, true)
	w.introduce(b)
	for name, want := range map[string]string{
		"Build Box":        "Build Box" + mark,
		"build\u200b  box": "build\u200b  box" + mark,
		"ME":               "ME" + mark,
		"other":            "other",
	} {
		p := peer(2, "x")
		p.Name = name
		w.introduce(p)
		if _, got := w.Identify(p.ID, "x", name); got != want {
			t.Errorf("%q is shown as %q, want %q", name, got, want)
		}
	}
	if _, got := w.Identify(b.ID, "b", b.Name); got != b.Name {
		t.Errorf("the box itself is shown as %q", got)
	}
}

// What is known outlasts the daemon, and a file that cannot be read is put
// aside.
func TestTheBookIsKept(t *testing.T) {
	dir := t.TempDir()
	w := newWorld(dir)
	b, server, passer := peer(1, "b"), peer(2, "server"), peer(3, "passer")
	w.let(b, true)
	w.introduce(b)
	server.LetsUsIn = true // though nobody approved it
	w.introduce(server)
	w.introduce(passer)
	w.Close()

	again := newWorld(dir)
	again.let(b, true)
	for i, node := range []string{"b", "server", "passer"} {
		again.introduce(peer(byte(i+11), node))
	}
	if got := again.peerOf("b", peer(11, "b"), b); got != b.ID {
		t.Errorf("after a restart b is %q", got)
	}
	if got := again.peerOf("server", peer(12, "server"), server); got != server.ID {
		t.Errorf("after a restart the server is %q", got)
	}
	if got := again.peerOf("passer", peer(13, "passer")); got == "" {
		t.Error("one that only passed by holds its ID after a restart")
	}
	again.Close()

	path := filepath.Join(dir, File)
	if err := os.WriteFile(path, []byte("[{"), 0o600); err != nil {
		t.Fatal(err)
	}
	newWorld(dir)
	if got, err := os.ReadFile(path + ".damaged"); err != nil || string(got) != "[{" {
		t.Fatalf("the damaged file: %q, %v", got, err)
	}
}

// Peers nobody approved do not grow the book, or its file, without end.
func TestStrangersDoNotFillTheBook(t *testing.T) {
	w := newWorld(t.TempDir())
	t.Cleanup(w.Close)
	b := peer(1, "b")
	w.let(b, true)
	w.introduce(b)
	for i := range maxNodes + 100 {
		w.introduce(Peer{ID: fmt.Sprint("s", i), Node: fmt.Sprint("n", i), Key: key(2), LetsUsIn: i%2 == 0})
	}
	var told []*protocol.Node
	for i := range 10 * maxTold {
		told = append(told, &protocol.Node{Id: fmt.Sprint("t", i), PeerId: fmt.Sprint("tp", i)})
	}
	if got := len(w.Hear("s1", protocol.Revision, told)); got != maxTold {
		t.Errorf("a stranger names %d nodes, want %d", got, maxTold)
	}
	if len(w.nodes) > maxNodes {
		t.Errorf("%d nodes kept", len(w.nodes))
	}
	kept := 0
	for _, e := range w.nodes {
		if e.kept {
			kept++
		}
	}
	if kept > maxKept+1 { // and b's own
		t.Errorf("%d of them written down", kept)
	}
	if w.peerOf("b", b) != b.ID {
		t.Error("the approved node was forgotten")
	}
}

// Whatever peers claim and tell, in whatever order, a node ID that a peer let
// in holds goes to none that is not, no two peers go by one ID, no peer by
// two, and a restart changes none of it.
func FuzzBook(f *testing.F) {
	f.Add([]byte{0, 1, 0, 1, 2, 0, 3, 1, 2})
	f.Add([]byte{0, 0, 0, 4, 0, 0, 0, 5, 0, 1, 6, 0, 2, 9, 9})
	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 300 {
			return
		}
		dir := t.TempDir()
		w := newWorld(dir)
		defer func() { w.Close() }()
		nodes := []string{"a", "b", "c"}
		peers := make([]Peer, 5)
		for i := range peers {
			peers[i] = peer(byte(i+1), "")
		}
		holder := func(node string) string {
			var got []string
			for _, p := range peers {
				if n, _ := w.Identify(p.ID, node, ""); n != "" {
					got = append(got, p.ID)
				}
			}
			if len(got) > 1 {
				t.Fatalf("%q is held by %v", node, got)
			}
			return slices.Concat(got, []string{""})[0]
		}
		isLet := func(id string) bool {
			return slices.ContainsFunc(peers, func(p Peer) bool { return p.ID == id && w.letIn[string(p.Key.Marshal())] })
		}
		for ; len(ops) >= 3; ops = ops[3:] {
			p, node := &peers[int(ops[1])%len(peers)], nodes[int(ops[2])%len(nodes)]
			before := map[string]string{}
			for _, n := range nodes {
				before[n] = holder(n)
			}
			mover := p.ID
			switch ops[0] % 6 {
			case 0:
				p.Node = node
				p.LetsUsIn = ops[2]&0x80 != 0
				w.introduce(*p)
			case 1:
				_, _ = w.Choose(*p, ops[2]&0x80 != 0, w.isLinked)
			case 2:
				w.Hear(p.ID, protocol.Revision, []*protocol.Node{{Id: node, PeerId: peers[int(ops[2]>>4)%len(peers)].ID, Trusted: ops[2]&0x80 != 0}})
			case 3:
				w.let(*p, ops[2]&1 != 0)
			case 4:
				w.linked[p.ID] = ops[2]&1 != 0
			case 5:
				w.Close()
				old := w
				w = newWorld(dir)
				w.letIn, w.linked = old.letIn, old.linked
			}
			for _, n := range nodes {
				was, now := before[n], holder(n)
				if was != "" && now != was && isLet(was) && mover != was && !isLet(now) {
					t.Fatalf("op %d by %s took %q from %s, which is let in, for %q", ops[0]%6, mover, n, was, now)
				}
			}
			for id, e := range w.peers {
				if e.Peer != id || w.nodes[e.Node] != e {
					t.Fatalf("%s goes by %q, which is another's", id, e.Node)
				}
			}
		}
	})
}

// A file of any content is read or put aside, and holds no ID that is
// reserved.
func FuzzOpen(f *testing.F) {
	f.Add([]byte(`[{"node":"b","peer":"p","key":"ssh-ed25519 AAAA","met":true},null,{"node":"self","peer":"q"}]`))
	f.Add([]byte(`{`))
	f.Fuzz(func(t *testing.T, data []byte) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, File), data, 0o600); err != nil {
			t.Fatal(err)
		}
		w := newWorld(dir)
		for id, e := range w.nodes {
			if w.reserved(id) || e.Peer == "" {
				t.Fatalf("took %+v", e)
			}
		}
		w.introduce(peer(1, "b"))
		w.Close()
	})
}
