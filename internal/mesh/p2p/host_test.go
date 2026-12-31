package p2p

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"gosuda.org/ivnp"

	"github.com/ironpark/mako/internal/mesh/meshstate"
	"github.com/ironpark/mako/pkg/fsutil"
)

var hosts atomic.Uint32 // made by newHost, each a node of its own

func newHost(t *testing.T, mod ...func(*Config)) *Host {
	t.Helper()
	node := fmt.Sprint("n", hosts.Add(1))
	cfg := Config{
		Dir:     t.TempDir(),
		Host:    "127.0.0.1",
		NoNAT:   true,
		LANOnly: true,
		Node:    node,
		Name:    node,
	}
	for _, m := range mod {
		m(&cfg)
	}
	h, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

// letIn has a let b in, by b's own key.
func letIn(t *testing.T, a, b *Host) {
	t.Helper()
	if err := a.Keys().Add(b.Key(), "b"); err != nil {
		t.Fatal(err)
	}
	a.Reconsider()
}

// echo serves the mako protocol on h by sending back what it reads.
func echo(h *Host) {
	h.HandleStreams(func(s *Stream) {
		defer s.Close()
		_, _ = io.Copy(s, s)
	})
}

// roundTrip opens a stream from a to b at addrs and checks it echoes.
func roundTrip(ctx context.Context, a, b *Host, addrs []string) error {
	s, err := a.Open(ctx, b.ID().String(), addrs)
	if err != nil {
		return err
	}
	defer s.Close()
	if _, err := s.Write([]byte("ping")); err != nil {
		return err
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(s, got); err != nil {
		return err
	}
	if string(got) != "ping" {
		return io.ErrUnexpectedEOF
	}
	return nil
}

// waitFor polls cond until it holds or the test gives up.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Trust runs one way: a host that lets another in serves it, and is not
// served by it unless that one lets it in too.
func TestTrustRunsOneWay(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	server, laptop := newHost(t), newHost(t)
	echo(server)
	echo(laptop)
	letIn(t, server, laptop)

	if err := roundTrip(ctx, laptop, server, server.Addrs()); err != nil {
		t.Fatalf("laptop to server: %v", err)
	}
	if err := roundTrip(ctx, server, laptop, laptop.Addrs()); !errors.Is(err, ErrNotTrusted) {
		t.Fatalf("server to laptop: %v, want ErrNotTrusted", err)
	}
	p, ok := laptop.Peer(server.ID().String())
	if !ok || p.Trusts || !p.TrustedBy || p.Name != server.cfg.Name {
		t.Fatalf("the laptop's view of the server: %+v %v", p, ok)
	}

	// Let in the other way too, which holds at once.
	letIn(t, laptop, server)
	waitFor(t, "the server to be let in", func() bool {
		p, _ := server.Peer(laptop.ID().String())
		return p.TrustedBy
	})
	if err := roundTrip(ctx, server, laptop, laptop.Addrs()); err != nil {
		t.Fatalf("server to laptop, let in: %v", err)
	}

	// A key taken out holds at once as well.
	if _, err := server.Keys().Remove(ssh.FingerprintSHA256(laptop.Key())); err != nil {
		t.Fatal(err)
	}
	server.Reconsider()
	waitFor(t, "the laptop to be let out", func() bool {
		p, _ := laptop.Peer(server.ID().String())
		return !p.TrustedBy
	})
	if err := roundTrip(ctx, laptop, server, server.Addrs()); !errors.Is(err, ErrNotTrusted) {
		t.Fatalf("laptop to server, let out: %v", err)
	}
}

// A peer let out is out at once, though it never answers the introduction
// that would tell it, and the link to it is hung up.
func TestALetOutPeerNeedNotAnswer(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	server, laptop := newHost(t), newHost(t)
	echo(server)
	letIn(t, server, laptop)
	if err := roundTrip(ctx, laptop, server, server.Addrs()); err != nil {
		t.Fatal(err)
	}
	laptop.trust.rejectTrust.Store(true)
	if _, err := server.Keys().Remove(ssh.FingerprintSHA256(laptop.Key())); err != nil {
		t.Fatal(err)
	}
	server.Reconsider()
	if server.trust.trusts(laptop.ID()) {
		t.Fatal("the laptop is still let in")
	}
	waitFor(t, "the server to hang up", func() bool {
		return !server.Connected(laptop.ID().String())
	})
}

// The streams a peer opened while it was let in are cut as it is let out.
func TestALetOutPeersStreamsAreCut(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	server, laptop := newHost(t), newHost(t)
	echo(server)
	letIn(t, server, laptop)
	s, err := laptop.Open(ctx, server.ID().String(), server.Addrs())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	buf := make([]byte, 4)
	if _, err := s.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(s, buf); err != nil {
		t.Fatal(err)
	}
	if _, err := server.Keys().Remove(ssh.FingerprintSHA256(laptop.Key())); err != nil {
		t.Fatal(err)
	}
	server.Reconsider()
	_ = s.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := s.Read(buf); !errors.Is(err, ErrReset) {
		t.Fatalf("the laptop's stream read %v, want ErrReset", err)
	}
}

// A host vouched for by an SSH key is let in where the key is, and by the
// hosts the same key vouches for.
func TestAnOwnersKeyVouchesForItsHosts(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	owned := func(c *Config) { c.Owner = signer }
	a, b, stranger := newHost(t, owned), newHost(t, owned), newHost(t)
	echo(a)
	echo(b)
	if err := roundTrip(ctx, a, b, b.Addrs()); err != nil {
		t.Fatalf("a to b, one owner: %v", err)
	}
	if err := roundTrip(ctx, b, a, a.Addrs()); err != nil {
		t.Fatalf("b to a, one owner: %v", err)
	}
	if err := roundTrip(ctx, stranger, a, a.Addrs()); !errors.Is(err, ErrNotTrusted) {
		t.Fatalf("stranger to a: %v", err)
	}
	// The owner's key let in lets in every host it vouches for.
	echo(stranger)
	if err := stranger.Keys().Add(signer.PublicKey(), "owner"); err != nil {
		t.Fatal(err)
	}
	stranger.Reconsider()
	waitFor(t, "a to be let in by the owner's key", func() bool {
		p, _ := a.Peer(stranger.ID().String())
		return p.TrustedBy
	})
	p, _ := stranger.Peer(a.ID().String())
	if p.Owner == nil || ssh.FingerprintSHA256(p.Owner) != ssh.FingerprintSHA256(signer.PublicKey()) {
		t.Fatalf("a's owner as the stranger has it: %v", p.Owner)
	}
}

// A key that may log in by SSH lets in the hosts it vouches for, unless
// its line limits it.
func TestSSHAuthorizedKeysVouch(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	line := ssh.MarshalAuthorizedKey(signer.PublicKey())
	file := filepath.Join(t.TempDir(), "authorized_keys")
	if err := os.WriteFile(file, append([]byte(`from="10.0.0.1" `), line...), 0o600); err != nil {
		t.Fatal(err)
	}
	server := newHost(t, func(c *Config) { c.SSHAuthorizedKeys = file })
	laptop := newHost(t, func(c *Config) { c.Owner = signer })
	echo(server)
	if err := roundTrip(ctx, laptop, server, server.Addrs()); !errors.Is(err, ErrNotTrusted) {
		t.Fatalf("a key limited to an address: %v, want ErrNotTrusted", err)
	}
	if len(server.SSHKeys().List()) != 0 {
		t.Fatalf("a limited key listed: %v", server.SSHKeys().List())
	}

	// The file is read again when it changes.
	if err := os.WriteFile(file, line, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the laptop to be let in", func() bool {
		p, _ := laptop.Peer(server.ID().String())
		return p.TrustedBy
	})
	if err := roundTrip(ctx, laptop, server, server.Addrs()); err != nil {
		t.Fatalf("laptop to server: %v", err)
	}
	if !server.SSHKeys().Has(signer.PublicKey()) || server.Keys().Has(signer.PublicKey()) {
		t.Fatal("the SSH key went into mako's own file")
	}
	if ok, err := server.SSHKeys().Remove(ssh.FingerprintSHA256(signer.PublicKey())); !ok || !errors.Is(err, ErrReadOnly) {
		t.Fatalf("taking the SSH key out: %v %v, want ErrReadOnly", ok, err)
	}
}

// A host that is not let in asks to be, and is told of being let in.
func TestAHostAsksToBeLetIn(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, b := newHost(t), newHost(t)
	asked := make(chan Peer, 1)
	var note, token string
	a.HandleAccess(func(from Peer, n, tok string) { note, token = n, tok; asked <- from })
	if _, err := b.RequestAccess(ctx, a.ID().String(), a.Addrs(), "it's me", "secret"); err != nil {
		t.Fatal(err)
	}
	from := <-asked
	if from.ID != b.ID() || note != "it's me" || token != "secret" || from.Trusts {
		t.Fatalf("asked by %+v, %q %q", from, note, token)
	}
	if err := a.Keys().Add(from.Key, from.Name); err != nil {
		t.Fatal(err)
	}
	a.Reconsider()
	waitFor(t, "b to hear it is let in", func() bool {
		p, _ := b.Peer(a.ID().String())
		return p.TrustedBy
	})
}

// States go to a peer either way trust runs, and not to one with none.
func TestStatesTravelWhereTrustRuns(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, b, stranger := newHost(t), newHost(t), newHost(t)
	got := make(chan string, 4)
	a.HandleState(func(from Peer, data []byte) { got <- string(data) })
	letIn(t, b, a) // b lets a in: b's state is for a
	if err := b.Ensure(ctx, a.ID().String(), a.Addrs()); err != nil {
		t.Fatal(err)
	}
	if err := b.SendState(ctx, a.ID(), meshstate.New([]byte("b's"))); err != nil {
		t.Fatal(err)
	}
	select {
	case s := <-got:
		if s != "b's" {
			t.Fatalf("got %q", s)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for b's state")
	}
	if err := stranger.Ensure(ctx, a.ID().String(), a.Addrs()); err != nil {
		t.Fatal(err)
	}
	_ = stranger.SendState(ctx, a.ID(), meshstate.New([]byte("stranger's")))
	select {
	case s := <-got:
		t.Fatalf("a took a stranger's state %q", s)
	case <-time.After(300 * time.Millisecond):
	}
}

// Two hosts that cannot reach each other directly communicate through a
// dedicated 1-hop IVNP relay floodfill solely by .b32.i2p address.
func TestHostsMeetThroughARelay(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	loopback := netip.MustParseAddrPort("127.0.0.1:0")
	makeNet := func(opts ...ivnp.NetworkOption) ivnp.NetworkConfig {
		base := []ivnp.NetworkOption{
			ivnp.WithListen(loopback),
			ivnp.WithAdvertise(loopback),
			ivnp.WithDisableReseed(),
			ivnp.WithIPRestriction(0),
			ivnp.WithBucketSubnetQuota(0),
			ivnp.WithNetDBConfig(ivnp.NetDBConfig{
				MinRouters:           1,
				RouterInfoFloodfillK: 1,
				LeaseSetFloodfillK:   1,
			}),
		}
		base = append(base, opts...)
		return ivnp.NewDedicatedNetwork("mesh", 110, base...)
	}

	relayRouter, err := ivnp.NewRouter(ctx, ivnp.NewRouterConfig(
		makeNet(ivnp.WithParticipation(ivnp.ParticipationContributor)),
	))
	if err != nil {
		t.Fatalf("relay router: %v", err)
	}
	defer relayRouter.Close()

	relayRI, err := relayRouter.ExportLocalRouterInfo("mesh")
	if err != nil {
		t.Fatalf("export relay RouterInfo: %v", err)
	}

	// Host A and Host B only know the relay's RouterInfo (never each other's)
	// and use 1-hop relayed tunnels through the relay.
	a := newHost(t, func(c *Config) {
		c.LANOnly = false
		c.customNetworks = []ivnp.NetworkConfig{
			makeNet(
				ivnp.WithParticipation(ivnp.ParticipationOnDemand),
				ivnp.WithPeerSeeds(relayRI),
			),
		}
		c.customDestOpts = []ivnp.DestinationOption{
			ivnp.WithHops(1, 1),
		}
	})
	b := newHost(t, func(c *Config) {
		c.LANOnly = false
		c.customNetworks = []ivnp.NetworkConfig{
			makeNet(
				ivnp.WithParticipation(ivnp.ParticipationOnDemand),
				ivnp.WithPeerSeeds(relayRI),
			),
		}
		c.customDestOpts = []ivnp.DestinationOption{
			ivnp.WithHops(1, 1),
		}
	})
	letIn(t, b, a)
	echo(b)

	// Dial purely by .b32.i2p address with zero local address hints.
	if err := roundTrip(ctx, a, b, nil); err != nil {
		t.Fatalf("a to b through 1-hop IVNP relay: %v", err)
	}
}

// The authorized_keys file keeps lines it does not know of when a key is
// taken out, and leaves out keys bound to a command.
func TestAuthorizedKeysKeepTheirFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	k := NewKeys(dir)
	_, p1, _ := ed25519.GenerateKey(rand.Reader)
	_, p2, _ := ed25519.GenerateKey(rand.Reader)
	s1, _ := ssh.NewSignerFromKey(p1)
	s2, _ := ssh.NewSignerFromKey(p2)
	if err := k.Add(s1.PublicKey(), "one"); err != nil {
		t.Fatal(err)
	}
	if err := k.Add(s2.PublicKey(), "two"); err != nil {
		t.Fatal(err)
	}
	if !k.Has(s1.PublicKey()) || len(k.List()) != 2 {
		t.Fatalf("keys: %v", k.List())
	}
	if ok, err := k.Remove(ssh.FingerprintSHA256(s1.PublicKey())); !ok || err != nil {
		t.Fatalf("remove: %v %v", ok, err)
	}
	if k.Has(s1.PublicKey()) || !k.Has(s2.PublicKey()) {
		t.Fatal("the wrong key went")
	}
	restricted := parseAuthorizedKeys([]byte(`command="ls" `+string(ssh.MarshalAuthorizedKey(s1.PublicKey()))), false)
	if len(restricted) != 0 {
		t.Fatal("a key bound to a command was let in")
	}
}

// A probe of a host's TCP port learns its peer ID and signed LAN RouterInfo.
func TestAProbeLearnsThePeerID(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	tcp := h.HostPort()
	if tcp == "" {
		t.Fatal("host has no TCP listen address")
	}
	res, err := ProbeInfo(context.Background(), tcp)
	if err != nil || res.ID != h.ID() || len(res.RouterInfo) == 0 {
		t.Fatalf("probe of %s: id=%v riLen=%d err=%v, want %v", tcp, res.ID, len(res.RouterInfo), err, h.ID())
	}
	if err := validateProbedRouterInfo(res.RouterInfo, tcp, res.RemoteIP, true); err != nil {
		t.Fatalf("validateProbedRouterInfo(loopback allowed): %v", err)
	}
	if err := validateProbedRouterInfo(res.RouterInfo, tcp, res.RemoteIP, false); err == nil {
		t.Fatal("validateProbedRouterInfo accepted loopback RouterInfo when allowLoopback=false")
	}
	if err := validateProbedRouterInfo(res.RouterInfo, "203.0.113.10:4243", netip.MustParseAddr("203.0.113.10"), true); err == nil {
		t.Fatal("validateProbedRouterInfo accepted mismatched public IP against loopback RouterInfo")
	}
	// A TLS 1.3 client without ALPN "mako-probe/1" must receive zero payload bytes.
	rawConn, err := tls.Dial("tcp", tcp, &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // test verifying probe ALPN rejection
		MinVersion:         tls.VersionTLS13,
		NextProtos:         []string{"h2"},
	})
	if err == nil {
		_ = rawConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		body, _ := io.ReadAll(rawConn)
		_ = rawConn.Close()
		if len(body) != 0 {
			t.Fatalf("probe server leaked %d bytes without matching ALPN: %q", len(body), body)
		}
	}
	// A TLS 1.3 client with NextProtos: nil completes the TLS handshake with no
	// negotiated ALPN; probeServer must still write 0 bytes and close cleanly.
	noALPNConn, err := tls.Dial("tcp", tcp, &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // test verifying probe empty-ALPN rejection
		MinVersion:         tls.VersionTLS13,
		NextProtos:         nil,
	})
	if err != nil {
		t.Fatalf("TLS handshake with NextProtos=nil failed: %v", err)
	}
	_ = noALPNConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	noALPNBody, err := io.ReadAll(noALPNConn)
	_ = noALPNConn.Close()
	if err != nil {
		t.Fatalf("read after NextProtos=nil handshake: %v", err)
	}
	if len(noALPNBody) != 0 {
		t.Fatalf("probe server wrote %d bytes for NextProtos=nil: %q", len(noALPNBody), noALPNBody)
	}
}

