package p2p

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"gosuda.org/ivnp"
)

// detachPeerSessionLocked removes p's active control session (when it matches
// sess, or unconditionally when sess == nil) and atomically detaches p's
// /mako/3 streams, those it opened and those opened to it, and cur-owned
// portState connections under ctrlMu -> inboundMu so a concurrently installed
// replacement session's streams are never reset by a retiring caller. Caller
// must hold h.ctrlMu.
func (h *Host) detachPeerSessionLocked(p PeerID, sess *ctrlSession) (*ctrlSession, []*Stream, []net.Conn) {
	cur := h.ctrlPeers[p]
	if cur == nil || (sess != nil && cur != sess) {
		return nil, nil, nil
	}
	delete(h.ctrlPeers, p)
	h.inboundMu.Lock()
	streams := slices.AppendSeq(slices.Collect(maps.Keys(h.inbound[p])), maps.Keys(h.outbound[p]))
	delete(h.inbound, p)
	delete(h.outbound, p)
	var stateList []net.Conn
	if set := h.stateConns[p]; set != nil {
		for c, entry := range set {
			if entry.sess == cur {
				stateList = append(stateList, c)
				delete(set, c)
			}
		}
		if len(set) == 0 {
			delete(h.stateConns, p)
		}
	}
	h.inboundMu.Unlock()
	return cur, streams, stateList
}

func (h *Host) closePeerSession(p PeerID, sess *ctrlSession) {
	h.ctrlMu.Lock()
	cur, streams, stateList := h.detachPeerSessionLocked(p, sess)
	h.ctrlMu.Unlock()
	if cur == nil {
		return
	}
	cur.close()
	for _, s := range streams {
		_ = s.Reset()
	}
	for _, c := range stateList {
		resetConn(c)
	}
}

// registerStream keeps s among streams, h.inbound or h.outbound, until it is
// closed or p's link goes. It reports false once the host is closed.
func (h *Host) registerStream(streams map[PeerID]map[*Stream]struct{}, p PeerID, s *Stream) bool {
	h.inboundMu.Lock()
	defer h.inboundMu.Unlock()
	if h.inboundClosed {
		return false
	}
	set := streams[p]
	if set == nil {
		set = map[*Stream]struct{}{}
		streams[p] = set
	}
	set[s] = struct{}{}
	return true
}

func (h *Host) unregisterStream(streams map[PeerID]map[*Stream]struct{}, p PeerID, s *Stream) {
	h.inboundMu.Lock()
	defer h.inboundMu.Unlock()
	if set := streams[p]; set != nil {
		delete(set, s)
		if len(set) == 0 {
			delete(streams, p)
		}
	}
}

func resetConn(c net.Conn) {
	if c == nil {
		return
	}
	if r, ok := c.(interface{ Reset() error }); ok {
		_ = r.Reset()
	} else {
		_ = c.Close()
	}
}

func (h *Host) registerStateConn(p PeerID, sess *ctrlSession, requireTrust bool, c net.Conn) bool {
	if sess == nil || sess.isClosed() {
		return false
	}
	h.inboundMu.Lock()
	if h.inboundClosed || sess.isClosed() {
		h.inboundMu.Unlock()
		return false
	}
	if h.stateConns == nil {
		h.stateConns = map[PeerID]map[net.Conn]stateConnEntry{}
	}
	set := h.stateConns[p]
	if set == nil {
		set = map[net.Conn]stateConnEntry{}
		h.stateConns[p] = set
	}
	set[c] = stateConnEntry{sess: sess, requireTrust: requireTrust}
	h.inboundMu.Unlock()
	return true
}

func (h *Host) unregisterStateConn(p PeerID, c net.Conn) {
	h.inboundMu.Lock()
	if set := h.stateConns[p]; set != nil {
		delete(set, c)
		if len(set) == 0 {
			delete(h.stateConns, p)
		}
	}
	h.inboundMu.Unlock()
}

func (h *Host) shutSessionStateConns(p PeerID, sess *ctrlSession) {
	h.inboundMu.Lock()
	var conns []net.Conn
	if set := h.stateConns[p]; set != nil {
		for c, entry := range set {
			if sess == nil || entry.sess == sess {
				conns = append(conns, c)
				delete(set, c)
			}
		}
		if len(set) == 0 {
			delete(h.stateConns, p)
		}
	}
	h.inboundMu.Unlock()
	for _, c := range conns {
		resetConn(c)
	}
}

