// Package mux multiplexes logical bidirectional streams over a single ordered
// byte transport (such as an IVNP stream or an SSH stdio pipe) with bounded
// per-stream flow control, prioritized control frames, and fair round-robin
// data scheduling.
package mux

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// Wire opcodes (9-byte big-endian header: op(1) | id(4) | arg(4) | payload).
	OpOpen   uint8 = 1
	OpOpenOK uint8 = 2
	OpData   uint8 = 3
	OpWindow uint8 = 4
	OpEOF    uint8 = 5
	OpClose  uint8 = 6
	OpErr    uint8 = 7

	HeaderSize           = 9
	DefaultInitialWindow = 256 * 1024 // 256 KiB per-stream receive window
	DefaultWindowStep    = 64 * 1024  // 64 KiB consumed before emitting OpWindow
	DefaultMaxPayload    = 32 * 1024  // 32 KiB maximum OpData / OpErr payload
	DefaultFairQuantum   = 16 * 1024  // 16 KiB per turn when streams compete
	DefaultSendBufCap    = 64 * 1024  // 64 KiB bounded outbound queue per stream
	DefaultMaxStreams    = 512        // default maximum concurrent logical streams
	DefaultAcceptQueue   = 128        // default inbound Accept queue depth

	// closeFlagReset is passed as arg on OpClose for abortive resets; 0 is a
	// graceful close that preserves already-delivered receive bytes for draining.
	closeFlagReset uint32 = 1

	ioBufSize      = 64 * 1024
	flushThreshold = 32 * 1024
)

var (
	ErrClosed      = errors.New("mux: session closed")
	ErrProtocol    = errors.New("mux: protocol error")
	ErrStreamReset = errors.New("mux: stream reset")
	ErrTooMany     = errors.New("mux: too many streams")
)

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

var errDeadline = timeoutError{}

// Config tunes a Session. Zero fields use package defaults.
type Config struct {
	InitialWindow int
	WindowStep    int
	MaxPayload    int
	FairQuantum   int
	SendBufCap    int
	MaxStreams    int
	AcceptQueue   int
	// RequireOpenOK makes Open wait for OpOpenOK or OpErr from the peer.
	// When false, Open returns immediately (0-RTT) after queueing OpOpen.
	RequireOpenOK bool
	// AutoOpenOK makes the server side queue OpOpenOK automatically when
	// admitting an inbound OpOpen. Leave false for 0-RTT peers or when the
	// acceptor explicitly calls Stream.AcceptOpen / Stream.RejectOpen.
	AutoOpenOK bool
	// LocalAddr and RemoteAddr are returned by Stream.LocalAddr / RemoteAddr.
	LocalAddr  net.Addr
	RemoteAddr net.Addr
}

func (c Config) normalized() Config {
	if c.InitialWindow <= 0 {
		c.InitialWindow = DefaultInitialWindow
	}
	if c.WindowStep <= 0 {
		c.WindowStep = max(c.InitialWindow/4, 1)
	}
	if c.MaxPayload <= 0 {
		c.MaxPayload = DefaultMaxPayload
	}
	if c.FairQuantum <= 0 {
		c.FairQuantum = min(DefaultFairQuantum, c.MaxPayload)
	} else if c.FairQuantum > c.MaxPayload {
		c.FairQuantum = c.MaxPayload
	}
	if c.SendBufCap <= 0 {
		c.SendBufCap = min(DefaultSendBufCap, c.InitialWindow)
	} else if c.SendBufCap > c.InitialWindow {
		c.SendBufCap = c.InitialWindow
	}
	if c.MaxStreams <= 0 {
		c.MaxStreams = DefaultMaxStreams
	}
	if c.AcceptQueue <= 0 {
		c.AcceptQueue = DefaultAcceptQueue
	}
	return c
}

type staticAddr string

func (a staticAddr) Network() string { return "mux" }
func (a staticAddr) String() string  { return string(a) }

