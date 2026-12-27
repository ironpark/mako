package sshremote

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	muxBanner = "MKMUX01\n"

	muxOpOpen   uint8 = 1
	muxOpOpenOK uint8 = 2
	muxOpData   uint8 = 3
	muxOpWindow uint8 = 4
	muxOpEOF    uint8 = 5
	muxOpClose  uint8 = 6
	muxOpErr    uint8 = 7

	muxHeaderSize  = 9
	muxInitWindow  = 256 * 1024
	muxWindowStep  = 64 * 1024
	muxMaxPayload  = 32 * 1024
	muxMaxBannerIn = 64 * 1024
)

var (
	errMuxClosed   = errors.New("ssh stdio mux closed")
	errMuxProto    = errors.New("ssh stdio mux protocol error")
	errMuxDeadline = timeoutError{}
)

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

type muxAddr string

func (a muxAddr) Network() string { return "ssh-stdio" }
func (a muxAddr) String() string  { return string(a) }

func writeMuxFrame(w io.Writer, op uint8, id, arg uint32, payload []byte) error {
	var hdr [muxHeaderSize]byte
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

func readMuxFrame(r io.Reader) (op uint8, id, arg uint32, payload []byte, err error) {
	var hdr [muxHeaderSize]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return 0, 0, 0, nil, err
	}
	op = hdr[0]
	id = binary.BigEndian.Uint32(hdr[1:5])
	arg = binary.BigEndian.Uint32(hdr[5:9])
	if op == muxOpData || op == muxOpErr {
		if arg > muxMaxPayload {
			return 0, 0, 0, nil, fmt.Errorf("%w: frame payload %d exceeds %d", errMuxProto, arg, muxMaxPayload)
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

// readMuxBanner reads from br until the exact muxBanner line appears, ignoring
// any preceding shell login noise up to muxMaxBannerIn bytes.
func readMuxBanner(ctx context.Context, br *bufio.Reader) error {
	done := make(chan error, 1)
	go func() {
		total := 0
		for total < muxMaxBannerIn {
			line, err := br.ReadString('\n')
			total += len(line)
			if line == muxBanner {
				done <- nil
				return
			}
			if err != nil {
				done <- err
				return
			}
		}
		done <- errors.New("remote ssh bridge did not send mux banner")
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// muxClient multiplexes multiple logical bidirectional streams over a single
// private SSH stdin/stdout pipe pair.
type muxClient struct {
	w      io.WriteCloser
	r      io.ReadCloser
	br     *bufio.Reader
	addr   muxAddr
	nextID atomic.Uint32

	writeMu sync.Mutex

	mu      sync.Mutex
	streams map[uint32]*muxStream
	closed  bool
	done    chan struct{}
	err     error
}

func newMuxClient(ctx context.Context, r io.ReadCloser, w io.WriteCloser, label string) (*muxClient, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	if err := readMuxBanner(ctx, br); err != nil {
		return nil, err
	}
	m := &muxClient{
		w:       w,
		r:       r,
		br:      br,
		addr:    muxAddr(label),
		streams: make(map[uint32]*muxStream),
		done:    make(chan struct{}),
	}
	go m.readLoop()
	return m, nil
}

func (m *muxClient) sendFrame(op uint8, id, arg uint32, payload []byte) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	return writeMuxFrame(m.w, op, id, arg, payload)
}

func (m *muxClient) Dial(ctx context.Context) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := m.nextID.Add(1)
	st := newMuxStream(m, id)

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errMuxClosed
	}
	m.streams[id] = st
	m.mu.Unlock()

	openSent := make(chan error, 1)
	go func() {
		openSent <- m.sendFrame(muxOpOpen, id, 0, nil)
	}()
	select {
	case err := <-openSent:
		if err != nil {
			m.removeStream(id)
			return nil, err
		}
	case <-m.done:
		m.removeStream(id)
		return nil, errMuxClosed
	case <-ctx.Done():
		m.removeStream(id)
		go func() {
			if err := <-openSent; err == nil {
				_ = m.sendFrame(muxOpClose, id, 0, nil)
			}
		}()
		return nil, ctx.Err()
	}

	select {
	case err := <-st.openCh:
		if err != nil {
			m.removeStream(id)
			return nil, err
		}
		return st, nil
	case <-m.done:
		m.removeStream(id)
		return nil, errMuxClosed
	case <-ctx.Done():
		m.removeStream(id)
		go func() { _ = m.sendFrame(muxOpClose, id, 0, nil) }()
		return nil, ctx.Err()
	}
}

func (m *muxClient) removeStream(id uint32) {
	m.mu.Lock()
	delete(m.streams, id)
	m.mu.Unlock()
}

func (m *muxClient) Close() error {
	m.shutdown(errMuxClosed)
	return nil
}

func (m *muxClient) Done() <-chan struct{} { return m.done }

func (m *muxClient) shutdown(cause error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.err = cause
	streams := make([]*muxStream, 0, len(m.streams))
	for _, st := range m.streams {
		streams = append(streams, st)
	}
	clear(m.streams)
	m.mu.Unlock()

	_ = m.w.Close()
	_ = m.r.Close()
	for _, st := range streams {
		st.fail(cause)
	}
	close(m.done)
}

func (m *muxClient) readLoop() {
	for {
		op, id, arg, payload, err := readMuxFrame(m.br)
		if err != nil {
			m.shutdown(err)
			return
		}
		m.mu.Lock()
		st := m.streams[id]
		m.mu.Unlock()
		if st == nil {
			continue
		}
		switch op {
		case muxOpOpenOK:
			st.finishOpen(nil)
		case muxOpErr:
			msg := string(payload)
			if msg == "" {
				msg = "remote stream error"
			}
			st.finishOpen(errors.New(msg))
			st.fail(errors.New(msg))
			m.removeStream(id)
		case muxOpData:
			st.pushData(payload)
		case muxOpWindow:
			st.addSendWindow(int(arg))
		case muxOpEOF:
			st.remoteEOF()
		case muxOpClose:
			st.fail(io.EOF)
			m.removeStream(id)
		}
	}
}

type muxStream struct {
	mux    *muxClient
	id     uint32
	openCh chan error

	mu            sync.Mutex
	openDone      bool
	recvBuf       []byte
	recvUnacked   int
	recvEOF       bool
	readClosed    bool
	writeClosed   bool
	closed        bool
	err           error
	sendWindow    int
	readDeadline  time.Time
	writeDeadline time.Time
	readNotify    chan struct{}
	writeNotify   chan struct{}
}

func newMuxStream(m *muxClient, id uint32) *muxStream {
	return &muxStream{
		mux:         m,
		id:          id,
		openCh:      make(chan error, 1),
		sendWindow:  muxInitWindow,
		readNotify:  make(chan struct{}, 1),
		writeNotify: make(chan struct{}, 1),
	}
}

func signalCh(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (s *muxStream) finishOpen(err error) {
	s.mu.Lock()
	if s.openDone {
		s.mu.Unlock()
		return
	}
	s.openDone = true
	s.mu.Unlock()
	s.openCh <- err
}

func (s *muxStream) pushData(data []byte) {
	if len(data) == 0 {
		return
	}
	s.mu.Lock()
	if s.readClosed || s.closed {
		s.mu.Unlock()
		return
	}
	s.recvBuf = append(s.recvBuf, data...)
	s.mu.Unlock()
	signalCh(s.readNotify)
}

func (s *muxStream) addSendWindow(delta int) {
	if delta <= 0 {
		return
	}
	s.mu.Lock()
	s.sendWindow += delta
	s.mu.Unlock()
	signalCh(s.writeNotify)
}

func (s *muxStream) remoteEOF() {
	s.mu.Lock()
	s.recvEOF = true
	s.mu.Unlock()
	signalCh(s.readNotify)
}

func (s *muxStream) fail(err error) {
	s.finishOpen(err)
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.recvEOF = true
	s.closed = true
	s.mu.Unlock()
	signalCh(s.readNotify)
	signalCh(s.writeNotify)
}

func (s *muxStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		s.mu.Lock()
		if len(s.recvBuf) > 0 {
			n := copy(p, s.recvBuf)
			s.recvBuf = s.recvBuf[n:]
			if len(s.recvBuf) == 0 {
				s.recvBuf = nil
			}
			s.recvUnacked += n
			ack := 0
			if s.recvUnacked >= muxWindowStep && !s.closed && !s.readClosed && !s.recvEOF {
				ack = s.recvUnacked
				s.recvUnacked = 0
			}
			s.mu.Unlock()
			if ack > 0 {
				_ = s.mux.sendFrame(muxOpWindow, s.id, uint32(ack), nil)
			}
			return n, nil
		}
		if s.readClosed {
			s.mu.Unlock()
			return 0, net.ErrClosed
		}
		if s.recvEOF {
			err := s.err
			s.mu.Unlock()
			if err == nil {
				return 0, io.EOF
			}
			return 0, err
		}
		dl := s.readDeadline
		s.mu.Unlock()

		var timer *time.Timer
		var timeout <-chan time.Time
		if !dl.IsZero() {
			wait := time.Until(dl)
			if wait <= 0 {
				return 0, errMuxDeadline
			}
			timer = time.NewTimer(wait)
			timeout = timer.C
		}
		select {
		case <-s.readNotify:
			if timer != nil {
				timer.Stop()
			}
		case <-timeout:
			return 0, errMuxDeadline
		}
	}
}

func (s *muxStream) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		s.mu.Lock()
		if s.closed || s.writeClosed {
			err := s.err
			s.mu.Unlock()
			if err != nil && err != io.EOF {
				return written, err
			}
			return written, net.ErrClosed
		}
		avail := s.sendWindow
		if avail > 0 {
			chunk := min(len(p), avail, muxMaxPayload)
			s.sendWindow -= chunk
			s.mu.Unlock()
			if err := s.mux.sendFrame(muxOpData, s.id, uint32(chunk), p[:chunk]); err != nil {
				return written, err
			}
			written += chunk
			p = p[chunk:]
			continue
		}
		dl := s.writeDeadline
		s.mu.Unlock()

		var timer *time.Timer
		var timeout <-chan time.Time
		if !dl.IsZero() {
			wait := time.Until(dl)
			if wait <= 0 {
				return written, errMuxDeadline
			}
			timer = time.NewTimer(wait)
			timeout = timer.C
		}
		select {
		case <-s.writeNotify:
			if timer != nil {
				timer.Stop()
			}
		case <-timeout:
			return written, errMuxDeadline
		}
	}
	return written, nil
}