// A pairing code's link reads back as it was made, its addresses those
// another device reaches, IPv4 first; overlay-only pairing links without
// local addresses also parse cleanly.
func TestPairingLink(t *testing.T) {
	t.Parallel()
	id := newHost(t).ID().String()
	p := Pairing{ID: id, Name: "my mac", Token: NewPairToken(), Addrs: []string{
		"127.0.0.1:4243",
		"[fe80::1]:4243",
		"[2001:db8::1]:4243",
		"192.168.0.7:4243",
	}}
	got, err := ParsePairing(p.Link())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"192.168.0.7:4243", "[2001:db8::1]:4243"}
	if got.ID != p.ID || got.Name != p.Name || got.Token != p.Token || !slices.Equal(got.Addrs, want) {
		t.Fatalf("read back %+v from %s", got, p.Link())
	}
	// Overlay-only pairing code (no &a= hints) must parse cleanly.
	overlayOnly := Pairing{ID: id, Name: "mobile", Token: NewPairToken()}
	gotOverlay, err := ParsePairing(overlayOnly.Link())
	if err != nil || gotOverlay.ID != id || len(gotOverlay.Addrs) != 0 {
		t.Fatalf("overlay-only pairing parse: %+v err=%v", gotOverlay, err)
	}
	for _, bad := range []string{"", "https://pair?id=x", "mako://pair?n=x&t=y&a=1.2.3.4:1", "mako://pair?id=notab32&t=y"} {
		if _, err := ParsePairing(bad); err == nil {
			t.Errorf("%q read as a pairing code", bad)
		}
	}
}

// An introduction that ends after its link went leaves nothing behind, and
// on the next link a later introduction clears an earlier failure.
func TestATrustStateGoesWithItsLink(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	tr := h.trust
	p := newHost(t).ID()

	tr.mu.Lock()
	old := tr.state(p, nil)
	tr.mu.Unlock()
	tr.forget(p, nil)
	select {
	case <-old.done:
	default:
		t.Fatal("an introduction of a link gone still pending")
	}
	tr.settle(p, nil, old, 0, errors.New("stream reset"))
	tr.settle(p, nil, old, 0, nil)
	tr.mu.Lock()
	left := tr.peers[p] != nil
	tr.mu.Unlock()
	if left {
		t.Fatal("an introduction of a link gone left a state behind")
	}

	// On a disconnected peer (no active control session), settle(errGone) must
	// not leave a poisoned state behind in tr.peers.
	tr.mu.Lock()
	orphan := tr.state(p, nil)
	tr.mu.Unlock()
	tr.settle(p, nil, orphan, 0, errGone)
	tr.mu.Lock()
	left = tr.peers[p] != nil
	tr.mu.Unlock()
	if left {
		t.Fatal("settle(errGone) without an active control session poisoned tr.peers")
	}

	// A failed introduction closes the failing control session and drops its
	// trust state; on the next live control session, a later introduction
	// succeeds cleanly.
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	live := &ctrlSession{remote: p, conn: c1, closed: make(chan struct{})}
	h.ctrlMu.Lock()
	h.ctrlPeers[p] = live
	h.ctrlMu.Unlock()
	defer func() {
		h.ctrlMu.Lock()
		delete(h.ctrlPeers, p)
		h.ctrlMu.Unlock()
	}()

	st := tr.bindSession(p, live)
	tr.mu.Lock()
	st.peer = Peer{ID: p, Trusts: true}
	tr.mu.Unlock()
	tr.settle(p, live, st, 0, errors.New("timed out"))
	if tr.trusts(p) {
		t.Fatal("trusted after a failed introduction")
	}
	if !live.isClosed() || h.getControl(p) != nil {
		t.Fatal("failed introduction did not close failing control session")
	}

	c3, c4 := net.Pipe()
	defer c3.Close()
	defer c4.Close()
	live2 := &ctrlSession{remote: p, conn: c3, closed: make(chan struct{})}
	h.ctrlMu.Lock()
	h.ctrlPeers[p] = live2
	h.ctrlMu.Unlock()
	st2 := tr.bindSession(p, live2)
	tr.mu.Lock()
	st2.peer = Peer{ID: p, Trusts: true}
	tr.mu.Unlock()
	tr.settle(p, live2, st2, 0, nil)
	if !tr.trusts(p) {
		t.Fatal("a later introduction on the next link did not clear the failure")
	}
}

