package mux

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func pipePair(t *testing.T, clientCfg, serverCfg Config) (client, server *Session) {
	t.Helper()
	c, s := net.Pipe()
	client = NewConn(c, false, clientCfg)
	server = NewConn(s, true, serverCfg)
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	return client, server
}

func TestZeroRTTEchoManyStreams(t *testing.T) {
	t.Parallel()
	client, server := pipePair(t, Config{}, Config{})

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	// Echo server accepts streams concurrently.
	go func() {
		for {
			st, err := server.Accept(ctx)
			if err != nil {
				return
			}
			go func(s *Stream) {
				defer s.Close()
				_, _ = io.Copy(s, s)
			}(st)
		}
	}()

	// Open 64 concurrent streams (well beyond IVNP's 32-stream peer cap) and
	// transfer payloads exceeding the 256 KiB per-stream receive window so
	// OpWindow updates exercise concurrently across all streams.
	const numStreams = 64
	payload := bytes.Repeat([]byte("mako-mux-0rtt-payload-0123456789\n"), 12000) // ~396 KiB
	var wg sync.WaitGroup
	errs := make(chan error, numStreams)
	for i := range numStreams {
		wg.Go(func() {
			st, err := client.Open(ctx)
			if err != nil {
				errs <- err
				return
			}
			defer st.Close()
			want := payload
			if i%3 != 0 {
				want = payload[:1024*(i%17+1)]
			}
			werrCh := make(chan error, 1)
			go func() {
				_, werr := st.Write(want)
				if werr == nil {
					werr = st.CloseWrite()
				}
				werrCh <- werr
			}()
			got, rerr := io.ReadAll(st)
			werr := <-werrCh
			if werr != nil {
				errs <- werr
				return
			}
			if rerr != nil {
				errs <- rerr
				return
			}
			if !bytes.Equal(got, want) {
				errs <- io.ErrUnexpectedEOF
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("stream error: %v", err)
	}

	// Verify all streams are cleaned up from both session tables once closed.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if client.NumStreams() == 0 && server.NumStreams() == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("leaked streams: client=%d server=%d", client.NumStreams(), server.NumStreams())
}

// TestGracefulClosePreservesBufferedReply verifies that writing an RPC reply
// and immediately calling defer Close() never truncates the reply on the peer.
func TestGracefulClosePreservesBufferedReply(t *testing.T) {
	t.Parallel()
	client, server := pipePair(t, Config{}, Config{})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	const rounds = 200
	replyBody := bytes.Repeat([]byte("ok-reply-"), 400) // 3.6 KiB

	go func() {
		for {
			st, err := server.Accept(ctx)
			if err != nil {
				return
			}
			go func(s *Stream) {
				defer s.Close()
				var req [4]byte
				if _, err := io.ReadFull(s, req[:]); err != nil {
					return
				}
				_, _ = s.Write(replyBody)
				// Immediate defer s.Close() without waiting for client to read.
			}(st)
		}
	}()

	for i := range rounds {
		st, err := client.Open(ctx)
		if err != nil {
			t.Fatalf("round %d open: %v", i, err)
		}
		if _, err := st.Write([]byte("ping")); err != nil {
			t.Fatalf("round %d write: %v", i, err)
		}
		got, err := io.ReadAll(st)
		_ = st.Close()
		if err != nil {
			t.Fatalf("round %d read: %v", i, err)
		}
		if !bytes.Equal(got, replyBody) {
			t.Fatalf("round %d got %d bytes, want %d", i, len(got), len(replyBody))
		}
	}
}

// TestFairSchedulingPreventsStarvation verifies that a heavy bulk stream cannot
// starve interactive control/RPC streams sharing the same mux session.
func TestFairSchedulingPreventsStarvation(t *testing.T) {
	t.Parallel()
	// Slow-ish pipe simulated by wrapping writer with a brief per-chunk delay
	// would make timing flaky; instead use real net.Pipe with back-to-back bulk
	// flood and assert small interactive streams complete promptly while bulk
	// is actively flooding.
	client, server := pipePair(t, Config{FairQuantum: 4 * 1024}, Config{FairQuantum: 4 * 1024})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var bulkRead atomic.Int64
	go func() {
		for {
			st, err := server.Accept(ctx)
			if err != nil {
				return
			}
			go func(s *Stream) {
				defer s.Close()
				var tag [1]byte
				if _, err := io.ReadFull(s, tag[:]); err != nil {
					return
				}
				if tag[0] == 'B' {
					buf := make([]byte, 32*1024)
					for {
						n, err := s.Read(buf)
						if n > 0 {
							bulkRead.Add(int64(n))
						}
						if err != nil {
							return
						}
					}
				}
				// Interactive echo: read 16 bytes, write 16 bytes back.
				var buf [16]byte
				if _, err := io.ReadFull(s, buf[:]); err != nil {
					return
				}
				_, _ = s.Write(buf[:])
			}(st)
		}
	}()

	// Launch 2 heavy bulk writers flooding continuously.
	bulkCtx, stopBulk := context.WithCancel(ctx)
	var bulkWG sync.WaitGroup
	chunk := bytes.Repeat([]byte("X"), 32*1024)
	for range 2 {
		bulkWG.Go(func() {
			st, err := client.Open(bulkCtx)
			if err != nil {
				return
			}
			defer st.Close()
			_, _ = st.Write([]byte{'B'})
			for bulkCtx.Err() == nil {
				if _, err := st.Write(chunk); err != nil {
					return
				}
			}
		})
	}

	// Wait until bulk traffic is flowing.
	deadline := time.Now().Add(3 * time.Second)
	for bulkRead.Load() < 64*1024 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if bulkRead.Load() == 0 {
		t.Fatal("bulk traffic did not start")
	}

	// Run 30 interactive RPCs while bulk is flooding; each must finish fast.
	want := []byte("0123456789abcdef")
	for i := range 30 {
		st, err := client.Open(ctx)
		if err != nil {
			t.Fatalf("interactive %d open: %v", i, err)
		}
		if _, err := st.Write(append([]byte{'I'}, want...)); err != nil {
			t.Fatalf("interactive %d write: %v", i, err)
		}
		var got [16]byte
		_ = st.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.ReadFull(st, got[:]); err != nil {
			t.Fatalf("interactive %d starved under bulk load: %v", i, err)
		}
		_ = st.Close()
		if !bytes.Equal(got[:], want) {
			t.Fatalf("interactive %d mismatch: %q", i, got)
		}
	}

	stopBulk()
	bulkWG.Wait()
}

func TestAbortiveResetPropagatesErrStreamReset(t *testing.T) {
	t.Parallel()
	client, server := pipePair(t, Config{}, Config{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	serverGot := make(chan *Stream, 1)
	go func() {
		st, err := server.Accept(ctx)
		if err == nil {
			serverGot <- st
		}
	}()

	cs, err := client.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ss := <-serverGot
	if _, err := cs.Write([]byte("before-reset")); err != nil {
		t.Fatal(err)
	}
	if err := cs.Reset(); err != nil {
		t.Fatal(err)
	}

	// Peer must observe ErrStreamReset (not clean EOF) and sibling stream must stay healthy.
	_ = ss.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 64)
	for {
		_, err := ss.Read(buf)
		if errors.Is(err, ErrStreamReset) {
			break
		}
		if err != nil {
			t.Fatalf("server read after client Reset = %v, want ErrStreamReset", err)
		}
	}

	// Session Reset cascades ErrStreamReset to live streams.
	go func() {
		st, err := server.Accept(ctx)
		if err == nil {
			serverGot <- st
		}
	}()
	cs2, err := client.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ss2 := <-serverGot
	defer ss2.Close()

	_ = client.Reset()
	if _, err := cs2.Read(buf); !errors.Is(err, ErrStreamReset) {
		t.Fatalf("local read after session Reset = %v, want ErrStreamReset", err)
	}
}

func TestWindowViolationIsolatesSingleStream(t *testing.T) {
	t.Parallel()
	c, s := net.Pipe()
	server := NewConn(s, true, Config{InitialWindow: 4096, MaxPayload: 2048, AutoOpenOK: true})
	t.Cleanup(func() {
		_ = c.Close()
		_ = server.Close()
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Accept stream 1 without reading from it (so its 4 KiB window never refills).
	s1Ch := make(chan *Stream, 1)
	go func() {
		st, err := server.Accept(ctx)
		if err == nil {
			s1Ch <- st
		}
	}()

	if err := WriteFrame(c, OpOpen, 1, 0, nil); err != nil {
		t.Fatal(err)
	}
	s1 := <-s1Ch
	defer s1.Close()

	// Send 3 * 2048 = 6144 > 4096 bytes on stream 1.
	chunk := make([]byte, 2048)
	for range 3 {
		if err := WriteFrame(c, OpData, 1, uint32(len(chunk)), chunk); err != nil {
			t.Fatal(err)
		}
	}

	// Read frames until we see OpClose for stream 1.
	for {
		op, id, _, _, err := ReadFrame(c, 2048)
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		if id == 1 && op == OpClose {
			break
		}
	}

	// Stream 2 must still work cleanly on the same session.
	s2Ch := make(chan *Stream, 1)
	go func() {
		st, err := server.Accept(ctx)
		if err == nil {
			s2Ch <- st
		}
	}()
	if err := WriteFrame(c, OpOpen, 2, 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(c, OpData, 2, 5, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(c, OpEOF, 2, 0, nil); err != nil {
		t.Fatal(err)
	}
	s2 := <-s2Ch
	defer s2.Close()
	got, err := io.ReadAll(s2)
	if err != nil || string(got) != "hello" {
		t.Fatalf("stream 2 got %q, %v; want hello", got, err)
	}
}

func TestDeadlinesAndRequireOpenOKReject(t *testing.T) {
	t.Parallel()
	client, server := pipePair(t, Config{RequireOpenOK: true}, Config{AutoOpenOK: false})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Reject first open with an error message.
	go func() {
		st, err := server.Accept(ctx)
		if err == nil {
			st.RejectOpen(errors.New("dial unix failed"))
		}
		st2, err := server.Accept(ctx)
		if err == nil {
			st2.AcceptOpen()
			// Leave st2 open without writing so client ReadDeadline fires.
			<-ctx.Done()
			_ = st2.Close()
		}
	}()

	if _, err := client.Open(ctx); err == nil || err.Error() != "dial unix failed" {
		t.Fatalf("rejected open err = %v, want 'dial unix failed'", err)
	}

	st, err := client.Open(ctx)
	if err != nil {
		t.Fatalf("accepted open err = %v", err)
	}
	defer st.Close()

	_ = st.SetReadDeadline(time.Now().Add(40 * time.Millisecond))
	var buf [8]byte
	_, err = st.Read(buf[:])
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("read deadline err = %v, want timeout", err)
	}
}

func TestMaxStreamsEnforced(t *testing.T) {
	t.Parallel()
	client, server := pipePair(t, Config{MaxStreams: 4}, Config{MaxStreams: 4})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	go func() {
		for {
			st, err := server.Accept(ctx)
			if err != nil {
				return
			}
			_ = st
		}
	}()

	var opened []*Stream
	for range 4 {
		st, err := client.Open(ctx)
		if err != nil {
			t.Fatalf("open within limit failed: %v", err)
		}
		opened = append(opened, st)
	}
	if _, err := client.Open(ctx); !errors.Is(err, ErrTooMany) {
		t.Fatalf("5th open err = %v, want ErrTooMany", err)
	}
	for _, st := range opened {
		_ = st.Reset()
	}
	// After reset, opening succeeds again.
	st, err := client.Open(ctx)
	if err != nil {
		t.Fatalf("open after reset failed: %v", err)
	}
	_ = st.Close()
}

func FuzzReadFrameAndSessionInput(f *testing.F) {
	f.Add([]byte{OpOpen, 0, 0, 0, 1, 0, 0, 0, 0})
	f.Add([]byte{OpData, 0, 0, 0, 1, 0, 0, 0, 3, 'a', 'b', 'c'})
	f.Add([]byte{OpWindow, 0, 0, 0, 1, 0, 0, 1, 0})
	f.Add([]byte{OpClose, 0, 0, 0, 1, 0, 0, 0, 1})
	f.Add([]byte{99, 0, 0, 0, 1, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, raw []byte) {
		// 1. ReadFrame never panics and enforces MaxPayload.
		r := bytes.NewReader(raw)
		for {
			op, _, arg, payload, err := ReadFrame(r, 1024)
			if err != nil {
				break
			}
			if (op == OpData || op == OpErr) && len(payload) != int(arg) {
				t.Fatalf("payload len %d != arg %d", len(payload), arg)
			}
		}
		// 2. Feeding arbitrary bytes into a Session readLoop terminates cleanly
		// without panicking or hanging.
		inR := bytes.NewReader(raw)
		sess := New(inR, io.NopCloser(inR), io.Discard, nil, true, Config{
			InitialWindow: 512,
			MaxPayload:    256,
			MaxStreams:    8,
		})
		select {
		case <-sess.Done():
		case <-time.After(2 * time.Second):
			_ = sess.Close()
			t.Fatal("session did not terminate on finite input")
		}
	})
}