// WriteFrame writes a single mux wire frame to w.
func WriteFrame(w io.Writer, op uint8, id, arg uint32, payload []byte) error {
	var hdr [HeaderSize]byte
	hdr[0] = op
	binary.BigEndian.PutUint32(hdr[1:5], id)
	binary.BigEndian.PutUint32(hdr[5:9], arg)
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

// ReadFrame reads a single mux wire frame from r, enforcing maxPayload on
// OpData and OpErr payloads.
func ReadFrame(r io.Reader, maxPayload int) (op uint8, id, arg uint32, payload []byte, err error) {
	if maxPayload <= 0 {
		maxPayload = DefaultMaxPayload
	}
	var hdr [HeaderSize]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return 0, 0, 0, nil, err
	}
	op = hdr[0]
	id = binary.BigEndian.Uint32(hdr[1:5])
	arg = binary.BigEndian.Uint32(hdr[5:9])
	if op == OpData || op == OpErr {
		if uint64(arg) > uint64(maxPayload) {
			return 0, 0, 0, nil, fmt.Errorf("%w: frame payload %d exceeds %d", ErrProtocol, arg, maxPayload)
		}
		if arg > 0 {
			payload = make([]byte, arg)
			if _, err = io.ReadFull(r, payload); err != nil {
				return 0, 0, 0, nil, err
			}
		}
	}
	return op, id, arg, payload, nil
}

type ctrlFrame struct {
	op      uint8
	id      uint32
	arg     uint32
	payload []byte
}

// Session multiplexes logical Stream instances over an underlying ordered byte
// transport.
//
// Lock order (strictly enforced to prevent deadlocks):
//
//	Session.mu -> Stream.mu -> Session.schedMu
//
// Neither readLoop nor writeLoop ever performs blocking I/O while holding a lock.
type Session struct {
	r        io.Reader
	rCloser  io.Closer
	w        io.Writer
	wCloser  io.Closer
	br       *bufio.Reader
	isServer bool
	cfg      Config
	local    net.Addr
	remote   net.Addr

	nextID atomic.Uint32

	mu      sync.Mutex
	streams map[uint32]*Stream
	closed  bool
	err     error

	schedMu   sync.Mutex
	ctrlQ     []ctrlFrame
	winQ      []*Stream
	readyQ    []*Stream
	writeWake chan struct{}

	acceptCh chan *Stream
	done     chan struct{}
	readDone chan struct{}
	shutOnce sync.Once
}

// New creates a Session over separate read and write streams (e.g., stdio pipes).
// r may already be a *bufio.Reader (preserving any buffered bytes read after a
// banner); rCloser and wCloser are closed on shutdown when non-nil.
func New(r io.Reader, rCloser io.Closer, w io.Writer, wCloser io.Closer, isServer bool, cfg Config) *Session {
	cfg = cfg.normalized()
	br, ok := r.(*bufio.Reader)
	if !ok {
		br = bufio.NewReaderSize(r, ioBufSize)
	}
	local := cfg.LocalAddr
	if local == nil {
		local = staticAddr("mux")
	}
	remote := cfg.RemoteAddr
	if remote == nil {
		remote = staticAddr("mux")
	}
	s := &Session{
		r:         r,
		rCloser:   rCloser,
		w:         w,
		wCloser:   wCloser,
		br:        br,
		isServer:  isServer,
		cfg:       cfg,
		local:     local,
		remote:    remote,
		streams:   make(map[uint32]*Stream),
		writeWake: make(chan struct{}, 1),
		acceptCh:  make(chan *Stream, cfg.AcceptQueue),
		done:      make(chan struct{}),
		readDone:  make(chan struct{}),
	}
	go s.writeLoop()
	go s.readLoop()
	return s
}

// NewConn creates a Session over a net.Conn.
func NewConn(conn net.Conn, isServer bool, cfg Config) *Session {
	if cfg.LocalAddr == nil {
		cfg.LocalAddr = conn.LocalAddr()
	}
	if cfg.RemoteAddr == nil {
		cfg.RemoteAddr = conn.RemoteAddr()
	}
	return New(conn, conn, conn, conn, isServer, cfg)
}

// Done is closed when the underlying session has terminated.
func (s *Session) Done() <-chan struct{} { return s.done }

// Err returns the session termination error, or nil while open.
func (s *Session) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// IsClosed reports whether the session has terminated.
func (s *Session) IsClosed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// NumStreams reports the number of currently registered logical streams.
func (s *Session) NumStreams() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.streams)
}

// Close shuts down the session and all open logical streams cleanly.
func (s *Session) Close() error {
	s.shutdown(ErrClosed)
	return nil
}

// Reset abortively tears down the session and resets all open logical streams
// with ErrStreamReset.
func (s *Session) Reset() error {
	s.shutdown(ErrStreamReset)
	return nil
}

