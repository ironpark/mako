package p2p

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"gosuda.org/ivnp"
	"gosuda.org/ivnp/controlplane"
)

type ctrlDialAttempt struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	sess    *ctrlSession
	err     error
}

type hintProbeFlight struct {
	done chan struct{}
	once sync.Once
}

func (f *hintProbeFlight) finish() {
	f.once.Do(func() { close(f.done) })
}

func (h *Host) linkTo(ctx context.Context, id string, addrs []string) (Peer, error) {
	p, _, err := h.linkStaged(ctx, id, addrs)
	return p, err
}

// linkStaged is linkTo, saying which stage an error came of: the link
// itself, or the introduction over it.
func (h *Host) linkStaged(ctx context.Context, id string, addrs []string) (Peer, OpenStage, error) {
	pid, err := ParsePeerID(id)
	if err != nil {
		return Peer{}, StageLink, err
	}
	if pid == h.id {
		return Peer{}, StageLink, errors.New("p2p: a link to itself")
	}
	h.importPeerHints(ctx, pid, addrs)
	sess, err := h.dialControl(ctx, pid)
	if err != nil {
		return Peer{}, StageLink, err
	}
	h.trust.begin(pid, sess)
	p, err := h.trust.wait(ctx, pid, sess)
	if errors.Is(err, errGone) {
		live := h.getControl(pid)
		if sess.superseded.Load() {
			// The peer replaced sess with a newer session it has already
			// opened or accepted; it reaches this host's control
			// listener or dialer shortly.
			live = h.replacementControl(ctx, pid, sess, trustTimeout)
		}
		if live != nil && live != sess {
			h.trust.begin(pid, live)
			p, err = h.trust.wait(ctx, pid, live)
		}
	}
	return p, StageTrust, err
}

// liveControl is p's control session, waiting briefly for the replacement of
// one the peer has superseded.
func (h *Host) liveControl(ctx context.Context, p PeerID) *ctrlSession {
	h.ctrlMu.Lock()
	cur := h.ctrlPeers[p]
	h.ctrlMu.Unlock()
	if cur == nil || !cur.isClosed() {
		return cur
	}
	if !cur.superseded.Load() {
		return nil
	}
	return h.replacementControl(ctx, p, cur, preferredDialGrace)
}

// replacementControl waits, for at most within, until p's control session is
// one other than old.
func (h *Host) replacementControl(ctx context.Context, p PeerID, old *ctrlSession, within time.Duration) *ctrlSession {
	timer := time.NewTimer(within)
	defer timer.Stop()
	for {
		h.ctrlMu.Lock()
		cur, changed := h.ctrlPeers[p], h.ctrlChanged
		h.ctrlMu.Unlock()
		if cur != nil && cur != old && !cur.isClosed() {
			return cur
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil
		case <-h.done:
			return nil
		case <-timer.C:
			return nil
		}
	}
}

// importPeerHints probes local host:port hints in addrs (prioritizing any
// previously verified hint in h.peerHints[target]) when "lan" is active and
// imports the verified "lan" RouterInfo. Probing runs detached on h.ctx via
// per-peer singleflight (bounded to 2s and tracked in sessionWG), waiting at
// most 350ms before returning so linkTo does not stall overlay dialing while
// still permitting late LAN imports (even after getControl != nil).
func (h *Host) importPeerHints(ctx context.Context, target PeerID, addrs []string) {
	if !h.lanEnabled || h.cfg.RelayedOnly {
		return
	}
	if existing := h.getControl(target); existing != nil {
		if info, ok := ivnp.ConnInfo(existing.conn); ok && info.Network == lanNetworkName {
			return
		}
	}

	h.ctrlMu.Lock()
	cachedHint := h.peerHints[target]
	h.ctrlMu.Unlock()

	var hints []string
	seen := make(map[string]struct{}, maxProbeHints)
	addHint := func(raw string) {
		if len(hints) >= maxProbeHints {
			return
		}
		raw = strings.TrimSpace(raw)
		if raw == "" || IsLegacyMultiaddr(raw) || strings.HasSuffix(strings.ToLower(raw), ".b32.i2p") {
			return
		}
		if !isPermittedHintAddr(raw, h.allowLoopback) {
			return
		}
		if _, dup := seen[raw]; dup {
			return
		}
		seen[raw] = struct{}{}
		hints = append(hints, raw)
	}
	addHint(cachedHint)
	for _, raw := range addrs {
		addHint(raw)
	}
	if len(hints) == 0 {
		return
	}

	h.ctrlMu.Lock()
	if h.ctrlClosed {
		h.ctrlMu.Unlock()
		return
	}
	if h.hintProbing == nil {
		h.hintProbing = map[PeerID]*hintProbeFlight{}
	}
	flight := h.hintProbing[target]
	if flight == nil {
		flight = &hintProbeFlight{done: make(chan struct{})}
		h.hintProbing[target] = flight
		h.sessionWG.Add(1)
		go h.runHintProbe(target, hints, flight)
	}
	h.ctrlMu.Unlock()

	timer := time.NewTimer(hintProbeHeadStart)
	defer timer.Stop()
	select {
	case <-flight.done:
	case <-timer.C:
	case <-ctx.Done():
	case <-h.done:
	}
}

