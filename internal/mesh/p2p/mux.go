package p2p

import (
	"context"
	"errors"
	"io"
	"net"
	"time"

	"gosuda.org/ivnp"

	"github.com/ironpark/mako/internal/wire/mux"
)

// Lane selects the traffic class for a multiplexed Mako peer stream.
// Separating control/interactive RPCs and lightweight watches from bulk
// terminal/file/tunnel traffic keeps IVNP stream usage bounded to 2 carrier
// streams per peer while preventing bulk head-of-line blocking.
type Lane uint8

const (
	// LaneControl carries interactive RPCs and lightweight watch subscriptions.
	LaneControl Lane = 0
	// LaneBulk carries high-bandwidth streams such as PTY terminal output,
	// file transfers, port forwarding, and device tunnels.
	LaneBulk Lane = 1

	muxLaneCount = 2

	// 2-byte lane preamble written by the dialer on portMakoMux before mux framing.
	muxLaneMagic byte = 'M'

	// maxInboundMuxLanesPerPeer caps concurrent inbound portMakoMux carrier
	// streams per peer (2 active lanes plus rotation overlap).
	maxInboundMuxLanesPerPeer = 6

	// muxLaneDialTimeout bounds establishing a carrier lane independently of any
	// single caller's tighter deadline so one short-lived caller cannot abort a
	// shared singleflight dial needed by sibling callers.
	muxLaneDialTimeout = 20 * time.Second
)

type muxLaneKey struct {
	peer PeerID
	lane Lane
}

type muxLane struct {
	carrier *Stream
	sess    *mux.Session
}

type muxDialAttempt struct {
	done chan struct{}
	lane *muxLane
	err  error
}

func normalizeLane(lane Lane) Lane {
	if lane >= muxLaneCount {
		return LaneControl
	}
	return lane
}

// closeMuxLanes shuts down all cached outbound mux lanes during Host.Close.
func (h *Host) closeMuxLanes() {
	h.muxMu.Lock()
	h.muxClosed = true
	lanes := make([]*muxLane, 0, len(h.muxOut))
	for _, l := range h.muxOut {
		lanes = append(lanes, l)
	}
	clear(h.muxOut)
	h.muxMu.Unlock()
	for _, l := range lanes {
		_ = l.sess.Close()
		_ = l.carrier.Close()
	}
}

func (h *Host) evictMuxLane(key muxLaneKey, l *muxLane) {
	h.muxMu.Lock()
	if h.muxOut[key] == l {
		delete(h.muxOut, key)
	}
	h.muxMu.Unlock()
}

// openMuxStream opens a 0-RTT logical stream on peer p's persistent mux lane.
// If an existing cached lane closed concurrently before the stream could be
// opened, stream establishment is retried once on a fresh lane (never retrying
// any RPC payload).
func (h *Host) openMuxStream(ctx context.Context, p Peer, lane Lane) (*Stream, error) {
	lane = normalizeLane(lane)
	key := muxLaneKey{peer: p.ID, lane: lane}
	for attempt := range 2 {
		l, err := h.acquireMuxLane(ctx, p, key)
		if err != nil {
			return nil, &OpenError{Stage: StageStream, Err: err}
		}
		st, err := l.sess.Open(ctx)
		if err == nil {
			return &Stream{Conn: st, remote: p.ID}, nil
		}
		if attempt == 0 && ctx.Err() == nil && isDeadMuxErr(err) {
			h.evictMuxLane(key, l)
			if h.liveControl(ctx, p.ID) != nil {
				continue
			}
		}
		return nil, &OpenError{Stage: StageStream, Err: err}
	}
	return nil, &OpenError{Stage: StageStream, Err: errGone}
}

func isDeadMuxErr(err error) bool {
	return errors.Is(err, mux.ErrClosed) || errors.Is(err, mux.ErrStreamReset) ||
		errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, ErrReset)
}

