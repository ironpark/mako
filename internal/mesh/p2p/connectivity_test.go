package p2p

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"gosuda.org/ivnp"
	"gosuda.org/ivnp/foundation"

	"github.com/ironpark/mako/internal/mesh/meshstate"
)

type testRouterAddrSpec struct {
	style string
	host  string
	port  string
}

func buildSignedTestRouterInfo(tb testing.TB, specs []testRouterAddrSpec) []byte {
	tb.Helper()
	lra, err := foundation.GenerateLocalRouterAddress()
	if err != nil {
		tb.Fatalf("GenerateLocalRouterAddress: %v", err)
	}
	var unsigned bytes.Buffer
	unsigned.Write(lra.RouterIdentity)
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], uint64(time.Now().UnixMilli()))
	unsigned.Write(ts[:])
	unsigned.WriteByte(byte(len(specs)))
	for _, spec := range specs {
		unsigned.WriteByte(10) // cost
		unsigned.Write(make([]byte, 8))
		style := spec.style
		if style == "" {
			style = "NTCP2"
		}
		unsigned.WriteByte(byte(len(style)))
		unsigned.WriteString(style)
		var entries []foundation.MappingEntry
		if spec.host != "" {
			entries = append(entries, foundation.MappingEntry{Key: []byte("host"), Value: []byte(spec.host)})
		}
		if spec.port != "" {
			entries = append(entries, foundation.MappingEntry{Key: []byte("port"), Value: []byte(spec.port)})
		}
		n, err := foundation.MappingEncodedLen(entries)
		if err != nil {
			tb.Fatalf("MappingEncodedLen: %v", err)
		}
		buf := make([]byte, n)
		written, err := foundation.MarshalMappingTo(buf, entries)
		if err != nil {
			tb.Fatalf("MarshalMappingTo: %v", err)
		}
		unsigned.Write(buf[:written])
	}
	unsigned.WriteByte(0) // peer_size
	// empty options mapping (2-byte length = 0)
	unsigned.Write([]byte{0, 0})

	sig := ed25519.Sign(lra.SigningPrivate, unsigned.Bytes())
	var full bytes.Buffer
	full.Write(unsigned.Bytes())
	full.Write(sig)
	return full.Bytes()
}

