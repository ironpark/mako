package p2p

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/ironpark/mako/internal/mesh/knownnodes"
)

// Trust runs one way. Once IVNP has cryptographically authenticated each
// host's destination key, the two introduce themselves over their persistent
// control stream: the node each is, and the certificate of the owner vouching
// for it, if one does. Each decides on its own whether it lets the other in,
// and tells it. A host serves the requests of a peer it lets in, and sends
// requests only to a peer that lets it in; two hosts that let in neither stay
// linked, so one can ask the other to let it in.
//
// The two introduce themselves again whenever either's keys change, so a
// key let in or taken out holds at once.

// ErrNotTrusted is a request to a peer that does not let this host in.
var ErrNotTrusted = errors.New("p2p: the peer has not let this node in")

// ErrNotNode is a request for a node to a peer that does not go by its ID.
var ErrNotNode = errors.New("p2p: the peer is not the node")

// errGone is an introduction cut short by the peer's link going.
var errGone = errors.New("p2p: the peer's link went")

// ErrIntroTimeout is a peer that did not answer an introduction within
// trustTimeout. It is the host's own bound, which passes whatever time the
// asker of a stream has left, and so is told from the asker's: it is a
// context.DeadlineExceeded to errors.Is, as it was before it had a name.
var ErrIntroTimeout error = introTimeout{}

type introTimeout struct{}

func (introTimeout) Error() string   { return "p2p: the peer did not introduce itself in time" }
func (introTimeout) Timeout() bool   { return true }
func (introTimeout) Is(e error) bool { return e == context.DeadlineExceeded }

// errTrustRejected is returned when a peer declines trust introductions.
var errTrustRejected = errors.New("p2p: peer rejected trust introduction")

// intro is what a host says of itself on the trust protocol.
type intro struct {
	Node string `json:"node"` // its node ID
	Name string `json:"name"`
	OS   string `json:"os,omitempty"`   // as Go names it: darwin, linux, windows, android
	Arch string `json:"arch,omitempty"` // as Go names it: arm64, amd64, ...
	Cert *Cert  `json:"cert,omitempty"`
	// KeepsStates says it reads one state after another on a stream, and takes
	// each as said again until the next; see statekeep.go.
	KeepsStates bool `json:"keeps_states,omitempty"`
	// MuxStreams says the host accepts persistent multiplexed lanes on
	// portMakoMux (LaneControl and LaneBulk); see mux.go.
	MuxStreams bool `json:"mux_streams,omitempty"`
}

// verdict is whether a host lets the other in, stamped with the sender's
// reconsider generation so an older introduction finishing late cannot
// overwrite a newer verdict.
type verdict struct {
	Trusts bool   `json:"trusts"`
	Gen    uint64 `json:"gen,omitempty"`
}

type trustIntroMsg struct {
	Seq   uint64 `json:"seq"`
	Intro intro  `json:"intro"`
}

type trustReplyMsg struct {
	Seq     uint64  `json:"seq"`
	Intro   intro   `json:"intro"`
	Verdict verdict `json:"verdict"`
}

type trustFinalMsg struct {
	Seq     uint64  `json:"seq"`
	Verdict verdict `json:"verdict"`
}

type trustRejectMsg struct {
	Seq uint64 `json:"seq"`
}

// Peer is how a host stands with a peer.
type Peer struct {
	ID   PeerID
	Node string // its node ID, "" if another peer holds the one it claims
	Name string // marked if it may pass for another node; see knownnodes
	// Claims is the node ID it claims and does not go by.
	Claims string
	OS     string // as Go names it, "" from an older build
	Arch   string
	Key    ssh.PublicKey // its own Ed25519 signing key from IVNP destination
	Owner  ssh.PublicKey // the SSH key vouching for it; nil without
	Addr   string        // local host:port hint or active network label when known
	Trusts bool          // this host lets it in
	// TrustedBy says the peer lets this host in.
	TrustedBy bool
	// KeepsStates says the peer's build takes states as intro.KeepsStates has it.
	KeepsStates bool
	// MuxStreams says the peer's build accepts multiplexed lanes on portMakoMux.
	MuxStreams bool
}

// Record is the ID the peer is shown by: its node ID or, while another peer
// holds the one it claims, its peer ID. It is "" for a peer that claims none.
func (p Peer) Record() string {
	if p.Node == "" && p.Claims != "" {
		return p.ID.String()
	}
	return p.Node
}

type trustHost interface {
	ID() PeerID
	hostCtx() context.Context
	isClosed() bool
	getControl(p PeerID) *ctrlSession
	inboundReady(sess *ctrlSession)
	closePeerSession(p PeerID, sess *ctrlSession)
	shutInbound(p PeerID)
	shutTrusted(p PeerID)
}