func (h *Host) markStateConnTrusted(p PeerID, sess *ctrlSession, c net.Conn) bool {
	if sess == nil || sess.isClosed() {
		return false
	}
	h.inboundMu.Lock()
	if h.inboundClosed || sess.isClosed() {
		h.inboundMu.Unlock()
		return false
	}
	set := h.stateConns[p]
	entry, ok := set[c]
	if !ok || entry.sess != sess {
		h.inboundMu.Unlock()
		return false
	}
	entry.requireTrust = true
	set[c] = entry
	h.inboundMu.Unlock()
	return true
}

func (h *Host) shutTrusted(p PeerID) {
	h.inboundMu.Lock()
	set := h.inbound[p]
	delete(h.inbound, p)
	var conns []net.Conn
	if stateSet := h.stateConns[p]; stateSet != nil {
		for c, entry := range stateSet {
			if entry.requireTrust {
				conns = append(conns, c)
				delete(stateSet, c)
			}
		}
		if len(stateSet) == 0 {
			delete(h.stateConns, p)
		}
	}
	h.inboundMu.Unlock()
	for s := range set {
		_ = s.Reset()
	}
	for _, c := range conns {
		resetConn(c)
	}
}

func (h *Host) shutInbound(p PeerID) {
	h.inboundMu.Lock()
	set := h.inbound[p]
	delete(h.inbound, p)
	stateSet := h.stateConns[p]
	delete(h.stateConns, p)
	h.inboundMu.Unlock()
	for s := range set {
		_ = s.Reset()
	}
	for c := range stateSet {
		resetConn(c)
	}
}

func (h *Host) acceptControlLoop() {
	defer h.acceptWG.Done()
	for {
		conn, err := h.ctrlLn.Accept()
		if err != nil {
			return
		}
		h.sessionWG.Add(1)
		go func(c net.Conn) {
			defer h.sessionWG.Done()
			info, ok := ivnp.ConnInfo(c)
			if !ok {
				_ = c.Close()
				return
			}
			host, _, err := net.SplitHostPort(info.RemoteAddr.String())
			if err != nil {
				_ = c.Close()
				return
			}
			remote, err := ParsePeerID(host)
			if err != nil {
				_ = c.Close()
				return
			}
			h.acceptInboundControl(remote, c)
		}(conn)
	}
}

// acceptInboundControl admits an inbound portControl stream from remote. When
// remote already has a live control session, a replacement candidate must send
// a valid opening frameTrustIntro before superseding it so silent or discarded
// streams (such as a losing Happy Eyeballs fallback leg) cannot tear down an
// active session and stall on handshake_timeout.
func (h *Host) acceptInboundControl(remote PeerID, c net.Conn) {
	h.ctrlMu.Lock()
	if h.ctrlClosed {
		h.ctrlMu.Unlock()
		_ = c.Close()
		return
	}
	old := h.ctrlPeers[remote]
	oldAlive := old != nil && !old.isClosed()
	if !oldAlive {
		h.ctrlMu.Unlock()
		if _, err := h.installControl(remote, c, false); err != nil {
			_ = c.Close()
		}
		return
	}
	// Preserve immediate deterministic tie-break rejection when our recent
	// outbound session wins over a simultaneous inbound connection.
	if old.outbound && time.Since(old.created) < 5*time.Second && h.id < remote {
		h.sessionWG.Add(1)
		h.ctrlMu.Unlock()
		go h.retireConn(c)
		if h.trust != nil && h.trust.isSettled(remote, old) {
			old.requestProbe()
		}
		return
	}
	if h.ctrlPending == nil {
		h.ctrlPending = map[PeerID]int{}
	}
	if h.ctrlPending[remote] >= maxPendingInboundControl {
		h.ctrlMu.Unlock()
		_ = c.Close()
		return
	}
	h.ctrlPending[remote]++
	h.ctrlMu.Unlock()

	defer func() {
		h.ctrlMu.Lock()
		if h.ctrlPending[remote] > 1 {
			h.ctrlPending[remote]--
		} else {
			delete(h.ctrlPending, remote)
		}
		h.ctrlMu.Unlock()
	}()

	stopClose := context.AfterFunc(h.hostCtx(), func() { _ = c.Close() })
	defer stopClose()

	_ = c.SetReadDeadline(time.Now().Add(trustTimeout))
	kind, payload, err := readFrame(c)
	_ = c.SetReadDeadline(time.Time{})
	if err != nil || kind != frameTrustIntro {
		_ = c.Close()
		return
	}
	var intro trustIntroMsg
	if json.Unmarshal(payload, &intro) != nil {
		_ = c.Close()
		return
	}
	if _, err := h.installControlWithFrame(remote, c, false, nil, &controlFrame{kind: kind, payload: payload}); err != nil {
		_ = c.Close()
	}
}