func TestReconsiderDuringInFlightIntroduction(t *testing.T) {
	t.Parallel()
	a := newHost(t)
	b := newHost(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := b.Ensure(ctx, a.ID().String(), a.Addrs()); err != nil {
		t.Fatal(err)
	}
	if err := a.Keys().Add(b.Key(), "b"); err != nil {
		t.Fatal(err)
	}
	a.Reconsider()
	if err := b.Keys().Add(a.Key(), "a"); err != nil {
		t.Fatal(err)
	}
	b.Reconsider()

	deadline := time.Now().Add(5 * time.Second)
	for {
		pa, oka := a.Peer(b.ID().String())
		pb, okb := b.Peer(a.ID().String())
		if oka && okb && pa.Trusts && pa.TrustedBy && pb.Trusts && pb.TrustedBy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("mutual trust never settled: a->b=(%v,%+v) b->a=(%v,%+v)", oka, pa, okb, pb)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStaleVerdictDoesNotOverwriteNewerGeneration(t *testing.T) {
	t.Parallel()
	tr := newHost(t).trust
	p := newHost(t).ID()

	tr.mu.Lock()
	st := tr.state(p, nil)
	tr.mu.Unlock()

	tr.applyExchange(p, nil, st, 0, 1, 0, Peer{ID: p, Node: "srv", Name: "server", Trusts: false, TrustedBy: true})
	tr.applyExchange(p, nil, st, 0, 0, 0, Peer{ID: p, Node: "srv", Name: "server", Trusts: false, TrustedBy: false})
	tr.settle(p, nil, st, 0, nil)
	got, ok := tr.get(p)
	if !ok || !got.TrustedBy {
		t.Fatalf("stale remote verdict overwrote newer generation: %+v %v", got, ok)
	}

	tr.updateLocal(p, st, 2, true)
	tr.updateLocal(p, st, 1, false)
	tr.applyExchange(p, nil, st, 1, 2, 0, Peer{ID: p, Node: "srv", Name: "server", Trusts: false, TrustedBy: false})
	got, ok = tr.get(p)
	if !ok || !got.Trusts || got.TrustedBy {
		t.Fatalf("independent local/remote generations not preserved: %+v %v", got, ok)
	}
}

type closeableSigner struct {
	ssh.Signer
	closes atomic.Int32
}

func (c *closeableSigner) Close() error {
	c.closes.Add(1)
	return nil
}

func TestHostCloseClosesOwnerOnce(t *testing.T) {
	t.Parallel()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	base, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	owner := &closeableSigner{Signer: base}
	h, err := New(context.Background(), Config{
		Dir:     t.TempDir(),
		Host:    "127.0.0.1",
		NoNAT:   true,
		LANOnly: true,
		Node:    "n",
		Name:    "n",
		Owner:   owner,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if got := owner.closes.Load(); got != 1 {
		t.Fatalf("owner.Close() called %d times, want 1", got)
	}
}

func TestLightParticipationTransitLimits(t *testing.T) {
	t.Parallel()
	ident, err := ivnp.GenerateIdentity()
	if err != nil {
		t.Fatalf("GenerateIdentity: %v", err)
	}

	tests := []struct {
		name          string
		participation string
		mobile        bool
		wantPart      ivnp.Participation
		wantLimits    ivnp.TransitLimits
	}{
		{
			name:          "desktop_light",
			participation: "light",
			wantPart:      ivnp.ParticipationLight,
			wantLimits: ivnp.TransitLimits{
				MaxTunnels:         lightMaxTransitTunnels,
				MaxBandwidthBytesS: lightMaxTransitBandwidthBytesS,
			},
		},
		{
			name:          "desktop_warm",
			participation: "warm",
			wantPart:      ivnp.ParticipationWarm,
		},
		{
			name:          "desktop_contributor",
			participation: "contributor",
			wantPart:      ivnp.ParticipationContributor,
		},
		{
			name:          "desktop_off",
			participation: "off",
			wantPart:      ivnp.ParticipationOnDemand,
		},
		{
			name:          "mobile_ignores_light",
			participation: "light",
			mobile:        true,
			wantPart:      ivnp.ParticipationClient,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := &Host{
				log: slog.New(slog.NewTextHandler(io.Discard, nil)),
				cfg: Config{
					Dir:            t.TempDir(),
					LAN:            false,
					I2PFallback:    true,
					ExplicitListen: !tc.mobile,
					Host:           "127.0.0.1",
					Port:           0,
					Participation:  tc.participation,
					Mobile:         tc.mobile,
					NoNAT:          true,
				},
			}
			var cleanups []func()
			t.Cleanup(func() {
				for _, fn := range cleanups {
					fn()
				}
			})
			rCfg, _, err := h.buildRouterAndDestConfig(ident, &cleanups)
			if err != nil {
				t.Fatalf("buildRouterAndDestConfig: %v", err)
			}
			wantI2PPart := ivnp.ParticipationOnDemand
			if tc.mobile {
				wantI2PPart = ivnp.ParticipationClient
			}
			seen := 0
			for _, nc := range rCfg.Networks {
				switch nc.Name {
				case ivnp.NetworkNameIVNP:
					seen++
					if nc.Participation != tc.wantPart {
						t.Errorf("%s Participation = %v, want %v", nc.Name, nc.Participation, tc.wantPart)
					}
					if nc.TransitLimits != tc.wantLimits {
						t.Errorf("%s TransitLimits = %+v, want %+v", nc.Name, nc.TransitLimits, tc.wantLimits)
					}
				case ivnp.NetworkNamePublicI2P:
					seen++
					if nc.Participation != wantI2PPart {
						t.Errorf("%s Participation = %v, want %v", nc.Name, nc.Participation, wantI2PPart)
					}
					if nc.TransitLimits != (ivnp.TransitLimits{}) {
						t.Errorf("%s TransitLimits = %+v, want zero", nc.Name, nc.TransitLimits)
					}
				}
			}
			if seen != 2 {
				t.Fatalf("checked %d overlay networks, want 2", seen)
			}
		})
	}
}

// Closing the control stream must immediately cut active inbound /mako/3
// request streams so a peer cannot keep streams alive after dropping control.
func TestControlCloseCutsActiveInboundStreams(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	server, laptop := newHost(t), newHost(t)
	echo(server)
	letIn(t, server, laptop)

	s, err := laptop.Open(ctx, server.ID().String(), server.Addrs())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	buf := make([]byte, 4)
	if _, err := s.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(s, buf); err != nil {
		t.Fatal(err)
	}

	// Laptop abruptly closes its control stream; server must tear down laptop's
	// active inbound /mako/3 stream too.
	if sess := laptop.getControl(server.ID()); sess != nil {
		sess.close()
	} else {
		t.Fatal("laptop has no active control session to server")
	}

	_ = s.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := s.Read(buf); !errors.Is(err, ErrReset) {
		t.Fatalf("stream after control close read %v, want ErrReset", err)
	}
}

func TestStalledLANStreamFallsBackBeforeRequestDeadline(t *testing.T) {
	t.Parallel()
	a, b := newHost(t), newHost(t)
	letIn(t, b, a)
	echo(b)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := a.Ensure(ctx, b.id.String(), b.Addrs()); err != nil {
		t.Fatal(err)
	}
	// Only the fresh request stream stalls. The existing LAN control
	// session remains healthy and the regular dial should still work.
	stalled := false
	a.dialLegsFunc = func(local context.Context, target PeerID, legs []ivnp.DialLeg, addr string) (net.Conn, error) {
		if target != b.id || len(legs) != 1 || legs[0].Network != lanNetworkName {
			t.Fatalf("unexpected preferred route to %s: %+v", target, legs)
		}
		stalled = true
		<-local.Done()
		return nil, local.Err()
	}
	if err := roundTrip(ctx, a, b, nil); err != nil {
		t.Fatal(err)
	}
	if !stalled {
		t.Fatal("did not try the live control path")
	}
}

func TestInboundHandshakeCompletesPendingDial(t *testing.T) {
	t.Parallel()
	a, b := newHost(t), newHost(t)
	if a.id > b.id {
		a, b = b, a
	}
	letIn(t, b, a)
	echo(b)

	// The smaller ID normally keeps dialing to break a simultaneous tie.
	// Simulate a stuck transport while a real LAN connection arrives from b.
	dialCtx, cancelDial := context.WithCancel(t.Context())
	defer cancelDial()
	attempt := &ctrlDialAttempt{done: make(chan struct{}), cancel: cancelDial}
	a.ctrlMu.Lock()
	a.ctrlDialing[b.id] = attempt
	a.ctrlMu.Unlock()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- a.Ensure(ctx, b.id.String(), nil) }()
	waitFor(t, "outbound waiter", func() bool {
		a.ctrlMu.Lock()
		defer a.ctrlMu.Unlock()
		return attempt.waiters == 1
	})
	if err := b.Ensure(ctx, a.id.String(), a.Addrs()); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatalf("Ensure after inbound handshake: %v", err)
	}
	select {
	case <-dialCtx.Done():
	case <-ctx.Done():
		t.Fatal("outbound dial still running")
	}
	if err := roundTrip(ctx, a, b, nil); err != nil {
		t.Fatal(err)
	}
}

// A peer accepting the preferred dial retires its own session in favor of it,
// even when that session settled first, so the dial must still complete.
func TestPreferredDialOutlivesSettledInbound(t *testing.T) {
	t.Parallel()
	a, b := newHost(t), newHost(t)
	if a.id > b.id {
		a, b = b, a
	}
	letIn(t, a, b)
	letIn(t, b, a)
	echo(b)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dialCtx, cancelDial := context.WithCancel(t.Context())
	defer cancelDial()
	attempt := &ctrlDialAttempt{done: make(chan struct{}), cancel: cancelDial}
	a.ctrlMu.Lock()
	a.ctrlDialing[b.id] = attempt
	a.ctrlMu.Unlock()

	if err := b.Ensure(ctx, a.id.String(), a.Addrs()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-attempt.done:
	case <-ctx.Done():
		t.Fatal("inbound session did not release the dial's callers")
	}
	inbound := attempt.sess

	// b retires the inbound session before a has installed the preferred one.
	// A stream b opens in between must wait for it, not be reset.
	b.ctrlMu.Lock()
	retiring := b.ctrlPeers[a.id]
	b.ctrlMu.Unlock()
	echo(a)
	b.sessionWG.Add(1)
	b.retireSession(retiring)
	waitFor(t, "a to see the inbound session retired", inbound.isClosed)
	between, err := b.dest.DialStream(ctx, net.JoinHostPort(a.id.String(), strconv.Itoa(portMako)))
	if err != nil {
		t.Fatal(err)
	}
	defer between.Close()
	if _, err := between.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}

	// inboundReady decides on the cancellation just after releasing callers.
	select {
	case <-dialCtx.Done():
		t.Fatal("preferred dial canceled as soon as the inbound session settled")
	case <-time.After(100 * time.Millisecond):
	}
	conn, err := a.dest.DialStream(dialCtx, net.JoinHostPort(b.id.String(), strconv.Itoa(portControl)))
	if err != nil {
		t.Fatalf("preferred dial: %v", err)
	}
	preferred, err := a.installControl(b.id, conn, true)
	if err != nil {
		t.Fatal(err)
	}
	if preferred == inbound {
		t.Fatal("the inbound session won the tie-break")
	}
	if err := roundTrip(ctx, a, b, nil); err != nil {
		t.Fatalf("round trip over the preferred session: %v", err)
	}
	_ = between.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadFull(between, make([]byte, 4)); err != nil {
		t.Fatalf("stream opened between the two sessions: %v", err)
	}
}

// Simultaneous outbound dials between two mutually trusted peers resolve
// cleanly onto a single winning control session and serve request streams.
func TestSimultaneousDialTieBreaking(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, b := newHost(t), newHost(t)
	echo(a)
	echo(b)
	letIn(t, a, b)
	letIn(t, b, a)

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs <- a.Ensure(ctx, b.ID().String(), b.Addrs())
	}()
	go func() {
		defer wg.Done()
		errs <- b.Ensure(ctx, a.ID().String(), a.Addrs())
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("simultaneous Ensure: %v", err)
		}
	}
	if err := roundTrip(ctx, a, b, b.Addrs()); err != nil {
		t.Fatalf("a to b after simultaneous dial: %v", err)
	}
	if err := roundTrip(ctx, b, a, a.Addrs()); err != nil {
		t.Fatalf("b to a after simultaneous dial: %v", err)
	}
}