type trust struct {
	host    trustHost
	keys    *Keys
	sshKeys *Keys            // the user's ~/.ssh/authorized_keys, whose keys vouch
	known   *knownnodes.Book // which peer is which node
	log     *slog.Logger
	owner   ssh.Signer    // the SSH key vouching for this host, nil for none
	own     ssh.PublicKey // owner's public half

	rejectTrust atomic.Bool      // test hook simulating an unresponsive trust handler
	clock       func() time.Time // optional test clock; nil uses time.Now

	mu    sync.Mutex
	gen   uint64 // incremented on every reconsider() so in-flight introductions re-run if keys changed
	self  intro  // what this host says of itself
	peers map[PeerID]*trustState
	// changed is told of a peer each time it introduces itself again.
	changed func(Peer)
	dropped func(id string)
	evicted func(id string)
}

// carriedStanding holds the last settled Peer record across a control-session
// replacement while the replacement session completes its trust introduction.
// It is exposed only to continuity display accessors (Host.Standing/Standings),
// never to fail-closed authorization paths.
type carriedStanding struct {
	peer        Peer
	certExpires int64
	deadline    time.Time
}

// trustState is where a peer stands over one control session: done is closed
// once the two have first introduced themselves, err saying whether the last
// introduction failed. Binding state to sess ensures a superseded control
// session (e.g., simultaneous dial tie-breaking or peer restart) can never
// close the winning session or carry stale remoteGen values.
type trustState struct {
	sess         *ctrlSession
	started      bool
	done         chan struct{}
	err          error
	settledOK    bool // true once initial introduction settled with err == nil; preserved across re-intro errors
	hadSettledOK bool // true when this state replaced a previously settled OK session
	carry        *carriedStanding
	peer         Peer
	certExpires  int64  // Unix seconds when peer's SSH cert expires; 0 if none
	localGen     uint64 // highest local t.gen applied to peer.Trusts
	remoteGen    uint64 // highest remote verdict.Gen applied to peer.TrustedBy and peer info
	introGen     uint64 // highest t.gen for which an introduction has been scheduled
}

func (t *trust) now() time.Time {
	if t != nil && t.clock != nil {
		return t.clock()
	}
	return time.Now()
}

func newTrust(keys, sshKeys *Keys, self intro, owner ssh.Signer, log *slog.Logger) *trust {
	t := &trust{keys: keys, sshKeys: sshKeys, self: self, owner: owner, log: log, peers: map[PeerID]*trustState{}}
	if owner != nil {
		t.own = owner.PublicKey()
	}
	t.know(knownnodes.New(log))
	return t
}

// know has known say which peer is which node, by whom this host lets in.
func (t *trust) know(known *knownnodes.Book) {
	known.SetLetsIn(t.lets)
	t.known = known
}

// named is p as it goes by: its state holds what it claims.
func (t *trust) named(p Peer) Peer {
	claims := p.Node
	if p.Node, p.Name = t.known.Identify(p.ID.String(), claims, p.Name); p.Node == "" {
		p.Claims = claims
	}
	return p
}

// linked is the peers linked now.
func (t *trust) linked() func(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	ids := make(map[string]bool, len(t.peers))
	for p := range t.peers {
		ids[p.String()] = true
	}
	return func(id string) bool { return ids[id] }
}

func claimOf(p Peer) knownnodes.Peer {
	return knownnodes.Peer{ID: p.ID.String(), Node: p.Node, Name: p.Name, Key: p.Key, Owner: p.Owner, LetsUsIn: p.TrustedBy}
}

// tell tells of p as it stands and goes by now, when that changed though it
// did not introduce itself.
func (t *trust) tell(p PeerID) {
	if info, ok := t.get(p); ok && t.changed != nil {
		t.changed(info)
	}
}

// choose notes that the user chose the peer p, byCode or as the node it is
// shown as; see knownnodes.Book.Choose.
func (t *trust) choose(p PeerID, byCode bool) error {
	t.mu.Lock()
	info, ok := settled(t.peers[p])
	t.mu.Unlock()
	if !ok {
		return errGone
	}
	from, err := t.known.Choose(claimOf(info), byCode, t.linked())
	if err != nil {
		return err
	}
	if from != "" {
		t.tell(PeerID(from))
	}
	t.tell(p)
	return nil
}