func (s *muxStream) CloseRead() error {
	s.mu.Lock()
	s.readClosed = true
	s.recvBuf = nil
	s.mu.Unlock()
	signalCh(s.readNotify)
	return nil
}

func (s *muxStream) CloseWrite() error {
	s.mu.Lock()
	if s.writeClosed || s.closed {
		s.mu.Unlock()
		return nil
	}
	s.writeClosed = true
	s.mu.Unlock()
	signalCh(s.writeNotify)
	return s.mux.sendFrame(muxOpEOF, s.id, 0, nil)
}

func (s *muxStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.readClosed = true
	s.writeClosed = true
	s.recvBuf = nil
	s.mu.Unlock()
	signalCh(s.readNotify)
	signalCh(s.writeNotify)
	s.mux.removeStream(s.id)
	_ = s.mux.sendFrame(muxOpClose, s.id, 0, nil)
	return nil
}

func (s *muxStream) LocalAddr() net.Addr  { return s.mux.addr }
func (s *muxStream) RemoteAddr() net.Addr { return s.mux.addr }

func (s *muxStream) SetDeadline(t time.Time) error {
	s.mu.Lock()
	s.readDeadline = t
	s.writeDeadline = t
	s.mu.Unlock()
	signalCh(s.readNotify)
	signalCh(s.writeNotify)
	return nil
}

