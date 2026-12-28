package p2p

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/ironpark/mako/internal/mesh/knownnodes"
)

// claims makes a host claim to be the node of h.
func claims(h *Host) func(*Config) {
	return func(c *Config) { c.Node, c.Name = h.cfg.Node, h.cfg.Name }
}

// link has a and b introduce themselves, and waits until each has settled
// the other.
func link(ctx context.Context, t *testing.T, a, b *Host) {
	t.Helper()
	if err := a.Ensure(ctx, b.ID().String(), b.Addrs()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "both to settle", func() bool {
		_, ok := a.Peer(b.ID().String())
		_, back := b.Peer(a.ID().String())
		return ok && back
	})
}

// quit closes h, which a hears of at once rather than by its silence.
func quit(t *testing.T, a, h *Host) {
	t.Helper()
	if err := h.Close(); err != nil {
		t.Error(err)
	}
	waitFor(t, "the closed host to be gone", func() bool {
		_, ok := a.Peer(h.ID().String())
		return !ok && !a.Connected(h.ID().String())
	})
}

// goesBy is the node ID a has the peer b go by.
func goesBy(a, b *Host) string {
	p, _ := a.Peer(b.ID().String())
	return p.Node
}

// A peer that claims the node ID of one let in does not have it, whether
// that one is linked, gone, or not met since a restart, and is asked nothing
// as that node.
func TestAStrangerDoesNotGetANodesID(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	dir := t.TempDir()
	in := func(c *Config) { c.Dir = dir }
	a, b := newHost(t, in), newHost(t)
	letIn(t, a, b)
	link(ctx, t, a, b)
	node := b.cfg.Node
	if goesBy(a, b) != node {
		t.Fatalf("b goes by %q", goesBy(a, b))
	}
	refused := func(when string, a *Host) {
		t.Helper()
		stranger := newHost(t, claims(b))
		echo(stranger)
		letIn(t, stranger, a)
		link(ctx, t, a, stranger)
		p, _ := a.Peer(stranger.ID().String())
		if p.Node != "" || p.Claims != node || p.Record() != stranger.ID().String() || p.Name == b.cfg.Name {
			t.Fatalf("%s, a has the stranger as %+v", when, p)
		}
		if _, err := a.OpenNode(ctx, node, stranger.ID().String(), nil); !errors.Is(err, ErrNotNode) {
			t.Fatalf("%s, a request for the node to the stranger: %v", when, err)
		}
	}
	refused("while b is linked", a)
	quit(t, a, b)
	refused("while b is gone", a)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	refused("after a restart", newHost(t, in))
}

// A peer nobody approved holds its ID only until the node the user lets in
// comes: the one that lost it is told of at once.
func TestALetInNodeTakesItsIDFromAStranger(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	told := make(chan Peer, 64)
	a, b := newHost(t, func(c *Config) { c.OnPeer = func(p Peer) { told <- p } }), newHost(t)
	stranger := newHost(t, claims(b))
	link(ctx, t, a, stranger)
	if goesBy(a, stranger) != b.cfg.Node {
		t.Fatal("the first to claim an ID does not have it")
	}
	letIn(t, a, b)
	link(ctx, t, a, b)
	if goesBy(a, b) != b.cfg.Node || goesBy(a, stranger) != "" {
		t.Fatalf("b goes by %q, the stranger by %q", goesBy(a, b), goesBy(a, stranger))
	}
	for {
		select {
		case p := <-told:
			if p.ID == stranger.ID() && p.Node == "" {
				return
			}
		case <-ctx.Done():
			t.Fatal("nobody was told that the stranger lost the ID")
		}
	}
}

// From a build that kept no book, two hosts that let each other in link as
// before with nothing done, though a stranger claims the ID of one before that
// one is back; so do those one SSH key vouches for.
func TestTrustedPeersOutlastTheUpgrade(t *testing.T) {
	t.Parallel()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	for name, owner := range map[string]ssh.Signer{"each by its key": nil, "by one owner": signer} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			start := func(dir, node string) *Host {
				h := newHost(t, func(c *Config) { c.Dir, c.Node, c.Name, c.Owner = dir, node, node, owner })
				echo(h)
				return h
			}
			dirA, dirB := t.TempDir(), t.TempDir()
			a, b := start(dirA, "a"), start(dirB, "b")
			if owner == nil {
				letIn(t, a, b)
				letIn(t, b, a)
			}
			link(ctx, t, a, b)
			quit(t, a, b)
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
			for _, dir := range []string{dirA, dirB} {
				if err := os.Remove(filepath.Join(dir, knownnodes.File)); err != nil {
					t.Fatal(err)
				}
			}

			a = start(dirA, "a")
			stranger := newHost(t, func(c *Config) { c.Node, c.Name = "b", "b" })
			letIn(t, stranger, a)
			link(ctx, t, a, stranger)
			b = start(dirB, "b")
			link(ctx, t, a, b)
			if goesBy(a, b) != "b" || goesBy(b, a) != "a" || goesBy(a, stranger) != "" {
				t.Fatalf("b goes by %q, a by %q, the stranger by %q", goesBy(a, b), goesBy(b, a), goesBy(a, stranger))
			}
			for _, to := range [][2]*Host{{a, b}, {b, a}} {
				s, err := to[0].OpenNode(ctx, to[1].cfg.Node, to[1].ID().String(), nil)
				if err != nil {
					t.Fatal(err)
				}
				_ = s.Close()
			}
		})
	}
}

