package transport

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

type resettableRWC struct {
	closes atomic.Int32
	resets atomic.Int32
}

func (r *resettableRWC) Read(p []byte) (int, error)  { return 0, io.EOF }
func (r *resettableRWC) Write(p []byte) (int, error) { return len(p), nil }
func (r *resettableRWC) Close() error                { r.closes.Add(1); return nil }
func (r *resettableRWC) Reset() error                { r.resets.Add(1); return nil }

func TestCloseWithPreservesGracefulCloseVsHangupReset(t *testing.T) {
	// 1. Stream.Close() on CloseWith-wrapped resettable stream must call Close(), NOT Reset().
	ctx1, cancel1 := context.WithCancel(context.Background())
	rw1 := &resettableRWC{}
	s1 := NewStream(rw1)
	CloseWith(s1, ctx1)
	if err := s1.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	cancel1()
	if rw1.closes.Load() != 1 || rw1.resets.Load() != 0 {
		t.Fatalf("after Close: closes=%d resets=%d, want 1, 0", rw1.closes.Load(), rw1.resets.Load())
	}

	// 2. Stream.Hangup() on CloseWith-wrapped resettable stream must call Reset() ONCE, NOT Close().
	ctx2, cancel2 := context.WithCancel(context.Background())
	rw2 := &resettableRWC{}
	s2 := NewStream(rw2)
	CloseWith(s2, ctx2)
	if err := s2.Hangup(); err != nil {
		t.Fatalf("Hangup: %v", err)
	}
	cancel2() // watch must have been stopped by Hangup
	if rw2.resets.Load() != 1 || rw2.closes.Load() != 0 {
		t.Fatalf("after Hangup: resets=%d closes=%d, want 1, 0", rw2.resets.Load(), rw2.closes.Load())
	}

	// 3. Cancelling CloseWith ctx on an open resettable stream must invoke Reset().
	ctx3, cancel3 := context.WithCancel(context.Background())
	rw3 := &resettableRWC{}
	s3 := NewStream(rw3)
	CloseWith(s3, ctx3)
	cancel3()
	deadline := time.Now().Add(time.Second)
	for rw3.resets.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if rw3.resets.Load() != 1 {
		t.Fatalf("after ctx cancel: resets=%d, want 1", rw3.resets.Load())
	}
}

func TestStreamPushBackByteAndClosedGuard(t *testing.T) {
	rw := &resettableRWC{}
	s := NewStream(rw)
	if err := s.PushBackByte('x'); err != nil {
		t.Fatalf("first PushBackByte: %v", err)
	}
	if err := s.PushBackByte('y'); err == nil {
		t.Fatal("expected error on second PushBackByte when buffer full")
	}
	var buf [1]byte
	n, err := s.Read(buf[:])
	if err != nil || n != 1 || buf[0] != 'x' {
		t.Fatalf("Read = (%d, %v, %q), want (1, nil, 'x')", n, err, buf[0])
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.PushBackByte('z'); err == nil {
		t.Fatal("expected error on PushBackByte after Close")
	}
}

func TestCloseWith_AlreadyCanceledRaceAndReset(t *testing.T) {
	for range 64 {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		rw := &resettableRWC{}
		s := NewPeerStream(rw)
		s.PackStream()

		var (
			beforeCount atomic.Int32
			afterCount  atomic.Int32
			wg          sync.WaitGroup
		)
		OnClose(s, func() { beforeCount.Add(1) })

		wg.Add(4)
		go func() {
			defer wg.Done()
			CloseWith(s, ctx)
		}()
		go func() {
			defer wg.Done()
			OnClose(s, func() { afterCount.Add(1) })
		}()
		go func() {
			defer wg.Done()
			var buf [8]byte
			_, _ = s.Read(buf[:])
			_ = s.SetReadDeadline(time.Now().Add(time.Millisecond))
		}()
		go func() {
			defer wg.Done()
			_ = s.Send(protocol.TypeOutput, "", &protocol.Output{SessionId: "s", Data: []byte("hi")})
		}()
		wg.Wait()

		// Wait briefly for the already-canceled AfterFunc goroutine to finish Hangup.
		deadline := time.Now().Add(2 * time.Second)
		for (rw.resets.Load() == 0 || beforeCount.Load() == 0 || afterCount.Load() == 0) && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if rw.resets.Load() != 1 || rw.closes.Load() != 0 {
			t.Fatalf("after already-canceled CloseWith: resets=%d closes=%d, want 1, 0", rw.resets.Load(), rw.closes.Load())
		}
		if beforeCount.Load() != 1 || afterCount.Load() != 1 {
			t.Fatalf("OnClose counts: before=%d after=%d, want 1, 1", beforeCount.Load(), afterCount.Load())
		}
		// Subsequent Close must be a no-op and Send must fail because codecs closed.
		_ = s.Close()
		if rw.resets.Load() != 1 || rw.closes.Load() != 0 {
			t.Fatalf("after subsequent Close: resets=%d closes=%d, want 1, 0", rw.resets.Load(), rw.closes.Load())
		}
		if err := s.Send(protocol.TypeOutput, "", &protocol.Output{SessionId: "s", Data: []byte("after")}); err == nil {
			t.Fatal("expected Send after CloseWith Hangup to fail")
		}
		// Registering OnClose on an already-closed stream invokes the hook immediately once.
		var lateCount atomic.Int32
		OnClose(s, func() { lateCount.Add(1) })
		if lateCount.Load() != 1 {
			t.Fatalf("late OnClose count = %d, want 1", lateCount.Load())
		}
	}
}

func TestStreamOnCloseReentrantCloseAndHangupNoDeadlock(t *testing.T) {
	for _, abortive := range []bool{false, true} {
		rw := &resettableRWC{}
		s := NewPeerStream(rw)
		s.PackStream()

		var hookRuns atomic.Int32
		OnClose(s, func() {
			hookRuns.Add(1)
			_ = s.Close()
			_ = s.Hangup()
		})

		done := make(chan error, 1)
		go func() {
			if abortive {
				done <- s.Hangup()
			} else {
				done <- s.Close()
			}
		}()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("abortive=%v: finish returned %v", abortive, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("abortive=%v: re-entrant Close/Hangup inside OnClose deadlocked", abortive)
		}

		if hookRuns.Load() != 1 {
			t.Fatalf("abortive=%v: hookRuns = %d, want 1", abortive, hookRuns.Load())
		}
		if abortive && (rw.resets.Load() != 1 || rw.closes.Load() != 0) {
			t.Fatalf("abortive=true: resets=%d closes=%d, want 1, 0", rw.resets.Load(), rw.closes.Load())
		}
		if !abortive && (rw.closes.Load() != 1 || rw.resets.Load() != 0) {
			t.Fatalf("abortive=false: closes=%d resets=%d, want 1, 0", rw.closes.Load(), rw.resets.Load())
		}
	}
}
