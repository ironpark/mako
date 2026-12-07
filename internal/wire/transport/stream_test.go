package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// answer reads one request on s and answers it with nodes, handing back
// the request as read.
func answer(t *testing.T, s *Stream) <-chan *protocol.Envelope {
	got := make(chan *protocol.Envelope, 1)
	go func() {
		env, err := protocol.ReadFrame(s)
		if err != nil {
			close(got)
			return
		}
		got <- env
		_ = s.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{})
	}()
	return got
}

// Ask tells the node answering how long it is waited for; CallContext,
// whose stream goes on past the reply, does not.
func TestAskTellsItsBound(t *testing.T) {
	for _, whole := range []bool{true, false} {
		a, b := net.Pipe()
		asker, answerer := NewStream(a), NewStream(b)
		got := answer(t, answerer)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		var err error
		if whole {
			_, err = Ask[*protocol.Nodes](ctx, asker, protocol.TypeListNodes, nil)
		} else {
			_, err = CallContext[*protocol.Nodes](ctx, asker, protocol.TypeListNodes, nil)
		}
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		within := Within(<-got)
		if whole && (within <= 4*time.Second || within > 5*time.Second) || !whole && within != 0 {
			t.Fatalf("whole=%v: told %v", whole, within)
		}
		a.Close()
		b.Close()
	}
}

// A call keeps to its context, failing with its error and closing the
// stream; one answered in time leaves the stream open.
func TestACallKeepsToItsContext(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	go func() { _, _ = protocol.ReadFrame(NewStream(b)) }() // and never answers
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := CallContext[*protocol.Nodes](ctx, NewStream(a), protocol.TypeListNodes, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a call past its deadline: %v", err)
	}
	if _, err := a.Write([]byte{0}); err == nil {
		t.Fatal("the stream was left open")
	}

	a, b = net.Pipe()
	defer a.Close()
	defer b.Close()
	answer(t, NewStream(b))
	ctx, cancel = context.WithCancel(context.Background())
	s := NewStream(a)
	if _, err := CallContext[*protocol.Nodes](ctx, s, protocol.TypeListNodes, nil); err != nil {
		t.Fatal(err)
	}
	cancel() // after the reply: the stream is the caller's now
	go func() { _, _ = b.Read(make([]byte, 1)) }()
	if _, err := a.Write([]byte{0}); err != nil {
		t.Fatalf("the stream was closed after its reply: %v", err)
	}
}

type halfCloseMock struct {
	r          *io.PipeReader
	w          *io.PipeWriter
	closeReads atomic.Int32
	closes     atomic.Int32
}

func (m *halfCloseMock) Read(p []byte) (int, error)  { return m.r.Read(p) }
func (m *halfCloseMock) Write(p []byte) (int, error) { return m.w.Write(p) }
func (m *halfCloseMock) CloseRead() error {
	m.closeReads.Add(1)
	return m.r.Close()
}
func (m *halfCloseMock) Close() error {
	m.closes.Add(1)
	// Deliberately only closes the write half (like an IVNP p2p.Stream)
	// so Read only unblocks if Stream.Close() calls CloseRead().
	return m.w.Close()
}

type resetOnlyMock struct {
	r      *io.PipeReader
	w      *io.PipeWriter
	resets atomic.Int32
}

func (m *resetOnlyMock) Read(p []byte) (int, error)  { return m.r.Read(p) }
func (m *resetOnlyMock) Write(p []byte) (int, error) { return m.w.Write(p) }
func (m *resetOnlyMock) Reset() error {
	m.resets.Add(1)
	_ = m.r.Close()
	return m.w.Close()
}
func (m *resetOnlyMock) Close() error {
	_ = m.r.Close()
	return m.w.Close()
}

func TestStreamCloseUnblocksRecvAndClosesPacker(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	pr2, pw2 := io.Pipe()
	defer pr2.Close()

	mock := &halfCloseMock{r: pr, w: pw2}
	s := NewPeerStream(mock)
	s.PackStream()

	recvErr := make(chan error, 1)
	go func() {
		_, err := s.Recv()
		recvErr <- err
	}()

	// Drain write pipe so Send succeeds while Recv is blocked.
	go func() { _, _ = io.Copy(io.Discard, pr2) }()
	if err := s.Send(protocol.TypeOutput, "", &protocol.Output{SessionId: "s", Data: []byte("hi")}); err != nil {
		t.Fatalf("Send before Close: %v", err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("first Stream.Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Stream.Close: %v", err)
	}

	select {
	case err := <-recvErr:
		if err == nil {
			t.Fatal("expected Recv to fail after Stream.Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Recv stayed blocked after Stream.Close")
	}

	if mock.closeReads.Load() != 1 || mock.closes.Load() != 1 {
		t.Fatalf("CloseRead=%d Close=%d, want 1, 1", mock.closeReads.Load(), mock.closes.Load())
	}
	if err := s.Send(protocol.TypeOutput, "", &protocol.Output{SessionId: "s", Data: []byte("after")}); err == nil {
		t.Fatal("expected Send after Stream.Close to fail")
	}
}

func TestStreamHangupResetClosesPacker(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	pr2, pw2 := io.Pipe()
	defer pr2.Close()

	mock := &resetOnlyMock{r: pr, w: pw2}
	s := NewPeerStream(mock)
	s.PackStream()

	s.mu.Lock()
	packer := s.packer
	s.mu.Unlock()
	if packer == nil {
		t.Fatal("expected packer to be initialized")
	}

	if err := s.Hangup(); err != nil {
		t.Fatalf("Hangup: %v", err)
	}
	if mock.resets.Load() != 1 {
		t.Fatalf("Reset called %d times, want 1", mock.resets.Load())
	}
	// Sending after Hangup must fail because packer and stream were closed.
	if err := s.Send(protocol.TypeOutput, "", &protocol.Output{SessionId: "s", Data: []byte("after")}); err == nil {
		t.Fatal("expected Send after Hangup to fail")
	}
}

func TestStreamConcurrentSendCloseRace(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	go func() { _, _ = io.Copy(io.Discard, b) }()

	s := NewPeerStream(a)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		s.PackStream()
	}()
	go func() {
		defer wg.Done()
		for range 20 {
			_ = s.Send(protocol.TypeOutput, "", &protocol.Output{SessionId: "s", Data: []byte("payload")})
		}
	}()
	go func() {
		defer wg.Done()
		time.Sleep(time.Millisecond)
		_ = s.Close()
	}()
	wg.Wait()
}

// packedReceiver reads what a packing stream wrote to b as a front-end
// does, unpacking each frame, and hands back the envelopes in the order
// they came; the channel closes when b ends or a frame fails to unpack,
// whose error is then sent on errc. b is closed then, so the writes of a
// sender to it fail rather than wait.
func packedReceiver(b net.Conn) (<-chan *protocol.Envelope, <-chan error) {
	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	go func() {
		err := protocol.UnpackFrames(pw, b)
		b.Close()
		pw.CloseWithError(err)
	}()
	got := make(chan *protocol.Envelope, 64)
	go func() {
		defer close(got)
		for {
			env, err := protocol.ReadFrame(pr)
			if err != nil {
				if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
					errc <- err
				}
				return
			}
			got <- env
		}
	}()
	return got, errc
}

