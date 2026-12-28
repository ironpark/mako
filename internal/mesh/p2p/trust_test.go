package p2p

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type fakeTrustHost struct {
	id     PeerID
	ctx    context.Context
	cancel context.CancelFunc

	mu           sync.Mutex
	closed       bool
	ctrls        map[PeerID]*ctrlSession
	shuts        []PeerID
	trustedShuts []PeerID
}

func newFakeTrustHost(t *testing.T, id PeerID) *fakeTrustHost {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	fh := &fakeTrustHost{
		id:     id,
		ctx:    ctx,
		cancel: cancel,
		ctrls:  map[PeerID]*ctrlSession{},
	}
	t.Cleanup(func() {
		fh.mu.Lock()
		fh.closed = true
		fh.mu.Unlock()
		cancel()
	})
	return fh
}

func (f *fakeTrustHost) ID() PeerID               { return f.id }
func (f *fakeTrustHost) hostCtx() context.Context { return f.ctx }
func (f *fakeTrustHost) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}
func (f *fakeTrustHost) getControl(p PeerID) *ctrlSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ctrls[p]
}
func (f *fakeTrustHost) setControl(p PeerID, sess *ctrlSession) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if sess == nil {
		delete(f.ctrls, p)
	} else {
		f.ctrls[p] = sess
	}
}
func (f *fakeTrustHost) inboundReady(*ctrlSession) {}
func (f *fakeTrustHost) closePeerSession(p PeerID, sess *ctrlSession) {
	f.mu.Lock()
	if f.ctrls[p] == sess {
		delete(f.ctrls, p)
	}
	f.mu.Unlock()
	if sess != nil {
		sess.close()
	}
}
func (f *fakeTrustHost) shutInbound(p PeerID) {
	f.mu.Lock()
	f.shuts = append(f.shuts, p)
	f.mu.Unlock()
}
func (f *fakeTrustHost) shutTrusted(p PeerID) {
	f.mu.Lock()
	f.trustedShuts = append(f.trustedShuts, p)
	f.mu.Unlock()
}

func testSSHKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	k, err := ed25519SSHKey(pub)
	if err != nil {
		t.Fatalf("convert ed25519 ssh key: %v", err)
	}
	return k
}

func newPipeCtrlSession(t *testing.T, remote PeerID, remoteKey ssh.PublicKey) (*ctrlSession, net.Conn) {
	t.Helper()
	localConn, remoteConn := net.Pipe()
	sess := &ctrlSession{
		host:      &Host{peerHints: map[PeerID]string{}},
		remote:    remote,
		remoteKey: remoteKey,
		conn:      localConn,
		closed:    make(chan struct{}),
	}
	t.Cleanup(func() {
		sess.close()
		_ = remoteConn.Close()
	})
	return sess, remoteConn
}

