package p2p

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
	"gosuda.org/ivnp"
)

type trustWaitResult struct {
	reply trustReplyMsg
	err   error
}

type accessReqMsg struct {
	Seq   uint64 `json:"seq"`
	Note  string `json:"note"`
	Token string `json:"token,omitempty"`
}

type accessRespMsg struct {
	Seq uint64 `json:"seq"`
}

type stateEnvelope struct {
	seq  uint64
	data []byte
	wire int // the bytes it came in
}

type controlFrame struct {
	kind    byte
	payload []byte
}

type ctrlSession struct {
	host          *Host
	remote        PeerID
	remoteKey     ssh.PublicKey
	conn          net.Conn
	outbound      bool
	preAuthorized bool
	created       time.Time
	initialFrame  *controlFrame // prefetched frameTrustIntro from an inbound replacement candidate

	writeMu sync.Mutex
	seq     atomic.Uint64

	mu               sync.Mutex
	trustWaiters     map[uint64]chan trustWaitResult
	pendingFinal     map[uint64]pendingInboundTrust
	pendingFinalBusy int
	pendingFinalDone chan struct{}
	accessWait       map[uint64]chan struct{}
	introducing      bool // an introduction of this host's is under way
	introduceAgain   bool // what it says changed meanwhile: another follows

	stateMu      sync.Mutex
	pendingState *stateEnvelope
	stateNotify  chan struct{}

	heldMu sync.Mutex
	held   heldState
	sentMu sync.Mutex
	sent   sentState
	out    net.Conn     // the stream kept for the states to the peer
	keptIn atomic.Int32 // the streams kept for states of the peer

	pingCh            chan struct{}
	pongCh            chan struct{}
	readDeadlineMu    sync.Mutex
	probeDeadlineNano atomic.Int64
	probeStartedAt    time.Time
	lastTrafficNano   atomic.Int64
	handlerSem        chan struct{}
	stateSlots        stateSlots

	closed    chan struct{}
	closeOnce sync.Once
	// superseded is set when this session is replaced by a newer control
	// session (either locally via retireSession or announced by the peer).
	superseded atomic.Bool
}

func (s *ctrlSession) requestProbe() {
	if s == nil || s.isClosed() {
		return
	}
	timeout := min(revalidateProbeTimeout, controlReadDeadline)
	s.readDeadlineMu.Lock()
	if s.isClosed() {
		s.readDeadlineMu.Unlock()
		return
	}
	now := time.Now()
	next := now.Add(timeout)
	if existing := s.probeDeadlineNano.Load(); existing <= 0 || next.UnixNano() < existing {
		s.probeDeadlineNano.Store(next.UnixNano())
		s.probeStartedAt = now
	}
	s.setReadDeadlineLocked(now)
	s.readDeadlineMu.Unlock()
	select {
	case s.pingCh <- struct{}{}:
	default:
	}
}

func (s *ctrlSession) applyReadDeadline() {
	s.readDeadlineMu.Lock()
	defer s.readDeadlineMu.Unlock()
	s.setReadDeadlineLocked(time.Now())
}

func (s *ctrlSession) setReadDeadlineLocked(now time.Time) {
	if s.isClosed() || s.conn == nil {
		return
	}
	dl := now.Add(controlReadDeadline)
	if pNano := s.probeDeadlineNano.Load(); pNano > 0 {
		if pd := time.Unix(0, pNano); pd.Before(dl) {
			dl = pd
		}
	}
	_ = s.conn.SetReadDeadline(dl)
}

func (s *ctrlSession) noteReadSuccess(readAt time.Time) {
	s.lastTrafficNano.Store(readAt.UnixNano())
	s.readDeadlineMu.Lock()
	if s.probeDeadlineNano.Load() > 0 && !s.probeStartedAt.After(readAt) {
		s.probeDeadlineNano.Store(0)
		s.probeStartedAt = time.Time{}
	}
	s.readDeadlineMu.Unlock()
}

func (s *ctrlSession) lastTraffic() time.Time {
	if n := s.lastTrafficNano.Load(); n > 0 {
		return time.Unix(0, n)
	}
	return s.created
}

func (s *ctrlSession) nextSeq() uint64 { return s.seq.Add(1) }

func (s *ctrlSession) isClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

func (s *ctrlSession) enqueueState(env stateEnvelope) {
	s.stateMu.Lock()
	if s.pendingState == nil || env.seq == 0 || env.seq >= s.pendingState.seq {
		cp := env
		s.pendingState = &cp
	}
	s.stateMu.Unlock()
	select {
	case s.stateNotify <- struct{}{}:
	default:
	}
}