func (s *muxStream) SetReadDeadline(t time.Time) error {
	s.mu.Lock()
	s.readDeadline = t
	s.mu.Unlock()
	signalCh(s.readNotify)
	return nil
}

func (s *muxStream) SetWriteDeadline(t time.Time) error {
	s.mu.Lock()
	s.writeDeadline = t
	s.mu.Unlock()
	signalCh(s.writeNotify)
	return nil
}

// muxServer is the remote end of the SSH stdio multiplexer.
type muxServer struct {
	ctx      context.Context // done once in has ended
	sockPath string

	writeMu sync.Mutex
	out     io.Writer

	mu      sync.Mutex
	streams map[uint32]*muxServerStream
	wg      sync.WaitGroup
}

// muxServerStream is a stream from when its OPEN is read, before there is a
// connection, until either end closes it.
type muxServerStream struct {
	srv    *muxServer
	id     uint32
	cancel context.CancelFunc // of the dial

	mu     sync.Mutex
	cond   *sync.Cond // any of the below changed
	conn   net.Conn   // nil until dialed
	closed bool
	window int // what the client takes yet

	// What came for the daemon is held until it takes it, up to the window
	// the client was given: the client counts bytes, however many frames
	// they come in.
	buf    []byte
	credit int // what the client may send yet
	eof    bool
}