func (s *Session) shutdown(cause error) {
	if cause == nil {
		cause = ErrClosed
	}
	s.shutOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.err = cause
		streams := make([]*Stream, 0, len(s.streams))
		for _, st := range s.streams {
			streams = append(streams, st)
		}
		clear(s.streams)
		s.mu.Unlock()

		close(s.done)
		signalCh(s.writeWake)

		abort := errors.Is(cause, ErrStreamReset)
		closeEnd := func(c io.Closer) {
			if c == nil {
				return
			}
			if abort {
				if r, ok := c.(interface{ Reset() error }); ok {
					_ = r.Reset()
					return
				}
			}
			_ = c.Close()
		}
		closeEnd(s.wCloser)
		if s.rCloser != s.wCloser {
			closeEnd(s.rCloser)
		}
		for _, st := range streams {
			st.sessionFailed(cause)
		}
	})
}

// Open opens a new logical stream. When Config.RequireOpenOK is false (0-RTT),
// Open queues OpOpen and returns immediately; otherwise it waits for the peer's
// OpOpenOK or OpErr while honoring ctx.
func (s *Session) Open(ctx context.Context) (*Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := s.nextID.Add(1)
	if id == 0 {
		// Wraparound guard: avoid stream ID 0.
		id = s.nextID.Add(1)
	}
	st := newStream(s, id)

	s.mu.Lock()
	if s.closed {
		err := s.err
		s.mu.Unlock()
		return nil, err
	}
	if len(s.streams) >= s.cfg.MaxStreams {
		s.mu.Unlock()
		return nil, ErrTooMany
	}
	if _, dup := s.streams[id]; dup {
		s.mu.Unlock()
		return nil, ErrTooMany
	}
	s.streams[id] = st
	s.mu.Unlock()

	s.enqueueCtrl(ctrlFrame{op: OpOpen, id: id})
	if !s.cfg.RequireOpenOK {
		return st, nil
	}
	select {
	case err := <-st.openCh:
		if err != nil {
			s.removeStream(id, st)
			return nil, err
		}
		return st, nil
	case <-s.done:
		s.removeStream(id, st)
		return nil, s.Err()
	case <-ctx.Done():
		s.removeStream(id, st)
		st.cancelLocal()
		s.enqueueCtrl(ctrlFrame{op: OpClose, id: id})
		return nil, ctx.Err()
	}
}

// Accept waits for and returns the next inbound logical stream opened by the
// peer, or returns an error when ctx ends or the session closes.
func (s *Session) Accept(ctx context.Context) (*Stream, error) {
	select {
	case st := <-s.acceptCh:
		return st, nil
	case <-s.readDone:
		// Drain any stream queued right before readLoop exited.
		select {
		case st := <-s.acceptCh:
			return st, nil
		default:
			if err := s.Err(); err != nil {
				return nil, err
			}
			return nil, ErrClosed
		}
	case <-s.done:
		if err := s.Err(); err != nil {
			return nil, err
		}
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Session) removeStream(id uint32, expected *Stream) {
	s.mu.Lock()
	if cur, ok := s.streams[id]; ok && (expected == nil || cur == expected) {
		delete(s.streams, id)
	}
	s.mu.Unlock()
}

func (s *Session) enqueueCtrl(f ctrlFrame) {
	s.schedMu.Lock()
	s.ctrlQ = append(s.ctrlQ, f)
	s.schedMu.Unlock()
	signalCh(s.writeWake)
}

func (s *Session) enqueueWindow(st *Stream, delta int) {
	if delta <= 0 {
		return
	}
	s.schedMu.Lock()
	st.pendingWin += delta
	if !st.inWinQ {
		st.inWinQ = true
		s.winQ = append(s.winQ, st)
	}
	s.schedMu.Unlock()
	signalCh(s.writeWake)
}

func (s *Session) enqueueReady(st *Stream) {
	s.schedMu.Lock()
	if !st.inReady {
		st.inReady = true
		s.readyQ = append(s.readyQ, st)
	}
	s.schedMu.Unlock()
	signalCh(s.writeWake)
}

func (s *Session) readLoop() {
	defer close(s.readDone)
	for {
		op, id, arg, payload, err := ReadFrame(s.br, s.cfg.MaxPayload)
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.shutdown(io.EOF)
			} else {
				s.shutdown(err)
			}
			return
		}
		switch op {
		case OpOpen:
			s.handleOpen(id)
		case OpOpenOK:
			if st := s.lookup(id); st != nil {
				st.finishOpen(nil)
			}
		case OpErr:
			msg := string(payload)
			if msg == "" {
				msg = "remote stream error"
			}
			err := errors.New(msg)
			if st := s.take(id); st != nil {
				st.remoteFail(err, false)
			}
		case OpData:
			if st := s.lookup(id); st != nil {
				if !st.pushData(payload) {
					// Peer exceeded its granted receive window: terminate only
					// this stream, leaving sibling streams unaffected.
					s.removeStream(id, st)
					st.remoteFail(ErrStreamReset, true)
					s.enqueueCtrl(ctrlFrame{op: OpClose, id: id})
				}
			}
		case OpWindow:
			if st := s.lookup(id); st != nil {
				st.addSendWindow(arg)
			}
		case OpEOF:
			if st := s.lookup(id); st != nil {
				if st.remoteEOF() {
					s.removeStream(id, st)
				}
			}
		case OpClose:
			if st := s.take(id); st != nil {
				if arg == closeFlagReset {
					st.remoteFail(ErrStreamReset, true)
				} else {
					st.remoteGracefulClose()
				}
			}
		default:
			s.shutdown(fmt.Errorf("%w: unknown opcode %d", ErrProtocol, op))
			return
		}
	}
}