// reclaim lets the peers linked that go by no node ID claim theirs again, as
// when the one that held it is gone.
func (t *trust) reclaim() {
	t.mu.Lock()
	var refused []Peer
	for _, st := range t.peers {
		if p, ok := settled(st); ok && t.named(p).Claims != "" {
			refused = append(refused, p)
		}
	}
	t.mu.Unlock()
	for _, p := range refused {
		from := t.known.Introduce(claimOf(p), t.linked())
		if t.named(p).Node != "" {
			t.tell(p.ID)
		}
		if from != "" {
			t.tell(PeerID(from))
		}
	}
}

// vouch has the owner sign this host's certificate, if there is an owner
// and the certificate is missing or runs out within certRenew, and
// reports whether it signed one.
func (t *trust) vouch(id PeerID) (bool, error) {
	if t.owner == nil {
		return false, nil
	}
	t.mu.Lock()
	cert := t.self.Cert
	t.mu.Unlock()
	if cert != nil && time.Until(time.Unix(cert.Expires, 0)) >= certRenew {
		return false, nil
	}
	cert, err := SignCert(t.owner, id)
	if err != nil {
		return false, err
	}
	t.mu.Lock()
	t.self.Cert = cert
	t.mu.Unlock()
	return true, nil
}

// expirePeerCerts clears expired SSH owner certificates on live peers (and
// carried standing entries) and reports whether any peer's owner claim expired.
func (t *trust) expirePeerCerts(now int64) bool {
	type carryExpired struct {
		p         PeerID
		st        *trustState
		key       ssh.PublicKey
		wasTrusts bool
	}
	expired := false
	var carried []carryExpired
	t.mu.Lock()
	for p, st := range t.peers {
		if st.certExpires > 0 && now > st.certExpires {
			st.certExpires = 0
			st.peer.Owner = nil
			expired = true
		}
		if st.carry != nil && st.carry.certExpires > 0 && now > st.carry.certExpires {
			st.carry.certExpires = 0
			st.carry.peer.Owner = nil
			carried = append(carried, carryExpired{
				p:         p,
				st:        st,
				key:       st.carry.peer.Key,
				wasTrusts: st.carry.peer.Trusts,
			})
			expired = true
		}
	}
	t.mu.Unlock()
	for _, c := range carried {
		nowTrusts := t.lets(c.key, nil)
		var (
			revoked bool
			updated Peer
			changed func(Peer)
		)
		t.mu.Lock()
		if t.peers[c.p] == c.st && c.st.carry != nil {
			if c.st.carry.peer.Trusts != nowTrusts {
				c.st.carry.peer.Trusts = nowTrusts
				updated = c.st.carry.peer
				changed = t.changed
			}
			if c.wasTrusts && !nowTrusts {
				revoked = true
			}
		}
		t.mu.Unlock()
		if revoked {
			t.shutTrusted(c.p)
			if changed != nil {
				changed(t.named(updated))
			}
		}
	}
	return expired
}

// bindSession binds p's trust state to sess whenever a control session is
// installed or replaces an older one. If p had an unsettled state (such as
// during simultaneous dial tie-breaking), it is rebound in place with fresh
// generation counters so waiters on done receive the winning session's result.
// If p was previously settled (peer reconnect/restart), a fresh state is
// allocated so the restarted peer's gen=0 verdicts are accepted, carrying
// display standing for at most trustTimeout when the remote signing key matches.
func (t *trust) bindSession(p PeerID, sess *ctrlSession) *trustState {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	var (
		hadSettledOK bool
		carry        *carriedStanding
	)
	if old := t.peers[p]; old != nil {
		if old.sess == sess {
			return old
		}
		select {
		case <-old.done:
			// Old session had already settled; start fresh for the new session.
			if old.err == nil && old.settledOK && sess != nil && sameKey(old.peer.Key, sess.remoteKey) {
				hadSettledOK = true
				carry = &carriedStanding{
					peer:        old.peer,
					certExpires: old.certExpires,
					deadline:    now.Add(trustTimeout),
				}
			} else if old.settledOK || old.hadSettledOK {
				hadSettledOK = true
			}
			old.settledOK = false
			old.hadSettledOK = false
			old.carry = nil
		default:
			// Unsettled state (e.g. simultaneous dial replacement): rebind in place.
			preservedCarry := old.carry
			if preservedCarry != nil && (sess == nil || !sameKey(preservedCarry.peer.Key, sess.remoteKey) || now.After(preservedCarry.deadline)) {
				preservedCarry = nil
			}
			old.sess = sess
			old.started = false
			old.err = nil
			old.peer = Peer{}
			old.certExpires = 0
			old.localGen = 0
			old.remoteGen = 0
			old.introGen = 0
			old.carry = preservedCarry
			return old
		}
	}
	st := &trustState{
		done:         make(chan struct{}),
		sess:         sess,
		hadSettledOK: hadSettledOK,
		carry:        carry,
	}
	t.peers[p] = st
	return st
}

