package transport

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// Stream is a bidirectional stream carrying protocol frames: a front-end's
// connection to its daemon's socket, or an IVNP stream from a peer.
//
// Its frames may be sent from several goroutines at once: each is packed
// and written whole before the next, so a frame never interleaves with
// another and frames packed as one stream go out in the order packed.
type Stream struct {
	io.ReadWriteCloser
	// wmu is held while a frame is packed and written. Close never takes
	// it: closing the connection is what unblocks a write stuck on it.
	wmu        sync.Mutex
	mu         sync.Mutex // guards closed and packer
	closed     bool
	pack       bool             // frames that compress well go compressed
	packer     *protocol.Packer // frames go packed as one stream, once asked
	hailed     atomic.Bool      // a hello was sent whose welcome is not read yet
	closeOnce  sync.Once
	closeErr   error
	peekMu     sync.Mutex
	peeked     bool
	peekByte   byte
	peekClosed bool
}

// NewStream carries frames over rw.
func NewStream(rw io.ReadWriteCloser) *Stream { return &Stream{ReadWriteCloser: rw} }

// Read drains any unread peek byte before reading from the underlying stream.
func (s *Stream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s.peekMu.Lock()
	if s.peeked && !s.peekClosed {
		p[0] = s.peekByte
		s.peeked = false
		s.peekMu.Unlock()
		return 1, nil
	}
	s.peekMu.Unlock()
	return s.ReadWriteCloser.Read(p)
}

// PushBackByte pushes a single peeked byte back so the next Read consumes it first.
func (s *Stream) PushBackByte(b byte) error {
	s.peekMu.Lock()
	defer s.peekMu.Unlock()
	if s.peekClosed {
		return io.ErrClosedPipe
	}
	if s.peeked {
		return errors.New("transport: peek buffer already full")
	}
	s.peekByte = b
	s.peeked = true
	return nil
}

// Packs reports whether the stream's frames go compressed: whether it is
// between daemons.
func (s *Stream) Packs() bool { return s.pack }

// NewPeerStream carries frames over rw, a stream between daemons, where
// the frames worth it go compressed. A front-end's socket is not worth
// it: its frames never leave the machine.
func NewPeerStream(rw io.ReadWriteCloser) *Stream { return &Stream{ReadWriteCloser: rw, pack: true} }

// PackStream packs the frames sent from here on as one zstd stream, as
// the daemon at the other end asked: see protocol.Packer. Only a stream
// between daemons packs.
func (s *Stream) PackStream() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pack && !s.closed && s.packer == nil {
		s.packer = protocol.NewPacker()
	}
}

func (s *Stream) closeCodecs() error {
	s.peekMu.Lock()
	s.peeked = false
	s.peekClosed = true
	s.peekMu.Unlock()
	s.mu.Lock()
	s.closed = true
	p := s.packer
	s.packer = nil
	s.mu.Unlock()
	if p != nil {
		return p.Close()
	}
	return nil
}

func unwrapRW(rw io.ReadWriteCloser) io.ReadWriteCloser {
	for {
		u, ok := rw.(interface{ unwrap() io.ReadWriteCloser })
		if !ok {
			return rw
		}
		rw = u.unwrap()
	}
}

func stopRWWatch(rw io.ReadWriteCloser) {
	for rw != nil {
		if w, ok := rw.(interface{ stopWatch() }); ok {
			w.stopWatch()
		}
		u, ok := rw.(interface{ unwrap() io.ReadWriteCloser })
		if !ok {
			return
		}
		rw = u.unwrap()
	}
}

// Close closes any stream packer, unblocks concurrent readers where CloseRead
// is supported, and closes the underlying stream. Safe to call repeatedly.
func (s *Stream) Close() error {
	s.closeOnce.Do(func() {
		packErr := s.closeCodecs()
		if r, ok := unwrapRW(s.ReadWriteCloser).(interface{ CloseRead() error }); ok {
			_ = r.CloseRead()
		}
		rwErr := s.ReadWriteCloser.Close()
		switch {
		case packErr == nil:
			s.closeErr = rwErr
		case rwErr == nil:
			s.closeErr = packErr
		default:
			s.closeErr = errors.Join(rwErr, packErr)
		}
	})
	return s.closeErr
}

// Hangup stops reading the stream as well as writing it, so a reader
// blocked on it returns at once.
func (s *Stream) Hangup() error {
	switch rw := unwrapRW(s.ReadWriteCloser).(type) {
	case interface{ Reset() error }:
		s.closeOnce.Do(func() {
			packErr := s.closeCodecs()
			stopRWWatch(s.ReadWriteCloser)
			rwErr := rw.Reset()
			switch {
			case packErr == nil:
				s.closeErr = rwErr
			case rwErr == nil:
				s.closeErr = packErr
			default:
				s.closeErr = errors.Join(rwErr, packErr)
			}
		})
		return s.closeErr
	case interface{ CloseRead() error }:
		_ = rw.CloseRead()
	}
	return s.Close()
}

// Send writes one frame: msg as a message of type t.
func (s *Stream) Send(t protocol.Type, id string, msg proto.Message) error {
	env, err := protocol.Encode(t, id, msg)
	if err != nil {
		return err
	}
	return s.send(env)
}