// From a build that kept no book, a server that lets the laptop in, and that
// the laptop's user approved nowhere on record, is taken as it comes. A
// stranger that comes first is taken for it, and the server shown apart, until
// the user chooses the server.
func TestAOneWayServerAfterTheUpgradeIsTheFirstToCome(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	server := newHost(t)
	server.HandleAccess(func(Peer, string, string) {})

	laptop := newHost(t)
	letIn(t, server, laptop)
	link(ctx, t, laptop, server)
	if goesBy(laptop, server) != server.cfg.Node {
		t.Fatal("alone, the server does not go by its ID")
	}

	laptop = newHost(t)
	letIn(t, server, laptop)
	stranger := newHost(t, claims(server))
	letIn(t, stranger, laptop)
	link(ctx, t, laptop, stranger)
	link(ctx, t, laptop, server)
	if goesBy(laptop, stranger) != server.cfg.Node || goesBy(laptop, server) != "" {
		t.Fatalf("the stranger goes by %q, the server by %q", goesBy(laptop, stranger), goesBy(laptop, server))
	}
	if _, err := laptop.RequestAccess(ctx, server.ID().String(), nil, "", ""); err != nil {
		t.Fatal(err)
	}
	if goesBy(laptop, server) != server.cfg.Node || goesBy(laptop, stranger) != "" {
		t.Fatal("chosen, the server does not have its ID")
	}
}

// A node set up anew, with another key, has its ID again once it is let in,
// and as soon as its old self is gone.
func TestANodeMadeAnewHasItsIDOnceLetIn(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, b := newHost(t), newHost(t)
	letIn(t, a, b)
	link(ctx, t, a, b)
	anew := newHost(t, claims(b))
	link(ctx, t, a, anew)
	if goesBy(a, anew) != "" {
		t.Fatal("a new key has the ID before it is let in")
	}
	letIn(t, a, anew)
	if p, ok := a.Peer(anew.ID().String()); !ok || !p.Trusts || p.Node != "" {
		t.Fatalf("while its old self is linked: %+v", p)
	}
	quit(t, a, b)
	waitFor(t, "the node made anew to have its ID", func() bool { return goesBy(a, anew) == b.cfg.Node })
}

// A server that lets the laptop in, which let nobody in, set up anew: asking
// it again is refused, as any host could stand in its place, and its new
// pairing code joins it.
func TestAServerMadeAnewIsJoinedByItsCode(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	laptop, server := newHost(t), newHost(t)
	server.HandleAccess(func(Peer, string, string) {})
	if _, err := laptop.RequestAccess(ctx, server.ID().String(), server.Addrs(), "", ""); err != nil {
		t.Fatal(err)
	}
	quit(t, laptop, server)

	anew := newHost(t, claims(server))
	asked := make(chan string, 2)
	anew.HandleAccess(func(_ Peer, _, token string) { asked <- token })
	if _, err := laptop.RequestAccess(ctx, anew.ID().String(), anew.Addrs(), "", ""); err == nil {
		t.Fatal("the user is not told that the server has another key")
	}
	p, err := laptop.RequestAccess(ctx, anew.ID().String(), anew.Addrs(), "", "token")
	if err != nil {
		t.Fatal(err)
	}
	if p.Node != server.cfg.Node {
		t.Fatalf("joined, the server goes by %q", p.Node)
	}
	select {
	case token := <-asked: // first, so the request refused did not reach it
		if token != "token" {
			t.Fatalf("the server was asked with %q", token)
		}
	case <-ctx.Done():
		t.Fatal("the server was not asked")
	}
}

// A peer named by its peer ID in the configuration has the user's word.
func TestAConfiguredPeerHasItsIDOverAStranger(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, b := newHost(t), newHost(t)
	stranger := newHost(t, claims(b))
	link(ctx, t, a, stranger)
	link(ctx, t, a, b)
	if goesBy(a, b) != "" {
		t.Fatal("two peers nobody approved: the second has the ID")
	}
	a.SetConfigured([]string{b.ID().String() + "@192.168.1.2:4243", "192.168.1.3"})
	if goesBy(a, b) != b.cfg.Node || goesBy(a, stranger) != "" {
		t.Fatalf("b goes by %q, the stranger by %q", goesBy(a, b), goesBy(a, stranger))
	}
}

// A host that closes says so to each peer before its router goes, however
// busy the machine.
func TestAHostsGoodbyeIsHeard(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	a := newHost(t)
	var others []*Host
	for range 3 {
		b := newHost(t)
		link(ctx, t, a, b)
		others = append(others, b)
	}
	var closing sync.WaitGroup
	for _, b := range others {
		closing.Go(func() { quit(t, a, b) })
	}
	closing.Wait()
}
