package p2p

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"gosuda.org/ivnp"
)

func newHost(t *testing.T, mod ...func(*Config)) *Host {
	t.Helper()
	cfg := Config{
		Dir:     t.TempDir(),
		Host:    "127.0.0.1",
		NoNAT:   true,
		LANOnly: true,
		Node:    "n",
		Name:    "n",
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
	if !ok || p.Trusts || !p.TrustedBy || p.Name != "n" {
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
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, b, stranger := newHost(t), newHost(t), newHost(t)
	got := make(chan string, 4)
	a.HandleState(func(from Peer, data []byte) { got <- string(data) })
	letIn(t, b, a) // b lets a in: b's state is for a
	if err := b.Ensure(ctx, a.ID().String(), a.Addrs()); err != nil {
		t.Fatal(err)
	}
	if err := b.SendState(ctx, a.ID(), []byte("b's")); err != nil {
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
	_ = stranger.SendState(ctx, a.ID(), []byte("stranger's"))
	select {
	case s := <-got:
		t.Fatalf("a took a stranger's state %q", s)
	case <-time.After(300 * time.Millisecond):
	}
}

// Two hosts that cannot reach each other directly communicate through a
// dedicated 1-hop IVNP relay floodfill solely by .b32.i2p address.
func TestHostsMeetThroughARelay(t *testing.T) {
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
}

// A pairing code's link reads back as it was made, its addresses those
// another device reaches, IPv4 first; overlay-only pairing links without
// local addresses also parse cleanly.
func TestPairingLink(t *testing.T) {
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

	// On a live control session, a later introduction clears an earlier failure.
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
	tr.settle(p, live, st, 0, nil)
	if !tr.trusts(p) {
		t.Fatal("a later introduction did not clear the failure")
	}
}

func TestReconsiderDuringInFlightIntroduction(t *testing.T) {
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
			seen := 0
			for _, nc := range rCfg.Networks {
				if nc.Name != ivnp.NetworkNameIVNP && nc.Name != "i2p" {
					continue
				}
				seen++
				if nc.Participation != tc.wantPart {
					t.Errorf("%s Participation = %v, want %v", nc.Name, nc.Participation, tc.wantPart)
				}
				if nc.TransitLimits != tc.wantLimits {
					t.Errorf("%s TransitLimits = %+v, want %+v", nc.Name, nc.TransitLimits, tc.wantLimits)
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

// Simultaneous outbound dials between two mutually trusted peers resolve
// cleanly onto a single winning control session and serve request streams.
func TestSimultaneousDialTieBreaking(t *testing.T) {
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

// ImportLANRouterInfo must refuse loopback RouterInfo when allowLoopback is false,
// even if the caller passes a 127.0.0.1 probedAddr hint.
func TestImportLANRouterInfoRejectsLoopbackWhenDisallowed(t *testing.T) {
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

// Sending a >1 MiB NodeState over portState succeeds without tearing down portControl.
func TestLargeStatePushDoesNotDropControlLink(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, b := newHost(t), newHost(t)
	got := make(chan []byte, 1)
	a.HandleState(func(from Peer, data []byte) { got <- data })
	letIn(t, b, a)
	if err := b.Ensure(ctx, a.ID().String(), a.Addrs()); err != nil {
		t.Fatal(err)
	}
	large := bytes.Repeat([]byte("S"), (1<<20)+(256<<10))
	if err := b.SendState(ctx, a.ID(), large); err != nil {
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