func (h *Host) acceptStateLoop() {
	defer h.acceptWG.Done()
	for {
		conn, err := h.stateLn.Accept()
		if err != nil {
			return
		}
		h.sessionWG.Add(1)
		go func(c net.Conn) {
			defer h.sessionWG.Done()
			h.handleStateConn(c)
		}(conn)
	}
}

// handleStateConn takes in the states conn carries: one, or, from a peer that
// keeps the stream, one after another until the link goes.
func (h *Host) handleStateConn(conn net.Conn) {
	defer conn.Close()
	remote, sess, ok := h.stateConnSession(conn)
	if !ok || !h.registerStateConn(remote, sess, false, conn) {
		resetConn(conn)
		return
	}
	defer h.unregisterStateConn(remote, conn)
	var next []byte // the header of a state after the first
	for {
		// The answer is written with the bounds on states let go, so that a
		// peer slow to take it holds up no state.
		answer, ok := h.takeStateConn(conn, remote, sess, next)
		if !ok || answerState(conn, answer) != nil {
			return
		}
		if next == nil {
			p, ok := h.trust.getForSession(remote, sess)
			if !ok || !p.KeepsStates {
				return
			}
			defer sess.keptIn.Add(-1)
			if sess.keptIn.Add(1) > maxKeptStates {
				return
			}
			next = make([]byte, stateHeader)
		}
		// It waits for the next as long as the link stands: with the link the
		// stream is reset.
		_ = conn.SetReadDeadline(time.Time{})
		if _, err := io.ReadFull(conn, next); err != nil {
			return
		}
	}
}

// stateConnSession is the peer conn is from, and its control session.
func (h *Host) stateConnSession(conn net.Conn) (PeerID, *ctrlSession, bool) {
	info, ok := ivnp.ConnInfo(conn)
	if !ok {
		return "", nil, false
	}
	host, _, err := net.SplitHostPort(info.RemoteAddr.String())
	if err != nil {
		return "", nil, false
	}
	remote, err := ParsePeerID(host)
	if err != nil {
		return "", nil, false
	}
	sess := h.getControl(remote)
	return remote, sess, sess != nil
}

