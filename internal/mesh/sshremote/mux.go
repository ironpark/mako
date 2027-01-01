package sshremote

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/wire/mux"
)

const (
	muxBanner = "MKMUX01\n"

	muxOpOpen   = mux.OpOpen
	muxOpOpenOK = mux.OpOpenOK
	muxOpData   = mux.OpData
	muxOpWindow = mux.OpWindow
	muxOpEOF    = mux.OpEOF
	muxOpClose  = mux.OpClose
	muxOpErr    = mux.OpErr

	muxInitWindow  = mux.DefaultInitialWindow
	muxWindowStep  = mux.DefaultWindowStep
	muxMaxPayload  = mux.DefaultMaxPayload
	muxMaxBannerIn = 64 * 1024
)

var errMuxClosed = mux.ErrClosed

type muxAddr string

func (a muxAddr) Network() string { return "ssh-stdio" }
func (a muxAddr) String() string  { return string(a) }

func writeMuxFrame(w io.Writer, op uint8, id, arg uint32, payload []byte) error {
	return mux.WriteFrame(w, op, id, arg, payload)
}

func readMuxFrame(r io.Reader) (op uint8, id, arg uint32, payload []byte, err error) {
	return mux.ReadFrame(r, muxMaxPayload)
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
// private SSH stdin/stdout pipe pair using the shared fair wire multiplexer.
type muxClient struct {
	sess *mux.Session
}

func newMuxClient(ctx context.Context, r io.ReadCloser, w io.WriteCloser, label string) (*muxClient, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	if err := readMuxBanner(ctx, br); err != nil {
		return nil, err
	}
	addr := muxAddr(label)
	sess := mux.New(br, r, w, w, false, mux.Config{
		RequireOpenOK: true,
		LocalAddr:     addr,
		RemoteAddr:    addr,
	})
	return &muxClient{sess: sess}, nil
}

func (m *muxClient) Dial(ctx context.Context) (net.Conn, error) {
	return m.sess.Open(ctx)
}

func (m *muxClient) Close() error {
	return m.sess.Close()
}

func (m *muxClient) Done() <-chan struct{} {
	return m.sess.Done()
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
	sess := mux.New(in, nil, out, nil, true, mux.Config{
		AutoOpenOK: false,
	})
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer func() {
		cancel()
		_ = sess.Close()
		wg.Wait()
	}()

	for {
		st, err := sess.Accept(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, mux.ErrClosed) {
				if serr := sess.Err(); serr != nil && !errors.Is(serr, io.EOF) && !errors.Is(serr, mux.ErrClosed) {
					return serr
				}
				return nil
			}
			return err
		}
		wg.Go(func() {
			serveSocketMuxStream(ctx, st, sockPath)
		})
	}
}

func serveSocketMuxStream(parentCtx context.Context, st *mux.Stream, sockPath string) {
	select {
	case <-st.Closed():
		return
	default:
	}
	dialCtx, cancel := context.WithTimeout(parentCtx, 5*time.Second)
	stopWatch := context.AfterFunc(parentCtx, cancel)
	stopStreamWatch := make(chan struct{})
	go func() {
		select {
		case <-st.Closed():
			cancel()
		case <-stopStreamWatch:
		}
	}()
	conn, err := (&net.Dialer{}).DialContext(dialCtx, "unix", sockPath)
	close(stopStreamWatch)
	stopWatch()
	cancel()
	if err != nil {
		st.RejectOpen(err)
		return
	}
	if !st.AcceptOpen() {
		_ = conn.Close()
		return
	}

	// Ensure a peer reset/close unblocks any pending Unix socket I/O promptly.
	done := make(chan struct{})
	go func() {
		select {
		case <-st.Closed():
			_ = conn.Close()
		case <-parentCtx.Done():
			_ = conn.Close()
			_ = st.Close()
		case <-done:
		}
	}()

	var copyWG sync.WaitGroup
	copyWG.Go(func() {
		buf := make([]byte, muxMaxPayload)
		_, copyErr := io.CopyBuffer(conn, st, buf)
		if copyErr != nil {
			_ = conn.Close()
			_ = st.Close()
			return
		}
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	})
	buf := make([]byte, muxMaxPayload)
	_, _ = io.CopyBuffer(st, conn, buf)
	_ = st.CloseWrite()
	copyWG.Wait()
	close(done)
	_ = conn.Close()
	_ = st.Close()
}