// Explicit IPv6 wildcard listen must not assign IPv4 advertised addresses or
// hijack VTLS FallbackAddr on a public explicit listen; mobile clients must
// stay outbound-only with bounded transport session caps.
func TestMobileAndExplicitListenRouterConfig(t *testing.T) {
	t.Parallel()
	ident, err := ivnp.GenerateIdentity()
	if err != nil {
		t.Fatalf("GenerateIdentity: %v", err)
	}

	t.Run("explicit_ipv6_wildcard_preserves_vtls_camouflage", func(t *testing.T) {
		h := &Host{
			log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			cfg: Config{
				Dir:            t.TempDir(),
				LAN:            true,
				ExplicitListen: true,
				Host:           "::",
				Port:           4243,
				Participation:  "light",
				NoNAT:          true,
			},
		}
		var cleanups []func()
		t.Cleanup(func() {
			for _, fn := range cleanups {
				fn()
			}
		})
		rCfg, _, err := h.buildRouterAndDestConfig(ident, &cleanups)
		if err != nil {
			t.Fatalf("buildRouterAndDestConfig: %v", err)
		}
		for _, nc := range rCfg.Networks {
			if nc.Name != lanNetworkName {
				continue
			}
			if nc.NTCP2.Advertised.IsValid() && nc.NTCP2.Advertised.Addr().Is4() {
				t.Fatalf("IPv6 wildcard bind assigned IPv4 advertised addr %s", nc.NTCP2.Advertised)
			}
			if nc.VTLS.FallbackAddr != "" {
				t.Fatalf("explicit public listen overrode VTLS FallbackAddr=%q", nc.VTLS.FallbackAddr)
			}
		}
	})

	t.Run("mobile_caps_sessions_and_outbound_only", func(t *testing.T) {
		h := &Host{
			log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			cfg: Config{
				Dir:         t.TempDir(),
				LAN:         true,
				I2PFallback: true,
				Mobile:      true,
				NoNAT:       true,
			},
		}
		var cleanups []func()
		t.Cleanup(func() {
			for _, fn := range cleanups {
				fn()
			}
		})
		rCfg, _, err := h.buildRouterAndDestConfig(ident, &cleanups)
		if err != nil {
			t.Fatalf("buildRouterAndDestConfig: %v", err)
		}
		for _, nc := range rCfg.Networks {
			if nc.Name != ivnp.NetworkNameIVNP && nc.Name != "i2p" {
				continue
			}
			if !nc.NTCP2.OutboundOnly || nc.NTCP2.MaxSessions != 16 {
				t.Errorf("%s NTCP2 OutboundOnly=%v MaxSessions=%d, want true / 16", nc.Name, nc.NTCP2.OutboundOnly, nc.NTCP2.MaxSessions)
			}
			if !nc.SSU2.OutboundOnly || nc.SSU2.MaxSessions != 16 {
				t.Errorf("%s SSU2 OutboundOnly=%v MaxSessions=%d, want true / 16", nc.Name, nc.SSU2.OutboundOnly, nc.SSU2.MaxSessions)
			}
		}
	})

	t.Run("desktop_caps_sessions_where_it_takes_a_light_part", func(t *testing.T) {
		for _, tc := range []struct {
			participation string
			ivnpCap       int // 0: ivnp's own, more than a light part's
		}{
			{"light", lightMaxSessions},
			{"off", lightMaxSessions},
			{"contributor", 0},
		} {
			h := &Host{
				log: slog.New(slog.NewTextHandler(io.Discard, nil)),
				cfg: Config{
					Dir:           t.TempDir(),
					LAN:           true,
					I2PFallback:   true,
					Participation: tc.participation,
					NoNAT:         true,
				},
			}
			var cleanups []func()
			rCfg, _, err := h.buildRouterAndDestConfig(ident, &cleanups)
			for _, fn := range cleanups {
				fn()
			}
			if err != nil {
				t.Fatalf("%s: buildRouterAndDestConfig: %v", tc.participation, err)
			}
			seen := 0
			for _, nc := range rCfg.Networks {
				want := 0
				switch nc.Name {
				case ivnp.NetworkNameIVNP:
					want = tc.ivnpCap
				case ivnp.NetworkNamePublicI2P:
					want = lightMaxSessions // a fallback only, whatever the part taken
				default:
					continue
				}
				seen++
				for name, tr := range map[string]ivnp.TransportConfig{"NTCP2": nc.NTCP2, "SSU2": nc.SSU2, "VTLS": nc.VTLS.TransportConfig, "VQUIC": nc.VQUIC.TransportConfig} {
					switch {
					case !tr.Enabled:
					case want == 0 && tr.MaxSessions <= lightMaxSessions:
						t.Errorf("%s: %s %s MaxSessions=%d, want ivnp's own", tc.participation, nc.Name, name, tr.MaxSessions)
					case want != 0 && tr.MaxSessions != want:
						t.Errorf("%s: %s %s MaxSessions=%d, want %d", tc.participation, nc.Name, name, tr.MaxSessions, want)
					}
				}
			}
			if seen != 2 {
				t.Fatalf("%s: %d of ivnp_net and i2p built", tc.participation, seen)
			}
		}
	})

	t.Run("mobile_relayed_only_enforces_one_hop_both_ways", func(t *testing.T) {
		h := &Host{
			log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			cfg: Config{
				Dir:         t.TempDir(),
				LAN:         true,
				I2PFallback: true,
				Mobile:      true,
				RelayedOnly: true,
				NoNAT:       true,
			},
		}
		var cleanups []func()
		t.Cleanup(func() {
			for _, fn := range cleanups {
				fn()
			}
		})
		_, destOpts, err := h.buildRouterAndDestConfig(ident, &cleanups)
		if err != nil {
			t.Fatalf("buildRouterAndDestConfig: %v", err)
		}
		dCfg := ivnp.DefaultDestinationConfig(destOpts...)
		if len(dCfg.MigrationDomains) != 0 {
			t.Fatalf("RelayedOnly must not configure MigrationDomains, got %+v", dCfg.MigrationDomains)
		}
		netPool, ok := dCfg.NetworkTunnels[ivnp.NetworkNameIVNP]
		if !ok {
			t.Fatalf("missing NetworkTunnels[%s]", ivnp.NetworkNameIVNP)
		}
		if netPool.Inbound.Hops != 1 || netPool.Outbound.Hops != 1 || netPool.Outbound.ZeroHop {
			t.Fatalf("Mobile+RelayedOnly hops = in:%d out:%d zeroHop:%v, want 1/1/false",
				netPool.Inbound.Hops, netPool.Outbound.Hops, netPool.Outbound.ZeroHop)
		}
		if netPool.Inbound.Count != 1 || netPool.Outbound.Count != 1 {
			t.Fatalf("Mobile+RelayedOnly tunnel counts = in:%d out:%d, want 1/1",
				netPool.Inbound.Count, netPool.Outbound.Count)
		}
		if netPool.Path.Mode != ivnp.PathRelayed {
			t.Fatalf("Mobile+RelayedOnly path mode = %v, want %v", netPool.Path.Mode, ivnp.PathRelayed)
		}
	})
}