func (s *Session) handleOpen(id uint32) {
	st := newStream(s, id)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if _, exists := s.streams[id]; exists {
		s.mu.Unlock()
		s.shutdown(fmt.Errorf("%w: stream %d opened twice", ErrProtocol, id))
		return
	}
	if len(s.streams) >= s.cfg.MaxStreams {
		s.mu.Unlock()
		msg := []byte(ErrTooMany.Error())
		s.enqueueCtrl(ctrlFrame{op: OpErr, id: id, arg: uint32(len(msg)), payload: msg})
		return
	}
	s.streams[id] = st
	s.mu.Unlock()

	select {
	case s.acceptCh <- st:
		if s.cfg.AutoOpenOK {
			s.enqueueCtrl(ctrlFrame{op: OpOpenOK, id: id})
		}
	default:
		s.removeStream(id, st)
		msg := []byte("accept queue full")
		s.enqueueCtrl(ctrlFrame{op: OpErr, id: id, arg: uint32(len(msg)), payload: msg})
	}
}

func (s *Session) lookup(id uint32) *Stream {
	s.mu.Lock()
	st := s.streams[id]
	s.mu.Unlock()
	return st
}

func (s *Session) take(id uint32) *Stream {
	s.mu.Lock()
	st := s.streams[id]
	delete(s.streams, id)
	s.mu.Unlock()
	return st
}