func (h *Host) runHintProbe(target PeerID, hints []string, flight *hintProbeFlight) {
	defer h.sessionWG.Done()
	defer func() {
		h.ctrlMu.Lock()
		if h.hintProbing[target] == flight {
			delete(h.hintProbing, target)
		}
		h.ctrlMu.Unlock()
		flight.finish()
	}()

	budgetCtx, budgetCancel := context.WithTimeout(h.hostCtx(), hintProbeBudget)
	defer budgetCancel()

	type probeOutcome struct {
		raw string
		res ProbeResult
	}
	results := make(chan probeOutcome, len(hints))
	var wg sync.WaitGroup
	for _, raw := range hints {
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(budgetCtx, probeReadTimeout)
			defer cancel()
			res, err := ProbeInfoWithControl(probeCtx, addr, h.cfg.SocketControl)
			if err != nil || res.ID != target || len(res.RouterInfo) == 0 {
				return
			}
			select {
			case results <- probeOutcome{raw: addr, res: res}:
			default:
			}
		}(raw)
	}
	go func() {
		wg.Wait()
		close(results)
	}()

	for out := range results {
		if err := h.ImportLANRouterInfoFrom(budgetCtx, out.res.RouterInfo, out.raw, out.res.RemoteIP); err == nil {
			h.ctrlMu.Lock()
			if h.peerHints == nil {
				h.peerHints = map[PeerID]string{}
			}
			h.peerHints[target] = out.raw
			if h.peerHintGen == nil {
				h.peerHintGen = map[PeerID]uint64{}
			}
			h.peerHintGen[target]++
			h.ctrlMu.Unlock()
			flight.finish()
			budgetCancel()
			break
		}
	}
	budgetCancel()
	wg.Wait()
}

func (h *Host) dialControl(ctx context.Context, target PeerID) (*ctrlSession, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	h.ctrlMu.Lock()
	if h.ctrlClosed {
		h.ctrlMu.Unlock()
		return nil, net.ErrClosed
	}
	if existing := h.ctrlPeers[target]; existing != nil && !existing.isClosed() {
		h.ctrlMu.Unlock()
		return existing, nil
	}
	attempt := h.ctrlDialing[target]
	if attempt == nil {
		dialCtx, dialCancel := context.WithCancel(h.ctx)
		attempt = &ctrlDialAttempt{done: make(chan struct{}), cancel: dialCancel, waiters: 1}
		h.ctrlDialing[target] = attempt
		h.sessionWG.Add(1)
		go h.runControlDial(dialCtx, target, attempt)
	} else {
		attempt.waiters++
	}
	h.ctrlMu.Unlock()

	select {
	case <-attempt.done:
		return attempt.sess, attempt.err
	case <-h.done:
		return nil, net.ErrClosed
	case <-ctx.Done():
		h.ctrlMu.Lock()
		attempt.waiters--
		if attempt.waiters == 0 && h.ctrlDialing[target] == attempt {
			delete(h.ctrlDialing, target)
			attempt.cancel()
		}
		h.ctrlMu.Unlock()
		return nil, ctx.Err()
	}
}

func (h *Host) hintProbeSnapshot(target PeerID) (*hintProbeFlight, uint64) {
	h.ctrlMu.Lock()
	defer h.ctrlMu.Unlock()
	return h.hintProbing[target], h.peerHintGen[target]
}

func (h *Host) hintImportGen(target PeerID) uint64 {
	h.ctrlMu.Lock()
	defer h.ctrlMu.Unlock()
	return h.peerHintGen[target]
}