// forget drops where p stands, its link gone. Only fires OnDrop if p had
// previously settled without error so failed handshakes never erase retry
// backoff in the daemon.
func (t *trust) forget(p PeerID, sess *ctrlSession) {
	t.forgetWithNotify(p, sess, true)
}

// forgetQuiet drops p's trust state for an evicted session without firing
// OnDrop so policy-evicted unauthenticated inbound peers do not trigger
// automatic outbound relink attempts in the daemon.
func (t *trust) forgetQuiet(p PeerID, sess *ctrlSession) {
	t.forgetWithNotify(p, sess, false)
}

func (t *trust) forgetWithNotify(p PeerID, sess *ctrlSession, notify bool) {
	t.mu.Lock()
	st := t.peers[p]
	if st == nil || (sess != nil && st.sess != sess) {
		t.mu.Unlock()
		return
	}
	wasSettledOK := st.settledOK || st.hadSettledOK
	st.settledOK = false
	st.hadSettledOK = false
	st.carry = nil
	select {
	case <-st.done:
	default:
		st.err = errGone
		close(st.done)
	}
	delete(t.peers, p)
	dropped := t.dropped
	evicted := t.evicted
	t.mu.Unlock()
	if t.host != nil && t.host.isClosed() {
		return
	}
	if notify {
		if wasSettledOK && dropped != nil {
			go dropped(p.String())
		}
	} else if evicted != nil {
		go evicted(p.String())
	}
	t.reclaim()
}

// state is where p stands, made the first time it is asked for. t.mu is held.
func (t *trust) state(p PeerID, sess *ctrlSession) *trustState {
	st := t.peers[p]
	if st == nil {
		st = &trustState{done: make(chan struct{}), sess: sess}
		t.peers[p] = st
	} else if st.sess == nil && sess != nil {
		st.sess = sess
	}
	return st
}

// settled is where st stands, once the peer has introduced itself
// without fail. t.mu is held, under which settle closes done.
func settled(st *trustState) (Peer, bool) {
	if st == nil {
		return Peer{}, false
	}
	select {
	case <-st.done:
		return st.peer, st.err == nil
	default:
		return Peer{}, false
	}
}

// get is how this host stands with p, once the two have introduced themselves.
func (t *trust) get(p PeerID) (Peer, bool) {
	t.mu.Lock()
	info, ok := settled(t.peers[p])
	t.mu.Unlock()
	return t.named(info), ok
}

// getForSession is how this host stands with p on sess, returning false if p's
// current trust state belongs to a different session or has not settled.
func (t *trust) getForSession(p PeerID, sess *ctrlSession) (Peer, bool) {
	if sess == nil {
		return Peer{}, false
	}
	t.mu.Lock()
	st := t.peers[p]
	if st == nil || st.sess != sess {
		t.mu.Unlock()
		return Peer{}, false
	}
	info, ok := settled(st)
	t.mu.Unlock()
	return t.named(info), ok
}

// isSettled reports whether sess has completed its initial trust introduction.
func (t *trust) isSettled(p PeerID, sess *ctrlSession) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.peers[p]
	if st == nil || (sess != nil && st.sess != sess) {
		return false
	}
	_, ok := settled(st)
	return ok
}

// list is how this host stands with each peer that introduced itself.
func (t *trust) list() []Peer {
	t.mu.Lock()
	var out []Peer
	for _, st := range t.peers {
		if p, ok := settled(st); ok {
			out = append(out, p)
		}
	}
	t.mu.Unlock()
	return t.allNamed(out)
}

func (t *trust) allNamed(peers []Peer) []Peer {
	for i, p := range peers {
		peers[i] = t.named(p)
	}
	return peers
}

// standingState returns settled peer standing or unexpired carried standing for
// continuity display. t.mu is held.
func standingState(st *trustState, now time.Time) (Peer, bool) {
	if p, ok := settled(st); ok {
		return p, true
	}
	if st != nil && st.carry != nil && now.Before(st.carry.deadline) {
		return st.carry.peer, true
	}
	return Peer{}, false
}

// standing returns settled standing for p, or unexpired carried standing while
// a replacement control session settles.
func (t *trust) standing(p PeerID) (Peer, bool) {
	t.mu.Lock()
	info, ok := standingState(t.peers[p], t.now())
	t.mu.Unlock()
	return t.named(info), ok
}