// writeLoop is the single writer goroutine for the session. It strictly
// prioritizes Tier-0 control frames (OpOpen, OpOpenOK, coalesced OpWindow,
// OpClose, OpErr) above Tier-1 data frames, and schedules data streams with
// fair round-robin turns so one heavy stream cannot starve sibling streams.
func (s *Session) writeLoop() {
	bw := bufio.NewWriterSize(s.w, ioBufSize)
	scratch := make([]byte, s.cfg.MaxPayload)
	var ctrlBatch []ctrlFrame
	type winUpdate struct {
		id    uint32
		delta uint32
	}
	var winBatch []winUpdate

	for {
		// 1. Drain all Tier-0 control frames and coalesced window updates.
		s.schedMu.Lock()
		if len(s.ctrlQ) > 0 {
			ctrlBatch, s.ctrlQ = s.ctrlQ, ctrlBatch[:0]
		}
		if len(s.winQ) > 0 {
			winBatch = winBatch[:0]
			for _, st := range s.winQ {
				if st.pendingWin > 0 {
					winBatch = append(winBatch, winUpdate{id: st.id, delta: uint32(st.pendingWin)})
					st.pendingWin = 0
				}
				st.inWinQ = false
			}
			clear(s.winQ)
			s.winQ = s.winQ[:0]
		}
		var next *Stream
		competing := false
		if len(ctrlBatch) == 0 && len(winBatch) == 0 && len(s.readyQ) > 0 {
			next = s.readyQ[0]
			s.readyQ[0] = nil
			s.readyQ = s.readyQ[1:]
			if len(s.readyQ) == 0 {
				s.readyQ = s.readyQ[:0]
			}
			competing = len(s.readyQ) > 0
		}
		s.schedMu.Unlock()

		// Emit Tier-0 control frames first.
		if len(ctrlBatch) > 0 || len(winBatch) > 0 {
			for _, f := range ctrlBatch {
				if err := WriteFrame(bw, f.op, f.id, f.arg, f.payload); err != nil {
					s.shutdown(err)
					return
				}
			}
			ctrlBatch = ctrlBatch[:0]
			for _, u := range winBatch {
				if err := WriteFrame(bw, OpWindow, u.id, u.delta, nil); err != nil {
					s.shutdown(err)
					return
				}
			}
			winBatch = winBatch[:0]
			if bw.Buffered() >= flushThreshold {
				if err := bw.Flush(); err != nil {
					s.shutdown(err)
					return
				}
			}
			continue
		}

		// Emit one fair data quantum from Tier-1 ready queue.
		if next != nil {
			quantum := s.cfg.MaxPayload
			if competing {
				quantum = s.cfg.FairQuantum
			}
			n, emitEOF, emitClose, remove := next.takeWriteQuantum(scratch[:quantum])
			if n > 0 {
				if err := WriteFrame(bw, OpData, next.id, uint32(n), scratch[:n]); err != nil {
					s.shutdown(err)
					return
				}
			}
			if emitEOF {
				if err := WriteFrame(bw, OpEOF, next.id, 0, nil); err != nil {
					s.shutdown(err)
					return
				}
			}
			if emitClose {
				if err := WriteFrame(bw, OpClose, next.id, 0, nil); err != nil {
					s.shutdown(err)
					return
				}
			}
			if remove {
				s.removeStream(next.id, next)
			}
			if bw.Buffered() >= flushThreshold {
				if err := bw.Flush(); err != nil {
					s.shutdown(err)
					return
				}
			}
			continue
		}

		// No immediate work queued: flush any buffered frames before sleeping.
		if bw.Buffered() > 0 {
			if err := bw.Flush(); err != nil {
				s.shutdown(err)
				return
			}
		}

		select {
		case <-s.writeWake:
		case <-s.done:
			return
		}
	}
}

// Stream is a single logical bidirectional stream within a Session. It
// implements net.Conn along with CloseRead, CloseWrite, and Reset.
type Stream struct {
	sess   *Session
	id     uint32
	openCh chan error

	// Fields protected by sess.schedMu (never read/written outside schedMu).
	inReady    bool
	inWinQ     bool
	pendingWin int

	mu             sync.Mutex
	openDone       bool
	openAnswered   bool
	recvBuf        []byte
	recvCredit     int // remaining bytes peer is allowed to send
	recvUnacked    int // bytes Read() consumed, pending OpWindow
	recvEOF        bool
	readClosed     bool
	sendBuf        []byte // outbound bytes whose sendWindow is already reserved
	sendWindow     int    // remaining peer window not yet reserved by sendBuf
	writeClosed    bool
	writeEOF       bool // CloseWrite / graceful Close requested
	eofSent        bool
	closeAfter     bool // emit graceful OpClose(0) once sendBuf + OpEOF drain
	closeSent      bool
	remoteClosed   bool
	closed         bool // fully torn down (Reset or session failure)
	reset          bool
	err            error
	readDeadline   time.Time
	writeDeadline  time.Time
	readNotify     chan struct{}
	writeNotify    chan struct{}
	closedCh       chan struct{}
	closedChClosed bool
}

func newStream(sess *Session, id uint32) *Stream {
	return &Stream{
		sess:        sess,
		id:          id,
		openCh:      make(chan error, 1),
		recvCredit:  sess.cfg.InitialWindow,
		sendWindow:  sess.cfg.InitialWindow,
		readNotify:  make(chan struct{}, 1),
		writeNotify: make(chan struct{}, 1),
		closedCh:    make(chan struct{}),
	}
}

// ID returns the logical stream identifier within its Session.
func (st *Stream) ID() uint32 { return st.id }

// Closed returns a channel that closes when the stream is closed or reset.
func (st *Stream) Closed() <-chan struct{} { return st.closedCh }

func (st *Stream) markClosedChLocked() {
	if !st.closedChClosed {
		st.closedChClosed = true
		close(st.closedCh)
	}
}