// waitForNewHintImport reports whether a LAN RouterInfo import for target
// completed since genBefore, either during the failed dial attempt or once an
// in-flight hint probe finishes.
func (h *Host) waitForNewHintImport(ctx context.Context, target PeerID, flight *hintProbeFlight, genBefore uint64) bool {
	if h.hintImportGen(target) != genBefore {
		return true
	}
	if flight == nil {
		flight, _ = h.hintProbeSnapshot(target)
		if flight == nil {
			return h.hintImportGen(target) != genBefore
		}
	}
	select {
	case <-flight.done:
	case <-ctx.Done():
		return false
	case <-h.done:
		return false
	}
	return h.hintImportGen(target) != genBefore
}

func (h *Host) runControlDial(dialCtx context.Context, target PeerID, attempt *ctrlDialAttempt) {
	defer h.sessionWG.Done()
	addr := net.JoinHostPort(target.String(), strconv.Itoa(portControl))
	var (
		conn net.Conn
		sess *ctrlSession
		err  error
	)
	const (
		maxNetDBExpiredRetries  = 2
		maxNetDBNotFoundRetries = 6
		maxHintRetries          = 2
	)
	netdbExpiredRetries := 0
	netdbNotFoundRetries := 0
	hintRetries := 0
	for {
		if existing := h.getControl(target); existing != nil {
			sess, err = existing, nil
			break
		}
		flight, genBefore := h.hintProbeSnapshot(target)
		conn, err = h.dest.DialStream(dialCtx, addr)
		if err == nil || dialCtx.Err() != nil {
			break
		}
		if hintRetries < maxHintRetries && h.waitForNewHintImport(dialCtx, target, flight, genBefore) {
			hintRetries++
			continue
		}
		if !isRetryableNetDBLookupErr(err) {
			break
		}
		var backoff time.Duration
		if errors.Is(err, controlplane.NetworkDatabaseErrLookupNotFound) {
			if netdbNotFoundRetries >= maxNetDBNotFoundRetries {
				break
			}
			netdbNotFoundRetries++
			backoff = time.Duration(netdbNotFoundRetries) * 100 * time.Millisecond
		} else {
			if netdbExpiredRetries >= maxNetDBExpiredRetries {
				break
			}
			netdbExpiredRetries++
			backoff = 100 * time.Millisecond
		}
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-dialCtx.Done():
			timer.Stop()
		}
		if dialCtx.Err() != nil {
			break
		}
	}
	attempt.cancel()
	if err == nil && conn != nil {
		sess, err = h.installControl(target, conn, true)
		if err != nil {
			_ = conn.Close()
		}
	}

	h.ctrlMu.Lock()
	if (err != nil || sess == nil) && !h.ctrlClosed {
		if existing := h.ctrlPeers[target]; existing != nil && !existing.isClosed() {
			sess, err = existing, nil
		}
	}
	h.finishControlDialLocked(target, attempt, sess, err)
	h.ctrlMu.Unlock()
}

// An inbound handshake can finish while the preferred outbound stream is
// still dialing. Release all callers once the inbound session is usable,
// without waiting for the transport to acknowledge cancellation.
//
// A dial that wins the tie-break is not canceled at once: the peer may already
// have accepted it and retired the inbound session in its favor, and a canceled
// dial sends no reset, which would leave the peer on a stream nobody serves.
func (h *Host) inboundReady(sess *ctrlSession) {
	h.ctrlMu.Lock()
	target := sess.remote
	attempt := h.ctrlDialing[target]
	if attempt == nil || h.ctrlPeers[target] != sess || sess.isClosed() {
		h.ctrlMu.Unlock()
		return
	}
	h.finishControlDialLocked(target, attempt, sess, nil)
	h.ctrlMu.Unlock()
	if h.id < target {
		time.AfterFunc(preferredDialGrace, attempt.cancel)
		return
	}
	attempt.cancel()
}

func (h *Host) finishControlDialLocked(target PeerID, attempt *ctrlDialAttempt, sess *ctrlSession, err error) {
	if h.ctrlDialing[target] != attempt {
		return // already satisfied by an inbound session, or all callers left
	}
	delete(h.ctrlDialing, target)
	attempt.sess, attempt.err = sess, err
	close(attempt.done)
}

func isRetryableNetDBLookupErr(err error) bool {
	return errors.Is(err, controlplane.NetworkDatabaseErrLookupNotFound) ||
		errors.Is(err, controlplane.NetworkDatabaseErrRequestExpired)
}

func (h *Host) retireConn(conn net.Conn) {
	defer h.sessionWG.Done()
	if conn == nil {
		return
	}
	var closeOnce sync.Once
	closeFn := func() {
		closeOnce.Do(func() {
			_ = conn.Close()
		})
	}
	timer := time.AfterFunc(retireWriteTimeout, closeFn)
	defer timer.Stop()
	_ = conn.SetWriteDeadline(time.Now().Add(retireWriteTimeout))
	_ = writeFrame(conn, frameSuperseded, nil)
	closeFn()
}