// standings returns settled or unexpired carried standing for all linked peers.
func (t *trust) standings() []Peer {
	t.mu.Lock()
	now := t.now()
	var out []Peer
	for _, st := range t.peers {
		if p, ok := standingState(st, now); ok {
			out = append(out, p)
		}
	}
	t.mu.Unlock()
	return t.allNamed(out)
}

// trusts reports whether this host lets p in.
func (t *trust) trusts(p PeerID) bool {
	if t.host != nil && p == t.host.ID() {
		return true
	}
	st, ok := t.get(p)
	return ok && st.Trusts
}

// wait waits until p has first introduced itself, and reports how this
// host stands with it.
func (t *trust) wait(ctx context.Context, p PeerID, sess *ctrlSession) (Peer, error) {
	var sessClosed <-chan struct{}
	if sess != nil {
		sessClosed = sess.closed
		select {
		case <-sessClosed:
			return Peer{}, errGone
		default:
		}
	}
	t.mu.Lock()
	var st *trustState
	if sess != nil {
		st = t.peers[p]
		if st == nil || st.sess != sess {
			t.mu.Unlock()
			return Peer{}, errGone
		}
	} else {
		st = t.state(p, nil)
	}
	done := st.done
	t.mu.Unlock()
	select {
	case <-done:
	case <-sessClosed:
		return Peer{}, errGone
	case <-ctx.Done():
		return Peer{}, ctx.Err()
	}
	t.mu.Lock()
	info, err := st.peer, st.err
	t.mu.Unlock()
	return t.named(info), err
}

// begin starts introducing this host to p over sess, once per session.
func (t *trust) begin(p PeerID, sess *ctrlSession) {
	if sess == nil {
		return
	}
	select {
	case <-sess.closed:
		return
	default:
	}
	t.mu.Lock()
	st := t.peers[p]
	if st == nil || st.sess != sess {
		t.mu.Unlock()
		return
	}
	start := !st.started
	st.started = true
	t.mu.Unlock()
	if start {
		t.introduce(p, sess, st)
	}
}

// introduce starts a trust exchange with p over sess, or, with one under way
// there, has another follow it. However many are asked for meanwhile, one
// follows, which says all that changed.
func (t *trust) introduce(p PeerID, sess *ctrlSession, st *trustState) {
	if sess == nil {
		t.settle(p, nil, st, 0, errGone)
		return
	}
	if !sess.beginIntroduction() {
		return
	}
	go func() {
		for {
			t.exchange(p, sess, st)
			if !sess.endIntroduction() {
				return
			}
		}
	}()
}

// exchange runs one trust exchange with p over sess.
func (t *trust) exchange(p PeerID, sess *ctrlSession, st *trustState) {
	t.mu.Lock()
	self := t.self
	t.mu.Unlock()

	seq := sess.nextSeq()
	replyCh := sess.registerTrustWaiter(seq)
	defer sess.unregisterTrustWaiter(seq)

	if err := sess.sendJSON(frameTrustIntro, trustIntroMsg{Seq: seq, Intro: self}); err != nil {
		t.settle(p, sess, st, 0, err)
		return
	}

	timer := time.NewTimer(trustTimeout)
	defer timer.Stop()

	var hostDone <-chan struct{}
	if t.host != nil {
		hostDone = t.host.hostCtx().Done()
	}
	var resp trustWaitResult
	select {
	case resp = <-replyCh:
	case <-sess.closed:
		t.settle(p, sess, st, 0, errGone)
		return
	case <-hostDone:
		t.settle(p, sess, st, 0, errGone)
		return
	case <-timer.C:
		t.settle(p, sess, st, 0, ErrIntroTimeout)
		return
	}
	if resp.err != nil {
		t.settle(p, sess, st, 0, resp.err)
		return
	}
	if sess.remoteKey == nil {
		t.settle(p, sess, st, 0, errors.New("p2p: missing remote signing key"))
		return
	}
	var owner ssh.PublicKey
	var certExpires int64
	if resp.reply.Intro.Cert != nil {
		var err error
		if owner, err = resp.reply.Intro.Cert.Verify(p); err != nil {
			t.log.Debug("a peer's certificate does not hold", "peer", p, "err", err)
			owner = nil
		} else {
			certExpires = resp.reply.Intro.Cert.Expires
		}
	}
	t.mu.Lock()
	gen := t.gen
	t.mu.Unlock()
	trusts := t.lets(sess.remoteKey, owner)

	if err := sess.sendJSON(frameTrustFinal, trustFinalMsg{
		Seq:     seq,
		Verdict: verdict{Trusts: trusts, Gen: gen},
	}); err != nil {
		t.settle(p, sess, st, gen, err)
		return
	}

	t.applyExchange(p, sess, st, gen, resp.reply.Verdict.Gen, certExpires, Peer{
		ID: p, Node: resp.reply.Intro.Node, Name: resp.reply.Intro.Name,
		OS: resp.reply.Intro.OS, Arch: resp.reply.Intro.Arch,
		KeepsStates: resp.reply.Intro.KeepsStates, MuxStreams: resp.reply.Intro.MuxStreams,
		Key: sess.remoteKey, Owner: owner, Addr: sess.peerAddr(),
		Trusts: trusts, TrustedBy: resp.reply.Verdict.Trusts,
	})
	t.settle(p, sess, st, gen, nil)
}

