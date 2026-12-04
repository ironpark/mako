package transport

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"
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