func (h *Host) retireSession(sess *ctrlSession) {
	defer h.sessionWG.Done()
	if sess == nil {
		return
	}
	sess.superseded.Store(true)
	timer := time.AfterFunc(retireWriteTimeout, sess.close)
	defer timer.Stop()
	sess.writeMu.Lock()
	if !sess.isClosed() && sess.conn != nil {
		_ = sess.conn.SetWriteDeadline(time.Now().Add(retireWriteTimeout))
		_ = writeFrame(sess.conn, frameSuperseded, nil)
		_ = sess.conn.SetWriteDeadline(time.Time{})
	}
	sess.writeMu.Unlock()
	sess.close()
}

func (h *Host) installControl(target PeerID, conn net.Conn, outbound bool) (*ctrlSession, error) {
	return h.installControlReplacing(target, conn, outbound, nil)
}

func (h *Host) installControlReplacing(target PeerID, conn net.Conn, outbound bool, expectedOld *ctrlSession) (*ctrlSession, error) {
	return h.installControlWithFrame(target, conn, outbound, expectedOld, nil)
}

func (h *Host) installControlWithFrame(target PeerID, conn net.Conn, outbound bool, expectedOld *ctrlSession, initial *controlFrame) (*ctrlSession, error) {
	info, ok := ivnp.ConnInfo(conn)
	if !ok {
		return nil, errors.New("p2p: missing IVNP connection metadata")
	}
	pub, err := info.RemoteSigningKey()
	if err != nil {
		return nil, fmt.Errorf("p2p: extract peer signing key: %w", err)
	}
	remoteKey, err := ed25519SSHKey(pub)
	if err != nil {
		return nil, err
	}
	preAuthorized := h.trust != nil && ((h.trust.keys != nil && h.trust.keys.Has(remoteKey)) || sameKey(remoteKey, h.trust.own))
	created := time.Now()
	sess := &ctrlSession{
		host:          h,
		remote:        target,
		remoteKey:     remoteKey,
		conn:          conn,
		outbound:      outbound,
		preAuthorized: preAuthorized,
		created:       created,
		initialFrame:  initial,
		pingCh:        make(chan struct{}, 1),
		pongCh:        make(chan struct{}, 1),
		stateNotify:   make(chan struct{}, 1),
		handlerSem:    make(chan struct{}, maxControlHandlersPerSession),
		closed:        make(chan struct{}),
	}
	sess.lastTrafficNano.Store(created.UnixNano())

	h.ctrlMu.Lock()
	if h.ctrlClosed {
		h.ctrlMu.Unlock()
		return nil, net.ErrClosed
	}
	old := h.ctrlPeers[target]
	if expectedOld != nil && old != expectedOld {
		h.ctrlMu.Unlock()
		return nil, errGone
	}
	oldAlive := old != nil && !old.isClosed()
	var (
		evicted        *ctrlSession
		evictedStreams []*Stream
		evictedState   []net.Conn
	)
	if !oldAlive && !outbound && !preAuthorized && !h.trust.trusts(target) {
		unauthCount := 0
		var oldestUnilateral *ctrlSession
		var oldestOneWay *ctrlSession
		for _, s := range h.ctrlPeers {
			if s.outbound || s.isClosed() {
				continue
			}
			if p, settled := h.trust.get(s.remote); settled {
				if p.Trusts {
					continue
				}
				unauthCount++
				if !p.TrustedBy {
					if oldestUnilateral == nil || s.created.Before(oldestUnilateral.created) {
						oldestUnilateral = s
					}
				} else if oldestOneWay == nil || s.created.Before(oldestOneWay.created) {
					oldestOneWay = s
				}
			} else if !s.preAuthorized {
				unauthCount++
			}
		}
		if unauthCount >= maxUnauthControlPeers {
			evict := oldestUnilateral
			if evict == nil {
				evict = oldestOneWay
			}
			if evict != nil {
				evicted, evictedStreams, evictedState = h.detachPeerSessionLocked(evict.remote, evict)
			} else {
				h.ctrlMu.Unlock()
				return nil, errors.New("p2p: too many concurrent unauthenticated control peers")
			}
		}
	}
	var cancelDial context.CancelFunc
	if oldAlive {
		simultaneous := !old.isClosed() && old.outbound != outbound && time.Since(old.created) < 5*time.Second
		if simultaneous {
			// Deterministic tie-breaking: keep the stream initiated by the lexicographically smaller PeerID.
			preferInbound := h.id > target
			keepNew := (outbound && !preferInbound) || (!outbound && preferInbound)
			if !keepNew {
				h.sessionWG.Add(1)
				h.ctrlMu.Unlock()
				go h.retireConn(conn)
				if h.trust != nil && h.trust.isSettled(target, old) {
					old.requestProbe()
				}
				return old, nil
			}
		}
	}
	h.ctrlPeers[target] = sess
	close(h.ctrlChanged)
	h.ctrlChanged = make(chan struct{})
	h.trust.bindSession(target, sess)
	h.sessionWG.Add(1)
	if oldAlive {
		old.superseded.Store(true)
		h.sessionWG.Add(1)
	}
	if !outbound && h.id > target {
		if att := h.ctrlDialing[target]; att != nil {
			cancelDial = att.cancel
		}
	}
	h.ctrlMu.Unlock()

	dir := "inbound"
	if outbound {
		dir = "outbound"
	}
	h.logger().Info("p2p control connected",
		"peer", target.String(),
		"network", info.Network,
		"path", connectionPathName(info.Path),
		"dir", dir,
	)

	go h.runControlSession(sess)
	if oldAlive {
		go h.retireSession(old)
	}
	if evicted != nil {
		h.trust.forgetQuiet(evicted.remote, evicted)
		evicted.close()
		for _, s := range evictedStreams {
			_ = s.Reset()
		}
		for _, c := range evictedState {
			resetConn(c)
		}
	}
	if cancelDial != nil {
		cancelDial()
	}
	if outbound {
		h.trust.begin(target, sess)
	}
	return sess, nil
}