type pendingInboundTrust struct {
	st          *trustState
	theirs      intro
	owner       ssh.PublicKey
	certExpires int64
	localGen    uint64
	trusts      bool
}

// handleTrustIntro handles an incoming trust introduction on sess.
func (t *trust) handleTrustIntro(sess *ctrlSession, msg trustIntroMsg) {
	if sess == nil || sess.isClosed() {
		return
	}
	if t.rejectTrust.Load() {
		_ = sess.sendJSON(frameTrustReject, trustRejectMsg{Seq: msg.Seq})
		return
	}
	p := sess.remote
	if sess.remoteKey == nil {
		_ = sess.sendJSON(frameTrustReject, trustRejectMsg{Seq: msg.Seq})
		return
	}
	t.mu.Lock()
	st := t.peers[p]
	if st == nil || st.sess != sess {
		t.mu.Unlock()
		return
	}
	self := t.self
	gen := t.gen
	t.mu.Unlock()

	var owner ssh.PublicKey
	var certExpires int64
	if msg.Intro.Cert != nil {
		var err error
		if owner, err = msg.Intro.Cert.Verify(p); err != nil {
			t.log.Debug("a peer's certificate does not hold", "peer", p, "err", err)
			owner = nil
		} else {
			certExpires = msg.Intro.Cert.Expires
		}
	}
	trusts := t.lets(sess.remoteKey, owner)
	if !sess.storePendingFinal(msg.Seq, pendingInboundTrust{
		st:          st,
		theirs:      msg.Intro,
		owner:       owner,
		certExpires: certExpires,
		localGen:    gen,
		trusts:      trusts,
	}) {
		// Peer flooded pending trust introductions without finishing them.
		sess.close()
		return
	}
	if err := sess.sendJSON(frameTrustReply, trustReplyMsg{
		Seq:     msg.Seq,
		Intro:   self,
		Verdict: verdict{Trusts: trusts, Gen: gen},
	}); err != nil {
		sess.cancelPendingFinal(msg.Seq)
		t.settle(p, sess, st, gen, err)
	}
}

// handleTrustFinal completes an inbound trust introduction when the initiator's
// verdict arrives. If keys changed since handleTrustIntro ran, local trust is
// re-evaluated before applying or settling so a revoked peer is never admitted,
// while settle receives the generation sent in frameTrustReply so a follow-up
// introduction updates the remote peer's TrustedBy state.
func (t *trust) handleTrustFinal(sess *ctrlSession, msg trustFinalMsg) {
	pending, ok := sess.beginPendingFinal(msg.Seq)
	if !ok {
		return
	}
	defer sess.finishPendingFinal()
	p := sess.remote
	sentGen := pending.localGen
	t.mu.Lock()
	curGen := t.gen
	t.mu.Unlock()
	if curGen > pending.localGen {
		pending.trusts = t.lets(sess.remoteKey, pending.owner)
		pending.localGen = curGen
	}
	t.applyExchange(p, sess, pending.st, pending.localGen, msg.Verdict.Gen, pending.certExpires, Peer{
		ID: p, Node: pending.theirs.Node, Name: pending.theirs.Name,
		OS: pending.theirs.OS, Arch: pending.theirs.Arch,
		KeepsStates: pending.theirs.KeepsStates, MuxStreams: pending.theirs.MuxStreams,
		Key: sess.remoteKey, Owner: pending.owner, Addr: sess.peerAddr(),
		Trusts: pending.trusts, TrustedBy: msg.Verdict.Trusts,
	})
	t.settle(p, sess, pending.st, sentGen, nil)
}