// takeStateConn takes in the next state conn carries, whose header is hdr or,
// when that is nil, to be read, and returns the answer to it, false when there
// is none.
func (h *Host) takeStateConn(conn net.Conn, remote PeerID, sess *ctrlSession, hdr []byte) (answer uint64, taken bool) {
	resetAndClose := func() { resetConn(conn) }
	// Bound concurrent inbound state streams per peer session separately from
	// handlerSem so portState traffic cannot starve frameAccessReq.
	if !sess.stateSlots.take(conn, hdr == nil) {
		resetAndClose()
		return 0, false
	}
	defer sess.stateSlots.free(conn)
	if h.getControl(remote) != sess || sess.isClosed() {
		resetAndClose()
		return 0, false
	}
	p, ok := h.trust.getForSession(remote, sess)
	if !ok {
		arrCtx, arrCancel := context.WithCancel(h.ctx)
		arrDone := make(chan struct{})
		go func() {
			select {
			case <-sess.closed:
				arrCancel()
			case <-arrDone:
			}
		}()
		_, _ = h.trust.arrived(arrCtx, remote)
		close(arrDone)
		arrCancel()
		p, ok = h.trust.getForSession(remote, sess)
	}
	if ok && !(p.Trusts || p.TrustedBy) {
		// A mid-session Reconsider() trust grant sends frameTrustFinal on
		// portControl right before dialing portState. If an inbound trust
		// re-introduction is already awaiting its frameTrustFinal on this
		// control session, wait briefly for it to apply before rejecting.
		if waitCh := sess.pendingTrustDone(); waitCh != nil {
			timer := time.NewTimer(500 * time.Millisecond)
			select {
			case <-waitCh:
			case <-sess.closed:
			case <-h.ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
			p, ok = h.trust.getForSession(remote, sess)
		}
	}
	if !ok || !(p.Trusts || p.TrustedBy) || h.getControl(remote) != sess || sess.isClosed() {
		resetAndClose()
		return 0, false
	}
	if p.Trusts {
		if !h.markStateConnTrusted(remote, sess, conn) {
			resetAndClose()
			return 0, false
		}
		if cur, ok := h.trust.getForSession(remote, sess); !ok || !cur.Trusts || h.getControl(remote) != sess || sess.isClosed() {
			resetAndClose()
			return 0, false
		}
	}
	// Acquire the global state stream semaphore AFTER trust settles, isolating
	// locally trusted peers from untrusted (!Trusts && TrustedBy) peers so
	// unsettled or self-declared Sybils cannot exhaust trusted state delivery.
	globalSem := h.stateSem
	if !p.Trusts {
		globalSem = h.untrustedStateSem
	}
	if globalSem != nil {
		select {
		case globalSem <- struct{}{}:
			defer func() { <-globalSem }()
		default:
			resetAndClose()
			return 0, false
		}
	}
	limit := uint32(maxStateBytes)
	if !p.Trusts {
		limit = maxUntrustedStateBytes
	}
	_ = conn.SetReadDeadline(time.Now().Add(trustTimeout))
	if hdr == nil {
		hdr = make([]byte, stateHeader)
		if _, err := io.ReadFull(conn, hdr); err != nil {
			return 0, false
		}
		if !sess.stateSlots.heard(conn) {
			return 0, false
		}
	}
	size := binary.BigEndian.Uint32(hdr[8:12])
	in := packedState{seq: binary.BigEndian.Uint64(hdr[0:8]), patch: size&statePatch != 0}
	size &^= statePatch
	if size > limit {
		resetAndClose()
		return 0, false
	}
	if in.patch {
		var base [8]byte
		if _, err := io.ReadFull(conn, base[:]); err != nil {
			return 0, false
		}
		in.base = binary.BigEndian.Uint64(base[:])
	}
	if size > 0 {
		if p.Trusts {
			_ = conn.SetReadDeadline(time.Now().Add(trustedStateReadTimeout))
		}
		// Read progressively without eager make([]byte, size) so a 12-byte
		// header cannot trigger an 8 MiB pre-allocation DoS.
		var buf bytes.Buffer
		if _, err := io.Copy(&buf, io.LimitReader(conn, int64(size))); err != nil {
			return 0, false
		}
		if uint64(buf.Len()) != uint64(size) {
			return 0, false
		}
		in.packed = buf.Bytes()
	}
	if h.getControl(remote) != sess || sess.isClosed() {
		resetAndClose()
		return 0, false
	}
	p, ok = h.trust.getForSession(remote, sess)
	if !ok || !(p.Trusts || p.TrustedBy) {
		resetAndClose()
		return 0, false
	}
	if !p.Trusts && uint64(len(in.packed)) > maxUntrustedStateBytes {
		resetAndClose()
		return 0, false
	}
	return sess.takeState(in), true
}

func (h *Host) acceptMakoLoop() {
	defer h.acceptWG.Done()
	for {
		conn, err := h.makoLn.Accept()
		if err != nil {
			return
		}
		h.sessionWG.Add(1)
		go func(c net.Conn) {
			defer h.sessionWG.Done()
			h.handleMakoConn(c)
		}(conn)
	}
}

func (h *Host) handleMakoConn(conn net.Conn) {
	info, ok := ivnp.ConnInfo(conn)
	if !ok {
		_ = conn.Close()
		return
	}
	host, _, err := net.SplitHostPort(info.RemoteAddr.String())
	if err != nil {
		_ = conn.Close()
		return
	}
	remote, err := ParsePeerID(host)
	if err != nil {
		_ = conn.Close()
		return
	}
	s := &Stream{Conn: conn, remote: remote}
	s.onClose = func() { h.unregisterStream(h.inbound, remote, s) }
	if h.liveControl(h.ctx, remote) == nil {
		_ = s.Reset()
		return
	}
	if p, ok := h.trust.arrived(h.ctx, remote); !ok || !p.Trusts {
		_ = s.Reset()
		return
	}
	h.handlersMu.RLock()
	fn := h.streamHandler
	h.handlersMu.RUnlock()
	if fn == nil {
		_ = s.Reset()
		return
	}
	if !h.registerStream(h.inbound, remote, s) {
		_ = s.Reset()
		return
	}
	// Re-check trust and control session after registration so a concurrent
	// revoke or control drop cannot race past shutInbound.
	if h.liveControl(h.ctx, remote) == nil {
		_ = s.Reset()
		return
	}
	if p, ok := h.trust.arrived(h.ctx, remote); !ok || !p.Trusts {
		_ = s.Reset()
		return
	}
	fn(s)
}

// AddrsAt returns the host:port address for ip and port.
func AddrsAt(ip string, port int) []string {
	return []string{net.JoinHostPort(ip, strconv.Itoa(port))}
}

// AddrsOf validates addr (host:port) and returns its normalized host:port slice.
func AddrsOf(addr string) ([]string, error) {
	host, p, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(p)
	if err != nil || port < 0 || port > 65535 {
		return nil, fmt.Errorf("p2p: invalid port in %q", addr)
	}
	return []string{net.JoinHostPort(host, strconv.Itoa(port))}, nil
}