func (h *Host) nonI2PDialLegs() []ivnp.DialLeg {
	var legs []ivnp.DialLeg
	for _, name := range h.networkNames {
		if name == ivnp.NetworkNamePublicI2P {
			continue
		}
		legs = append(legs, ivnp.DialLeg{Network: name, After: 0})
	}
	return legs
}

func (h *Host) dialLegs(ctx context.Context, target PeerID, legs []ivnp.DialLeg, addr string) (net.Conn, error) {
	if h.dialLegsFunc != nil {
		return h.dialLegsFunc(ctx, target, legs, addr)
	}
	if h.dest == nil {
		return nil, errors.New("p2p: destination unavailable")
	}
	return (&ivnp.Dialer{
		Destination: h.dest,
		Policy: &ivnp.DialPolicy{
			Strategy: ivnp.DialHappyEyeballs,
			Advance:  ivnp.DialAdvanceFastFail,
			Legs:     legs,
		},
	}).DialContext(ctx, "", addr)
}

func (h *Host) runI2PUpgrade(sess *ctrlSession, nonI2PLegs []ivnp.DialLeg) {
	backoff := i2pUpgradeBaseInterval
	if backoff <= 0 {
		backoff = 45 * time.Second
	}
	maxBackoff := max(i2pUpgradeMaxInterval, backoff)
	for {
		timer := time.NewTimer(backoff)
		select {
		case <-sess.closed:
			timer.Stop()
			return
		case <-h.done:
			timer.Stop()
			return
		case <-timer.C:
		}
		if sess.isClosed() || h.getControl(sess.remote) != sess {
			return
		}
		if info, ok := ivnp.ConnInfo(sess.conn); !ok || info.Network != ivnp.NetworkNamePublicI2P {
			return
		}
		if h.trust != nil && !h.trust.isSettled(sess.remote, sess) {
			continue
		}

		dialTimeout := i2pUpgradeDialTimeout
		if dialTimeout <= 0 {
			dialTimeout = 15 * time.Second
		}
		upgradeCtx, upgradeCancel := context.WithTimeout(h.hostCtx(), dialTimeout)
		stopWatch := make(chan struct{})
		go func() {
			select {
			case <-sess.closed:
				upgradeCancel()
			case <-stopWatch:
			}
		}()

		if h.lanEnabled {
			h.importPeerHints(upgradeCtx, sess.remote, nil)
		}
		addr := net.JoinHostPort(sess.remote.String(), strconv.Itoa(portControl))
		conn, err := h.dialLegs(upgradeCtx, sess.remote, nonI2PLegs, addr)
		close(stopWatch)
		upgradeCancel()
		if err != nil {
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		if conn == nil {
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		if _, err := h.installControlReplacing(sess.remote, conn, true, sess); err != nil {
			_ = conn.Close()
		}
		return
	}
}