// reconsider introduces this host again to every peer, as when its keys
// changed, so each side decides anew.
func (t *trust) reconsider() {
	type stand struct {
		p    PeerID
		sess *ctrlSession
		st   *trustState
		info Peer
	}
	type carryStand struct {
		p    PeerID
		st   *trustState
		info Peer
	}
	var all []stand
	var carried []carryStand
	t.mu.Lock()
	t.gen++
	gen := t.gen
	for p, st := range t.peers {
		if info, ok := settled(st); ok {
			st.introGen = gen
			all = append(all, stand{p, st.sess, st, info})
		} else if st.carry != nil {
			carried = append(carried, carryStand{p: p, st: st, info: st.carry.peer})
		}
	}
	changed := t.changed
	t.mu.Unlock()
	for _, s := range all {
		trusts := t.lets(s.info.Key, s.info.Owner)
		info, still, flipped := t.updateLocal(s.p, s.st, gen, trusts)
		// Revocations notify immediately so local access drops without waiting
		// for a round trip. Grants with an active control session wait for the
		// re-introduction below to send frameTrustFinal so outbound portState
		// pushes do not race ahead of the peer learning TrustedBy=true.
		if still && flipped && changed != nil && (!trusts || s.sess == nil) {
			changed(t.named(info))
		}
		if still && s.sess != nil {
			t.introduce(s.p, s.sess, s.st)
		}
	}
	for _, c := range carried {
		nowTrusts := t.lets(c.info.Key, c.info.Owner)
		var (
			flipped bool
			updated Peer
		)
		t.mu.Lock()
		if t.peers[c.p] == c.st && c.st.carry != nil {
			if c.st.carry.peer.Trusts != nowTrusts {
				c.st.carry.peer.Trusts = nowTrusts
				updated = c.st.carry.peer
				flipped = true
			}
		}
		t.mu.Unlock()
		if flipped && !nowTrusts {
			t.shutTrusted(c.p)
			if changed != nil {
				changed(t.named(updated))
			}
		}
	}
}

// lets reports whether this host lets in a peer of key, vouched for by
// owner, which may be nil.
func (t *trust) lets(key, owner ssh.PublicKey) bool {
	return t.keys.Has(key) || t.keys.Has(owner) || t.sshKeys.Has(owner) || sameKey(owner, t.own)
}

// shut resets all inbound /mako/3 streams and all portState streams for p
// once neither side trusts the other.
func (t *trust) shut(p PeerID) {
	if t.host != nil {
		t.host.shutInbound(p)
	}
}

// shutTrusted resets inbound /mako/3 streams and locally-trusted portState
// streams for p when this host does not let p in, while preserving one-way
// TrustedBy portState streams.
func (t *trust) shutTrusted(p PeerID) {
	if t.host != nil {
		t.host.shutTrusted(p)
	}
}

// applyExchange records the result of an exchange in st, has p claim its
// node ID, and cuts inbound streams if this host let p in and no longer does.
// Older evaluations of either side's generation do not overwrite newer ones.
func (t *trust) applyExchange(p PeerID, sess *ctrlSession, st *trustState, localGen, remoteGen uint64, certExpires int64, got Peer) {
	t.mu.Lock()
	if t.peers[p] != st || (sess != nil && st.sess != sess) {
		t.mu.Unlock()
		return
	}
	was, ok := settled(st)
	if remoteGen >= st.remoteGen {
		trusts := st.peer.Trusts
		st.peer = got
		st.peer.Trusts = trusts
		st.certExpires = certExpires
		st.remoteGen = remoteGen
	}
	if localGen >= st.localGen {
		st.peer.Trusts = got.Trusts
		st.localGen = localGen
	}
	info, still := st.peer, t.peers[p] == st
	t.mu.Unlock()
	if still {
		if from := t.known.Introduce(claimOf(info), t.linked()); from != "" {
			t.tell(PeerID(from))
		}
	}
	if still && ok {
		if !(info.Trusts || info.TrustedBy) && (was.Trusts || was.TrustedBy) {
			t.shut(p)
		} else if was.Trusts && !info.Trusts {
			t.shutTrusted(p)
		}
	}
}

// updateLocal updates whether this host lets p in at generation gen and
// cuts inbound streams if it let p in and no longer does. It reports the
// peer as set, whether st is still p's link, and whether Trusts changed.
func (t *trust) updateLocal(p PeerID, st *trustState, gen uint64, trusts bool) (Peer, bool, bool) {
	t.mu.Lock()
	was, ok := settled(st)
	flipped := false
	if gen >= st.localGen {
		flipped = st.peer.Trusts != trusts
		st.peer.Trusts = trusts
		st.localGen = gen
	}
	info, still := st.peer, t.peers[p] == st
	t.mu.Unlock()
	if still && ok && was.Trusts && !info.Trusts {
		if !info.TrustedBy {
			t.shut(p)
		} else {
			t.shutTrusted(p)
		}
	}
	return info, still, flipped
}