// acquireMuxLane returns the cached carrier lane for key or establishes one via
// per-(peer, lane) singleflight so concurrent stream opens coalesce into a
// single IVNP SYN handshake.
func (h *Host) acquireMuxLane(ctx context.Context, p Peer, key muxLaneKey) (*muxLane, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h.muxMu.Lock()
		if h.muxClosed {
			h.muxMu.Unlock()
			return nil, errGone
		}
		if l := h.muxOut[key]; l != nil {
			if !l.sess.IsClosed() {
				h.muxMu.Unlock()
				return l, nil
			}
			delete(h.muxOut, key)
		}
		if att := h.muxDialing[key]; att != nil {
			h.muxMu.Unlock()
			select {
			case <-att.done:
				if att.err != nil {
					return nil, att.err
				}
				return att.lane, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		att := &muxDialAttempt{done: make(chan struct{})}
		h.muxDialing[key] = att
		h.muxWG.Add(1)
		h.muxMu.Unlock()

		// Dial the carrier lane in a goroutine bound to the host context and
		// muxLaneDialTimeout so one caller cancelling does not poison sibling
		// callers waiting on the same singleflight attempt.
		go func() {
			defer h.muxWG.Done()
			defer close(att.done)
			l, err := h.dialMuxLane(p, key)
			h.muxMu.Lock()
			delete(h.muxDialing, key)
			if err == nil {
				if h.muxClosed {
					err = errGone
				} else if existing := h.muxOut[key]; existing != nil && !existing.sess.IsClosed() {
					// Keep the existing live lane and discard the duplicate.
					_ = l.sess.Reset()
					_ = l.carrier.Reset()
					l = existing
				} else {
					h.muxOut[key] = l
					h.muxWG.Add(1)
					go func(lane *muxLane) {
						defer h.muxWG.Done()
						<-lane.sess.Done()
						h.evictMuxLane(key, lane)
						_ = lane.carrier.Close()
					}(l)
				}
			}
			h.muxMu.Unlock()
			if err != nil && l != nil {
				_ = l.sess.Reset()
				_ = l.carrier.Reset()
				l = nil
			}
			att.lane, att.err = l, err
		}()

		select {
		case <-att.done:
			if att.err != nil {
				return nil, att.err
			}
			return att.lane, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (h *Host) dialMuxLane(p Peer, key muxLaneKey) (*muxLane, error) {
	dialCtx, cancel := context.WithTimeout(h.hostCtx(), muxLaneDialTimeout)
	defer cancel()
	conn, err := h.dialPeerStream(dialCtx, p.ID, portMakoMux)
	if err != nil {
		return nil, err
	}
	preamble := [2]byte{muxLaneMagic, byte(key.lane)}
	_ = conn.SetWriteDeadline(time.Now().Add(trustTimeout))
	_, werr := conn.Write(preamble[:])
	_ = conn.SetWriteDeadline(time.Time{})
	if werr != nil {
		resetConn(conn)
		return nil, werr
	}

	carrier := &Stream{Conn: conn, remote: p.ID}
	carrier.onClose = func() { h.unregisterStream(h.outbound, p.ID, carrier) }
	if !h.registerStream(h.outbound, p.ID, carrier) || h.liveControl(dialCtx, p.ID) == nil {
		_ = carrier.Reset()
		return nil, errGone
	}

	sess := mux.NewConn(carrier, false, mux.Config{RequireOpenOK: false})
	carrier.setOnReset(func() { _ = sess.Reset() })
	return &muxLane{carrier: carrier, sess: sess}, nil
}

// outboundMuxLaneCount returns the number of live cached outbound mux lanes for
// peer p (for diagnostics and tests).
func (h *Host) outboundMuxLaneCount(p PeerID) int {
	h.muxMu.Lock()
	defer h.muxMu.Unlock()
	n := 0
	for k, l := range h.muxOut {
		if k.peer == p && l != nil && !l.sess.IsClosed() {
			n++
		}
	}
	return n
}

func (h *Host) acceptMakoMuxLoop() {
	defer h.acceptWG.Done()
	for {
		conn, err := h.muxLn.Accept()
		if err != nil {
			return
		}
		h.sessionWG.Add(1)
		go func(c net.Conn) {
			defer h.sessionWG.Done()
			h.handleMakoMuxConn(c)
		}(conn)
	}
}

func (h *Host) handleMakoMuxConn(conn net.Conn) {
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
	carrier := &Stream{Conn: conn, remote: remote}
	carrier.onClose = func() { h.unregisterStream(h.inbound, remote, carrier) }
	if h.liveControl(h.ctx, remote) == nil {
		_ = carrier.Reset()
		return
	}
	if p, ok := h.trust.arrived(h.ctx, remote); !ok || !p.Trusts {
		_ = carrier.Reset()
		return
	}
	h.handlersMu.RLock()
	fn := h.streamHandler
	h.handlersMu.RUnlock()
	if fn == nil {
		_ = carrier.Reset()
		return
	}

	// Enforce per-peer inbound mux carrier lane cap.
	h.muxMu.Lock()
	if h.muxClosed || h.muxInCount[remote] >= maxInboundMuxLanesPerPeer {
		h.muxMu.Unlock()
		_ = carrier.Reset()
		return
	}
	h.muxInCount[remote]++
	h.muxMu.Unlock()
	defer func() {
		h.muxMu.Lock()
		if h.muxInCount[remote] <= 1 {
			delete(h.muxInCount, remote)
		} else {
			h.muxInCount[remote]--
		}
		h.muxMu.Unlock()
	}()

	if !h.registerStream(h.inbound, remote, carrier) {
		_ = carrier.Reset()
		return
	}
	// Re-check trust and control session after registration so a concurrent
	// revoke or control drop cannot race past shutInbound / shutTrusted.
	if h.liveControl(h.ctx, remote) == nil {
		_ = carrier.Reset()
		return
	}
	if p, ok := h.trust.arrived(h.ctx, remote); !ok || !p.Trusts {
		_ = carrier.Reset()
		return
	}

	var preamble [2]byte
	_ = carrier.SetReadDeadline(time.Now().Add(trustTimeout))
	_, err = io.ReadFull(carrier, preamble[:])
	_ = carrier.SetReadDeadline(time.Time{})
	if err != nil || preamble[0] != muxLaneMagic || preamble[1] >= muxLaneCount {
		_ = carrier.Reset()
		return
	}

	sess := mux.NewConn(carrier, true, mux.Config{AutoOpenOK: false})
	carrier.setOnReset(func() { _ = sess.Reset() })
	defer func() {
		_ = sess.Close()
		_ = carrier.Close()
	}()

	for {
		st, err := sess.Accept(h.ctx)
		if err != nil {
			return
		}
		if h.liveControl(h.ctx, remote) == nil {
			_ = st.Reset()
			return
		}
		if p, ok := h.trust.get(remote); !ok || !p.Trusts {
			_ = st.Reset()
			return
		}
		h.sessionWG.Add(1)
		go func(ms *mux.Stream) {
			defer h.sessionWG.Done()
			ls := &Stream{Conn: ms, remote: remote}
			defer ls.Close()
			fn(ls)
		}(st)
	}
}