func (s *ctrlSession) takePendingState() (stateEnvelope, bool) {
	s.stateMu.Lock()
	env := s.pendingState
	s.pendingState = nil
	s.stateMu.Unlock()
	if env == nil {
		return stateEnvelope{}, false
	}
	return *env, true
}

func (s *ctrlSession) peerAddr() string {
	if info, ok := ivnp.ConnInfo(s.conn); ok && info.Network != "" {
		if info.Network == lanNetworkName && s.host != nil {
			s.host.ctrlMu.Lock()
			hint := s.host.peerHints[s.remote]
			s.host.ctrlMu.Unlock()
			if hint != "" {
				return hint
			}
		}
		return info.Network
	}
	return s.remote.String()
}

func (s *ctrlSession) sendRaw(kind byte, data []byte) error {
	if len(data) > maxControlMessage {
		return fmt.Errorf("p2p: control frame of %d bytes exceeds limit %d", len(data), maxControlMessage)
	}
	s.writeMu.Lock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(trustTimeout))
	err := writeFrame(s.conn, kind, data)
	_ = s.conn.SetWriteDeadline(time.Time{})
	s.writeMu.Unlock()
	if err != nil {
		// Any failed write may have left a partial frame on the stream; tear
		// down the session immediately so framing can never desynchronize.
		s.close()
	}
	return err
}

func (s *ctrlSession) sendJSON(kind byte, v any) error {
	data, err := marshalJSONFrame(v)
	if err != nil {
		return err
	}
	return s.sendRaw(kind, data)
}

func (s *ctrlSession) registerTrustWaiter(seq uint64) chan trustWaitResult {
	ch := make(chan trustWaitResult, 1)
	s.mu.Lock()
	if s.trustWaiters == nil {
		s.trustWaiters = map[uint64]chan trustWaitResult{}
	}
	s.trustWaiters[seq] = ch
	s.mu.Unlock()
	return ch
}

// beginIntroduction reports whether an introduction may start now. Only one
// is under way at a time, as the peer hangs up on a host that starts more
// than it finishes; one asked for meanwhile follows it.
func (s *ctrlSession) beginIntroduction() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.introducing {
		s.introduceAgain = true
		return false
	}
	s.introducing = true
	return true
}

// endIntroduction ends the introduction under way, and reports whether
// another is to follow, which is then under way.
func (s *ctrlSession) endIntroduction() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.introducing = s.introduceAgain
	s.introduceAgain = false
	return s.introducing
}

func (s *ctrlSession) unregisterTrustWaiter(seq uint64) {
	s.mu.Lock()
	delete(s.trustWaiters, seq)
	s.mu.Unlock()
}

func (s *ctrlSession) deliverTrustReply(seq uint64, res trustWaitResult) {
	s.mu.Lock()
	ch := s.trustWaiters[seq]
	delete(s.trustWaiters, seq)
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- res:
		default:
		}
	}
}

func (s *ctrlSession) storePendingFinal(seq uint64, p pendingInboundTrust) bool {
	s.mu.Lock()
	if s.pendingFinal == nil {
		s.pendingFinal = map[uint64]pendingInboundTrust{}
	}
	if _, exists := s.pendingFinal[seq]; !exists {
		if len(s.pendingFinal) >= maxPendingTrust {
			s.mu.Unlock()
			return false
		}
		if s.pendingFinalDone == nil {
			s.pendingFinalDone = make(chan struct{})
		}
	}
	s.pendingFinal[seq] = p
	s.mu.Unlock()
	return true
}

func (s *ctrlSession) beginPendingFinal(seq uint64) (pendingInboundTrust, bool) {
	s.mu.Lock()
	p, ok := s.pendingFinal[seq]
	if ok {
		delete(s.pendingFinal, seq)
		s.pendingFinalBusy++
	}
	s.mu.Unlock()
	return p, ok
}

func (s *ctrlSession) finishPendingFinal() {
	s.mu.Lock()
	if s.pendingFinalBusy > 0 {
		s.pendingFinalBusy--
	}
	if len(s.pendingFinal) == 0 && s.pendingFinalBusy == 0 && s.pendingFinalDone != nil {
		close(s.pendingFinalDone)
		s.pendingFinalDone = nil
	}
	s.mu.Unlock()
}

func (s *ctrlSession) cancelPendingFinal(seq uint64) {
	s.mu.Lock()
	delete(s.pendingFinal, seq)
	if len(s.pendingFinal) == 0 && s.pendingFinalBusy == 0 && s.pendingFinalDone != nil {
		close(s.pendingFinalDone)
		s.pendingFinalDone = nil
	}
	s.mu.Unlock()
}