// Frames sent at once from many goroutines on a stream packed as one zstd
// stream all reach the client whole, each goroutine's in the order it sent
// them: the frames go out in the order the encoder packed them.
func TestConcurrentPackedSendsReachTheClientWhole(t *testing.T) {
	const senders, each = 8, 200
	a, b := net.Pipe()
	defer b.Close()
	s := NewPeerStream(a)
	s.PackStream()
	got, errc := packedReceiver(b)

	var wg sync.WaitGroup
	for g := range senders {
		wg.Go(func() {
			for i := range each {
				// Alike enough that each piece refers back to those before.
				data := fmt.Appendf(nil, "%d:%d %s", g, i, strings.Repeat("spinner redrawn ", 8+i%16))
				if err := s.Send(protocol.TypeOutput, "", &protocol.Output{SessionId: fmt.Sprint(g), Data: data}); err != nil {
					t.Errorf("send %d:%d: %v", g, i, err)
					return
				}
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); s.Close(); close(done) }()

	next := make([]int, senders)
	n := 0
	for env := range got {
		out := env.GetOutput()
		var g, i int
		if _, err := fmt.Sscanf(string(out.GetData()), "%d:%d", &g, &i); err != nil {
			t.Fatalf("frame %d came garbled: %q", n, out.GetData())
		}
		want := fmt.Appendf(nil, "%d:%d %s", g, i, strings.Repeat("spinner redrawn ", 8+i%16))
		if out.GetSessionId() != fmt.Sprint(g) || string(out.GetData()) != string(want) {
			t.Fatalf("frame %d came garbled: %q", n, out.GetData())
		}
		if i != next[g] {
			t.Fatalf("sender %d: frame %d came where %d was due", g, i, next[g])
		}
		next[g]++
		n++
	}
	<-done
	select {
	case err := <-errc:
		t.Fatalf("after %d frames: %v", n, err)
	default:
	}
	if n != senders*each {
		t.Fatalf("%d frames came of %d", n, senders*each)
	}
}

// Closing a packing stream while sends are under way, some of them stuck
// on a write nobody reads, returns at once and fails those sends; what
// was written before the close unpacks whole.
func TestClosingAPackedStreamUnderConcurrentSends(t *testing.T) {
	for range 20 {
		a, b := net.Pipe()
		s := NewPeerStream(a)
		s.PackStream()
		got, errc := packedReceiver(b)
		// Read a few frames, then stop reading, so the sends block.
		var read sync.WaitGroup
		read.Go(func() {
			for range 5 {
				if _, ok := <-got; !ok {
					return
				}
			}
		})

		var wg sync.WaitGroup
		for g := range 4 {
			wg.Go(func() {
				for i := 0; ; i++ {
					data := fmt.Appendf(nil, "%d:%d %s", g, i, strings.Repeat("x", 64))
					if s.Send(protocol.TypeOutput, "", &protocol.Output{SessionId: "s", Data: data}) != nil {
						return
					}
				}
			})
		}
		read.Wait()
		// Until nothing is read any more, and a send is stuck on its write.
		for len(got) < cap(got) {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		closed := make(chan error, 1)
		go func() { closed <- s.Close() }()
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Fatal("Close waited for a stuck write")
		}
		sent := make(chan struct{})
		go func() { wg.Wait(); close(sent) }()
		select {
		case <-sent:
		case <-time.After(2 * time.Second):
			t.Fatal("sends stayed stuck after Close")
		}
		b.Close()
		for range got {
		}
		select {
		case err := <-errc:
			// A frame cut off by the close is no fault; one garbled is.
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("a frame written before the close: %v", err)
			}
		default:
		}
		if err := s.Send(protocol.TypeOutput, "", &protocol.Output{SessionId: "s"}); err == nil {
			t.Fatal("a send after Close succeeded")
		}
	}
}