// AcceptOpen sends OpOpenOK for an accepted server stream when AutoOpenOK is
// false, returning false if the stream was already closed or reset by the peer
// before the handshake completed.
func (st *Stream) AcceptOpen() bool {
	st.mu.Lock()
	if st.closed || st.remoteClosed || st.readClosed || st.openAnswered {
		st.mu.Unlock()
		return false
	}
	st.openAnswered = true
	st.mu.Unlock()
	st.sess.enqueueCtrl(ctrlFrame{op: OpOpenOK, id: st.id})
	return true
}

// RejectOpen rejects an accepted server stream with err by sending OpErr and
// tearing down the stream. Safe to call if the peer already closed the stream.
func (st *Stream) RejectOpen(err error) {
	st.mu.Lock()
	already := st.closed || st.remoteClosed || st.openAnswered
	st.openAnswered = true
	st.closed = true
	st.readClosed = true
	st.writeClosed = true
	st.recvBuf = nil
	st.sendBuf = nil
	if st.err == nil {
		st.err = err
	}
	st.markClosedChLocked()
	st.mu.Unlock()

	signalCh(st.readNotify)
	signalCh(st.writeNotify)
	st.sess.removeStream(st.id, st)
	if !already {
		msg := []byte(err.Error())
		if len(msg) > st.sess.cfg.MaxPayload {
			msg = msg[:st.sess.cfg.MaxPayload]
		}
		st.sess.enqueueCtrl(ctrlFrame{op: OpErr, id: st.id, arg: uint32(len(msg)), payload: msg})
	}
}

func (st *Stream) finishOpen(err error) {
	st.mu.Lock()
	if st.openDone {
		st.mu.Unlock()
		return
	}
	st.openDone = true
	st.mu.Unlock()
	st.openCh <- err
}

func (st *Stream) cancelLocal() {
	st.mu.Lock()
	st.closed = true
	st.readClosed = true
	st.writeClosed = true
	st.recvBuf = nil
	st.sendBuf = nil
	st.markClosedChLocked()
	st.mu.Unlock()
	signalCh(st.readNotify)
	signalCh(st.writeNotify)
}

func (st *Stream) pushData(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	st.mu.Lock()
	if len(data) > st.recvCredit {
		st.mu.Unlock()
		return false
	}
	if st.closed || st.readClosed || st.recvEOF {
		st.mu.Unlock()
		return true
	}
	st.recvCredit -= len(data)
	st.recvBuf = append(st.recvBuf, data...)
	st.mu.Unlock()
	signalCh(st.readNotify)
	return true
}

func (st *Stream) addSendWindow(delta uint32) {
	if delta == 0 {
		return
	}
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	// Cap window to avoid signed int overflow on hostile values.
	const maxWindow = 1 << 30
	if int64(st.sendWindow)+int64(delta) > maxWindow {
		st.sendWindow = maxWindow
	} else {
		st.sendWindow += int(delta)
	}
	st.mu.Unlock()
	signalCh(st.writeNotify)
}

func (st *Stream) remoteEOF() (remove bool) {
	st.mu.Lock()
	st.recvEOF = true
	remove = st.eofSent && (st.readClosed || st.closed)
	st.mu.Unlock()
	signalCh(st.readNotify)
	return remove
}

func (st *Stream) remoteGracefulClose() {
	st.finishOpen(io.EOF)
	st.mu.Lock()
	st.remoteClosed = true
	st.recvEOF = true
	st.writeClosed = true
	st.sendBuf = nil
	if st.err == nil {
		st.err = io.EOF
	}
	st.markClosedChLocked()
	st.mu.Unlock()
	signalCh(st.readNotify)
	signalCh(st.writeNotify)
}

func (st *Stream) remoteFail(err error, reset bool) {
	st.finishOpen(err)
	st.mu.Lock()
	st.closed = true
	st.recvEOF = true
	st.writeClosed = true
	st.sendBuf = nil
	if reset {
		st.reset = true
		st.recvBuf = nil
		st.err = ErrStreamReset
	} else if st.err == nil {
		st.err = err
	}
	st.markClosedChLocked()
	st.mu.Unlock()
	signalCh(st.readNotify)
	signalCh(st.writeNotify)
}

func (st *Stream) sessionFailed(cause error) {
	st.finishOpen(cause)
	st.mu.Lock()
	st.closed = true
	st.recvEOF = true
	st.writeClosed = true
	st.sendBuf = nil
	if errors.Is(cause, ErrStreamReset) {
		st.reset = true
		st.recvBuf = nil
		st.err = ErrStreamReset
	} else if st.err == nil {
		st.err = cause
	}
	st.markClosedChLocked()
	st.mu.Unlock()
	signalCh(st.readNotify)
	signalCh(st.writeNotify)
}