func (s *ctrlSession) pendingTrustDone() <-chan struct{} {
	s.mu.Lock()
	ch := s.pendingFinalDone
	s.mu.Unlock()
	return ch
}

func (s *ctrlSession) registerAccessWaiter(seq uint64) chan struct{} {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	if s.accessWait == nil {
		s.accessWait = map[uint64]chan struct{}{}
	}
	s.accessWait[seq] = ch
	s.mu.Unlock()
	return ch
}

func (s *ctrlSession) unregisterAccessWaiter(seq uint64) {
	s.mu.Lock()
	delete(s.accessWait, seq)
	s.mu.Unlock()
}

func (s *ctrlSession) deliverAccessResp(seq uint64) {
	s.mu.Lock()
	ch := s.accessWait[seq]
	delete(s.accessWait, seq)
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (s *ctrlSession) close() {
	s.closeOnce.Do(func() {
		close(s.closed)
		if s.conn != nil {
			_ = s.conn.Close()
		}
		if s.host != nil {
			s.host.shutSessionStateConns(s.remote, s)
		}
	})
}

// leave closes the session of a host about to close once the peer has heard
// of it, which it shows by closing its own end. A close only queues what tells
// the peer, and the router that is to send it closes next: lost with it, the
// peer would take the host to be there until its read deadline.
func (s *ctrlSession) leave() {
	defer s.close()
	c, ok := s.conn.(interface{ CloseWrite() error })
	if !ok || c.CloseWrite() != nil {
		return
	}
	timer := time.NewTimer(goodbyeTimeout)
	defer timer.Stop()
	select {
	case <-s.closed: // by its reader, at the end of what the peer sends
	case <-timer.C:
	}
}

func (h *Host) runControlSession(sess *ctrlSession) {
	defer h.sessionWG.Done()
	if sess.lastTrafficNano.Load() == 0 {
		t := sess.created
		if t.IsZero() {
			t = time.Now()
		}
		sess.lastTrafficNano.Store(t.UnixNano())
	}
	var handshakeTimedOut atomic.Bool
	handshakeTimer := time.AfterFunc(trustTimeout, func() {
		if !h.trust.isSettled(sess.remote, sess) {
			handshakeTimedOut.Store(true)
			sess.close()
		}
	})
	defer handshakeTimer.Stop()

	keepDone := make(chan struct{})
	go func() {
		defer close(keepDone)
		ticker := time.NewTicker(controlKeepaliveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-sess.closed:
				return
			case <-h.done:
				return
			case <-sess.pongCh:
				if err := sess.sendRaw(framePong, nil); err != nil {
					sess.close()
					return
				}
			case <-sess.pingCh:
				if err := sess.ping(); err != nil {
					sess.close()
					return
				}
			case <-ticker.C:
				if err := sess.ping(); err != nil {
					sess.close()
					return
				}
			}
		}
	}()

	// One consumer of states per session, so that they do not race out of
	// order across streams.
	stateDone := make(chan struct{})
	go func() {
		defer close(stateDone)
		h.consumeStates(sess)
	}()

	var upgradeDone chan struct{}
	if sess.outbound && !h.cfg.RelayedOnly {
		if info, ok := ivnp.ConnInfo(sess.conn); ok && info.Network == ivnp.NetworkNamePublicI2P {
			if nonI2PLegs := h.nonI2PDialLegs(); len(nonI2PLegs) > 0 {
				upgradeDone = make(chan struct{})
				go func() {
					defer close(upgradeDone)
					h.runI2PUpgrade(sess, nonI2PLegs)
				}()
			}
		}
	}

	var (
		handlerWG sync.WaitGroup
		readErr   error
	)
	defer func() {
		sess.close()
		<-keepDone
		<-stateDone
		if upgradeDone != nil {
			<-upgradeDone
		}
		handlerWG.Wait()

		netName := ""
		if info, ok := ivnp.ConnInfo(sess.conn); ok {
			netName = info.Network
		}
		sup := sess.superseded.Load()
		age := time.Since(sess.created).Round(time.Millisecond)
		reason := "closed"
		switch {
		case sup:
			reason = "superseded"
		case handshakeTimedOut.Load():
			reason = "handshake_timeout"
		case h.isClosed():
			reason = "host_closed"
		case readErr != nil:
			if ne, ok := readErr.(net.Error); ok && ne.Timeout() {
				reason = "read_timeout"
			} else if errors.Is(readErr, io.EOF) {
				reason = "eof"
			} else {
				reason = readErr.Error()
			}
		}
		if sup || h.isClosed() {
			h.logger().Info("p2p control closed",
				"peer", sess.remote.String(),
				"network", netName,
				"reason", reason,
				"age", age,
				"superseded", sup,
			)
		} else {
			h.logger().Warn("p2p control closed",
				"peer", sess.remote.String(),
				"network", netName,
				"reason", reason,
				"age", age,
				"superseded", sup,
			)
		}

		if sup {
			// The peer has moved to a newer session this host may not have
			// installed yet; its streams and standing carry over to that one.
			h.liveControl(h.hostCtx(), sess.remote)
		}
		h.ctrlMu.Lock()
		cur, streams, stateList := h.detachPeerSessionLocked(sess.remote, sess)
		h.ctrlMu.Unlock()
		if cur != nil {
			for _, s := range streams {
				_ = s.Reset()
			}
			for _, c := range stateList {
				resetConn(c)
			}
			h.trust.forget(sess.remote, sess)
		}
	}()

	runBounded := func(fn func()) {
		select {
		case sess.handlerSem <- struct{}{}:
			handlerWG.Go(func() {
				defer func() { <-sess.handlerSem }()
				fn()
			})
		default:
		}
	}

	for {
		var (
			kind    byte
			payload []byte
			err     error
		)
		if sess.initialFrame != nil {
			kind, payload = sess.initialFrame.kind, sess.initialFrame.payload
			sess.initialFrame = nil
		} else {
			sess.applyReadDeadline()
			kind, payload, err = readFrame(sess.conn)
			if err != nil {
				readErr = err
				return
			}
		}
		sess.noteReadSuccess(time.Now())
		switch kind {
		case frameTrustIntro:
			var msg trustIntroMsg
			if json.Unmarshal(payload, &msg) == nil {
				h.trust.handleTrustIntro(sess, msg)
			}
		case frameTrustReply:
			var msg trustReplyMsg
			if json.Unmarshal(payload, &msg) == nil {
				sess.deliverTrustReply(msg.Seq, trustWaitResult{reply: msg})
			}
		case frameTrustFinal:
			var msg trustFinalMsg
			if json.Unmarshal(payload, &msg) == nil {
				h.trust.handleTrustFinal(sess, msg)
			}
		case frameTrustReject:
			var msg trustRejectMsg
			if json.Unmarshal(payload, &msg) == nil {
				sess.deliverTrustReply(msg.Seq, trustWaitResult{err: errTrustRejected})
			}
		case frameAccessReq:
			// Drop access requests from unsettled or superseded sessions immediately so
			// unauthenticated or retiring peers cannot occupy handlers or deliver under
			// a replacement session's trust state.
			if p, ok := h.trust.getForSession(sess.remote, sess); ok {
				var msg accessReqMsg
				if json.Unmarshal(payload, &msg) == nil {
					runBounded(func() { h.dispatchAccess(sess, p, msg) })
				}
			}
		case frameAccessResp:
			var msg accessRespMsg
			if json.Unmarshal(payload, &msg) == nil {
				sess.deliverAccessResp(msg.Seq)
			}
		case framePing:
			sess.pinged(payload)
			select {
			case sess.pongCh <- struct{}{}:
			default:
			}
		case framePong:
		case frameSuperseded:
			sess.superseded.Store(true)
		}
	}
}

func (h *Host) dispatchState(sess *ctrlSession, env stateEnvelope) {
	if sess == nil {
		return
	}
	h.handlersMu.RLock()
	fn := h.stateHandler
	h.handlersMu.RUnlock()
	if fn == nil {
		return
	}
	p, ok := h.trust.getForSession(sess.remote, sess)
	if !ok || !(p.Trusts || p.TrustedBy) {
		return
	}
	if !p.Trusts && env.wire > maxUntrustedStateBytes {
		return
	}
	fn(p, env.data)
}

func (h *Host) dispatchAccess(sess *ctrlSession, from Peer, msg accessReqMsg) {
	h.handlersMu.RLock()
	fn := h.accessHandler
	h.handlersMu.RUnlock()
	if fn == nil {
		return
	}
	fn(from, msg.Note, msg.Token)
	_ = sess.sendJSON(frameAccessResp, accessRespMsg{Seq: msg.Seq})
}

func (h *Host) getControl(p PeerID) *ctrlSession {
	h.ctrlMu.Lock()
	sess := h.ctrlPeers[p]
	h.ctrlMu.Unlock()
	if sess == nil || sess.isClosed() {
		return nil
	}
	return sess
}