// Flooding pending trust intros past maxPendingTrust or sending an oversized
// control frame must disconnect the peer immediately.
func TestControlFloodAndOversizedFrameRejected(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	server, attacker := newHost(t), newHost(t)
	attacker.importPeerHints(ctx, server.ID(), server.Addrs())

	t.Run("pending_trust_flood_disconnects", func(t *testing.T) {
		conn, err := attacker.dest.DialStream(ctx, net.JoinHostPort(server.ID().String(), strconv.Itoa(portControl)))
		if err != nil {
			t.Fatalf("dial control: %v", err)
		}
		defer conn.Close()
		for seq := uint64(1); seq <= maxPendingTrust+4; seq++ {
			raw, _ := marshalJSONFrame(trustIntroMsg{Seq: seq, Intro: intro{Node: "evil", Name: "evil"}})
			_ = writeFrame(conn, frameTrustIntro, raw)
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 256)
		for {
			if _, err := conn.Read(buf); err != nil {
				break
			}
		}
		waitFor(t, "server to drop flooding control peer", func() bool {
			return !server.Connected(attacker.ID().String())
		})
	})

	t.Run("oversized_control_frame_disconnects", func(t *testing.T) {
		conn, err := attacker.dest.DialStream(ctx, net.JoinHostPort(server.ID().String(), strconv.Itoa(portControl)))
		if err != nil {
			t.Fatalf("dial control: %v", err)
		}
		defer conn.Close()
		big := bytes.Repeat([]byte("a"), maxControlMessage+64)
		_ = writeFrame(conn, frameTrustIntro, big)
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 64)
		if _, err := conn.Read(buf); err == nil {
			t.Fatal("server kept control stream open after oversized frame")
		}
	})
}