// settle records in st that p has introduced itself, or failed to.
// If keys changed (reconsider incremented t.gen) while an initial handshake was
// in flight, local trust is re-evaluated synchronously before closing st.done
// so a revoked peer is never admitted while the follow-up introduction runs.
func (t *trust) settle(p PeerID, sess *ctrlSession, st *trustState, gen uint64, err error) {
	if err == nil {
		for {
			t.mu.Lock()
			if t.peers[p] != st || (sess != nil && st.sess != sess) {
				t.mu.Unlock()
				return
			}
			if t.gen <= st.localGen {
				break
			}
			curGen := t.gen
			key, owner := st.peer.Key, st.peer.Owner
			t.mu.Unlock()

			nowTrusts := t.lets(key, owner)
			t.mu.Lock()
			if t.peers[p] != st || (sess != nil && st.sess != sess) {
				t.mu.Unlock()
				return
			}
			if curGen >= st.localGen {
				st.peer.Trusts = nowTrusts
				st.localGen = curGen
			}
			if t.gen <= st.localGen {
				break
			}
			t.mu.Unlock()
		}
	} else {
		t.mu.Lock()
		if t.peers[p] != st || (sess != nil && st.sess != sess) {
			t.mu.Unlock()
			return
		}
	}

	st.err = err
	st.carry = nil
	if err == nil {
		st.settledOK = true
		st.hadSettledOK = false
	}
	select {
	case <-st.done:
	default:
		close(st.done)
	}
	info, changed := st.peer, t.changed
	activeSess := st.sess
	reintro := false
	if err == nil {
		if gen > st.introGen {
			st.introGen = gen
		}
		if t.gen > st.introGen {
			st.introGen = t.gen
			reintro = true
		}
	}
	t.mu.Unlock()

	if err != nil {
		t.log.Debug("peer could not introduce itself", "peer", p, "err", err)
		if t.host != nil {
			t.host.closePeerSession(p, sess)
			if t.host.getControl(p) == nil {
				t.mu.Lock()
				var (
					wasSettledOK bool
					dropped      func(string)
				)
				if t.peers[p] == st {
					wasSettledOK = st.settledOK || st.hadSettledOK
					st.settledOK = false
					st.hadSettledOK = false
					dropped = t.dropped
					delete(t.peers, p)
				}
				t.mu.Unlock()
				if wasSettledOK && dropped != nil && !t.host.isClosed() {
					go dropped(p.String())
				}
				t.reclaim()
			}
		}
		return
	}
	if t.host != nil && activeSess != nil && !activeSess.outbound {
		t.host.inboundReady(activeSess)
	}
	if !info.Trusts {
		if !info.TrustedBy {
			t.shut(p)
		} else {
			t.shutTrusted(p)
		}
	}
	if reintro && activeSess != nil {
		t.introduce(p, activeSess, st)
	}
	if changed != nil {
		changed(t.named(info))
	}
}

// arrived returns how this host stands with p once its control session has
// completed its initial introduction, waiting up to trustTimeout or until ctx
// is canceled. Returns false immediately when p has no active control session
// so unauthenticated portMako dials cannot leak entries into t.peers.
func (t *trust) arrived(ctx context.Context, p PeerID) (Peer, bool) {
	if st, ok := t.get(p); ok {
		return st, true
	}
	if t.host == nil {
		return Peer{}, false
	}
	sess := t.host.getControl(p)
	if sess == nil {
		return Peer{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	wctx, cancel := context.WithTimeout(ctx, trustTimeout)
	defer cancel()
	st, err := t.wait(wctx, p, sess)
	if errors.Is(err, errGone) {
		if live := t.host.getControl(p); live != nil && live != sess {
			st, err = t.wait(wctx, p, live)
		}
	}
	return st, err == nil
}

func sameKey(a, b ssh.PublicKey) bool {
	return a != nil && b != nil && bytes.Equal(a.Marshal(), b.Marshal())
}

// maxControlMessage bounds what a host reads of a single control frame on
// portControl (trust introductions, access requests, ping/pong). Large
// NodeState snapshots travel on portState instead.
const maxControlMessage = 16 << 10

func writeFrame(w io.Writer, kind byte, payload []byte) error {
	var hdr [5]byte
	hdr[0] = kind
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	_, err := w.Write(payload)
	return err
}

func readFrame(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(hdr[1:])
	if size > maxControlMessage {
		return 0, nil, fmt.Errorf("p2p: a control frame of %d bytes", size)
	}
	if size == 0 {
		return hdr[0], nil, nil
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return 0, nil, err
	}
	return hdr[0], data, nil
}

func marshalJSONFrame(v any) ([]byte, error) {
	return json.Marshal(v)
}