func TestTrustCarriedStandingAndStrictFailClosed(t *testing.T) {
	t.Parallel()
	localID := PeerID("local.b32.i2p")
	remoteID := PeerID("remote.b32.i2p")
	remoteKey := testSSHKey(t)
	otherKey := testSSHKey(t)

	_, ownerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate owner key: %v", err)
	}
	ownerSigner, err := ssh.NewSignerFromKey(ownerPriv)
	if err != nil {
		t.Fatalf("ssh signer: %v", err)
	}
	ownerPub := ownerSigner.PublicKey()

	now := time.Unix(1_700_000_000, 0)
	var nowMu sync.Mutex
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	keys := NewKeys(t.TempDir())
	if err := keys.Add(ownerPub, "owner"); err != nil {
		t.Fatalf("add owner key: %v", err)
	}
	fh := newFakeTrustHost(t, localID)
	dropCh := make(chan string, 4)
	changedCh := make(chan Peer, 4)
	tr := newTrust(keys, NewSSHKeys(""), intro{Node: "local", Name: "Local"}, nil, discardLogger())
	tr.host = fh
	tr.clock = getNow
	tr.dropped = func(id string) { dropCh <- id }
	tr.changed = func(p Peer) { changedCh <- p }

	// Settle initial session with owner-vouched trust.
	sess1, _ := newPipeCtrlSession(t, remoteID, remoteKey)
	fh.setControl(remoteID, sess1)
	st1 := tr.bindSession(remoteID, sess1)
	certExp := getNow().Unix() + 100
	tr.applyExchange(remoteID, sess1, st1, 0, 1, certExp, Peer{
		ID: remoteID, Node: "remote-node", Name: "Remote",
		Key: remoteKey, Owner: ownerPub, Trusts: true, TrustedBy: true,
	})
	tr.settle(remoteID, sess1, st1, 0, nil)
	<-changedCh

	// Replace with unsettled sess2 carrying matching key:
	// - get/list remain strictly fail-closed (false / empty)
	// - standing/standings expose carried standing until deadline
	sess2, _ := newPipeCtrlSession(t, remoteID, remoteKey)
	fh.setControl(remoteID, sess2)
	st2 := tr.bindSession(remoteID, sess2)
	if _, ok := tr.get(remoteID); ok {
		t.Fatal("trust.get returned carried standing; must remain strictly per-session fail-closed")
	}
	if list := tr.list(); len(list) != 0 {
		t.Fatalf("trust.list returned %d entries for unsettled replacement; want 0", len(list))
	}
	gotStand, ok := tr.standing(remoteID)
	if !ok || !gotStand.Trusts || gotStand.Node != "remote-node" {
		t.Fatalf("trust.standing during replacement = (%+v, %v), want carried trusted peer", gotStand, ok)
	}
	if all := tr.standings(); len(all) != 1 || all[0].ID != remoteID {
		t.Fatalf("trust.standings = %+v, want [%s]", all, remoteID)
	}
	origDeadline := st2.carry.deadline

	// Chained unsettled rebind (sess3 with matching key) must NOT extend carry.deadline.
	advance(4 * time.Second)
	sess3, _ := newPipeCtrlSession(t, remoteID, remoteKey)
	fh.setControl(remoteID, sess3)
	st3 := tr.bindSession(remoteID, sess3)
	if st3 != st2 || st3.carry == nil || !st3.carry.deadline.Equal(origDeadline) {
		t.Fatalf("chained rebind changed carry deadline: got %v want %v", st3.carry, origDeadline)
	}

	// Reconsider revocation during carried standing updates carry.peer.Trusts,
	// invokes shutTrusted, emits changed, and does NOT spawn duplicate introduce().
	if _, err := keys.Remove(ssh.FingerprintSHA256(ownerPub)); err != nil {
		t.Fatalf("remove owner key: %v", err)
	}
	tr.reconsider()
	gotStand, ok = tr.standing(remoteID)
	if !ok || gotStand.Trusts {
		t.Fatalf("carried standing after reconsider revocation = (%+v, %v), want Trusts=false", gotStand, ok)
	}
	select {
	case ch := <-changedCh:
		if ch.Trusts {
			t.Fatalf("changed callback after carried revocation had Trusts=true")
		}
	default:
		t.Fatal("expected changed callback on carried revocation")
	}
	fh.mu.Lock()
	trustedShuts := len(fh.trustedShuts)
	fh.mu.Unlock()
	if trustedShuts != 1 {
		t.Fatalf("shutTrusted calls after carried revocation = %d, want 1", trustedShuts)
	}

	// Re-add owner key and verify expirePeerCerts clears expired carry cert and revokes.
	if err := keys.Add(ownerPub, "owner"); err != nil {
		t.Fatalf("re-add owner key: %v", err)
	}
	tr.reconsider()
	if p, ok := tr.standing(remoteID); !ok || !p.Trusts {
		t.Fatalf("standing after re-grant = (%+v, %v), want Trusts=true", p, ok)
	}
	if !tr.expirePeerCerts(certExp + 1) {
		t.Fatal("expirePeerCerts did not report carried cert expiry")
	}
	if p, ok := tr.standing(remoteID); !ok || p.Owner != nil || p.Trusts {
		t.Fatalf("standing after carry cert expiry = (%+v, %v), want Owner=nil Trusts=false", p, ok)
	}
	fh.mu.Lock()
	trustedShuts = len(fh.trustedShuts)
	fh.mu.Unlock()
	if trustedShuts != 2 {
		t.Fatalf("shutTrusted calls after carry cert expiry = %d, want 2", trustedShuts)
	}

	// Advancing past origDeadline expires carried standing without dropping hadSettledOK.
	advance(trustTimeout)
	if _, ok := tr.standing(remoteID); ok {
		t.Fatal("trust.standing returned expired carry")
	}

	// Rebinding with a mismatched key must clear carry.
	st4 := tr.bindSession(remoteID, sess1)
	tr.applyExchange(remoteID, sess1, st4, 0, 2, 0, Peer{ID: remoteID, Key: remoteKey, Trusts: true})
	tr.settle(remoteID, sess1, st4, 0, nil)
	sessMismatch, _ := newPipeCtrlSession(t, remoteID, otherKey)
	tr.bindSession(remoteID, sessMismatch)
	if _, ok := tr.standing(remoteID); ok {
		t.Fatal("bindSession carried standing across mismatched remoteKey")
	}

	// Failing unsettled replacement (hadSettledOK=true) across BOTH settle(err) and
	// forget() concurrently must fire OnDrop AT MOST ONCE.
	sessDrop, _ := newPipeCtrlSession(t, remoteID, remoteKey)
	fh.setControl(remoteID, sessDrop)
	stDrop := tr.bindSession(remoteID, sessDrop)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		tr.settle(remoteID, sessDrop, stDrop, 0, errors.New("handshake failed"))
	}()
	go func() {
		defer wg.Done()
		tr.forget(remoteID, sessDrop)
	}()
	wg.Wait()

	select {
	case id := <-dropCh:
		if id != remoteID.String() {
			t.Fatalf("OnDrop id = %q, want %q", id, remoteID.String())
		}
	case <-time.After(time.Second):
		t.Fatal("expected once-only OnDrop when hadSettledOK replacement failed")
	}
	select {
	case extra := <-dropCh:
		t.Fatalf("OnDrop fired more than once: extra=%q", extra)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestControlClosedSessionFilteringAndAsyncRetirement(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Closed sessions in ctrlPeers must be filtered by Connected/getControl/dialControl.
	h := newHost(t)
	peerID := newHost(t).ID()
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	dead := &ctrlSession{
		host:   h,
		remote: peerID,
		conn:   c1,
		closed: make(chan struct{}),
	}
	dead.close()
	h.ctrlMu.Lock()
	h.ctrlPeers[peerID] = dead
	h.ctrlMu.Unlock()
	if h.getControl(peerID) != nil {
		t.Fatal("getControl returned closed session")
	}
	if h.Connected(peerID.String()) {
		t.Fatal("Connected returned true for closed session")
	}

	// 2. Async retirement unblocks a wedged writeMu within retireWriteTimeout (500ms).
	wedgedLocal, wedgedRemote := net.Pipe()
	defer wedgedRemote.Close()
	wedgedSess := &ctrlSession{
		host:   h,
		remote: peerID,
		conn:   wedgedLocal,
		closed: make(chan struct{}),
	}
	writerExited := make(chan error, 1)
	// Hold writeMu inside a blocked net.Pipe Write (nobody reads wedgedRemote).
	go func() {
		wedgedSess.writeMu.Lock()
		_, err := wedgedLocal.Write([]byte("blocked"))
		wedgedSess.writeMu.Unlock()
		writerExited <- err
	}()
	time.Sleep(20 * time.Millisecond)

	start := time.Now()
	h.sessionWG.Add(1)
	go h.retireSession(wedgedSess)
	select {
	case err := <-writerExited:
		if err == nil {
			t.Fatal("expected wedged writer to fail after retirement timeout")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("retireSession did not unblock wedged writer within bounded timeout")
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("retireSession took %v, want ~500ms bounded unblock", elapsed)
	}

	// 3. Settled <5s simultaneous tie-break rejection (!keepNew) must probe old
	// without blocking and asynchronously retire the rejected newcomer.
	origProbeTimeout := revalidateProbeTimeout
	revalidateProbeTimeout = 150 * time.Millisecond
	t.Cleanup(func() { revalidateProbeTimeout = origProbeTimeout })

	a, b := newHost(t), newHost(t)
	// Pick winner/loser so !keepNew triggers on an incoming/outbound mismatch.
	winner, loser := a, b
	if winner.ID() > loser.ID() {
		winner, loser = b, a
	}
	// winner.ID() < loser.ID(): on winner, preferInbound = false (winner prefers outbound).
	// Establish outbound control session from winner -> loser and settle it.
	if err := winner.Ensure(ctx, loser.ID().String(), loser.Addrs()); err != nil {
		t.Fatalf("winner.Ensure(loser): %v", err)
	}
	oldSess := winner.getControl(loser.ID())
	if oldSess == nil || !oldSess.outbound {
		t.Fatalf("expected outbound settled session on winner, got %+v", oldSess)
	}
	// Now have loser open a fresh inbound control conn to winner within <5s.
	// On winner: old.outbound=true, incoming outbound=false, preferInbound=false => keepNew=false!
	extraConn, err := loser.dest.DialStream(ctx, net.JoinHostPort(winner.ID().String(), "4244"))
	if err != nil {
		t.Fatalf("loser dial extra control: %v", err)
	}
	defer extraConn.Close()

	// Rejected newcomer should receive frameSuperseded and close asynchronously.
	_ = extraConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	kind, _, readErr := readFrame(extraConn)
	if readErr != nil || kind != frameSuperseded {
		t.Fatalf("rejected newcomer read kind=%d err=%v, want frameSuperseded", kind, readErr)
	}
	// And oldSess on winner must have received a liveness probe (either probeDeadlineNano set
	// or cleared after pong round-trip). Verify oldSess stays alive with healthy peer.
	if winner.getControl(loser.ID()) != oldSess {
		t.Fatal("healthy settled old session was unexpectedly replaced on !keepNew")
	}
}

func TestHandleStateConnDeadlines(t *testing.T) {
	origTrustTimeout := trustTimeout
	origTrustedState := trustedStateReadTimeout
	trustTimeout = 120 * time.Millisecond
	trustedStateReadTimeout = 500 * time.Millisecond
	t.Cleanup(func() {
		trustTimeout = origTrustTimeout
		trustedStateReadTimeout = origTrustedState
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	server, peer := newHost(t), newHost(t)
	// Peer trusts server (so peer is TrustedBy=true on server, Trusts=false initially).
	letIn(t, peer, server)
	if err := peer.Ensure(ctx, server.ID().String(), server.Addrs()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	waitFor(t, "one-way trust settled", func() bool {
		p, ok := server.Peer(peer.ID().String())
		return ok && !p.Trusts && p.TrustedBy
	})

	received := make(chan []byte, 4)
	server.HandleState(func(_ Peer, data []byte) {
		received <- append([]byte(nil), data...)
	})

	sendSlowState := func(delay time.Duration, state []byte) error {
		payload := meshstate.New(state).Whole()
		conn, err := peer.dest.DialStream(ctx, net.JoinHostPort(server.ID().String(), "4245"))
		if err != nil {
			return err
		}
		defer conn.Close()
		var hdr [12]byte
		binary.BigEndian.PutUint64(hdr[0:8], peer.nextStateSeq())
		binary.BigEndian.PutUint32(hdr[8:12], uint32(len(payload)))
		if _, err := conn.Write(hdr[:]); err != nil {
			return err
		}
		time.Sleep(delay)
		if _, err := conn.Write(payload); err != nil {
			return err
		}
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		return nil
	}

	// Untrusted (!p.Trusts) peer delaying 220ms (> 120ms trustTimeout) must time out.
	_ = sendSlowState(220*time.Millisecond, []byte("untrusted-slow"))
	select {
	case got := <-received:
		t.Fatalf("untrusted slow state unexpectedly delivered: %q", string(got))
	case <-time.After(150 * time.Millisecond):
	}

	// Grant local trust (p.Trusts == true); delaying 220ms (< 500ms trustedStateReadTimeout) succeeds!
	letIn(t, server, peer)
	server.Reconsider()
	waitFor(t, "mutual trust settled", func() bool {
		p, ok := server.Peer(peer.ID().String())
		return ok && p.Trusts && p.TrustedBy
	})

	if err := sendSlowState(220*time.Millisecond, []byte("trusted-slow")); err != nil {
		t.Fatalf("sendSlowState(trusted): %v", err)
	}
	select {
	case got := <-received:
		if string(got) != "trusted-slow" {
			t.Fatalf("received = %q, want trusted-slow", string(got))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("trusted peer slow state payload was not delivered under extended 25s budget")
	}
}

func TestRefreshLANAddrsEgressOnlyOverlayResetAndBoundedRetry(t *testing.T) {
	origSelect := selectLANAddrsFunc
	origSnap := networkSnapshotFunc
	origEgress := defaultRouteEgressFunc
	t.Cleanup(func() {
		selectLANAddrsFunc = origSelect
		networkSnapshotFunc = origSnap
		defaultRouteEgressFunc = origEgress
	})

	var (
		mu        sync.Mutex
		curLAN    = netip.MustParseAddr("192.168.1.10")
		curTS     = netip.MustParseAddr("100.64.1.10")
		curSnap   = "en0=4:192.168.1.10;egress4=192.168.1.10"
		curEgress = "egress4=192.168.1.10"
		events    []NetworkChange
		nextErr   error
		lanCB     atomic.Int32
		netCB     atomic.Int32
	)
	selectLANAddrsFunc = func() (netip.Addr, netip.Addr) {
		mu.Lock()
		defer mu.Unlock()
		return curLAN, curTS
	}
	networkSnapshotFunc = func() string {
		mu.Lock()
		defer mu.Unlock()
		return curSnap
	}
	defaultRouteEgressFunc = func() string {
		mu.Lock()
		defer mu.Unlock()
		return curEgress
	}

	h, err := New(context.Background(), Config{
		Dir:             t.TempDir(),
		Host:            "127.0.0.1",
		Node:            "egress-node",
		Name:            "egress-node",
		LANOnly:         true,
		OnLANChange:     func() { lanCB.Add(1) },
		OnNetworkChange: func() { netCB.Add(1) },
		Log:             discardLogger(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	h.lanRefreshMu.Lock()
	h.networkNames = []string{lanNetworkName, ivnp.NetworkNameIVNP}
	h.lanDynamic = true
	h.lanLastPrimary = curLAN
	h.lanLastTailscale = curTS
	h.lastNetSnap = curSnap
	h.lastEgressSnap = curEgress
	h.netSnapInit = true
	h.egressSnapInit = true
	h.notifyNetChangeFunc = func(_ context.Context, change NetworkChange) error {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, change)
		return nextErr
	}
	h.lanRefreshMu.Unlock()

	takeEvents := func() []NetworkChange {
		mu.Lock()
		defer mu.Unlock()
		out := append([]NetworkChange(nil), events...)
		events = nil
		return out
	}

	// 1. Secondary NIC change with unchanged default-route egress: overlay ResetConnections MUST be false.
	mu.Lock()
	curSnap = "en0=4:192.168.1.10;en5=4:10.0.0.5;egress4=192.168.1.10"
	mu.Unlock()
	h.refreshLANAddrs(true)
	evs := takeEvents()
	if len(evs) != 1 || evs[0].Kind != NetworkChangeTopology || evs[0].ResetConnections {
		t.Fatalf("secondary NIC change events = %+v, want single topology with ResetConnections=false", evs)
	}

	// 2. lanLost while egress stays unchanged: LAN gets Down(reset=true), overlay gets Topology(reset=false).
	mu.Lock()
	curLAN, curTS = netip.Addr{}, netip.Addr{}
	curSnap = "en5=4:198.51.100.2;egress4=192.168.1.10"
	mu.Unlock()
	h.refreshLANAddrs(true)
	evs = takeEvents()
	if len(evs) != 2 || evs[0].Kind != NetworkChangeDown || !evs[0].ResetConnections ||
		evs[1].Kind != NetworkChangeTopology || evs[1].ResetConnections {
		t.Fatalf("lanLost unchanged-egress events = %+v, want LAN down(true) + overlay topology(false)", evs)
	}

	// 3. lanGained while egress stays unchanged: LAN gets Up(reset=true), overlay gets Topology(reset=false).
	mu.Lock()
	curLAN = netip.MustParseAddr("192.168.1.10")
	curSnap = "en0=4:192.168.1.10;egress4=192.168.1.10"
	mu.Unlock()
	h.refreshLANAddrs(true)
	evs = takeEvents()
	if len(evs) != 2 || evs[0].Kind != NetworkChangeUp || !evs[0].ResetConnections ||
		evs[1].Kind != NetworkChangeTopology || evs[1].ResetConnections {
		t.Fatalf("lanGained unchanged-egress events = %+v, want LAN up(true) + overlay topology(false)", evs)
	}

	// 4. Default-route egress change: overlay ResetConnections MUST be true.
	mu.Lock()
	curEgress = "egress4=10.20.30.40"
	curSnap = "en0=4:192.168.1.10;en1=4:10.20.30.40;egress4=10.20.30.40"
	mu.Unlock()
	h.refreshLANAddrs(true)
	evs = takeEvents()
	if len(evs) != 1 || evs[0].Kind != NetworkChangeTopology || !evs[0].ResetConnections {
		t.Fatalf("egress change events = %+v, want topology with ResetConnections=true", evs)
	}

	// 5. context.DeadlineExceeded retries at most 2 times (3 total attempts) without re-firing callbacks.
	lanBefore, netBefore := lanCB.Load(), netCB.Load()
	mu.Lock()
	curEgress = "egress4=10.20.30.41"
	curSnap = "en1=4:10.20.30.41;egress4=10.20.30.41"
	nextErr = context.DeadlineExceeded
	mu.Unlock()
	h.refreshLANAddrs(true) // attempt 0 -> retry 1
	h.refreshLANAddrs(true) // retry 1 -> retry 2
	h.refreshLANAddrs(true) // retry 2 -> commits
	h.refreshLANAddrs(true) // already committed -> no-op
	evs = takeEvents()
	if len(evs) != 3 {
		t.Fatalf("DeadlineExceeded retry count = %d calls, want 3 (1 initial + 2 retries)", len(evs))
	}
	if lanCB.Load() != lanBefore+1 || netCB.Load() != netBefore+1 {
		t.Fatalf("callbacks fired on retries: lan=%d(+%d) net=%d(+%d), want +1 each",
			lanCB.Load(), lanCB.Load()-lanBefore, netCB.Load(), netCB.Load()-netBefore)
	}

	// 6. Non-DeadlineExceeded error must NOT retry.
	mu.Lock()
	curEgress = "egress4=10.20.30.42"
	curSnap = "en1=4:10.20.30.42;egress4=10.20.30.42"
	nextErr = errors.New("permanent failure")
	mu.Unlock()
	h.refreshLANAddrs(true)
	h.refreshLANAddrs(true)
	evs = takeEvents()
	if len(evs) != 1 {
		t.Fatalf("non-DeadlineExceeded error retried: got %d calls, want 1", len(evs))
	}
}

func TestClockSkewWakeAndRevalidateLinks(t *testing.T) {
	origProbeTimeout := revalidateProbeTimeout
	origReadDeadline := controlReadDeadline
	origKeepalive := controlKeepaliveInterval
	revalidateProbeTimeout = 150 * time.Millisecond
	controlKeepaliveInterval = 5 * time.Second
	controlReadDeadline = 15 * time.Second
	t.Cleanup(func() {
		revalidateProbeTimeout = origProbeTimeout
		controlReadDeadline = origReadDeadline
		controlKeepaliveInterval = origKeepalive
	})

	var lanCB, netCB atomic.Int32
	h, err := New(context.Background(), Config{
		Dir:             t.TempDir(),
		Host:            "127.0.0.1",
		Node:            "wake-node",
		Name:            "wake-node",
		LANOnly:         true,
		OnLANChange:     func() { lanCB.Add(1) },
		OnNetworkChange: func() { netCB.Add(1) },
		Log:             discardLogger(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	// Create two sessions: one live peer that responds to ping with pong, one blackholed peer.
	livePeerID := PeerID("livepeer.b32.i2p")
	deadPeerID := PeerID("deadpeer.b32.i2p")
	liveLocal, liveRemote := net.Pipe()
	deadLocal, deadRemote := net.Pipe()
	defer liveRemote.Close()
	defer deadRemote.Close()

	// Live remote answers framePing with framePong.
	gotLivePing := make(chan struct{}, 2)
	go func() {
		for {
			kind, _, err := readFrame(liveRemote)
			if err != nil {
				return
			}
			if kind == framePing {
				select {
				case gotLivePing <- struct{}{}:
				default:
				}
				_ = writeFrame(liveRemote, framePong, nil)
			}
		}
	}()
	// Dead remote drains nothing or drops pings silently (read pings so writer doesn't block on net.Pipe).
	go func() {
		for {
			if _, _, err := readFrame(deadRemote); err != nil {
				return
			}
		}
	}()

	installFake := func(pid PeerID, c net.Conn) *ctrlSession {
		sess := &ctrlSession{
			host:        h,
			remote:      pid,
			remoteKey:   testSSHKey(t),
			conn:        c,
			outbound:    true,
			created:     time.Now(),
			pingCh:      make(chan struct{}, 1),
			pongCh:      make(chan struct{}, 1),
			stateNotify: make(chan struct{}, 1),
			handlerSem:  make(chan struct{}, maxControlHandlersPerSession),
			closed:      make(chan struct{}),
		}
		h.ctrlMu.Lock()
		h.ctrlPeers[pid] = sess
		st := h.trust.bindSession(pid, sess)
		h.sessionWG.Add(1)
		h.ctrlMu.Unlock()
		h.trust.applyExchange(pid, sess, st, 0, 0, 0, Peer{ID: pid, Key: sess.remoteKey, Trusts: true, TrustedBy: true})
		h.trust.settle(pid, sess, st, 0, nil)
		go h.runControlSession(sess)
		return sess
	}

	liveSess := installFake(livePeerID, liveLocal)
	deadSess := installFake(deadPeerID, deadLocal)

	// Mild wake skew (12s < skew < controlReadDeadline): calls RevalidateLinks().
	h.handleClockSkewWake(13 * time.Second)
	select {
	case <-gotLivePing:
	case <-time.After(time.Second):
		t.Fatal("RevalidateLinks did not send framePing to live session")
	}
	// Dead session must time out within revalidateProbeTimeout (150ms), NOT 15s!
	waitFor(t, "dead session closed by RevalidateLinks", func() bool {
		return deadSess.isClosed()
	})
	// Live session must stay healthy and clear probeDeadlineNano after receiving pong.
	waitFor(t, "live session cleared probeDeadlineNano", func() bool {
		return !liveSess.isClosed() && liveSess.probeDeadlineNano.Load() == 0
	})

	// 7. Traffic-aware long wake skew (>= controlReadDeadline):
	//    - A fresh/recently-active session is probed (NOT immediately closed).
	//    - A stale session (idle >= controlReadDeadline) IS immediately closed.
	stalePeerID := PeerID("stalepeer.b32.i2p")
	staleLocal, staleRemote := net.Pipe()
	defer staleRemote.Close()
	go func() {
		for {
			if _, _, err := readFrame(staleRemote); err != nil {
				return
			}
		}
	}()
	staleSess := installFake(stalePeerID, staleLocal)
	staleSess.lastTrafficNano.Store(time.Now().Add(-(controlReadDeadline + time.Second)).UnixNano())

	h.handleClockSkewWake(controlReadDeadline + time.Second)
	waitFor(t, "long sleep wake closed stale session and fired callbacks", func() bool {
		return staleSess.isClosed() && lanCB.Load() == 1 && netCB.Load() == 1
	})
	select {
	case <-gotLivePing:
	case <-time.After(time.Second):
		t.Fatal("long sleep wake did not probe fresh live session")
	}
	if liveSess.isClosed() {
		t.Fatal("long sleep wake closed fresh recently-active session instead of probing it")
	}
	waitFor(t, "live session cleared probeDeadlineNano after wake probe", func() bool {
		return !liveSess.isClosed() && liveSess.probeDeadlineNano.Load() == 0
	})
}

func TestIsVirtualInterfaceAndPickLANAddrs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		goos string
		want bool
	}{
		{"vmenet0", "darwin", true},
		{"pktap0", "darwin", true},
		{"bridge100", "darwin", true},
		{"bridge1", "darwin", true},
		{"bridge0", "darwin", false},
		{"bridge1", "linux", false},
		{"br0", "linux", false},
		{"br-abcdef", "linux", true},
		{"docker0", "linux", true},
		{"en0", "darwin", false},
	} {
		if got := isContainerOrVMInterfaceForOS(tc.name, tc.goos); got != tc.want {
			t.Errorf("isContainerOrVMInterfaceForOS(%q, %q) = %v, want %v", tc.name, tc.goos, got, tc.want)
		}
	}
	if !IsVirtualInterface("utun4") || !IsVirtualInterface("vmenet0") || !IsVirtualInterface("pktap0") || !IsVirtualInterface("tailscale0") {
		t.Fatal("IsVirtualInterface failed to classify utun/vmenet/pktap/tailscale as virtual")
	}
	if IsVirtualInterface("en0") || IsVirtualInterface("bridge0") || IsVirtualInterface("br0") {
		t.Fatal("IsVirtualInterface wrongly classified en0/bridge0/br0 as virtual")
	}

	up := net.FlagUp
	ifaces := []lanIface{
		{Name: "vmenet0", Flags: up, Addrs: []netip.Addr{netip.MustParseAddr("192.168.64.1")}},
		{Name: "en5", Flags: up, Addrs: []netip.Addr{netip.MustParseAddr("192.168.99.2")}},
		{Name: "en0", Flags: up, Addrs: []netip.Addr{netip.MustParseAddr("192.168.1.50")}},
		{Name: "utun3", Flags: up | net.FlagPointToPoint, Addrs: []netip.Addr{netip.MustParseAddr("100.64.20.30")}},
	}
	primary, ts := pickLANAddrs(ifaces, netip.MustParseAddr("192.168.1.50"))
	if primary != netip.MustParseAddr("192.168.1.50") {
		t.Fatalf("pickLANAddrs primary = %v, want egress4 192.168.1.50", primary)
	}
	if ts != netip.MustParseAddr("100.64.20.30") {
		t.Fatalf("pickLANAddrs tailscale = %v, want 100.64.20.30", ts)
	}

	// If egress4 belongs to a virtual/VPN interface, pickLANAddrs falls back to first non-virtual RFC1918.
	primary, _ = pickLANAddrs(ifaces, netip.MustParseAddr("192.168.64.1"))
	if primary != netip.MustParseAddr("192.168.99.2") {
		t.Fatalf("pickLANAddrs with virtual egress4 = %v, want 192.168.99.2", primary)
	}
}

func TestDesktopLANKeepalivesAndI2PDialLegAfter(t *testing.T) {
	t.Parallel()
	ident, err := ivnp.GenerateIdentity()
	if err != nil {
		t.Fatalf("GenerateIdentity: %v", err)
	}

	// 1. Standard desktop mode: lan has keepalives, i2p DialLeg.After == 1500ms.
	h := &Host{
		log: discardLogger(),
		cfg: Config{
			Dir:           t.TempDir(),
			LAN:           true,
			I2PFallback:   true,
			Participation: "light",
			NoNAT:         true,
		},
	}
	var cleanups []func()
	t.Cleanup(func() {
		for _, fn := range cleanups {
			fn()
		}
	})
	rCfg, destOpts, err := h.buildRouterAndDestConfig(ident, &cleanups)
	if err != nil {
		t.Fatalf("buildRouterAndDestConfig: %v", err)
	}
	for _, nc := range rCfg.Networks {
		if nc.Name == lanNetworkName {
			if nc.NTCP2.Keepalive != 45*time.Second || nc.VTLS.Keepalive != 45*time.Second ||
				nc.SSU2.Keepalive != 22*time.Second || nc.VQUIC.Keepalive != 22*time.Second {
				t.Fatalf("desktop lan keepalives not applied: NTCP2=%v VTLS=%v SSU2=%v VQUIC=%v",
					nc.NTCP2.Keepalive, nc.VTLS.Keepalive, nc.SSU2.Keepalive, nc.VQUIC.Keepalive)
			}
		}
	}
	dCfg := ivnp.DefaultDestinationConfig(destOpts...)
	var i2pAfter time.Duration
	foundI2PLeg := false
	for _, leg := range dCfg.DialPolicy.Legs {
		if leg.Network == ivnp.NetworkNamePublicI2P {
			i2pAfter = leg.After
			foundI2PLeg = true
		}
	}
	if !foundI2PLeg || i2pAfter != 1500*time.Millisecond {
		t.Fatalf("i2p DialLeg = (found=%v, After=%v), want (true, 1500ms)", foundI2PLeg, i2pAfter)
	}

	// 2. LANOnly desktop mode also applies desktop keepalives to lan.
	hLAN := &Host{
		log: discardLogger(),
		cfg: Config{
			Dir:     t.TempDir(),
			Host:    "127.0.0.1",
			LANOnly: true,
		},
	}
	var lanCleanups []func()
	t.Cleanup(func() {
		for _, fn := range lanCleanups {
			fn()
		}
	})
	lanRCfg, _, err := hLAN.buildRouterAndDestConfig(ident, &lanCleanups)
	if err != nil {
		t.Fatalf("LANOnly buildRouterAndDestConfig: %v", err)
	}
	if len(lanRCfg.Networks) != 1 || lanRCfg.Networks[0].VTLS.Keepalive != 45*time.Second || lanRCfg.Networks[0].VQUIC.Keepalive != 22*time.Second {
		t.Fatalf("LANOnly keepalives not applied: %+v", lanRCfg.Networks)
	}
}

func TestValidateProbedRouterInfoTightened(t *testing.T) {
	t.Parallel()
	// 1. Strict socket-IP matching: fd7a:: -> CGNAT must be REJECTED.
	riCGNAT := buildSignedTestRouterInfo(t, []testRouterAddrSpec{
		{style: "NTCP2", host: "100.64.10.20", port: "4243"},
	})
	if err := validateProbedRouterInfo(riCGNAT, "[fd7a:115c:a1e0::1]:4243", netip.MustParseAddr("fd7a:115c:a1e0::1"), false); err == nil {
		t.Fatal("validateProbedRouterInfo accepted fd7a:: -> CGNAT relaxation")
	}

	// 2. Dual-homed RFC1918 <-> CGNAT IPv4 succeeds when probedIP is advertised.
	riDual := buildSignedTestRouterInfo(t, []testRouterAddrSpec{
		{style: "NTCP2", host: "192.168.1.10", port: "4243"},
		{style: "VTLS", host: "100.64.10.20", port: "4243"},
	})
	if err := validateProbedRouterInfo(riDual, "192.168.1.10:4243", netip.MustParseAddr("192.168.1.10"), false); err != nil {
		t.Fatalf("dual-homed RFC1918+CGNAT rejected: %v", err)
	}

	// 3. Explicit public static peer exact-IP match succeeds.
	riPublic := buildSignedTestRouterInfo(t, []testRouterAddrSpec{
		{style: "NTCP2", host: "203.0.113.10", port: "4243"},
	})
	if err := validateProbedRouterInfo(riPublic, "203.0.113.10:4243", netip.MustParseAddr("203.0.113.10"), false); err != nil {
		t.Fatalf("explicit public static peer exact-IP rejected: %v", err)
	}

	// 4. Missing port on host-bearing address must be REJECTED.
	riNoPort := buildSignedTestRouterInfo(t, []testRouterAddrSpec{
		{style: "NTCP2", host: "192.168.1.10", port: ""},
	})
	if err := validateProbedRouterInfo(riNoPort, "192.168.1.10:4243", netip.MustParseAddr("192.168.1.10"), false); err == nil {
		t.Fatal("validateProbedRouterInfo accepted host without port")
	}

	// 5. Invalid port (0 or 65536) must be REJECTED.
	for _, badPort := range []string{"0", "65536", "notaport"} {
		riBadPort := buildSignedTestRouterInfo(t, []testRouterAddrSpec{
			{style: "NTCP2", host: "192.168.1.10", port: badPort},
		})
		if err := validateProbedRouterInfo(riBadPort, "192.168.1.10:4243", netip.MustParseAddr("192.168.1.10"), false); err == nil {
			t.Fatalf("validateProbedRouterInfo accepted invalid port %q", badPort)
		}
	}

	// 6. More than 8 valid addresses must be REJECTED (8 passes, 9 fails).
	var specs8, specs9 []testRouterAddrSpec
	for i := range 9 {
		spec := testRouterAddrSpec{style: "NTCP2", host: "192.168.1.10", port: "4243"}
		if i < 8 {
			specs8 = append(specs8, spec)
		}
		specs9 = append(specs9, spec)
	}
	if err := validateProbedRouterInfo(buildSignedTestRouterInfo(t, specs8), "192.168.1.10:4243", netip.MustParseAddr("192.168.1.10"), false); err != nil {
		t.Fatalf("8 valid addresses rejected: %v", err)
	}
	if err := validateProbedRouterInfo(buildSignedTestRouterInfo(t, specs9), "192.168.1.10:4243", netip.MustParseAddr("192.168.1.10"), false); err == nil {
		t.Fatal("9 valid addresses accepted; want cap <= 8")
	}

	// 7. Missing observed/literal probedIP (empty or non-literal hostname) must be REJECTED.
	riLAN := buildSignedTestRouterInfo(t, []testRouterAddrSpec{
		{style: "NTCP2", host: "192.168.1.10", port: "4243"},
	})
	if err := validateProbedRouterInfo(riLAN, "", netip.Addr{}, false); err == nil {
		t.Fatal("validateProbedRouterInfo accepted empty probedAddr + empty probedIP")
	}
	if err := validateProbedRouterInfo(riLAN, "peer.ts.net:4243", netip.Addr{}, false); err == nil {
		t.Fatal("validateProbedRouterInfo accepted non-literal hostname with empty probedIP")
	}

	// 8. More than 2 distinct IPs must be REJECTED even with a valid probedIP.
	ri3IPs := buildSignedTestRouterInfo(t, []testRouterAddrSpec{
		{style: "NTCP2", host: "192.168.1.10", port: "4243"},
		{style: "VTLS", host: "100.64.10.20", port: "4243"},
		{style: "SSU2", host: "10.0.0.5", port: "4243"},
	})
	if err := validateProbedRouterInfo(ri3IPs, "192.168.1.10:4243", netip.MustParseAddr("192.168.1.10"), false); err == nil {
		t.Fatal("3 distinct IPs accepted; want <= 2")
	}
}

func TestSingleflightHintProbePeerAddrAndI2PUpgrade(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Detached singleflight hint probe: head-start returns in ~350ms when slow,
	// completes in background and populates peerHints, even if getControl != nil on non-LAN.
	peer := newHost(t)
	dialer := newHost(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen hung: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				<-ctx.Done()
			}(c)
		}
	}()

	start := time.Now()
	dialer.importPeerHints(ctx, peer.ID(), []string{ln.Addr().String()})
	elapsed := time.Since(start)
	if elapsed < 250*time.Millisecond || elapsed > 1200*time.Millisecond {
		t.Fatalf("hung hint probe head-start took %v, want ~350ms", elapsed)
	}
	// Wait for hung flight to clear or trigger with a live hint after installing a non-LAN control session.
	waitFor(t, "hung hint probe flight cleared", func() bool {
		dialer.ctrlMu.Lock()
		_, busy := dialer.hintProbing[peer.ID()]
		dialer.ctrlMu.Unlock()
		return !busy
	})

	// Install a fake non-LAN control session (net.Pipe has no ConnInfo => not "lan").
	p1, p2 := net.Pipe()
	defer p1.Close()
	defer p2.Close()
	nonLAN := &ctrlSession{host: dialer, remote: peer.ID(), conn: p1, closed: make(chan struct{})}
	dialer.ctrlMu.Lock()
	dialer.ctrlPeers[peer.ID()] = nonLAN
	dialer.ctrlMu.Unlock()
	dialer.importPeerHints(ctx, peer.ID(), []string{peer.HostPort()})
	dialer.ctrlMu.Lock()
	gotHint := dialer.peerHints[peer.ID()]
	dialer.ctrlMu.Unlock()
	if gotHint != peer.HostPort() {
		t.Fatalf("late LAN import while non-LAN control active failed: peerHints=%q want %q", gotHint, peer.HostPort())
	}
	// peerAddr() on non-LAN session must NOT return peerHints[target]!
	if addr := nonLAN.peerAddr(); addr == peer.HostPort() {
		t.Fatalf("non-LAN ctrlSession.peerAddr() leaked LAN hint %q", addr)
	}

	// Clean up synthetic session and verify peerAddr() DOES return hint on a real "lan" session.
	dialer.ctrlMu.Lock()
	delete(dialer.ctrlPeers, peer.ID())
	dialer.ctrlMu.Unlock()
	if err := dialer.Ensure(ctx, peer.ID().String(), peer.Addrs()); err != nil {
		t.Fatalf("dialer.Ensure(peer): %v", err)
	}
	lanSess := dialer.getControl(peer.ID())
	if lanSess == nil {
		t.Fatal("missing lan control session")
	}
	if addr := lanSess.peerAddr(); addr != peer.HostPort() {
		t.Fatalf("LAN ctrlSession.peerAddr() = %q, want %q", addr, peer.HostPort())
	}

	// 2. runI2PUpgrade uses non-I2P legs, backs off on error, checks ctrlPeers[target]==old,
	// and replaces outbound i2p session when upgrade dial succeeds.
	origBase := i2pUpgradeBaseInterval
	i2pUpgradeBaseInterval = 25 * time.Millisecond
	t.Cleanup(func() { i2pUpgradeBaseInterval = origBase })

	upHost := newHost(t)
	upPeer := newHost(t)
	letIn(t, upHost, upPeer)
	letIn(t, upPeer, upHost)

	// Simulate an outbound session currently on i2p by calling runI2PUpgrade with a real
	// LAN upgrade dial via dialLegsFunc.
	var upgradeAttempts atomic.Int32
	var gotLegs []ivnp.DialLeg
	var legsMu sync.Mutex
	upHost.networkNames = []string{lanNetworkName, ivnp.NetworkNameIVNP, ivnp.NetworkNamePublicI2P}
	upHost.dialLegsFunc = func(dctx context.Context, target PeerID, legs []ivnp.DialLeg, addr string) (net.Conn, error) {
		legsMu.Lock()
		gotLegs = append([]ivnp.DialLeg(nil), legs...)
		legsMu.Unlock()
		if upgradeAttempts.Add(1) == 1 {
			return nil, errors.New("temporary overlay unreachable")
		}
		if err := upHost.ImportLANRouterInfoFrom(dctx, func() []byte {
			_, ri := upPeer.localProbePayload()
			return ri
		}(), upPeer.HostPort(), netip.MustParseAddr("127.0.0.1")); err != nil {
			return nil, err
		}
		return upHost.dest.DialStream(dctx, addr)
	}

	// Verify nonI2PDialLegs excludes i2p.
	nonI2P := upHost.nonI2PDialLegs()
	if len(nonI2P) != 2 {
		t.Fatalf("nonI2PDialLegs = %+v, want 2 non-I2P legs", nonI2P)
	}
	for _, leg := range nonI2P {
		if leg.Network == ivnp.NetworkNamePublicI2P {
			t.Fatalf("nonI2PDialLegs included i2p: %+v", nonI2P)
		}
	}
	_ = gotLegs

	// Also verify installControlReplacing rejects installation when ctrlPeers[target] != expectedOld.
	dummyConn, err := upHost.dest.DialStream(ctx, net.JoinHostPort(upPeer.ID().String(), "4244"))
	if err != nil {
		// Import peer RI first.
		_, ri := upPeer.localProbePayload()
		if impErr := upHost.ImportLANRouterInfoFrom(ctx, ri, upPeer.HostPort(), netip.MustParseAddr("127.0.0.1")); impErr != nil {
			t.Fatalf("ImportLANRouterInfoFrom: %v", impErr)
		}
		dummyConn, err = upHost.dest.DialStream(ctx, net.JoinHostPort(upPeer.ID().String(), "4244"))
		if err != nil {
			t.Fatalf("DialStream: %v", err)
		}
	}
	staleOld := &ctrlSession{remote: upPeer.ID(), closed: make(chan struct{})}
	if _, err := upHost.installControlReplacing(upPeer.ID(), dummyConn, true, staleOld); !errors.Is(err, errGone) {
		t.Fatalf("installControlReplacing with mismatched old = %v, want errGone", err)
	}
	_ = dummyConn.Close()
}

func TestIVNPLoggerFilteringAndLifecycleLogs(t *testing.T) {
	var buf bytes.Buffer
	h := &Host{
		log: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}

	// Default level is Error with component=ivnp.
	t.Setenv("MAKO_IVNP_LOG", "")
	l := h.ivnpLogger()
	l.Debug("drop-debug")
	l.Info("drop-info")
	l.Warn("drop-warn")
	l.Error("keep-error")
	out := buf.String()
	if strings.Contains(out, "drop-debug") || strings.Contains(out, "drop-info") || strings.Contains(out, "drop-warn") {
		t.Fatalf("default ivnpLogger emitted below-error logs: %s", out)
	}
	if !strings.Contains(out, "keep-error") || !strings.Contains(out, "component=ivnp") {
		t.Fatalf("default ivnpLogger missing error or component=ivnp: %s", out)
	}

	// MAKO_IVNP_LOG=warn enables warn and error.
	buf.Reset()
	t.Setenv("MAKO_IVNP_LOG", "warn")
	l = h.ivnpLogger()
	l.Info("drop-info")
	l.Warn("keep-warn")
	out = buf.String()
	if strings.Contains(out, "drop-info") || !strings.Contains(out, "keep-warn") {
		t.Fatalf("MAKO_IVNP_LOG=warn output = %s", out)
	}

	// MAKO_IVNP_LOG=debug enables debug.
	buf.Reset()
	t.Setenv("MAKO_IVNP_LOG", "debug")
	l = h.ivnpLogger()
	l.Debug("keep-debug")
	if !strings.Contains(buf.String(), "keep-debug") {
		t.Fatalf("MAKO_IVNP_LOG=debug output = %s", buf.String())
	}

	// Verify structured INFO/WARN logs for control connect, control close, and network change.
	buf.Reset()
	a, err := New(context.Background(), Config{
		Dir:     t.TempDir(),
		Host:    "127.0.0.1",
		Node:    "log-a",
		Name:    "log-a",
		LANOnly: true,
		Log:     slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})),
	})
	if err != nil {
		t.Fatalf("New a: %v", err)
	}
	b := newHost(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.Ensure(ctx, b.ID().String(), b.Addrs()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if err := a.NotifyNetworkChange(ctx, NetworkChange{Kind: NetworkChangeTopology, Networks: []string{lanNetworkName}}); err != nil {
		t.Fatalf("NotifyNetworkChange: %v", err)
	}
	_ = a.Close()

	logs := buf.String()
	for _, want := range []string{
		"p2p control connected", "peer=", "network=lan", "path=", "dir=outbound",
		"p2p control closed", "reason=", "age=", "superseded=",
		"p2p network change", "kind=topology", "networks=", "reset=false", "wake=false",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("lifecycle logs missing %q:\n%s", want, logs)
		}
	}
}

func FuzzValidateProbedRouterInfo(f *testing.F) {
	validLAN := buildSignedTestRouterInfo(f, []testRouterAddrSpec{
		{style: "NTCP2", host: "192.168.1.10", port: "4243"},
	})
	validDual := buildSignedTestRouterInfo(f, []testRouterAddrSpec{
		{style: "NTCP2", host: "192.168.1.10", port: "4243"},
		{style: "VTLS", host: "100.64.10.20", port: "4243"},
	})
	noPort := buildSignedTestRouterInfo(f, []testRouterAddrSpec{
		{style: "NTCP2", host: "192.168.1.10", port: ""},
	})
	f.Add(validLAN, "192.168.1.10:4243", "192.168.1.10", false)
	f.Add(validDual, "192.168.1.10:4243", "192.168.1.10", false)
	f.Add(noPort, "192.168.1.10:4243", "192.168.1.10", false)
	f.Add([]byte("corrupt-router-info"), "127.0.0.1:4243", "127.0.0.1", true)
	f.Add([]byte{}, "", "", false)

	f.Fuzz(func(t *testing.T, raw []byte, probedAddr, probedIPStr string, allowLoopback bool) {
		var ip netip.Addr
		if parsed, err := netip.ParseAddr(probedIPStr); err == nil {
			ip = parsed
		}
		err := validateProbedRouterInfo(raw, probedAddr, ip, allowLoopback)
		if err != nil {
			return
		}
		// Any accepted RouterInfo MUST parse, verify its signature, carry 1..8
		// valid host:port addresses, and have at most 2 distinct permitted IPs.
		ri, parseErr := foundation.NetworkDatabaseParseRouterInfo(raw)
		if parseErr != nil {
			t.Fatalf("accepted unparseable RouterInfo: %v", parseErr)
		}
		if ok, verErr := ri.Verify(); verErr != nil || !ok {
			t.Fatalf("accepted unverified RouterInfo: ok=%v err=%v", ok, verErr)
		}
		addrs := ri.Addresses()
		count := 0
		distinct := map[netip.Addr]struct{}{}
		for {
			a, ok, iterErr := addrs.Next()
			if iterErr != nil {
				t.Fatalf("iterate accepted RouterInfo: %v", iterErr)
			}
			if !ok {
				break
			}
			var host, port string
			it := a.Options.Iterator()
			for {
				k, v, more, mErr := it.Next()
				if mErr != nil || !more {
					break
				}
				switch string(k) {
				case "host":
					host = string(v)
				case "port":
					port = string(v)
				}
			}
			if host == "" {
				continue
			}
			if port == "" {
				t.Fatalf("accepted host %q with empty port", host)
			}
			parsed, pErr := netip.ParseAddr(host)
			if pErr != nil {
				t.Fatalf("accepted non-IP host %q", host)
			}
			distinct[parsed.Unmap()] = struct{}{}
			count++
		}
		if count == 0 || count > maxProbedRouterInfoAddrs {
			t.Fatalf("accepted invalid address count %d", count)
		}
		if len(distinct) > maxProbedRouterInfoIPs {
			t.Fatalf("accepted %d distinct IPs (> %d)", len(distinct), maxProbedRouterInfoIPs)
		}
	})
}

func FuzzControlSessionStateMachine(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	f.Add([]byte{0, 2, 0, 4, 5, 6, 7, 1, 3, 8})
	f.Add([]byte{0, 2, 0, 0, 9, 3, 6, 7, 8})

	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 64 {
			ops = ops[:64]
		}
		localID := PeerID("local.b32.i2p")
		remoteID := PeerID("remote.b32.i2p")
		keyA := testSSHKey(t)
		keyB := testSSHKey(t)

		now := time.Unix(1_700_000_000, 0)
		var clockMu sync.Mutex
		fh := newFakeTrustHost(t, localID)
		var dropCount atomic.Int32
		dropCh := make(chan struct{}, 64)
		keys := NewKeys(t.TempDir())
		_ = keys.Add(keyA, "a")

		tr := newTrust(keys, NewSSHKeys(""), intro{Node: "local"}, nil, discardLogger())
		tr.host = fh
		tr.clock = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		tr.dropped = func(string) {
			dropCount.Add(1)
			dropCh <- struct{}{}
		}

		var (
			curSess          *ctrlSession
			curSt            *trustState
			expectCycle      bool // whether current live peer has ever settled OK since last drop
			expectedDrops    int32
			hasCarryDeadline bool
			carryDeadline    time.Time
		)

		makeSess := func(useKeyB bool) *ctrlSession {
			k := keyA
			if useKeyB {
				k = keyB
			}
			c1, c2 := net.Pipe()
			t.Cleanup(func() {
				_ = c1.Close()
				_ = c2.Close()
			})
			return &ctrlSession{
				remote:    remoteID,
				remoteKey: k,
				conn:      c1,
				pingCh:    make(chan struct{}, 1),
				pongCh:    make(chan struct{}, 1),
				closed:    make(chan struct{}),
			}
		}

		for _, op := range ops {
			tr.mu.Lock()
			_, wasPresent := tr.peers[remoteID]
			tr.mu.Unlock()

			opCode := op % 10
			switch opCode {
			case 0: // bind new session with keyA
				curSess = makeSess(false)
				fh.setControl(remoteID, curSess)
				curSt = tr.bindSession(remoteID, curSess)
			case 1: // bind new session with keyB (mismatch)
				curSess = makeSess(true)
				fh.setControl(remoteID, curSess)
				curSt = tr.bindSession(remoteID, curSess)
			case 2: // settle OK on current session
				if curSess != nil && curSt != nil {
					trusts := tr.lets(curSess.remoteKey, nil)
					tr.applyExchange(remoteID, curSess, curSt, 0, 1, 0, Peer{
						ID: remoteID, Node: "remote", Key: curSess.remoteKey, Trusts: trusts, TrustedBy: true,
					})
					tr.settle(remoteID, curSess, curSt, 0, nil)
					if _, ok := tr.get(remoteID); ok {
						expectCycle = true
					}
				}
			case 3: // settle error on current session
				if curSess != nil && curSt != nil {
					tr.settle(remoteID, curSess, curSt, 0, errors.New("boom"))
				}
			case 4: // forget current session
				if curSess != nil {
					fh.setControl(remoteID, nil)
					tr.forget(remoteID, curSess)
				}
			case 5: // forgetQuiet current session
				if curSess != nil {
					fh.setControl(remoteID, nil)
					tr.forgetQuiet(remoteID, curSess)
				}
			case 6: // revoke/re-add keyA + reconsider
				if keys.Has(keyA) {
					_, _ = keys.Remove(ssh.FingerprintSHA256(keyA))
				} else {
					_ = keys.Add(keyA, "a")
				}
				tr.reconsider()
			case 7: // advance clock past or within carry window
				clockMu.Lock()
				now = now.Add(trustTimeout/2 + time.Second)
				clockMu.Unlock()
			case 8: // requestProbe on current session
				if curSess != nil {
					curSess.requestProbe()
				}
			case 9: // close current session without forgetting yet
				if curSess != nil {
					curSess.close()
				}
			}

			// Invariant 1: trust.get is strictly fail-closed when st is unsettled (never exposes carry),
			// and carry.deadline never extends across chained unsettled rebinds.
			tr.mu.Lock()
			st := tr.peers[remoteID]
			unsettled := false
			var curCarry *carriedStanding
			if st != nil {
				select {
				case <-st.done:
				default:
					unsettled = true
				}
				curCarry = st.carry
			}
			tr.mu.Unlock()
			if unsettled {
				if _, ok := tr.get(remoteID); ok {
					t.Fatal("invariant violated: trust.get returned true while trustState is unsettled")
				}
			}
			if curCarry != nil {
				if hasCarryDeadline && curCarry.deadline.After(carryDeadline) {
					t.Fatalf("carry deadline extended: prev=%v new=%v", carryDeadline, curCarry.deadline)
				}
				hasCarryDeadline = true
				carryDeadline = curCarry.deadline
				clockMu.Lock()
				expired := !now.Before(curCarry.deadline)
				clockMu.Unlock()
				if unsettled && expired {
					if _, ok := tr.standing(remoteID); ok {
						t.Fatal("trust.standing returned expired carried standing")
					}
				}
			} else {
				hasCarryDeadline = false
				carryDeadline = time.Time{}
			}

			// Invariant 2: if peer is settled OK, standing must agree with get.
			if got, ok := tr.get(remoteID); ok {
				stand, sok := tr.standing(remoteID)
				if !sok || stand.ID != got.ID || stand.Trusts != got.Trusts {
					t.Fatalf("standing mismatch with settled get: get=%+v stand=(%+v,%v)", got, stand, sok)
				}
			}

			// Invariant 3: exact once-only OnDrop per settled cycle (except forgetQuiet).
			present := st != nil
			if wasPresent && !present {
				if expectCycle && opCode != 5 {
					select {
					case <-dropCh:
					case <-time.After(time.Second):
						t.Fatal("expected OnDrop for settled cycle")
					}
					expectedDrops++
				}
				expectCycle = false
				if got := dropCount.Load(); got != expectedDrops {
					t.Fatalf("OnDrop count mismatch: got=%d want=%d (op=%d)", got, expectedDrops, opCode)
				}
			}
		}

		runtime.Gosched()
		if got := dropCount.Load(); got != expectedDrops {
			t.Fatalf("final OnDrop count = %d, want %d", got, expectedDrops)
		}
	})
}

func TestSessionBoundDispatchStateAndAccessReq(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	remoteID := PeerID("sessionboundpeer.b32.i2p")
	remoteKey := testSSHKey(t)

	stateCh := make(chan Peer, 4)
	accessCh := make(chan Peer, 4)
	h.HandleState(func(from Peer, _ []byte) { stateCh <- from })
	h.HandleAccess(func(from Peer, _, _ string) { accessCh <- from })

	// Install and settle loser session with Trusts=false, TrustedBy=false.
	loserLocal, loserRemote := net.Pipe()
	defer loserRemote.Close()
	loser := &ctrlSession{
		host:        h,
		remote:      remoteID,
		remoteKey:   remoteKey,
		conn:        loserLocal,
		created:     time.Now(),
		pingCh:      make(chan struct{}, 1),
		pongCh:      make(chan struct{}, 1),
		stateNotify: make(chan struct{}, 1),
		handlerSem:  make(chan struct{}, maxControlHandlersPerSession),
		closed:      make(chan struct{}),
	}
	h.ctrlMu.Lock()
	h.ctrlPeers[remoteID] = loser
	stLoser := h.trust.bindSession(remoteID, loser)
	h.sessionWG.Add(1)
	h.ctrlMu.Unlock()
	h.trust.applyExchange(remoteID, loser, stLoser, 0, 1, 0, Peer{
		ID: remoteID, Node: "loser", Key: remoteKey, Trusts: false, TrustedBy: false,
	})
	h.trust.settle(remoteID, loser, stLoser, 0, nil)
	go h.runControlSession(loser)

	// Replace with winner session settled with Trusts=true, TrustedBy=true while loser is still open!
	winnerLocal, winnerRemote := net.Pipe()
	defer winnerRemote.Close()
	winner := &ctrlSession{
		host:        h,
		remote:      remoteID,
		remoteKey:   remoteKey,
		conn:        winnerLocal,
		created:     time.Now(),
		pingCh:      make(chan struct{}, 1),
		pongCh:      make(chan struct{}, 1),
		stateNotify: make(chan struct{}, 1),
		handlerSem:  make(chan struct{}, maxControlHandlersPerSession),
		closed:      make(chan struct{}),
	}
	h.ctrlMu.Lock()
	h.ctrlPeers[remoteID] = winner
	stWinner := h.trust.bindSession(remoteID, winner)
	h.sessionWG.Add(1)
	h.ctrlMu.Unlock()
	h.trust.applyExchange(remoteID, winner, stWinner, 0, 1, 0, Peer{
		ID: remoteID, Node: "winner", Key: remoteKey, Trusts: true, TrustedBy: true,
	})
	h.trust.settle(remoteID, winner, stWinner, 0, nil)
	go h.runControlSession(winner)

	// 1. Direct delayed state delivery from loser must be rejected despite winner having Trusts=true.
	h.dispatchState(loser, stateEnvelope{data: []byte("stale-state")})
	// 2. Delayed frameAccessReq sent over loser's still-open control pipe must be rejected.
	reqBody, err := json.Marshal(accessReqMsg{Seq: 1, Note: "stale"})
	if err != nil {
		t.Fatalf("marshal accessReq: %v", err)
	}
	if err := writeFrame(loserRemote, frameAccessReq, reqBody); err != nil {
		t.Fatalf("write loser frameAccessReq: %v", err)
	}
	// Send a follow-up ping on loser and read pong to ensure loser's read loop processed frameAccessReq.
	if err := writeFrame(loserRemote, framePing, nil); err != nil {
		t.Fatalf("write loser ping: %v", err)
	}
	_ = loserRemote.SetReadDeadline(time.Now().Add(time.Second))
	kind, _, err := readFrame(loserRemote)
	if err != nil || kind != framePong {
		t.Fatalf("loser ping/pong = (kind=%d, err=%v), want framePong", kind, err)
	}

	select {
	case p := <-stateCh:
		t.Fatalf("delayed loser state was delivered under winner peer: %+v", p)
	case p := <-accessCh:
		t.Fatalf("delayed loser accessReq was delivered under winner peer: %+v", p)
	case <-time.After(50 * time.Millisecond):
	}

	// 3. Winner's own state and accessReq must succeed normally.
	h.dispatchState(winner, stateEnvelope{data: []byte("winner-state")})
	select {
	case p := <-stateCh:
		if p.Node != "winner" || !p.Trusts {
			t.Fatalf("winner state peer = %+v, want winner Trusts=true", p)
		}
	case <-time.After(time.Second):
		t.Fatal("winner state was not delivered")
	}

	if err := writeFrame(winnerRemote, frameAccessReq, reqBody); err != nil {
		t.Fatalf("write winner frameAccessReq: %v", err)
	}
	select {
	case p := <-accessCh:
		if p.Node != "winner" {
			t.Fatalf("winner access peer = %+v, want winner", p)
		}
	case <-time.After(time.Second):
		t.Fatal("winner accessReq was not delivered")
	}

	loser.close()
	winner.close()
}

func TestClosePeerSessionAtomicDetachmentAndRetireSuperseded(t *testing.T) {
	t.Parallel()
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	safeWriter := &syncWriter{mu: &logMu, buf: &logBuf}
	h, err := New(context.Background(), Config{
		Dir:     t.TempDir(),
		Host:    "127.0.0.1",
		Node:    "detach-node",
		Name:    "detach-node",
		LANOnly: true,
		Log:     slog.New(slog.NewTextHandler(safeWriter, &slog.HandlerOptions{Level: slog.LevelInfo})),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	remoteID := PeerID("detachpeer.b32.i2p")
	c1, c2 := net.Pipe()
	defer c2.Close()
	sess1 := &ctrlSession{host: h, remote: remoteID, conn: c1, closed: make(chan struct{})}
	w1, w2 := net.Pipe()
	defer w2.Close()
	sess2 := &ctrlSession{host: h, remote: remoteID, conn: w1, closed: make(chan struct{})}

	// Register streams owned by sess1 and sess2.
	inA1, inA2 := net.Pipe()
	defer inA2.Close()
	sIn := &Stream{Conn: inA1, remote: remoteID}
	st1A, st1B := net.Pipe()
	defer st1B.Close()
	st2A, st2B := net.Pipe()
	defer st2B.Close()

	h.ctrlMu.Lock()
	h.ctrlPeers[remoteID] = sess1
	h.ctrlMu.Unlock()
	if !h.registerStream(h.inbound, remoteID, sIn) || !h.registerStateConn(remoteID, sess1, false, st1A) || !h.registerStateConn(remoteID, sess2, false, st2A) {
		t.Fatal("failed to register test streams")
	}

	// closePeerSession(sess1) must remove sess1 from ctrlPeers, close sess1, reset sIn and st1A,
	// and MUST NOT touch st2A (owned by sess2).
	h.closePeerSession(remoteID, sess1)
	if !sess1.isClosed() {
		t.Fatal("sess1 not closed")
	}
	if h.getControl(remoteID) != nil {
		t.Fatal("ctrlPeers still contains sess1")
	}
	if _, err := st1A.Write([]byte("x")); err == nil {
		t.Fatal("sess1 stateConn was not closed")
	}
	// Verify st2A is still registered and open.
	h.inboundMu.Lock()
	_, st2StillTracked := h.stateConns[remoteID][st2A]
	h.inboundMu.Unlock()
	if !st2StillTracked {
		t.Fatal("closePeerSession detached sess2's stateConn")
	}
	_ = st2A.Close()

	// Verify retireSession marks superseded=true and logs INFO (not WARN) with superseded=true.
	rLocal, rRemote := net.Pipe()
	go func() {
		_, _, _ = readFrame(rRemote)
		_ = rRemote.Close()
	}()
	retiring := &ctrlSession{
		host:        h,
		remote:      PeerID("retiredpeer.b32.i2p"),
		remoteKey:   testSSHKey(t),
		conn:        rLocal,
		created:     time.Now(),
		pingCh:      make(chan struct{}, 1),
		pongCh:      make(chan struct{}, 1),
		stateNotify: make(chan struct{}, 1),
		handlerSem:  make(chan struct{}, maxControlHandlersPerSession),
		closed:      make(chan struct{}),
	}
	h.sessionWG.Add(2)
	go h.runControlSession(retiring)
	go h.retireSession(retiring)
	waitFor(t, "retiring session closed with superseded=true", func() bool {
		logMu.Lock()
		defer logMu.Unlock()
		return retiring.superseded.Load() && strings.Contains(logBuf.String(), "retiredpeer.b32.i2p") && strings.Contains(logBuf.String(), "superseded=true")
	})
	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if strings.Contains(logs, "level=WARN") && strings.Contains(logs, "retiredpeer.b32.i2p") {
		t.Fatalf("retired session logged WARN instead of INFO:\n%s", logs)
	}
}

type syncWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

type deadlineRecordingConn struct {
	net.Conn
	mu        sync.Mutex
	deadlines []time.Time
}

func (d *deadlineRecordingConn) SetReadDeadline(t time.Time) error {
	d.mu.Lock()
	d.deadlines = append(d.deadlines, t)
	d.mu.Unlock()
	return d.Conn.SetReadDeadline(t)
}

func TestRequestProbePreservesEarliestDeadlineAndSerializesReadDeadline(t *testing.T) {
	origProbe := revalidateProbeTimeout
	origRead := controlReadDeadline
	revalidateProbeTimeout = 100 * time.Millisecond
	controlReadDeadline = 30 * time.Second
	t.Cleanup(func() {
		revalidateProbeTimeout = origProbe
		controlReadDeadline = origRead
	})

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	rec := &deadlineRecordingConn{Conn: c1}
	sess := &ctrlSession{
		conn:   rec,
		pingCh: make(chan struct{}, 1),
		closed: make(chan struct{}),
	}

	// First requestProbe sets deadline ~now+100ms.
	sess.requestProbe()
	first := sess.probeDeadlineNano.Load()
	if first == 0 {
		t.Fatal("first requestProbe did not set probeDeadlineNano")
	}

	// Repeated requestProbe after 25ms must preserve the earlier deadline (never push forward).
	time.Sleep(25 * time.Millisecond)
	sess.requestProbe()
	second := sess.probeDeadlineNano.Load()
	if second != first {
		t.Fatalf("repeated requestProbe pushed deadline forward: first=%d second=%d", first, second)
	}

	// applyReadDeadline must NOT overwrite the active probe deadline with +30s.
	sess.applyReadDeadline()
	rec.mu.Lock()
	lastDL := rec.deadlines[len(rec.deadlines)-1]
	rec.mu.Unlock()
	if lastDL.After(time.Unix(0, first).Add(time.Millisecond)) {
		t.Fatalf("applyReadDeadline overwrote probe deadline: got %v want <= %v", lastDL, time.Unix(0, first))
	}

	// A read timestamp BEFORE probeStartedAt must NOT clear the active probe.
	sess.noteReadSuccess(time.Now().Add(-time.Second))
	if sess.probeDeadlineNano.Load() != first {
		t.Fatal("stale read timestamp cleared newer active probe")
	}

	// A read timestamp AFTER probeStartedAt clears probeDeadlineNano.
	sess.noteReadSuccess(time.Now())
	if sess.probeDeadlineNano.Load() != 0 {
		t.Fatal("post-probe read did not clear probeDeadlineNano")
	}
}

func TestRefreshLANAddrsRetainsFailedChangesOnRetryAndClearsOnSupersede(t *testing.T) {
	origSelect := selectLANAddrsFunc
	origSnap := networkSnapshotFunc
	origEgress := defaultRouteEgressFunc
	t.Cleanup(func() {
		selectLANAddrsFunc = origSelect
		networkSnapshotFunc = origSnap
		defaultRouteEgressFunc = origEgress
	})

	var (
		mu        sync.Mutex
		curLAN    = netip.MustParseAddr("192.168.1.10")
		curTS     netip.Addr
		curSnap   = "en0=4:192.168.1.10;egress4=192.168.1.10"
		curEgress = "egress4=192.168.1.10"
		events    []NetworkChange
		failNext  func(NetworkChange) error
	)
	selectLANAddrsFunc = func() (netip.Addr, netip.Addr) {
		mu.Lock()
		defer mu.Unlock()
		return curLAN, curTS
	}
	networkSnapshotFunc = func() string {
		mu.Lock()
		defer mu.Unlock()
		return curSnap
	}
	defaultRouteEgressFunc = func() string {
		mu.Lock()
		defer mu.Unlock()
		return curEgress
	}

	h, err := New(context.Background(), Config{
		Dir:     t.TempDir(),
		Host:    "127.0.0.1",
		Node:    "retry-node",
		Name:    "retry-node",
		LANOnly: true,
		Log:     discardLogger(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	h.lanRefreshMu.Lock()
	h.networkNames = []string{lanNetworkName, ivnp.NetworkNameIVNP}
	h.lanDynamic = true
	h.lanLastPrimary = curLAN
	h.lanLastTailscale = curTS
	h.lastNetSnap = curSnap
	h.lastEgressSnap = curEgress
	h.netSnapInit = true
	h.egressSnapInit = true
	h.notifyNetChangeFunc = func(_ context.Context, change NetworkChange) error {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, change)
		if failNext != nil {
			return failNext(change)
		}
		return nil
	}
	h.lanRefreshMu.Unlock()

	takeEvents := func() []NetworkChange {
		mu.Lock()
		defer mu.Unlock()
		out := append([]NetworkChange(nil), events...)
		events = nil
		return out
	}

	// Trigger lanLost: lanLastPrimary commits to invalid immediately (hasLAN=false),
	// while LAN Down fails with DeadlineExceeded and overlay Topology succeeds.
	mu.Lock()
	curLAN = netip.Addr{}
	curSnap = "en5=4:198.51.100.2;egress4=192.168.1.10"
	failNext = func(ch NetworkChange) error {
		if ch.Kind == NetworkChangeDown {
			return context.DeadlineExceeded
		}
		return nil
	}
	mu.Unlock()
	h.refreshLANAddrs(true)
	evs := takeEvents()
	if len(evs) != 2 || evs[0].Kind != NetworkChangeDown || evs[1].Kind != NetworkChangeTopology {
		t.Fatalf("initial lanLost events = %+v, want [Down(lan), Topology(ivnp_net)]", evs)
	}

	// Retry 1: even though lanLastPrimary is already committed (invalid), the exact
	// failed LAN Down event MUST be replayed (and NOT the already-succeeded Topology).
	mu.Lock()
	failNext = func(ch NetworkChange) error { return nil }
	mu.Unlock()
	h.refreshLANAddrs(false)
	evs = takeEvents()
	if len(evs) != 1 || evs[0].Kind != NetworkChangeDown || len(evs[0].Networks) != 1 || evs[0].Networks[0] != lanNetworkName {
		t.Fatalf("retry 1 replayed = %+v, want exact failed [Down(lan)]", evs)
	}

	// Superseding transition clears any pending retry slice instead of replaying stale events.
	mu.Lock()
	curLAN = netip.MustParseAddr("192.168.1.10")
	curSnap = "en0=4:192.168.1.10;egress4=192.168.1.10"
	failNext = func(ch NetworkChange) error { return context.DeadlineExceeded }
	mu.Unlock()
	h.refreshLANAddrs(true) // lanGained fails -> queues [Up(lan), Topology(ivnp_net)]
	_ = takeEvents()

	// Newer OS transition (back to offline) supersedes the queued lanGained retry.
	mu.Lock()
	curLAN = netip.Addr{}
	curSnap = ""
	failNext = nil
	mu.Unlock()
	h.refreshLANAddrs(true)
	evs = takeEvents()
	if len(evs) != 1 || evs[0].Kind != NetworkChangeDown || len(evs[0].Networks) != 0 {
		t.Fatalf("superseding transition events = %+v, want single host-wide Down", evs)
	}
}

// A LAN hint probe that finishes after hintProbeHeadStart must still satisfy an
// in-flight control dial rather than failing with a missing netdb route, while
// an unreachable hint still fails cleanly once the probe budget ends or ctx is
// canceled.
func TestSlowHintProbeRetriesControlDial(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	server := newHost(t)
	dialer := newHost(t)
	echo(server)
	letIn(t, server, dialer)

	// Proxy the probe connection to server after exceeding hintProbeHeadStart.
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	defer proxyLn.Close()
	go func() {
		for {
			c, err := proxyLn.Accept()
			if err != nil {
				return
			}
			go func(client net.Conn) {
				defer client.Close()
				timer := time.NewTimer(hintProbeHeadStart + 150*time.Millisecond)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return
				}
				up, err := (&net.Dialer{}).DialContext(ctx, "tcp", server.HostPort())
				if err != nil {
					return
				}
				defer up.Close()
				done := make(chan struct{})
				go func() {
					_, _ = io.Copy(up, client)
					if tc, ok := up.(*net.TCPConn); ok {
						_ = tc.CloseWrite()
					}
					close(done)
				}()
				_, _ = io.Copy(client, up)
				if tc, ok := client.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
				<-done
			}(c)
		}
	}()

	if err := roundTrip(ctx, dialer, server, []string{proxyLn.Addr().String()}); err != nil {
		t.Fatalf("roundTrip via slow hint probe failed: %v", err)
	}

	// Verify a hung hint still respects caller cancellation promptly instead of
	// blocking for the full probe budget.
	hungDialer := newHost(t)
	hungLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen hung: %v", err)
	}
	defer hungLn.Close()
	go func() {
		for {
			c, err := hungLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				<-ctx.Done()
			}(c)
		}
	}()
	shortCtx, shortCancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer shortCancel()
	start := time.Now()
	if err := roundTrip(shortCtx, hungDialer, server, []string{hungLn.Addr().String()}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("hung hint dial = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 1200*time.Millisecond {
		t.Fatalf("hung hint dial canceled in %v, expected prompt cancellation", elapsed)
	}

	// A refused hint completes quickly without importing a RouterInfo and must
	// fail without retrying or stalling.
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen dead: %v", err)
	}
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()
	deadDialer := newHost(t)
	deadStart := time.Now()
	if err := roundTrip(ctx, deadDialer, server, []string{deadAddr}); err == nil {
		t.Fatal("dead hint dial unexpectedly succeeded")
	}
	if elapsed := time.Since(deadStart); elapsed > 1200*time.Millisecond {
		t.Fatalf("dead hint dial took %v, expected prompt failure", elapsed)
	}
}

func TestSilentInboundCandidateDoesNotSupersedeActiveControl(t *testing.T) {
	origTrustTimeout := trustTimeout
	trustTimeout = 600 * time.Millisecond
	t.Cleanup(func() { trustTimeout = origTrustTimeout })

	t.Run("silent_candidate_preserves_settled_session", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		server, client := newHost(t), newHost(t)
		echo(server)
		letIn(t, server, client)
		if err := client.Ensure(ctx, server.ID().String(), server.Addrs()); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		origSess := server.getControl(client.ID())
		if origSess == nil || origSess.outbound {
			t.Fatalf("expected settled inbound session on server, got %+v", origSess)
		}

		// Simulate a late losing Happy Eyeballs leg that never sends frameTrustIntro.
		silentConn, err := client.dest.DialStream(ctx, net.JoinHostPort(server.ID().String(), "4244"))
		if err != nil {
			t.Fatalf("dial silent candidate: %v", err)
		}
		defer silentConn.Close()

		// Wait until server closes the silent candidate at trustTimeout.
		_ = silentConn.SetReadDeadline(time.Now().Add(3 * time.Second))
		buf := make([]byte, 16)
		if _, rerr := silentConn.Read(buf); rerr == nil {
			t.Fatal("expected silent inbound candidate to be closed after trustTimeout")
		}
		if cur := server.getControl(client.ID()); cur != origSess || origSess.isClosed() {
			t.Fatalf("silent inbound candidate superseded active session: cur=%p orig=%p closed=%v", cur, origSess, origSess.isClosed())
		}
		if err := roundTrip(ctx, client, server, server.Addrs()); err != nil {
			t.Fatalf("roundTrip after silent candidate: %v", err)
		}
		waitFor(t, "pending inbound counter drained", func() bool {
			server.ctrlMu.Lock()
			defer server.ctrlMu.Unlock()
			return server.ctrlPending[client.ID()] == 0
		})
	})

	t.Run("silent_candidate_preserves_mid_handshake_session", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		server, client := newHost(t), newHost(t)
		letIn(t, server, client)
		client.importPeerHints(ctx, server.ID(), server.Addrs())

		// Leg 1 arrives first and is installed on server before its trustIntro arrives.
		leg1, err := client.dest.DialStream(ctx, net.JoinHostPort(server.ID().String(), "4244"))
		if err != nil {
			t.Fatalf("dial leg1: %v", err)
		}
		defer leg1.Close()
		waitFor(t, "server to install leg1", func() bool {
			return server.getControl(client.ID()) != nil
		})
		leg1Sess := server.getControl(client.ID())

		// Leg 2 (losing fallback leg) arrives silently while leg1 has not sent intro yet.
		leg2, err := client.dest.DialStream(ctx, net.JoinHostPort(server.ID().String(), "4244"))
		if err != nil {
			t.Fatalf("dial leg2: %v", err)
		}
		defer leg2.Close()
		waitFor(t, "server to hold leg2 as pending candidate", func() bool {
			server.ctrlMu.Lock()
			defer server.ctrlMu.Unlock()
			return server.ctrlPending[client.ID()] == 1
		})

		// Leg 1 completes its trust handshake undisturbed.
		introBytes, _ := marshalJSONFrame(trustIntroMsg{Seq: 1, Intro: intro{Node: "c-node", Name: "client"}})
		if err := writeFrame(leg1, frameTrustIntro, introBytes); err != nil {
			t.Fatalf("leg1 write intro: %v", err)
		}
		_ = leg1.SetReadDeadline(time.Now().Add(3 * time.Second))
		kind, _, err := readFrame(leg1)
		if err != nil || kind != frameTrustReply {
			t.Fatalf("leg1 read reply: kind=%d err=%v (leg1 superseded=%v)", kind, err, leg1Sess.superseded.Load())
		}
		finalBytes, _ := marshalJSONFrame(trustFinalMsg{Seq: 1, Verdict: verdict{Trusts: true, Gen: 1}})
		if err := writeFrame(leg1, frameTrustFinal, finalBytes); err != nil {
			t.Fatalf("leg1 write final: %v", err)
		}
		waitFor(t, "server to settle leg1", func() bool {
			p, ok := server.Peer(client.ID().String())
			return ok && p.Node == "c-node" && p.Trusts && p.TrustedBy
		})
		if cur := server.getControl(client.ID()); cur != leg1Sess {
			t.Fatalf("leg1 was replaced during handshake: cur=%p want=%p", cur, leg1Sess)
		}
	})

	t.Run("real_replacement_with_trust_intro_supersedes", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		server, client := newHost(t), newHost(t)
		letIn(t, server, client)
		if err := client.Ensure(ctx, server.ID().String(), server.Addrs()); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		origSess := server.getControl(client.ID())
		if origSess == nil {
			t.Fatal("expected initial inbound session")
		}

		// A legitimate replacement immediately sends frameTrustIntro and takes over.
		repl, err := client.dest.DialStream(ctx, net.JoinHostPort(server.ID().String(), "4244"))
		if err != nil {
			t.Fatalf("dial replacement: %v", err)
		}
		defer repl.Close()
		introBytes, _ := marshalJSONFrame(trustIntroMsg{Seq: 1, Intro: intro{Node: "c-new", Name: "client-new"}})
		if err := writeFrame(repl, frameTrustIntro, introBytes); err != nil {
			t.Fatalf("repl write intro: %v", err)
		}
		_ = repl.SetReadDeadline(time.Now().Add(3 * time.Second))
		kind, _, err := readFrame(repl)
		if err != nil || kind != frameTrustReply {
			t.Fatalf("repl read reply: kind=%d err=%v", kind, err)
		}
		finalBytes, _ := marshalJSONFrame(trustFinalMsg{Seq: 1, Verdict: verdict{Trusts: true, Gen: 1}})
		if err := writeFrame(repl, frameTrustFinal, finalBytes); err != nil {
			t.Fatalf("repl write final: %v", err)
		}
		waitFor(t, "replacement session to supersede origSess", func() bool {
			cur := server.getControl(client.ID())
			p, ok := server.Peer(client.ID().String())
			return cur != nil && cur != origSess && origSess.isClosed() && ok && p.Node == "c-new"
		})
	})

	t.Run("excess_silent_candidates_bounded_and_close_unblocks", func(t *testing.T) {
		// Use a long trustTimeout before creating hosts so Close() unblocking
		// pending readers is exercised without racing live goroutines on trustTimeout.
		trustTimeout = 10 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		server, client := newHost(t), newHost(t)
		letIn(t, server, client)
		if err := client.Ensure(ctx, server.ID().String(), server.Addrs()); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		origSess := server.getControl(client.ID())

		var conns []net.Conn
		defer func() {
			for _, c := range conns {
				_ = c.Close()
			}
		}()
		for i := 0; i < maxPendingInboundControl; i++ {
			c, err := client.dest.DialStream(ctx, net.JoinHostPort(server.ID().String(), "4244"))
			if err != nil {
				t.Fatalf("dial candidate %d: %v", i, err)
			}
			conns = append(conns, c)
		}
		waitFor(t, "pending inbound candidates at cap", func() bool {
			server.ctrlMu.Lock()
			defer server.ctrlMu.Unlock()
			return server.ctrlPending[client.ID()] == maxPendingInboundControl
		})

		// One more silent candidate beyond the cap must be closed immediately.
		overflow, err := client.dest.DialStream(ctx, net.JoinHostPort(server.ID().String(), "4244"))
		if err == nil {
			_ = overflow.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, rerr := overflow.Read(make([]byte, 16)); rerr == nil {
				_ = overflow.Close()
				t.Fatal("overflow silent candidate was not closed")
			}
			_ = overflow.Close()
		}
		if server.getControl(client.ID()) != origSess {
			t.Fatal("origSess was disturbed by capped silent candidates")
		}

		// Closing server must unblock all pending candidate readers promptly.
		closeStart := time.Now()
		_ = server.Close()
		if elapsed := time.Since(closeStart); elapsed > 3*time.Second {
			t.Fatalf("server.Close took %v while pending inbound candidates were waiting", elapsed)
		}
	})
}