// Revoking a peer between frameTrustReply and frameTrustFinal must never admit
// the peer onto portMako (/mako/3) even momentarily.
func TestRevokeDuringInFlightInboundHandshakeBlocks4243(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	server, laptop := newHost(t), newHost(t)
	echo(server)
	letIn(t, server, laptop)
	laptop.importPeerHints(ctx, server.ID(), server.Addrs())

	conn, err := laptop.dest.DialStream(ctx, net.JoinHostPort(server.ID().String(), strconv.Itoa(portControl)))
	if err != nil {
		t.Fatalf("dial control: %v", err)
	}
	defer conn.Close()

	introBytes, _ := marshalJSONFrame(trustIntroMsg{Seq: 1, Intro: intro{Node: "l", Name: "laptop"}})
	if err := writeFrame(conn, frameTrustIntro, introBytes); err != nil {
		t.Fatalf("write intro: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	kind, payload, err := readFrame(conn)
	if err != nil || kind != frameTrustReply {
		t.Fatalf("read reply: kind=%d err=%v", kind, err)
	}
	var reply trustReplyMsg
	if err := json.Unmarshal(payload, &reply); err != nil || !reply.Verdict.Trusts {
		t.Fatalf("unexpected reply: %+v err=%v", reply, err)
	}

	// Revoke laptop BEFORE sending frameTrustFinal.
	if _, err := server.Keys().Remove(ssh.FingerprintSHA256(laptop.Key())); err != nil {
		t.Fatal(err)
	}
	server.Reconsider()

	finalBytes, _ := marshalJSONFrame(trustFinalMsg{Seq: 1, Verdict: verdict{Trusts: true, Gen: 1}})
	if err := writeFrame(conn, frameTrustFinal, finalBytes); err != nil {
		t.Fatalf("write final: %v", err)
	}

	// Wait until server settles laptop's state, then verify portMako is rejected.
	waitFor(t, "server to settle revoked peer", func() bool {
		_, ok := server.Peer(laptop.ID().String())
		return ok
	})
	if server.trust.trusts(laptop.ID()) {
		t.Fatal("server admitted revoked peer after mid-handshake Reconsider")
	}

	makoConn, err := laptop.dest.DialStream(ctx, net.JoinHostPort(server.ID().String(), strconv.Itoa(portMako)))
	if err == nil {
		defer makoConn.Close()
		_ = makoConn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _ = makoConn.Write([]byte("ping"))
		buf := make([]byte, 4)
		if _, err := makoConn.Read(buf); !errors.Is(err, ErrReset) {
			t.Fatalf("revoked peer portMako read = %v, want ErrReset", err)
		}
	}
}

// LANOnly test hosts allow loopback and omit the production admission hook.
// Exercise IVNP's actual import callback on an outbound-only client instead.
func TestLANProbeAdmission(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	addr := netip.MustParseAddrPort("192.168.1.10:4243")
	server, err := ivnp.NewRouter(ctx, ivnp.NewRouterConfig(ivnp.NewDirectNetwork(
		lanNetworkName, lanNetworkID, ivnp.WithDisableReseed(),
		ivnp.WithListen(netip.MustParseAddrPort("127.0.0.1:0")),
		ivnp.WithAdvertise(addr), ivnp.WithSharedPort(),
	)))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	raw, err := server.ExportLocalRouterInfo(lanNetworkName)
	if err != nil {
		t.Fatal(err)
	}

	h := &Host{lanEnabled: true}
	client, err := ivnp.NewRouter(ctx, ivnp.NewRouterConfig(ivnp.NewDirectNetwork(
		lanNetworkName, lanNetworkID, ivnp.WithDisableReseed(), ivnp.WithOutboundOnly(),
		ivnp.WithParticipation(ivnp.ParticipationClient), ivnp.WithPeerAdmission(h.lanPeerAdmission),
	)))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	h.routerPtr.Store(client)
	if err := h.ImportLANRouterInfoFrom(ctx, raw, addr.String(), netip.MustParseAddr("192.168.1.11")); err == nil {
		t.Fatal("accepted an address different from the probe socket")
	}
	if err := h.ImportLANRouterInfoFrom(ctx, raw, addr.String(), addr.Addr()); err != nil {
		t.Fatalf("valid signed LAN probe rejected during IVNP import: %v", err)
	}
	// The successful probe grants no standing exemption to addressless imports.
	if _, err := client.ImportRouterInfo(ctx, lanNetworkName, raw); !errors.Is(err, ivnp.ErrPeerDenied) {
		t.Fatalf("unscoped import: got %v, want ErrPeerDenied", err)
	}
}

// ImportLANRouterInfo must refuse loopback RouterInfo when allowLoopback is false,
// even if the caller passes a 127.0.0.1 probedAddr hint.
func TestImportLANRouterInfoRejectsLoopbackWhenDisallowed(t *testing.T) {
	t.Parallel()
	peer := newHost(t)
	res, err := ProbeInfo(context.Background(), peer.HostPort())
	if err != nil || len(res.RouterInfo) == 0 {
		t.Fatalf("probe loopback peer: %v", err)
	}
	prod := newHost(t)
	prod.allowLoopback = false
	if err := prod.ImportLANRouterInfo(context.Background(), res.RouterInfo, peer.HostPort()); err == nil {
		t.Fatal("ImportLANRouterInfo accepted loopback RouterInfo when allowLoopback=false")
	}
}

// Sending a >1 MiB NodeState over portState from a trusted peer succeeds without tearing down portControl.
func TestLargeStatePushDoesNotDropControlLink(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, b := newHost(t), newHost(t)
	got := make(chan []byte, 1)
	a.HandleState(func(from Peer, data []byte) { got <- data })
	letIn(t, a, b)
	letIn(t, b, a)
	if err := b.Ensure(ctx, a.ID().String(), a.Addrs()); err != nil {
		t.Fatal(err)
	}
	large := bytes.Repeat([]byte("S"), (1<<20)+(256<<10))
	if err := b.SendState(ctx, a.ID(), meshstate.New(large)); err != nil {
		t.Fatalf("SendState(1.25 MiB): %v", err)
	}
	select {
	case recv := <-got:
		if !bytes.Equal(recv, large) {
			t.Fatalf("received %d bytes, want %d", len(recv), len(large))
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for large state")
	}
	if !b.Connected(a.ID().String()) || !a.Connected(b.ID().String()) {
		t.Fatal("control link dropped after large state push")
	}
}

func TestParsePeerSpec(t *testing.T) {
	t.Parallel()
	id := newHost(t).ID()
	if gotID, gotHint, ok := ParsePeerSpec(id.String()); !ok || gotID != id || gotHint != "" {
		t.Fatalf("plain b32 = (%q, %q, %v)", gotID, gotHint, ok)
	}
	if gotID, gotHint, ok := ParsePeerSpec(id.String() + "@192.168.1.5:4243"); !ok || gotID != id || gotHint != "192.168.1.5:4243" {
		t.Fatalf("b32@ipv4 = (%q, %q, %v)", gotID, gotHint, ok)
	}
	if gotID, gotHint, ok := ParsePeerSpec(id.String() + "@[fd00::1]:4243"); !ok || gotID != id || gotHint != "[fd00::1]:4243" {
		t.Fatalf("b32@ipv6 = (%q, %q, %v)", gotID, gotHint, ok)
	}
	if _, _, ok := ParsePeerSpec("not-a-peer@192.168.1.5:4243"); ok {
		t.Fatal("accepted invalid peer ID")
	}
}

type dummyAddr string

func (d dummyAddr) Network() string { return "tcp" }
func (d dummyAddr) String() string  { return string(d) }

// P0-1: A settled outbound control session and its active /mako/3 stream must
// stay alive past trustTimeout even while completely idle before keepalive fires,
// while an unsettled control session must still be closed at trustTimeout.
func TestOutboundControlSurvivesPastTrustTimeoutAndUnsettledDrops(t *testing.T) {
	origTrust := trustTimeout
	origKeepalive := controlKeepaliveInterval
	origRead := controlReadDeadline
	trustTimeout = 300 * time.Millisecond
	controlKeepaliveInterval = 600 * time.Millisecond
	controlReadDeadline = 3 * controlKeepaliveInterval
	t.Cleanup(func() {
		trustTimeout = origTrust
		controlKeepaliveInterval = origKeepalive
		controlReadDeadline = origRead
	})

	t.Run("settled_outbound_survives_idle_past_trust_timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		server, laptop := newHost(t), newHost(t)
		echo(server)
		letIn(t, server, laptop)

		s, err := laptop.Open(ctx, server.ID().String(), server.Addrs())
		if err != nil {
			t.Fatalf("laptop.Open: %v", err)
		}
		defer s.Close()

		ping := func(label string) {
			t.Helper()
			_ = s.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := s.Write([]byte("ping")); err != nil {
				t.Fatalf("%s write: %v", label, err)
			}
			buf := make([]byte, 4)
			if _, err := io.ReadFull(s, buf); err != nil {
				t.Fatalf("%s read: %v", label, err)
			}
			if string(buf) != "ping" {
				t.Fatalf("%s got %q, want ping", label, buf)
			}
		}

		ping("initial")

		// Idle strictly past trustTimeout (300ms) and before controlKeepaliveInterval (600ms).
		time.Sleep(trustTimeout + 200*time.Millisecond)
		if !laptop.Connected(server.ID().String()) || !server.Connected(laptop.ID().String()) {
			t.Fatal("settled outbound control session dropped after trustTimeout")
		}
		ping("after_trust_timeout")

		// Also survive across keepalive ticks.
		time.Sleep(controlKeepaliveInterval + 150*time.Millisecond)
		if !laptop.Connected(server.ID().String()) || !server.Connected(laptop.ID().String()) {
			t.Fatal("settled outbound control session dropped across keepalive")
		}
		ping("after_keepalive")
	})

	t.Run("unsettled_inbound_closes_at_trust_timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		server, silent := newHost(t), newHost(t)
		silent.importPeerHints(ctx, server.ID(), server.Addrs())

		conn, err := silent.dest.DialStream(ctx, net.JoinHostPort(server.ID().String(), strconv.Itoa(portControl)))
		if err != nil {
			t.Fatalf("dial control: %v", err)
		}
		defer conn.Close()

		waitFor(t, "server to accept silent control peer", func() bool {
			return server.Connected(silent.ID().String())
		})

		start := time.Now()
		_ = conn.SetReadDeadline(time.Now().Add(controlReadDeadline))
		buf := make([]byte, 16)
		if _, err := conn.Read(buf); err == nil {
			t.Fatal("server kept unsettled control session open")
		}
		elapsed := time.Since(start)
		if elapsed > controlReadDeadline-200*time.Millisecond {
			t.Fatalf("unsettled session closed too late (%v), expected near trustTimeout (%v)", elapsed, trustTimeout)
		}
		waitFor(t, "server to remove timed-out unsettled session", func() bool {
			return !server.Connected(silent.ID().String())
		})
	})
}

// P0-2: portState must cap untrusted (!Trusts && TrustedBy) payloads at
// maxUntrustedStateBytes, avoid eager make([]byte, size) pre-allocation from a
// 12-byte header, and isolate stateSlots from handlerSem so stalled 4245 streams
// never starve frameAccessReq.
func TestStateStreamDosBoundedAndDoesNotStarveAccess(t *testing.T) {
	t.Run("untrusted_cap_and_no_eager_alloc", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		a, b := newHost(t), newHost(t)
		received := make(chan []byte, 4)
		a.HandleState(func(_ Peer, data []byte) { received <- data })

		// Only b trusts a: on a, b has !Trusts && TrustedBy.
		letIn(t, b, a)
		if err := b.Ensure(ctx, a.ID().String(), a.Addrs()); err != nil {
			t.Fatal(err)
		}

		// Sending header > maxUntrustedStateBytes (1 MiB) from an untrusted peer must be rejected.
		conn, err := b.dest.DialStream(ctx, net.JoinHostPort(a.ID().String(), strconv.Itoa(portState)))
		if err != nil {
			t.Fatalf("dial portState: %v", err)
		}
		var hdr [12]byte
		binary.BigEndian.PutUint64(hdr[0:8], 1)
		binary.BigEndian.PutUint32(hdr[8:12], maxUntrustedStateBytes+64)
		_, _ = conn.Write(hdr[:])
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		buf := make([]byte, 16)
		if _, err := conn.Read(buf); err == nil {
			_ = conn.Close()
			t.Fatal("server accepted oversized untrusted state header")
		}
		_ = conn.Close()

		// Now let a trust b so 8 MiB header is within limit, and send 8 headers
		// claiming 8 MiB followed immediately by EOF; progressive reading must
		// NOT eagerly allocate 8 * 8 MiB = 64 MiB.
		letIn(t, a, b)
		waitFor(t, "a to trust b", func() bool {
			p, ok := a.Peer(b.ID().String())
			return ok && p.Trusts
		})

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := uint64(2); i < 10; i++ {
			c, err := b.dest.DialStream(ctx, net.JoinHostPort(a.ID().String(), strconv.Itoa(portState)))
			if err != nil {
				t.Fatalf("dial portState %d: %v", i, err)
			}
			binary.BigEndian.PutUint64(hdr[0:8], i)
			binary.BigEndian.PutUint32(hdr[8:12], maxStateBytes)
			_, _ = c.Write(hdr[:])
			_ = c.Close()
		}
		waitFor(t, "a to drain truncated state streams", func() bool {
			a.inboundMu.Lock()
			n := len(a.stateConns[b.ID()])
			a.inboundMu.Unlock()
			return n == 0
		})
		runtime.ReadMemStats(&after)
		if delta := after.TotalAlloc - before.TotalAlloc; delta >= 32<<20 {
			t.Fatalf("truncated 8 MiB state headers allocated %d bytes (eager allocation regression)", delta)
		}
		select {
		case got := <-received:
			t.Fatalf("received unexpected truncated state of %d bytes", len(got))
		case <-time.After(150 * time.Millisecond):
		}
	})

	t.Run("stalled_state_streams_do_not_starve_access_req", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		a, b := newHost(t), newHost(t)
		asked := make(chan string, 1)
		a.HandleAccess(func(_ Peer, note, _ string) { asked <- note })
		letIn(t, b, a)
		if err := b.Ensure(ctx, a.ID().String(), a.Addrs()); err != nil {
			t.Fatal(err)
		}

		var stalled []net.Conn
		defer func() {
			for _, c := range stalled {
				_ = c.Close()
			}
		}()
		for i := range maxStateHandlersPerSession {
			c, err := b.dest.DialStream(ctx, net.JoinHostPort(a.ID().String(), strconv.Itoa(portState)))
			if err != nil {
				t.Fatalf("dial stalled portState %d: %v", i, err)
			}
			stalled = append(stalled, c)
			// Send partial 4-byte header so handleStateConn holds a slot waiting in io.ReadFull.
			if _, err := c.Write([]byte{0, 0, 0, 1}); err != nil {
				t.Fatalf("write partial hdr %d: %v", i, err)
			}
		}
		waitFor(t, "a to hold both state slots", func() bool {
			a.inboundMu.Lock()
			n := len(a.stateConns[b.ID()])
			a.inboundMu.Unlock()
			return n == maxStateHandlersPerSession
		})

		// A 3rd takes the slot of the oldest, which is reset: no more are held.
		extra, err := b.dest.DialStream(ctx, net.JoinHostPort(a.ID().String(), strconv.Itoa(portState)))
		if err != nil {
			t.Fatalf("dial 3rd portState: %v", err)
		}
		stalled = append(stalled, extra)
		_ = stalled[0].SetReadDeadline(time.Now().Add(3 * time.Second))
		var tmp [8]byte
		var timeout net.Error
		if _, err := stalled[0].Read(tmp[:]); err == nil || errors.As(err, &timeout) && timeout.Timeout() {
			t.Fatalf("the oldest stalled portState stream was not reset: %v", err)
		}
		waitFor(t, "a to hold no more than its slots", func() bool {
			a.inboundMu.Lock()
			defer a.inboundMu.Unlock()
			return len(a.stateConns[b.ID()]) == maxStateHandlersPerSession
		})

		// frameAccessReq uses handlerSem (separate from stateSlots) and must succeed immediately.
		reqCtx, reqCancel := context.WithTimeout(ctx, 3*time.Second)
		defer reqCancel()
		if _, err := b.RequestAccess(reqCtx, a.ID().String(), a.Addrs(), "unstarved", "tok"); err != nil {
			t.Fatalf("RequestAccess starved by stalled portState streams: %v", err)
		}
		select {
		case note := <-asked:
			if note != "unstarved" {
				t.Fatalf("access note = %q, want unstarved", note)
			}
		case <-reqCtx.Done():
			t.Fatal("access handler was not invoked")
		}
	})
}

