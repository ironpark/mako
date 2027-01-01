package p2p

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"gosuda.org/ivnp"
)

// fakeControl gives h a settled control session to pid over conn, as one
// that linked and introduced itself.
func fakeControl(t *testing.T, h *Host, pid PeerID, conn net.Conn) *ctrlSession {
	t.Helper()
	sess := &ctrlSession{
		host:        h,
		remote:      pid,
		remoteKey:   testSSHKey(t),
		conn:        conn,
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

// A link whose other end is gone carries no new stream, and looks up until
// its next keepalive goes unanswered: every request meanwhile would wait out
// its whole bound. The first stream that cannot be opened over it asks the
// link to prove it stands, so a dead one is closed within the probe's bound,
// and one that answers is left as it is.
func TestAStreamThatCannotOpenProvesItsLink(t *testing.T) {
	origProbe, origRead, origKeepalive := revalidateProbeTimeout, controlReadDeadline, controlKeepaliveInterval
	revalidateProbeTimeout, controlKeepaliveInterval, controlReadDeadline = 150*time.Millisecond, time.Minute, 3*time.Minute
	t.Cleanup(func() {
		revalidateProbeTimeout, controlReadDeadline, controlKeepaliveInterval = origProbe, origRead, origKeepalive
	})
	h := newHost(t)
	// No stream opens, as over a link that lost its other end: the dial
	// waits for as long as its asker does.
	h.dialAllFunc = func(ctx context.Context, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	live, dead := PeerID("livepeer.b32.i2p"), PeerID("deadpeer.b32.i2p")
	liveLocal, liveRemote := net.Pipe()
	deadLocal, deadRemote := net.Pipe()
	defer liveRemote.Close()
	defer deadRemote.Close()
	pinged := make(chan struct{}, 4)
	go func() { // answers its pings
		for {
			kind, _, err := readFrame(liveRemote)
			if err != nil {
				return
			}
			if kind == framePing {
				pinged <- struct{}{}
				_ = writeFrame(liveRemote, framePong, nil)
			}
		}
	}()
	go func() { // takes what is written, and says nothing
		for {
			if _, _, err := readFrame(deadRemote); err != nil {
				return
			}
		}
	}()
	liveSess, deadSess := fakeControl(t, h, live, liveLocal), fakeControl(t, h, dead, deadLocal)

	open := func(to PeerID) error {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := h.dialPeerStream(ctx, to, portMako)
		return err
	}
	began := time.Now()
	if err := open(dead); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a stream over the dead link: %v, want its deadline", err)
	}
	waitFor(t, "the dead link to be closed", deadSess.isClosed)
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("the dead link was closed after %v: by its keepalive, not by the stream that could not open", took)
	}

	if err := open(live); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a stream over the live link: %v, want its deadline", err)
	}
	select {
	case <-pinged:
	case <-time.After(5 * time.Second):
		t.Fatal("the live link was not asked to prove it stands")
	}
	waitFor(t, "the live link to have answered", func() bool { return liveSess.probeDeadlineNano.Load() == 0 })
	time.Sleep(2 * revalidateProbeTimeout)
	if liveSess.isClosed() {
		t.Fatal("a link that answered its probe was closed")
	}

	// A stream its asker gave up says nothing of the link.
	gaveUp, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.dialPeerStream(gaveUp, live, portMako); !errors.Is(err, context.Canceled) {
		t.Fatalf("a stream given up: %v", err)
	}
	if liveSess.probeDeadlineNano.Load() != 0 {
		t.Fatal("a stream its asker gave up asked the link to prove it stands")
	}
}

// A stream that cannot be opened says how far it got, which its cause, a
// deadline that passed, does not: no link to the peer, or a link that
// carries no stream.
func TestOpenSaysHowFarItGot(t *testing.T) {
	t.Parallel()
	server, laptop := newHost(t), newHost(t)
	echo(server)
	letIn(t, server, laptop)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := roundTrip(ctx, laptop, server, server.Addrs()); err != nil {
		t.Fatalf("laptop to server: %v", err)
	}

	// Drop any cached mux carrier from roundTrip so the next OpenNode must dial
	// a fresh stream over the live link.
	laptop.muxMu.Lock()
	for k, l := range laptop.muxOut {
		if k.peer == server.ID() {
			delete(laptop.muxOut, k)
			_ = l.sess.Close()
			_ = l.carrier.Close()
		}
	}
	laptop.muxMu.Unlock()

	// The link stands, and carries no stream.
	refused := errors.New("no stream today")
	laptop.dialLegsFunc = func(context.Context, PeerID, []ivnp.DialLeg, string) (net.Conn, error) { return nil, refused }
	laptop.dialAllFunc = func(context.Context, string) (net.Conn, error) { return nil, refused }
	_, err := laptop.OpenNode(ctx, server.cfg.Node, server.ID().String(), server.Addrs())
	var failed *OpenError
	if !errors.As(err, &failed) || failed.Stage != StageStream || !errors.Is(err, refused) {
		t.Fatalf("a stream over a link that carries none: %v, want the stream stage and its cause", err)
	}
	if !laptop.Connected(server.ID().String()) {
		t.Fatal("the link to a server that answers went with the stream that could not open")
	}

	// No link at all: a peer nobody is.
	nobody := newHost(t)
	id := nobody.ID().String()
	nobody.Close()
	short, stop := context.WithTimeout(ctx, 300*time.Millisecond)
	defer stop()
	_, err = laptop.OpenNode(short, "nobody", id, nil)
	if !errors.As(err, &failed) || failed.Stage != StageLink {
		t.Fatalf("a stream to a peer that is gone: %v, want the link stage", err)
	}
}

// A peer that stops answering introductions over a link that stood loses
// the link by the host's own bound, whatever time an asker has left: told
// from an asker's deadline by its name, and a deadline still to those that
// only ask whether it was one.
func TestAnIntroductionOutOfTimeIsToldFromAnAskersDeadline(t *testing.T) {
	orig := trustTimeout
	trustTimeout = 100 * time.Millisecond
	t.Cleanup(func() { trustTimeout = orig })
	h := newHost(t)
	pid := PeerID("mutepeer.b32.i2p")
	local, remote := net.Pipe()
	defer remote.Close()
	go func() { // takes what is written, and never answers
		for {
			if _, _, err := readFrame(remote); err != nil {
				return
			}
		}
	}()
	sess := fakeControl(t, h, pid, local)
	h.trust.mu.Lock()
	st := h.trust.peers[pid]
	h.trust.mu.Unlock()

	h.trust.introduce(pid, sess, st) // as when what the host says of itself changed
	waitFor(t, "the link to a peer that no longer introduces itself to go", sess.isClosed)
	h.trust.mu.Lock()
	err := st.err
	h.trust.mu.Unlock()
	if !errors.Is(err, ErrIntroTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the introduction failed by %v, want ErrIntroTimeout, a deadline", err)
	}
	if strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
		t.Fatalf("the introduction's own bound reads as an asker's deadline: %v", err)
	}
}