func TestTrustHandleTrustFinalReintroOnMidHandshakeReconsider(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		startTrusted bool
		endTrusted   bool
	}{
		{
			name:         "revoked_mid_handshake",
			startTrusted: true,
			endTrusted:   false,
		},
		{
			name:         "admitted_mid_handshake",
			startTrusted: false,
			endTrusted:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			localID := PeerID("local.b32.i2p")
			remoteID := PeerID("remote.b32.i2p")
			remoteKey := testSSHKey(t)

			keys := NewKeys(t.TempDir())
			if tc.startTrusted {
				if err := keys.Add(remoteKey, "remote"); err != nil {
					t.Fatalf("add initial key: %v", err)
				}
			}

			fh := newFakeTrustHost(t, localID)
			tr := newTrust(keys, NewSSHKeys(""), intro{Node: "local", Name: "Local"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
			tr.host = fh

			sess, remoteConn := newPipeCtrlSession(t, remoteID, remoteKey)
			fh.setControl(remoteID, sess)
			tr.bindSession(remoteID, sess)

			// Step 1: Inbound handleTrustIntro sends frameTrustReply at gen=0.
			introDone := make(chan struct{})
			go func() {
				defer close(introDone)
				tr.handleTrustIntro(sess, trustIntroMsg{
					Seq:   1,
					Intro: intro{Node: "remote", Name: "Remote"},
				})
			}()

			_ = remoteConn.SetReadDeadline(time.Now().Add(2 * time.Second))
			kind, payload, err := readFrame(remoteConn)
			if err != nil {
				t.Fatalf("read frameTrustReply: %v", err)
			}
			if kind != frameTrustReply {
				t.Fatalf("got frame kind %d, want frameTrustReply (%d)", kind, frameTrustReply)
			}
			var reply trustReplyMsg
			if err := json.Unmarshal(payload, &reply); err != nil {
				t.Fatalf("unmarshal frameTrustReply: %v", err)
			}
			if reply.Verdict.Trusts != tc.startTrusted {
				t.Fatalf("initial reply Trusts = %v, want %v", reply.Verdict.Trusts, tc.startTrusted)
			}
			if reply.Verdict.Gen != 0 {
				t.Fatalf("initial reply Gen = %d, want 0", reply.Verdict.Gen)
			}
			<-introDone

			// Step 2: Change key membership and call reconsider() mid-handshake
			// (before frameTrustFinal arrives).
			if tc.endTrusted {
				if err := keys.Add(remoteKey, "remote"); err != nil {
					t.Fatalf("add key mid-handshake: %v", err)
				}
			} else {
				if _, err := keys.Remove(ssh.FingerprintSHA256(remoteKey)); err != nil {
					t.Fatalf("remove key mid-handshake: %v", err)
				}
			}
			tr.reconsider()

			// Step 3: Receive frameTrustFinal. Local trust must reflect the new
			// policy immediately, and settle must trigger a follow-up introduce
			// over the control stream so the remote updates its TrustedBy state.
			tr.handleTrustFinal(sess, trustFinalMsg{
				Seq:     1,
				Verdict: verdict{Trusts: true, Gen: 1},
			})

			got, ok := tr.get(remoteID)
			if !ok {
				t.Fatal("peer not settled after handleTrustFinal")
			}
			if got.Trusts != tc.endTrusted {
				t.Fatalf("local Trusts after handleTrustFinal = %v, want %v", got.Trusts, tc.endTrusted)
			}
			if !got.TrustedBy {
				t.Fatal("local TrustedBy = false, want true")
			}

			// Verify follow-up frameTrustIntro is sent on the control stream.
			_ = remoteConn.SetReadDeadline(time.Now().Add(2 * time.Second))
			kind, payload, err = readFrame(remoteConn)
			if err != nil {
				t.Fatalf("expected follow-up frameTrustIntro after mid-handshake reconsider: %v", err)
			}
			if kind != frameTrustIntro {
				t.Fatalf("got frame kind %d, want frameTrustIntro (%d)", kind, frameTrustIntro)
			}
			var reintro trustIntroMsg
			if err := json.Unmarshal(payload, &reintro); err != nil {
				t.Fatalf("unmarshal follow-up frameTrustIntro: %v", err)
			}

			// Complete the follow-up exchange and verify the remote receives the
			// updated verdict with the new generation.
			sess.deliverTrustReply(reintro.Seq, trustWaitResult{
				reply: trustReplyMsg{
					Seq:     reintro.Seq,
					Intro:   intro{Node: "remote", Name: "Remote"},
					Verdict: verdict{Trusts: true, Gen: 1},
				},
			})

			_ = remoteConn.SetReadDeadline(time.Now().Add(2 * time.Second))
			kind, payload, err = readFrame(remoteConn)
			if err != nil {
				t.Fatalf("read follow-up frameTrustFinal: %v", err)
			}
			if kind != frameTrustFinal {
				t.Fatalf("got frame kind %d, want frameTrustFinal (%d)", kind, frameTrustFinal)
			}
			var finalMsg trustFinalMsg
			if err := json.Unmarshal(payload, &finalMsg); err != nil {
				t.Fatalf("unmarshal follow-up frameTrustFinal: %v", err)
			}
			if finalMsg.Verdict.Trusts != tc.endTrusted {
				t.Fatalf("follow-up final Verdict.Trusts = %v, want %v", finalMsg.Verdict.Trusts, tc.endTrusted)
			}
			if finalMsg.Verdict.Gen != 1 {
				t.Fatalf("follow-up final Verdict.Gen = %d, want 1", finalMsg.Verdict.Gen)
			}

			// Ensure no infinite reintro loop occurs after the follow-up finishes.
			_ = remoteConn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
			kind, _, err = readFrame(remoteConn)
			if err == nil {
				t.Fatalf("unexpected extra control frame kind=%d after follow-up reintro settled", kind)
			}
		})
	}
}