// P0-3: Pre-authorized inbound peers must never be blocked by maxUnauthControlPeers,
// and idle settled-but-untrusted inbound sessions must be evicted oldest-first when
// the unauthenticated cap is reached.
func TestPreAuthorizedPeerBypassesUnauthControlCap(t *testing.T) {
	origCap := maxUnauthControlPeers
	maxUnauthControlPeers = 3
	t.Cleanup(func() { maxUnauthControlPeers = origCap })

	t.Run("preauthorized_connects_when_unsettled_slots_full", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		server, trusted := newHost(t), newHost(t)
		echo(server)
		letIn(t, server, trusted)

		var held []net.Conn
		defer func() {
			for _, c := range held {
				_ = c.Close()
			}
		}()
		strangers := make([]*Host, maxUnauthControlPeers)
		for i := 0; i < maxUnauthControlPeers; i++ {
			s := newHost(t)
			strangers[i] = s
			s.importPeerHints(ctx, server.ID(), server.Addrs())
			c, err := s.dest.DialStream(ctx, net.JoinHostPort(server.ID().String(), strconv.Itoa(portControl)))
			if err != nil {
				t.Fatalf("stranger %d dial: %v", i, err)
			}
			held = append(held, c)
			waitFor(t, "server to hold unsettled stranger", func() bool {
				return server.Connected(s.ID().String())
			})
		}

		// A 4th unauthenticated peer must be rejected while all slots hold active handshakes.
		extra := newHost(t)
		extra.importPeerHints(ctx, server.ID(), server.Addrs())
		extraConn, err := extra.dest.DialStream(ctx, net.JoinHostPort(server.ID().String(), strconv.Itoa(portControl)))
		if err == nil {
			_ = extraConn.SetReadDeadline(time.Now().Add(3 * time.Second))
			buf := make([]byte, 16)
			if _, rerr := extraConn.Read(buf); rerr == nil {
				_ = extraConn.Close()
				t.Fatal("server admitted unauthenticated peer beyond maxUnauthControlPeers")
			}
			_ = extraConn.Close()
		}

		// Pre-authorized peer (in server.Keys()) must still connect immediately.
		if err := roundTrip(ctx, trusted, server, server.Addrs()); err != nil {
			t.Fatalf("pre-authorized peer blocked by unauthenticated cap: %v", err)
		}
	})

	t.Run("idle_untrusted_evicted_oldest_first", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		server := newHost(t)

		strangers := make([]*Host, maxUnauthControlPeers)
		for i := 0; i < maxUnauthControlPeers; i++ {
			s := newHost(t)
			strangers[i] = s
			if err := s.Ensure(ctx, server.ID().String(), server.Addrs()); err != nil {
				t.Fatalf("stranger %d Ensure: %v", i, err)
			}
			waitFor(t, "server to settle stranger", func() bool {
				_, ok := server.Peer(s.ID().String())
				return ok
			})
			time.Sleep(10 * time.Millisecond)
		}

		newest := newHost(t)
		if err := newest.Ensure(ctx, server.ID().String(), server.Addrs()); err != nil {
			t.Fatalf("newest stranger Ensure failed instead of evicting oldest idle: %v", err)
		}
		if !server.Connected(newest.ID().String()) {
			t.Fatal("newest stranger not connected on server")
		}
		waitFor(t, "oldest idle untrusted peer to be evicted", func() bool {
			return !server.Connected(strangers[0].ID().String())
		})
	})
}

// P1-4: Verify mutex-protected latest-wins state slot ordering, Host-level
// monotonic stateSeq across reconnects, and immediate abort of active 4245
// streams on trust revocation and control session close.
func TestStateStreamLifecycleRevocationAndOrdering(t *testing.T) {
	t.Parallel()
	t.Run("latest_wins_slot_and_host_monotonic_seq", func(t *testing.T) {
		sess := &ctrlSession{stateNotify: make(chan struct{}, 1)}
		sess.enqueueState(stateEnvelope{seq: 5, data: []byte("five")})
		sess.enqueueState(stateEnvelope{seq: 3, data: []byte("three-stale")})
		sess.enqueueState(stateEnvelope{seq: 7, data: []byte("seven")})
		got, ok := sess.takePendingState()
		if !ok || got.seq != 7 || string(got.data) != "seven" {
			t.Fatalf("takePendingState = (%+v, %v), want seq=7 data=seven", got, ok)
		}
		if _, ok := sess.takePendingState(); ok {
			t.Fatal("expected empty pendingState after take")
		}

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		a, b := newHost(t), newHost(t)
		states := make(chan string, 4)
		a.HandleState(func(_ Peer, data []byte) { states <- string(data) })
		letIn(t, a, b)
		letIn(t, b, a)

		if err := b.Ensure(ctx, a.ID().String(), a.Addrs()); err != nil {
			t.Fatal(err)
		}
		if err := b.SendState(ctx, a.ID(), meshstate.New([]byte("s1"))); err != nil {
			t.Fatalf("SendState s1: %v", err)
		}
		select {
		case s := <-states:
			if s != "s1" {
				t.Fatalf("got %q, want s1", s)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for s1")
		}
		seq1 := b.stateSeq.Load()
		if seq1 == 0 {
			t.Fatal("expected non-zero host stateSeq")
		}

		// Drop and reconnect control session; stateSeq must keep increasing monotonically.
		b.getControl(a.ID()).close()
		waitFor(t, "both sides to drop control session", func() bool {
			return !b.Connected(a.ID().String()) && !a.Connected(b.ID().String())
		})
		if err := b.Ensure(ctx, a.ID().String(), a.Addrs()); err != nil {
			t.Fatalf("reconnect Ensure: %v", err)
		}
		if err := b.SendState(ctx, a.ID(), meshstate.New([]byte("s2"))); err != nil {
			t.Fatalf("SendState s2: %v", err)
		}
		select {
		case s := <-states:
			if s != "s2" {
				t.Fatalf("got %q, want s2", s)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for s2")
		}
		if seq2 := b.stateSeq.Load(); seq2 <= seq1 {
			t.Fatalf("stateSeq did not increase across reconnect: seq1=%d seq2=%d", seq1, seq2)
		}
	})

	t.Run("revocation_and_control_close_cut_active_state_streams", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		a, b := newHost(t), newHost(t)
		letIn(t, a, b)
		if err := b.Ensure(ctx, a.ID().String(), a.Addrs()); err != nil {
			t.Fatal(err)
		}

		openPartialState := func(seq uint64) net.Conn {
			t.Helper()
			c, err := b.dest.DialStream(ctx, net.JoinHostPort(a.ID().String(), strconv.Itoa(portState)))
			if err != nil {
				t.Fatalf("dial portState: %v", err)
			}
			var hdr [12]byte
			binary.BigEndian.PutUint64(hdr[0:8], seq)
			binary.BigEndian.PutUint32(hdr[8:12], 64<<10)
			if _, err := c.Write(hdr[:]); err != nil {
				_ = c.Close()
				t.Fatalf("write hdr: %v", err)
			}
			if _, err := c.Write([]byte("partial-payload!")); err != nil {
				_ = c.Close()
				t.Fatalf("write partial payload: %v", err)
			}
			waitFor(t, "a to track active state stream", func() bool {
				a.inboundMu.Lock()
				n := len(a.stateConns[b.ID()])
				a.inboundMu.Unlock()
				return n > 0
			})
			return c
		}

		// 1. Trust revocation must immediately reset the active 4245 stream.
		c1 := openPartialState(10)
		defer c1.Close()
		if _, err := a.Keys().Remove(ssh.FingerprintSHA256(b.Key())); err != nil {
			t.Fatal(err)
		}
		a.Reconsider()
		_ = c1.SetReadDeadline(time.Now().Add(3 * time.Second))
		buf := make([]byte, 16)
		if _, err := c1.Read(buf); !errors.Is(err, ErrReset) {
			t.Fatalf("active 4245 stream after revoke read %v, want ErrReset", err)
		}

		// 2. Closing the control session must also immediately reset active 4245 streams.
		letIn(t, a, b)
		waitFor(t, "b to be trusted again", func() bool {
			p, ok := b.Peer(a.ID().String())
			return ok && p.TrustedBy
		})
		c2 := openPartialState(11)
		defer c2.Close()
		b.getControl(a.ID()).close()
		_ = c2.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := c2.Read(buf); !errors.Is(err, ErrReset) {
			t.Fatalf("active 4245 stream after control close read %v, want ErrReset", err)
		}
	})
}

// P2-2, P2-3, P2-4: Verify sendRaw enforces maxControlMessage before writing,
// lanPeerAdmission fails closed on nil/invalid RemoteAddr, ImportLANRouterInfoFrom
// does not admit an IP when ImportRouterInfo fails, and importPeerHints probes
// multiple hints in parallel.
func TestSendRawLimitLANAdmissionFailClosedAndParallelHints(t *testing.T) {
	t.Run("sendRaw_rejects_oversized_without_closing", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()
		sess := &ctrlSession{conn: c1, closed: make(chan struct{})}
		err := sess.sendRaw(frameAccessReq, make([]byte, maxControlMessage+1))
		if err == nil {
			t.Fatal("sendRaw accepted oversized control frame")
		}
		if sess.isClosed() {
			t.Fatal("sendRaw closed session even though nothing was written")
		}
	})

	t.Run("lanPeerAdmission_fail_closed", func(t *testing.T) {
		h := &Host{allowLoopback: false}
		if err := h.lanPeerAdmission(context.Background(), ivnp.PeerAdmission{RemoteAddr: nil}); !errors.Is(err, ivnp.ErrPeerDenied) {
			t.Fatalf("nil RemoteAddr returned %v, want ErrPeerDenied", err)
		}
		if err := h.lanPeerAdmission(context.Background(), ivnp.PeerAdmission{RemoteAddr: dummyAddr("invalid-addr")}); !errors.Is(err, ivnp.ErrPeerDenied) {
			t.Fatalf("invalid RemoteAddr returned %v, want ErrPeerDenied", err)
		}
	})

	t.Run("importLANRouterInfo_does_not_admit_ip_on_import_error", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		pubAddr := netip.MustParseAddrPort("198.51.100.7:4243")
		rCfg := ivnp.NewRouterConfig(ivnp.NewDirectNetwork(
			lanNetworkName,
			lanNetworkID,
			ivnp.WithListen(netip.MustParseAddrPort("127.0.0.1:0")),
			ivnp.WithAdvertise(pubAddr),
			ivnp.WithSharedPort(),
			ivnp.WithDisableReseed(),
			ivnp.WithParticipation(ivnp.ParticipationContributor),
		))
		rCfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
		pubRouter, err := ivnp.NewRouter(ctx, rCfg)
		if err != nil {
			t.Fatalf("NewRouter: %v", err)
		}
		defer pubRouter.Close()
		rawRI, err := pubRouter.ExportLocalRouterInfo(lanNetworkName)
		if err != nil || len(rawRI) == 0 {
			t.Fatalf("ExportLocalRouterInfo: %v", err)
		}

		// Close h's router so router.ImportRouterInfo fails; allowAdmittedLANIP must not run.
		h := newHost(t)
		_ = h.router.Close()
		if err := h.ImportLANRouterInfoFrom(ctx, rawRI, pubAddr.String(), pubAddr.Addr()); err == nil {
			t.Fatal("expected ImportRouterInfo error on closed router")
		}
		if h.isAdmittedLANIP(pubAddr.Addr()) {
			t.Fatal("admitted LAN IP was recorded despite failed ImportRouterInfo")
		}
	})

	t.Run("importPeerHints_probes_in_parallel", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		// Two silent TCP listeners that accept connections and never respond to TLS.
		var hungAddrs []string
		for i := range 2 {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen hung %d: %v", i, err)
			}
			defer ln.Close()
			hungAddrs = append(hungAddrs, ln.Addr().String())
			go func(l net.Listener) {
				for {
					c, err := l.Accept()
					if err != nil {
						return
					}
					go func(conn net.Conn) {
						defer conn.Close()
						<-ctx.Done()
					}(c)
				}
			}(ln)
		}

		peer := newHost(t)
		dialer := newHost(t)
		start := time.Now()
		dialer.importPeerHints(ctx, peer.ID(), []string{hungAddrs[0], hungAddrs[1], peer.HostPort()})
		elapsed := time.Since(start)
		if elapsed >= 1500*time.Millisecond {
			t.Fatalf("importPeerHints took %v; expected parallel probing to finish quickly", elapsed)
		}
		dialer.ctrlMu.Lock()
		gotHint := dialer.peerHints[peer.ID()]
		dialer.ctrlMu.Unlock()
		if gotHint != peer.HostPort() {
			t.Fatalf("peerHints[%s] = %q, want %q", peer.ID(), gotHint, peer.HostPort())
		}
	})
}