// SendWithin writes one frame like Send, stamping within (> 0) as the
// envelope's within_ms deadline budget before writing under the stream's write
// lock and stream packer.
func (s *Stream) SendWithin(t protocol.Type, id string, within time.Duration, msg proto.Message) error {
	env, err := protocol.Encode(t, id, msg)
	if err != nil {
		return err
	}
	if within > 0 {
		env.WithinMs = uint32(min(max(within.Milliseconds(), 1), math.MaxUint32))
	}
	return s.send(env)
}

// send writes env as one frame, under wmu: a packed stream's encoder moves
// on with each frame it packs, so the frames must reach the wire in the
// order they were packed, which two sends racing between packing and
// writing would not keep.
func (s *Stream) send(env *protocol.Envelope) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.mu.Lock()
	p, closed := s.packer, s.closed
	s.mu.Unlock()
	if closed {
		// Not written plain in place of packed: the packer is gone.
		return net.ErrClosed
	}
	if p != nil {
		return protocol.WriteStreamed(s, env, p)
	}
	return protocol.WriteFrame(s, env, s.pack)
}

// Recv reads one frame, after the welcome to a hail.
func (s *Stream) Recv() (*protocol.Envelope, error) {
	if _, err := s.Welcomed(); err != nil {
		return nil, err
	}
	return protocol.ReadFrame(s)
}

// Hail sends hello without waiting for its welcome, so a request can
// follow it at once, saving a round trip on a stream across the mesh.
// The welcome is read before the first reply, or by Welcomed.
func (s *Stream) Hail(hello *protocol.Hello) error {
	// Marked before the hello goes out, so a reader can never take the
	// welcome for the reply to a request.
	s.hailed.Store(true)
	if err := s.Send(protocol.TypeHello, "", hello); err != nil {
		s.hailed.Store(false)
		return err
	}
	return nil
}

// Welcomed reads the welcome to a hail, if it is still to be read, and
// returns the node it names. A stream whose bytes are copied without
// reading frames reads it first.
func (s *Stream) Welcomed() (*protocol.Node, error) {
	if !s.hailed.Swap(false) {
		return nil, nil
	}
	env, err := protocol.ReadFrame(s)
	if err != nil {
		return nil, err
	}
	welcome, err := Reply[*protocol.Welcome](env)
	if err != nil {
		return nil, err
	}
	if welcome.GetNode() == nil {
		return nil, errors.New("transport: a welcome without its node")
	}
	return welcome.GetNode(), nil
}

// Call sends req as a message of type t and returns the reply's message as
// R, failing on an Error.
func Call[R proto.Message](s *Stream, t protocol.Type, req proto.Message) (R, error) {
	var zero R
	if err := s.Send(t, "", req); err != nil {
		return zero, err
	}
	env, err := s.Recv()
	if err != nil {
		return zero, err
	}
	return Reply[R](env)
}

// CallContext is Call keeping to ctx: its end, by its deadline or its
// cancel, closes s and fails the call with ctx's error. Once the reply
// comes s is left open, for what may follow it on s.
//
// Not a read deadline, which would race ctx's own timer and report the
// timeout as some other error.
func CallContext[R proto.Message](ctx context.Context, s *Stream, t protocol.Type, req proto.Message) (R, error) {
	return call[R](ctx, s, t, req, false)
}

// Ask is CallContext for a request whose reply ends s's use: it tells the
// node answering how long it is waited for (protocol.Envelope's
// within_ms), so a daemon passing it on waits no longer either.
func Ask[R proto.Message](ctx context.Context, s *Stream, t protocol.Type, req proto.Message) (R, error) {
	return call[R](ctx, s, t, req, true)
}

func call[R proto.Message](ctx context.Context, s *Stream, t protocol.Type, req proto.Message, whole bool) (R, error) {
	var zero R
	env, err := protocol.Encode(t, "", req)
	if err != nil {
		return zero, err
	}
	if deadline, ok := ctx.Deadline(); whole && ok {
		env.WithinMs = uint32(min(max(time.Until(deadline).Milliseconds(), 1), math.MaxUint32))
	}
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	reply, err := func() (R, error) {
		if err := s.send(env); err != nil {
			return zero, err
		}
		env, err := s.Recv()
		if err != nil {
			return zero, err
		}
		return Reply[R](env)
	}()
	if !stop() {
		return zero, ctx.Err() // ctx ended, and closed s, first
	}
	return reply, err
}

// Within is the time a request's asker waits for its reply, as within_ms
// says; 0 for no bound.
func Within(env *protocol.Envelope) time.Duration {
	return time.Duration(env.GetWithinMs()) * time.Millisecond
}

// Reply is the message env carries as R, or the Error it carries.
func Reply[R proto.Message](env *protocol.Envelope) (R, error) {
	var zero R
	if e := env.GetError(); e != nil {
		// A CodedError, its code "" for none, so a caller tells the
		// daemon's answer from a request failing on the way.
		return zero, &protocol.CodedError{Code: e.GetCode(), Message: "remote: " + e.GetMessage(), Args: e.GetArgs()}
	}
	return protocol.Body[R](env)
}

// SetReadDeadline bounds the next reads, where the stream can be bounded,
// as sockets and IVNP streams can.
func (s *Stream) SetReadDeadline(t time.Time) error {
	if rw, ok := s.ReadWriteCloser.(interface{ SetReadDeadline(time.Time) error }); ok {
		return rw.SetReadDeadline(t)
	}
	return errors.ErrUnsupported
}