func TestTrustHandleTrustFinalNoSpuriousReintroWhenUnchanged(t *testing.T) {
	t.Parallel()
	localID := PeerID("local.b32.i2p")
	remoteID := PeerID("remote.b32.i2p")
	remoteKey := testSSHKey(t)

	keys := NewKeys(t.TempDir())
	if err := keys.Add(remoteKey, "remote"); err != nil {
		t.Fatalf("add key: %v", err)
	}

	fh := newFakeTrustHost(t, localID)
	tr := newTrust(keys, NewSSHKeys(""), intro{Node: "local", Name: "Local"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	tr.host = fh

	// Advance t.gen before the peer connects to ensure non-zero baseline gen
	// does not cause a spurious reintro when nothing changed mid-handshake.
	tr.reconsider()
	tr.reconsider()

	sess, remoteConn := newPipeCtrlSession(t, remoteID, remoteKey)
	fh.setControl(remoteID, sess)
	tr.bindSession(remoteID, sess)

	introDone := make(chan struct{})
	go func() {
		defer close(introDone)
		tr.handleTrustIntro(sess, trustIntroMsg{
			Seq:   1,
			Intro: intro{Node: "remote", Name: "Remote"},
		})
	}()

	_ = remoteConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	kind, payload, err := readFrame(remoteConn)
	if err != nil || kind != frameTrustReply {
		t.Fatalf("read frameTrustReply: kind=%d err=%v", kind, err)
	}
	var reply trustReplyMsg
	if err := json.Unmarshal(payload, &reply); err != nil {
		t.Fatalf("unmarshal reply: %v", err)
	}
	if reply.Verdict.Gen != 2 {
		t.Fatalf("reply Gen = %d, want 2", reply.Verdict.Gen)
	}
	<-introDone

	tr.handleTrustFinal(sess, trustFinalMsg{
		Seq:     1,
		Verdict: verdict{Trusts: true, Gen: 1},
	})

	_ = remoteConn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	kind, _, err = readFrame(remoteConn)
	if err == nil {
		t.Fatalf("unexpected frame kind=%d when no reconsider ran mid-handshake", kind)
	}
}

func TestTrustWaitDoesNotRecreateDeadStateAfterForget(t *testing.T) {
	t.Run("after_forget", func(t *testing.T) {
		p := PeerID("peer.b32.i2p")
		tr := newTrust(NewKeys(t.TempDir()), NewSSHKeys(""), intro{Node: "local"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		sess, _ := newPipeCtrlSession(t, p, testSSHKey(t))

		tr.bindSession(p, sess)
		tr.forget(p, sess)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		start := time.Now()
		_, err := tr.wait(ctx, p, sess)
		if !errors.Is(err, errGone) {
			t.Fatalf("wait after forget = %v, want errGone", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("wait after forget took %v, expected immediate return", elapsed)
		}

		tr.mu.Lock()
		leaked := tr.peers[p]
		tr.mu.Unlock()
		if leaked != nil {
			t.Fatalf("wait recreated dead trustState in tr.peers[%q]", p)
		}
	})

	t.Run("after_session_closed_before_forget", func(t *testing.T) {
		p := PeerID("peer.b32.i2p")
		tr := newTrust(NewKeys(t.TempDir()), NewSSHKeys(""), intro{Node: "local"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		sess, _ := newPipeCtrlSession(t, p, testSSHKey(t))

		tr.bindSession(p, sess)
		sess.close()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		start := time.Now()
		_, err := tr.wait(ctx, p, sess)
		if !errors.Is(err, errGone) {
			t.Fatalf("wait on closed session = %v, want errGone", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("wait on closed session took %v, expected immediate return", elapsed)
		}
	})

	t.Run("session_closes_while_waiting", func(t *testing.T) {
		p := PeerID("peer.b32.i2p")
		tr := newTrust(NewKeys(t.TempDir()), NewSSHKeys(""), intro{Node: "local"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		sess, _ := newPipeCtrlSession(t, p, testSSHKey(t))

		tr.bindSession(p, sess)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			_, err := tr.wait(ctx, p, sess)
			errCh <- err
		}()

		time.Sleep(10 * time.Millisecond)
		sess.close()

		select {
		case err := <-errCh:
			if !errors.Is(err, errGone) {
				t.Fatalf("wait when session closed mid-wait = %v, want errGone", err)
			}
		case <-time.After(time.Second):
			t.Fatal("wait did not return promptly when sess.closed fired")
		}
	})

	t.Run("after_session_replaced", func(t *testing.T) {
		p := PeerID("peer.b32.i2p")
		tr := newTrust(NewKeys(t.TempDir()), NewSSHKeys(""), intro{Node: "local"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		sess1, _ := newPipeCtrlSession(t, p, testSSHKey(t))
		sess2, _ := newPipeCtrlSession(t, p, testSSHKey(t))

		tr.bindSession(p, sess1)
		tr.bindSession(p, sess2)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err := tr.wait(ctx, p, sess1)
		if !errors.Is(err, errGone) {
			t.Fatalf("wait on superseded session = %v, want errGone", err)
		}

		tr.mu.Lock()
		cur := tr.peers[p]
		tr.mu.Unlock()
		if cur == nil || cur.sess != sess2 {
			t.Fatalf("tr.peers[%q] session corrupted: got %+v, want sess2", p, cur)
		}
	})

	t.Run("begin_after_forget_does_not_recreate", func(t *testing.T) {
		p := PeerID("peer.b32.i2p")
		tr := newTrust(NewKeys(t.TempDir()), NewSSHKeys(""), intro{Node: "local"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		sess, _ := newPipeCtrlSession(t, p, testSSHKey(t))

		tr.bindSession(p, sess)
		tr.forget(p, sess)
		tr.begin(p, sess)

		tr.mu.Lock()
		leaked := tr.peers[p]
		tr.mu.Unlock()
		if leaked != nil {
			t.Fatalf("begin recreated dead trustState in tr.peers[%q]", p)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := tr.wait(ctx, p, sess); !errors.Is(err, errGone) {
			t.Fatalf("wait after begin+forget = %v, want errGone", err)
		}
	})

	t.Run("arrived_retries_replacement_session", func(t *testing.T) {
		localID := PeerID("local.b32.i2p")
		p := PeerID("peer.b32.i2p")
		remoteKey := testSSHKey(t)

		fh := newFakeTrustHost(t, localID)
		tr := newTrust(NewKeys(t.TempDir()), NewSSHKeys(""), intro{Node: "local"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		tr.host = fh

		sess1, _ := newPipeCtrlSession(t, p, remoteKey)
		sess2, _ := newPipeCtrlSession(t, p, remoteKey)
		fh.setControl(p, sess1)
		tr.bindSession(p, sess1)

		done := make(chan struct {
			peer Peer
			ok   bool
		}, 1)
		go func() {
			peer, ok := tr.arrived(context.Background(), p)
			done <- struct {
				peer Peer
				ok   bool
			}{peer, ok}
		}()

		time.Sleep(10 * time.Millisecond)
		fh.setControl(p, sess2)
		st2 := tr.bindSession(p, sess2)
		sess1.close()

		tr.applyExchange(p, sess2, st2, 0, 0, 0, Peer{ID: p, Node: "peer", Key: remoteKey, Trusts: true, TrustedBy: true})
		tr.settle(p, sess2, st2, 0, nil)

		select {
		case res := <-done:
			if !res.ok || !res.peer.Trusts {
				t.Fatalf("arrived after session replacement = (%+v, %v), want trusted peer", res.peer, res.ok)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("arrived did not complete after session replacement")
		}
	})

	t.Run("handleTrustIntro_after_forget_does_not_recreate_dead_state", func(t *testing.T) {
		p := PeerID("evicted.b32.i2p")
		remoteKey := testSSHKey(t)
		tr := newTrust(NewKeys(t.TempDir()), NewSSHKeys(""), intro{Node: "local"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		// Nil session must be safe even when rejectTrust test hook is enabled.
		tr.rejectTrust.Store(true)
		tr.handleTrustIntro(nil, trustIntroMsg{Seq: 1})
		tr.rejectTrust.Store(false)

		sess, _ := newPipeCtrlSession(t, p, remoteKey)
		tr.bindSession(p, sess)
		tr.forgetQuiet(p, sess)

		// 1. Before sess.close(): st == nil branch must not recreate dead state.
		tr.handleTrustIntro(sess, trustIntroMsg{Seq: 1, Intro: intro{Node: "remote", Name: "remote"}})
		tr.mu.Lock()
		_, leakedBeforeClose := tr.peers[p]
		tr.mu.Unlock()
		if leakedBeforeClose {
			t.Fatalf("handleTrustIntro before close recreated dead trustState in tr.peers[%q]", p)
		}

		// 2. After sess.close(): closed guard must not recreate dead state.
		sess.close()
		tr.handleTrustIntro(sess, trustIntroMsg{Seq: 2, Intro: intro{Node: "remote", Name: "remote"}})

		tr.mu.Lock()
		_, leaked := tr.peers[p]
		tr.mu.Unlock()
		if leaked {
			t.Fatalf("handleTrustIntro recreated dead trustState in tr.peers[%q]", p)
		}
	})
}

func TestTrustSettleOneWayUsesShutTrusted(t *testing.T) {
	t.Parallel()
	localID := PeerID("local.b32.i2p")
	remoteID := PeerID("remote.b32.i2p")
	remoteKey := testSSHKey(t)

	t.Run("one_way_trusted_by_preserves_untrusted_state_conns", func(t *testing.T) {
		fh := newFakeTrustHost(t, localID)
		tr := newTrust(NewKeys(t.TempDir()), NewSSHKeys(""), intro{Node: "local", Name: "Local"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		tr.host = fh

		sess, remoteConn := newPipeCtrlSession(t, remoteID, remoteKey)
		fh.setControl(remoteID, sess)
		tr.bindSession(remoteID, sess)

		replyDone := make(chan struct{})
		go func() {
			defer close(replyDone)
			_, _, _ = readFrame(remoteConn)
		}()
		tr.handleTrustIntro(sess, trustIntroMsg{Seq: 1, Intro: intro{Node: "remote", Name: "Remote"}})
		<-replyDone

		tr.handleTrustFinal(sess, trustFinalMsg{Seq: 1, Verdict: verdict{Trusts: true, Gen: 1}})

		fh.mu.Lock()
		fullShuts := append([]PeerID(nil), fh.shuts...)
		trustedShuts := append([]PeerID(nil), fh.trustedShuts...)
		fh.mu.Unlock()

		if len(fullShuts) != 0 {
			t.Fatalf("one-way TrustedBy settle called shutInbound: %v", fullShuts)
		}
		if len(trustedShuts) != 1 || trustedShuts[0] != remoteID {
			t.Fatalf("one-way TrustedBy settle trustedShuts = %v, want [%s]", trustedShuts, remoteID)
		}
	})

	t.Run("neither_trusts_calls_full_shutInbound", func(t *testing.T) {
		fh := newFakeTrustHost(t, localID)
		tr := newTrust(NewKeys(t.TempDir()), NewSSHKeys(""), intro{Node: "local", Name: "Local"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		tr.host = fh

		sess, remoteConn := newPipeCtrlSession(t, remoteID, remoteKey)
		fh.setControl(remoteID, sess)
		tr.bindSession(remoteID, sess)

		replyDone := make(chan struct{})
		go func() {
			defer close(replyDone)
			_, _, _ = readFrame(remoteConn)
		}()
		tr.handleTrustIntro(sess, trustIntroMsg{Seq: 1, Intro: intro{Node: "remote", Name: "Remote"}})
		<-replyDone

		tr.handleTrustFinal(sess, trustFinalMsg{Seq: 1, Verdict: verdict{Trusts: false, Gen: 1}})

		fh.mu.Lock()
		fullShuts := append([]PeerID(nil), fh.shuts...)
		fh.mu.Unlock()

		if len(fullShuts) != 1 || fullShuts[0] != remoteID {
			t.Fatalf("untrusted settle shutInbound = %v, want [%s]", fullShuts, remoteID)
		}
	})
}