// takeWriteQuantum pulls up to len(dst) bytes from st.sendBuf and reports
// whether trailing OpEOF / OpClose(0) frames should be emitted. It re-enqueues
// st in readyQ if additional outbound data remains.
func (st *Stream) takeWriteQuantum(dst []byte) (n int, emitEOF, emitClose, remove bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed || st.reset {
		st.sess.schedMu.Lock()
		st.inReady = false
		st.sess.schedMu.Unlock()
		return 0, false, false, false
	}
	if len(st.sendBuf) > 0 && len(dst) > 0 {
		n = copy(dst, st.sendBuf)
		if n == len(st.sendBuf) {
			st.sendBuf = st.sendBuf[:0]
		} else {
			// Compact when more than half consumed so backing array doesn't
			// drift endlessly under steady streaming.
			remaining := len(st.sendBuf) - n
			if remaining <= cap(st.sendBuf)/2 {
				copy(st.sendBuf[:remaining], st.sendBuf[n:])
				st.sendBuf = st.sendBuf[:remaining]
			} else {
				st.sendBuf = st.sendBuf[n:]
			}
		}
		signalCh(st.writeNotify)
	}
	moreData := len(st.sendBuf) > 0
	if !moreData && st.writeEOF && !st.eofSent {
		st.eofSent = true
		emitEOF = true
	}
	if !moreData && st.closeAfter && !st.closeSent {
		st.closeSent = true
		if !st.recvEOF && !st.remoteClosed {
			emitClose = true
		}
		remove = true
	}
	if !remove && st.eofSent && st.recvEOF && st.readClosed {
		remove = true
	}

	st.sess.schedMu.Lock()
	if moreData {
		st.inReady = true
		st.sess.readyQ = append(st.sess.readyQ, st)
	} else {
		st.inReady = false
	}
	st.sess.schedMu.Unlock()
	return n, emitEOF, emitClose, remove
}

func (st *Stream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		st.mu.Lock()
		if st.reset {
			st.mu.Unlock()
			return 0, ErrStreamReset
		}
		if len(st.recvBuf) > 0 {
			n := copy(p, st.recvBuf)
			if n == len(st.recvBuf) {
				st.recvBuf = nil
			} else {
				remaining := len(st.recvBuf) - n
				if remaining <= cap(st.recvBuf)/2 {
					copy(st.recvBuf[:remaining], st.recvBuf[n:])
					st.recvBuf = st.recvBuf[:remaining]
				} else {
					st.recvBuf = st.recvBuf[n:]
				}
			}
			st.recvUnacked += n
			ack := 0
			if st.recvUnacked >= st.sess.cfg.WindowStep && !st.closed && !st.readClosed && !st.recvEOF {
				ack = st.recvUnacked
				st.recvUnacked = 0
				st.recvCredit += ack
			}
			if ack > 0 {
				st.sess.enqueueWindow(st, ack)
			}
			st.mu.Unlock()
			return n, nil
		}
		if st.readClosed {
			st.mu.Unlock()
			return 0, net.ErrClosed
		}
		if st.recvEOF || st.closed {
			err := st.err
			st.mu.Unlock()
			if err == nil {
				return 0, io.EOF
			}
			return 0, err
		}
		dl := st.readDeadline
		st.mu.Unlock()

		var timer *time.Timer
		var timeout <-chan time.Time
		if !dl.IsZero() {
			wait := time.Until(dl)
			if wait <= 0 {
				return 0, errDeadline
			}
			timer = time.NewTimer(wait)
			timeout = timer.C
		}
		select {
		case <-st.readNotify:
			if timer != nil {
				timer.Stop()
			}
		case <-timeout:
			return 0, errDeadline
		}
	}
}

