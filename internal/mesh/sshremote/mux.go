package sshremote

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

// ServeSocketMux runs the remote end of the SSH stdio multiplexer, forwarding
// each opened logical stream to the Unix domain socket at sockPath. It exits
// and closes all remote connections immediately when in reaches EOF.
func ServeSocketMux(in io.Reader, out io.Writer, sockPath string) error {
	if err := validateRemoteSockPath(sockPath); err != nil {
		return err
	}
	var writeMu sync.Mutex
	send := func(op uint8, id, arg uint32, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeMuxFrame(out, op, id, arg, payload)
	}
	writeMu.Lock()
	_, err := io.WriteString(out, muxBanner)
	writeMu.Unlock()
	if err != nil {
		return err
	}

	type srvStream struct {
		conn    net.Conn
		mu      sync.Mutex
		window  int
		closed  bool
		notify  chan struct{}
		writeCh chan []byte // nil payload signals CloseWrite (EOF)
		unacked int
	}
	var (
		mu      sync.Mutex
		streams = make(map[uint32]*srvStream)
		wg      sync.WaitGroup
	)
	closeStream := func(id uint32, st *srvStream) {
		st.mu.Lock()
		if st.closed {
			st.mu.Unlock()
			return
		}
		st.closed = true
		close(st.writeCh)
		st.mu.Unlock()
		signalCh(st.notify)
		_ = st.conn.Close()
		mu.Lock()
		if streams[id] == st {
			delete(streams, id)
		}
		mu.Unlock()
	}
	closeAll := func() {
		mu.Lock()
		ids := make([]uint32, 0, len(streams))
		list := make([]*srvStream, 0, len(streams))
		for id, st := range streams {
			ids = append(ids, id)
			list = append(list, st)
		}
		clear(streams)
		mu.Unlock()
		for i, st := range list {
			closeStream(ids[i], st)
		}
		wg.Wait()
	}
	defer closeAll()

	br := bufio.NewReaderSize(in, 64*1024)
	for {
		op, id, arg, payload, err := readMuxFrame(br)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch op {
		case muxOpOpen:
			wg.Add(1)
			go func(streamID uint32) {
				defer wg.Done()
				conn, dialErr := net.DialTimeout("unix", sockPath, 5*time.Second)
				if dialErr != nil {
					msg := []byte(dialErr.Error())
					if len(msg) > muxMaxPayload {
						msg = msg[:muxMaxPayload]
					}
					_ = send(muxOpErr, streamID, uint32(len(msg)), msg)
					return
				}
				st := &srvStream{
					conn:    conn,
					window:  muxInitWindow,
					notify:  make(chan struct{}, 1),
					writeCh: make(chan []byte, 32),
				}
				mu.Lock()
				streams[streamID] = st
				mu.Unlock()
				if err := send(muxOpOpenOK, streamID, 0, nil); err != nil {
					closeStream(streamID, st)
					return
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					for chunk := range st.writeCh {
						if chunk == nil {
							if cw, ok := conn.(interface{ CloseWrite() error }); ok {
								_ = cw.CloseWrite()
							}
							continue
						}
						if _, werr := conn.Write(chunk); werr != nil {
							closeStream(streamID, st)
							_ = send(muxOpClose, streamID, 0, nil)
							return
						}
						st.mu.Lock()
						st.unacked += len(chunk)
						ack := 0
						if st.unacked >= muxWindowStep && !st.closed {
							ack = st.unacked
							st.unacked = 0
						}
						st.mu.Unlock()
						if ack > 0 {
							_ = send(muxOpWindow, streamID, uint32(ack), nil)
						}
					}
				}()
				buf := make([]byte, muxMaxPayload)
				for {
					st.mu.Lock()
					for st.window <= 0 && !st.closed {
						st.mu.Unlock()
						<-st.notify
						st.mu.Lock()
					}
					if st.closed {
						st.mu.Unlock()
						return
					}
					maxRead := min(len(buf), st.window)
					st.mu.Unlock()

					n, rerr := conn.Read(buf[:maxRead])
					if n > 0 {
						st.mu.Lock()
						st.window -= n
						closed := st.closed
						st.mu.Unlock()
						if closed {
							return
						}
						if err := send(muxOpData, streamID, uint32(n), buf[:n]); err != nil {
							return
						}
					}
					if rerr != nil {
						st.mu.Lock()
						closed := st.closed
						st.mu.Unlock()
						if !closed {
							_ = send(muxOpEOF, streamID, 0, nil)
						}
						return
					}
				}
			}(id)

		case muxOpData:
			mu.Lock()
			st := streams[id]
			mu.Unlock()
			if st == nil {
				continue
			}
			st.mu.Lock()
			if !st.closed {
				select {
				case st.writeCh <- payload:
					st.mu.Unlock()
				default:
					st.mu.Unlock()
					closeStream(id, st)
					_ = send(muxOpClose, id, 0, nil)
				}
			} else {
				st.mu.Unlock()
			}

		case muxOpWindow:
			mu.Lock()
			st := streams[id]
			mu.Unlock()
			if st == nil {
				continue
			}
			st.mu.Lock()
			st.window += int(arg)
			st.mu.Unlock()
			signalCh(st.notify)

		case muxOpEOF:
			mu.Lock()
			st := streams[id]
			mu.Unlock()
			if st != nil {
				st.mu.Lock()
				if !st.closed {
					select {
					case st.writeCh <- nil:
					default:
					}
				}
				st.mu.Unlock()
			}

		case muxOpClose:
			mu.Lock()
			st := streams[id]
			mu.Unlock()
			if st != nil {
				closeStream(id, st)
			}
		}
	}
}