// ServeSocketMux runs the remote end of the SSH stdio multiplexer, forwarding
// each opened logical stream to the Unix domain socket at sockPath. It exits
// and closes all remote connections immediately when in reaches EOF.
func ServeSocketMux(in io.Reader, out io.Writer, sockPath string) error {
	if err := validateRemoteSockPath(sockPath); err != nil {
		return err
	}
	if _, err := io.WriteString(out, muxBanner); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &muxServer{ctx: ctx, sockPath: sockPath, out: out, streams: make(map[uint32]*muxServerStream)}
	defer func() {
		cancel()
		m.mu.Lock()
		streams := slices.Collect(maps.Values(m.streams))
		m.mu.Unlock()
		for _, st := range streams {
			st.close()
		}
		m.wg.Wait()
	}()

	br := bufio.NewReaderSize(in, 64*1024)
	for {
		op, id, arg, payload, err := readMuxFrame(br)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if op == muxOpOpen {
			if err := m.open(id); err != nil {
				return err
			}
			continue
		}
		m.mu.Lock()
		st := m.streams[id]
		m.mu.Unlock()
		if st == nil {
			continue // closed here, which the client is yet to hear
		}
		switch op {
		case muxOpData:
			if !st.push(payload) {
				st.close()
				_ = m.send(muxOpClose, id, 0, nil)
			}
		case muxOpWindow:
			st.set(func() { st.window += int(arg) })
		case muxOpEOF:
			st.set(func() { st.eof = true })
		case muxOpClose:
			st.close()
		}
	}
}

func (m *muxServer) send(op uint8, id, arg uint32, payload []byte) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	return writeMuxFrame(m.out, op, id, arg, payload)
}

// open has the stream id be, for a CLOSE right behind it to find, and starts
// it.
func (m *muxServer) open(id uint32) error {
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	st := &muxServerStream{srv: m, id: id, cancel: cancel, window: muxInitWindow, credit: muxInitWindow}
	st.cond = sync.NewCond(&st.mu)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.streams[id] != nil {
		cancel()
		return fmt.Errorf("%w: stream %d opened twice", errMuxProto, id)
	}
	m.streams[id] = st
	m.wg.Go(func() { st.run(ctx) })
	return nil
}