func (st *Stream) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		st.mu.Lock()
		if st.reset {
			st.mu.Unlock()
			return written, ErrStreamReset
		}
		if st.closed || st.writeClosed || st.writeEOF {
			err := st.err
			st.mu.Unlock()
			if err != nil && !errors.Is(err, io.EOF) {
				return written, err
			}
			return written, net.ErrClosed
		}
		bufAvail := st.sess.cfg.SendBufCap - len(st.sendBuf)
		avail := min(bufAvail, st.sendWindow)
		if avail > 0 {
			n := min(len(p), avail)
			st.sendBuf = append(st.sendBuf, p[:n]...)
			st.sendWindow -= n
			st.sess.enqueueReady(st)
			st.mu.Unlock()
			written += n
			p = p[n:]
			continue
		}
		dl := st.writeDeadline
		st.mu.Unlock()

		var timer *time.Timer
		var timeout <-chan time.Time
		if !dl.IsZero() {
			wait := time.Until(dl)
			if wait <= 0 {
				return written, errDeadline
			}
			timer = time.NewTimer(wait)
			timeout = timer.C
		}
		select {
		case <-st.writeNotify:
			if timer != nil {
				timer.Stop()
			}
		case <-timeout:
			return written, errDeadline
		}
	}
	return written, nil
}

// CloseRead stops local reads and discards unread receive bytes while leaving
// the write half untouched.
func (st *Stream) CloseRead() error {
	st.mu.Lock()
	st.readClosed = true
	st.recvBuf = nil
	remove := st.eofSent && st.recvEOF
	st.mu.Unlock()
	signalCh(st.readNotify)
	if remove {
		st.sess.removeStream(st.id, st)
	}
	return nil
}

// CloseWrite half-closes the outbound side: any bytes already accepted by Write
// are flushed first, followed by OpEOF.
func (st *Stream) CloseWrite() error {
	st.mu.Lock()
	if st.closed || st.writeClosed || st.writeEOF {
		st.mu.Unlock()
		return nil
	}
	st.writeClosed = true
	st.writeEOF = true
	st.sess.enqueueReady(st)
	st.mu.Unlock()
	signalCh(st.writeNotify)
	return nil
}

// Reset abortively tears down the stream, discarding any unsent outbound bytes
// and signaling ErrStreamReset to the peer.
func (st *Stream) Reset() error {
	st.mu.Lock()
	already := st.closed && st.reset
	sendReset := !st.closed && !st.remoteClosed && !st.closeSent
	st.closed = true
	st.reset = true
	st.readClosed = true
	st.writeClosed = true
	st.closeSent = true
	st.recvBuf = nil
	st.sendBuf = nil
	st.err = ErrStreamReset
	st.markClosedChLocked()
	st.mu.Unlock()

	if already {
		return nil
	}
	signalCh(st.readNotify)
	signalCh(st.writeNotify)
	st.sess.removeStream(st.id, st)
	if sendReset {
		st.sess.enqueueCtrl(ctrlFrame{op: OpClose, id: st.id, arg: closeFlagReset})
	}
	return nil
}

// Close gracefully closes the stream: local reads stop immediately, any bytes
// already accepted by Write drain in order followed by OpEOF (and OpClose(0)
// if the peer has not yet reached EOF).
func (st *Stream) Close() error {
	st.mu.Lock()
	if st.closed || (st.readClosed && st.writeClosed && st.closeAfter) {
		st.mu.Unlock()
		return nil
	}
	st.readClosed = true
	st.recvBuf = nil
	st.writeClosed = true
	st.writeEOF = true
	st.closeAfter = true
	st.markClosedChLocked()
	// Drain queued data + OpEOF + OpClose(0) via writeLoop so an RPC reply
	// written immediately before defer Close() is never truncated.
	st.sess.enqueueReady(st)
	st.mu.Unlock()

	signalCh(st.readNotify)
	signalCh(st.writeNotify)
	return nil
}

func (st *Stream) LocalAddr() net.Addr  { return st.sess.local }
func (st *Stream) RemoteAddr() net.Addr { return st.sess.remote }

func (st *Stream) SetDeadline(t time.Time) error {
	st.mu.Lock()
	st.readDeadline = t
	st.writeDeadline = t
	st.mu.Unlock()
	signalCh(st.readNotify)
	signalCh(st.writeNotify)
	return nil
}

func (st *Stream) SetReadDeadline(t time.Time) error {
	st.mu.Lock()
	st.readDeadline = t
	st.mu.Unlock()
	signalCh(st.readNotify)
	return nil
}

func (st *Stream) SetWriteDeadline(t time.Time) error {
	st.mu.Lock()
	st.writeDeadline = t
	st.mu.Unlock()
	signalCh(st.writeNotify)
	return nil
}

func signalCh(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