func TestRound3Hardening(t *testing.T) {
	t.Run("self_declared_trusted_by_bounded_by_unauth_cap_without_ondrop", func(t *testing.T) {
		origCap := maxUnauthControlPeers
		maxUnauthControlPeers = 2
		t.Cleanup(func() { maxUnauthControlPeers = origCap })

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		var dropped atomic.Int32
		evictedCh := make(chan string, 4)
		server := newHost(t, func(cfg *Config) {
			cfg.OnDrop = func(string) { dropped.Add(1) }
			cfg.OnEvict = func(id string) { evictedCh <- id }
		})

		// Three Sybil peers each unilaterally trust server (TrustedBy=true on server)
		// while server trusts none of them. Server must still count & evict them at cap=2
		// without firing OnDrop (which would trigger outbound relink in the daemon).
		sybils := make([]*Host, 3)
		for i := range sybils {
			sybils[i] = newHost(t)
			letIn(t, sybils[i], server)
		}
		for i := range 2 {
			if err := sybils[i].Ensure(ctx, server.ID().String(), server.Addrs()); err != nil {
				t.Fatalf("sybil %d Ensure: %v", i, err)
			}
			waitFor(t, "sybil settled on server", func() bool {
				p, ok := server.Peer(sybils[i].ID().String())
				return ok && !p.Trusts && p.TrustedBy
			})
		}
		if err := sybils[2].Ensure(ctx, server.ID().String(), server.Addrs()); err != nil {
			t.Fatalf("sybil 2 Ensure: %v", err)
		}
		waitFor(t, "oldest self-declared sybil evicted", func() bool {
			server.ctrlMu.Lock()
			n := len(server.ctrlPeers)
			_, stillFirst := server.ctrlPeers[sybils[0].ID()]
			server.ctrlMu.Unlock()
			return n == 2 && !stillFirst
		})
		select {
		case gotEvicted := <-evictedCh:
			if gotEvicted != sybils[0].ID().String() {
				t.Fatalf("OnEvict got %q, want %q", gotEvicted, sybils[0].ID().String())
			}
		case <-time.After(2 * time.Second):
			t.Fatal("expected OnEvict callback for evicted unauthenticated peer")
		}
		time.Sleep(50 * time.Millisecond)
		if got := dropped.Load(); got != 0 {
			t.Fatalf("evicted unauthenticated peer fired OnDrop %d times, want 0", got)
		}
	})

	t.Run("untrusted_state_sem_cannot_starve_trusted_state_delivery", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		server := newHost(t)
		trusted := newHost(t)
		gotState := make(chan string, 2)
		server.HandleState(func(_ Peer, data []byte) { gotState <- string(data) })
		letIn(t, server, trusted)
		letIn(t, trusted, server)

		if err := trusted.Ensure(ctx, server.ID().String(), server.Addrs()); err != nil {
			t.Fatalf("trusted Ensure: %v", err)
		}

		// Saturate the untrusted global semaphore completely.
		for i := 0; i < cap(server.untrustedStateSem); i++ {
			server.untrustedStateSem <- struct{}{}
		}
		defer func() {
			for i := 0; i < cap(server.untrustedStateSem); i++ {
				<-server.untrustedStateSem
			}
		}()

		// Trusted peer's state delivery uses the dedicated trusted stateSem and must succeed.
		if err := trusted.SendStateFor(ctx, server.ID(), true, meshstate.New([]byte("trusted-state"))); err != nil {
			t.Fatalf("trusted SendStateFor blocked by saturated untrustedStateSem: %v", err)
		}
		select {
		case got := <-gotState:
			if got != "trusted-state" {
				t.Fatalf("got state %q, want trusted-state", got)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for trusted state")
		}
	})

	t.Run("send_state_for_enforces_require_trust_on_one_way_demotion", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		server := newHost(t)
		client := newHost(t)
		gotState := make(chan string, 2)
		client.HandleState(func(_ Peer, data []byte) { gotState <- string(data) })

		// One-way trust: client trusts server, server does NOT trust client.
		letIn(t, client, server)
		if err := client.Ensure(ctx, server.ID().String(), server.Addrs()); err != nil {
			t.Fatalf("client Ensure: %v", err)
		}
		waitFor(t, "server sees !Trusts && TrustedBy", func() bool {
			p, ok := server.Peer(client.ID().String())
			return ok && !p.Trusts && p.TrustedBy
		})

		if err := server.SendStateFor(ctx, client.ID(), true, meshstate.New([]byte("private-only"))); !errors.Is(err, ErrNotTrusted) {
			t.Fatalf("SendStateFor(requireTrust=true) = %v, want ErrNotTrusted", err)
		}
		if err := server.SendStateFor(ctx, client.ID(), false, meshstate.New([]byte("public-ok"))); err != nil {
			t.Fatalf("SendStateFor(requireTrust=false) = %v, want nil", err)
		}
		select {
		case got := <-gotState:
			if got != "public-ok" {
				t.Fatalf("got state %q, want public-ok", got)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for public-ok state")
		}
	})
}

func TestShutTrustedPreservesOneWayStateConn(t *testing.T) {
	t.Parallel()
	h := &Host{
		inbound:    map[PeerID]map[*Stream]struct{}{},
		stateConns: map[PeerID]map[net.Conn]stateConnEntry{},
	}
	peer := PeerID("peer.b32.i2p")
	sess := &ctrlSession{closed: make(chan struct{})}

	makoLocal, makoRemote := net.Pipe()
	defer makoLocal.Close()
	defer makoRemote.Close()
	makoStream := &Stream{Conn: makoLocal, remote: peer}
	if !h.registerStream(h.inbound, peer, makoStream) {
		t.Fatal("registerStream failed")
	}

	trustedLocal, trustedRemote := net.Pipe()
	defer trustedLocal.Close()
	defer trustedRemote.Close()
	if !h.registerStateConn(peer, sess, true, trustedLocal) {
		t.Fatal("registerStateConn(trusted) failed")
	}

	oneWayLocal, oneWayRemote := net.Pipe()
	defer oneWayLocal.Close()
	defer oneWayRemote.Close()
	if !h.registerStateConn(peer, sess, false, oneWayLocal) {
		t.Fatal("registerStateConn(oneWay) failed")
	}

	h.shutTrusted(peer)

	// /mako/3 and requireTrust=true state stream must be closed/reset.
	var buf [1]byte
	_ = makoRemote.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := makoRemote.Read(buf[:]); err == nil {
		t.Fatal("expected /mako/3 stream to be closed by shutTrusted")
	}
	_ = trustedRemote.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := trustedRemote.Read(buf[:]); err == nil {
		t.Fatal("expected requireTrust=true state stream to be closed by shutTrusted")
	}

	// requireTrust=false one-way state stream must remain registered and open.
	h.inboundMu.Lock()
	_, kept := h.stateConns[peer][oneWayLocal]
	h.inboundMu.Unlock()
	if !kept {
		t.Fatal("shutTrusted dropped requireTrust=false one-way state stream")
	}
	writeDone := make(chan error, 1)
	go func() {
		_, err := oneWayRemote.Write([]byte("ok"))
		writeDone <- err
	}()
	var got [2]byte
	_ = oneWayLocal.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := io.ReadFull(oneWayLocal, got[:]); err != nil || string(got[:]) != "ok" {
		t.Fatalf("one-way state stream unusable after shutTrusted: %q, %v", got[:], err)
	}
	if err := <-writeDone; err != nil {
		t.Fatalf("oneWayRemote write: %v", err)
	}

	// Full shutInbound must close the remaining one-way state stream too.
	h.shutInbound(peer)
	_ = oneWayRemote.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := oneWayRemote.Read(buf[:]); err == nil {
		t.Fatal("expected one-way state stream to be closed by shutInbound")
	}
}

// A stream this host opened ends when the link to its peer goes, though the
// peer, gone without a word, never resets it.
func TestAStreamEndsWithTheLinkToItsPeer(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	server, laptop := newHost(t), newHost(t)
	serving := make(chan *Stream, 1)
	server.HandleStreams(func(s *Stream) {
		_, _ = s.Write([]byte("x"))
		serving <- s
		<-ctx.Done()
	})
	letIn(t, server, laptop)
	s, err := laptop.Open(ctx, server.ID().String(), server.Addrs())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(s, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	// The server forgets the stream, so nothing on its side ends it.
	server.unregisterStream(server.inbound, laptop.ID(), <-serving)

	ended := make(chan error, 1)
	go func() {
		_, err := s.Read(make([]byte, 1))
		ended <- err
	}()
	laptop.getControl(server.ID()).close()
	select {
	case err := <-ended:
		if !errors.Is(err, ErrReset) {
			t.Fatalf("the read ended with %v, want ErrReset", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the read outlived the link")
	}
	laptop.inboundMu.Lock()
	defer laptop.inboundMu.Unlock()
	if n := len(laptop.outbound[server.ID()]); n != 0 {
		t.Fatalf("%d streams kept after the link went", n)
	}
}

func init() { fsutil.DisableSync() }