// run connects the stream to the daemon, then carries what each sends.
func (st *muxServerStream) run(ctx context.Context) {
	defer st.cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", st.srv.sockPath)
	if err != nil {
		if st.close() {
			msg := []byte(err.Error())
			msg = msg[:min(len(msg), muxMaxPayload)]
			_ = st.srv.send(muxOpErr, st.id, uint32(len(msg)), msg)
		}
		return
	}
	st.mu.Lock()
	st.conn = conn
	closed := st.closed
	st.mu.Unlock()
	if closed { // while it dialed: close had no connection to close
		_ = conn.Close()
		return
	}
	if err := st.srv.send(muxOpOpenOK, st.id, 0, nil); err != nil {
		st.close()
		return
	}
	st.srv.wg.Go(func() { st.toDaemon(conn) })
	st.fromDaemon(conn)
}

// set changes the stream's state and wakes what waits for it to.
func (st *muxServerStream) set(change func()) {
	st.mu.Lock()
	change()
	st.mu.Unlock()
	st.cond.Broadcast()
}

// close ends the stream, and reports whether it had not ended already.
func (st *muxServerStream) close() bool {
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return false
	}
	st.closed = true
	st.buf = nil
	conn := st.conn
	st.mu.Unlock()
	st.cond.Broadcast()
	st.cancel()
	if conn != nil {
		_ = conn.Close()
	}
	st.srv.mu.Lock()
	delete(st.srv.streams, st.id)
	st.srv.mu.Unlock()
	return true
}

// push holds data for the daemon, and reports whether the client had the
// credit to send it.
func (st *muxServerStream) push(data []byte) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(data) > st.credit {
		return false
	}
	if st.closed || st.eof {
		return true
	}
	st.credit -= len(data)
	st.buf = append(st.buf, data...)
	st.cond.Broadcast()
	return true
}

// toDaemon writes what the client sent, crediting it as the daemon takes it.
func (st *muxServerStream) toDaemon(conn net.Conn) {
	var chunk []byte
	unacked := 0
	for {
		st.mu.Lock()
		for len(st.buf) == 0 && !st.eof && !st.closed {
			st.cond.Wait()
		}
		if st.closed {
			st.mu.Unlock()
			return
		}
		// The two buffers change places: this one is written while the
		// other fills.
		chunk, st.buf = st.buf, chunk[:0]
		st.mu.Unlock()
		if len(chunk) == 0 { // the end, all before it written
			if cw, ok := conn.(interface{ CloseWrite() error }); ok {
				_ = cw.CloseWrite()
			}
			return
		}
		for piece := range slices.Chunk(chunk, muxMaxPayload) {
			if _, err := conn.Write(piece); err != nil {
				if st.close() {
					_ = st.srv.send(muxOpClose, st.id, 0, nil)
				}
				return
			}
			if unacked += len(piece); unacked >= muxWindowStep {
				st.set(func() { st.credit += unacked })
				_ = st.srv.send(muxOpWindow, st.id, uint32(unacked), nil)
				unacked = 0
			}
		}
	}
}

// fromDaemon sends the client what the daemon writes, as it takes it.
func (st *muxServerStream) fromDaemon(conn net.Conn) {
	buf := make([]byte, muxMaxPayload)
	for {
		st.mu.Lock()
		for st.window <= 0 && !st.closed {
			st.cond.Wait()
		}
		closed, n := st.closed, min(len(buf), st.window)
		st.mu.Unlock()
		if closed {
			return
		}
		n, err := conn.Read(buf[:n])
		if n > 0 {
			st.set(func() { st.window -= n })
			if err := st.srv.send(muxOpData, st.id, uint32(n), buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			st.mu.Lock()
			closed := st.closed
			st.mu.Unlock()
			if !closed {
				_ = st.srv.send(muxOpEOF, st.id, 0, nil)
			}
			return
		}
	}
}
