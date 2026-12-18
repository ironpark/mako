package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type streamCloseMode int

const (
	streamOpen streamCloseMode = iota
	streamClosedGraceful
	streamHungUpAbortive
)

type streamCloseHook struct {
	runs atomic.Int32
	done chan struct{}
}

type streamSUT struct {
	rw       *resettableRWC
	s        *Stream
	ctx      context.Context
	cancel   context.CancelFunc
	closedCh chan struct{}

	mu         sync.Mutex
	hooks      []*streamCloseHook
	attachedCW bool
}

func newStreamSUT() *streamSUT {
	rw := &resettableRWC{}
	s := NewPeerStream(rw)
	ctx, cancel := context.WithCancel(context.Background())
	sut := &streamSUT{
		rw:       rw,
		s:        s,
		ctx:      ctx,
		cancel:   cancel,
		closedCh: make(chan struct{}),
	}
	OnClose(s, func() {
		close(sut.closedCh)
	})
	return sut
}

func (sut *streamSUT) close() {
	sut.cancel()
	_ = sut.s.Close()
	<-sut.closedCh
}

type streamModel struct {
	Mode        streamCloseMode
	Packed      bool
	HasPeekByte bool
	PeekByte    byte
	AttachedCW  bool
	CanceledCW  bool
	HookCount   int
}

func cloneStreamModel(m streamModel) streamModel { return m }

func equalStreamModel(a, b streamModel) bool { return a == b }

func hashStreamModel(m streamModel) uint64 {
	var h uint64 = 1469598103934665603
	mix := func(v uint64) {
		h *= 1099511628211
		h ^= v
	}
	mixBool := func(b bool) {
		if b {
			mix(1)
		} else {
			mix(0)
		}
	}
	mix(uint64(m.Mode))
	mixBool(m.Packed)
	mixBool(m.HasPeekByte)
	mix(uint64(m.PeekByte))
	mixBool(m.AttachedCW)
	mixBool(m.CanceledCW)
	mix(uint64(m.HookCount))
	return h
}

func TestStreamLifecycleHomunParallel(t *testing.T) {
	packRule := stateful.StaticRule("PackStream", 2, gen.Const(struct{}{}),
		func(sut *streamSUT, _ struct{}) struct{} {
			sut.s.PackStream()
			return struct{}{}
		},
		func(m *streamModel, _ struct{}, _ struct{}) error {
			if m.Mode == streamOpen {
				m.Packed = true
			}
			return nil
		},
	)

	pushBackRule := stateful.StaticRule("PushBackByte", 4, gen.OneOf(byte('a'), byte('b'), byte('z')),
		func(sut *streamSUT, b byte) error {
			return sut.s.PushBackByte(b)
		},
		func(m *streamModel, b byte, err error) error {
			if m.Mode != streamOpen {
				if err == nil {
					return errors.New("PushBackByte succeeded on closed stream")
				}
				return nil
			}
			if m.HasPeekByte {
				if err == nil {
					return errors.New("PushBackByte succeeded when peek buffer full")
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("PushBackByte failed on open empty peek buffer: %v", err)
			}
			m.HasPeekByte = true
			m.PeekByte = b
			return nil
		},
	)

	type readObs struct {
		N   int
		B   byte
		EOF bool
	}

	readByteRule := stateful.StaticRule("ReadByte", 4, gen.Const(struct{}{}),
		func(sut *streamSUT, _ struct{}) readObs {
			var buf [1]byte
			n, err := sut.s.Read(buf[:])
			return readObs{N: n, B: buf[0], EOF: errors.Is(err, io.EOF)}
		},
		func(m *streamModel, _ struct{}, got readObs) error {
			if m.Mode == streamOpen && m.HasPeekByte {
				if got.N != 1 || got.B != m.PeekByte || got.EOF {
					return fmt.Errorf("Read = %+v, want peeked byte %q", got, m.PeekByte)
				}
				m.HasPeekByte = false
				m.PeekByte = 0
				return nil
			}
			if got.N != 0 || !got.EOF {
				return fmt.Errorf("Read without peek byte = %+v, want (0, EOF)", got)
			}
			return nil
		},
	)

	sendRule := stateful.StaticRule("SendFrame", 4, gen.Const(struct{}{}),
		func(sut *streamSUT, _ struct{}) error {
			return sut.s.Send(protocol.TypeOutput, "", &protocol.Output{SessionId: "s", Data: []byte("hi")})
		},
		func(m *streamModel, _ struct{}, err error) error {
			if m.Mode != streamOpen {
				if err == nil {
					return errors.New("Send succeeded on closed stream")
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("Send failed on open stream: %v", err)
			}
			return nil
		},
	)

	// hookKind: 0 = plain counter, 1 = re-entrant Close(), 2 = re-entrant Hangup().
	registerOnCloseRule := stateful.StaticRule("RegisterOnClose", 4, gen.IntRange(0, 2),
		func(sut *streamSUT, kind int) struct{} {
			hook := &streamCloseHook{done: make(chan struct{})}
			sut.mu.Lock()
			sut.hooks = append(sut.hooks, hook)
			sut.mu.Unlock()
			OnClose(sut.s, func() {
				if hook.runs.Add(1) == 1 {
					defer close(hook.done)
				}
				switch kind {
				case 1:
					_ = sut.s.Close()
				case 2:
					_ = sut.s.Hangup()
				}
			})
			return struct{}{}
		},
		func(m *streamModel, _ int, _ struct{}) error {
			m.HookCount++
			return nil
		},
	)

	attachCloseWithRule := stateful.StaticRule("AttachCloseWith", 3, gen.Const(struct{}{}),
		func(sut *streamSUT, _ struct{}) struct{} {
			sut.mu.Lock()
			if !sut.attachedCW {
				CloseWith(sut.s, sut.ctx)
				sut.attachedCW = true
			}
			sut.mu.Unlock()
			// Even a repeated attach models a closed stream on return
			// when the context has already been canceled.
			if sut.ctx.Err() != nil {
				<-sut.closedCh
			}
			return struct{}{}
		},
		func(m *streamModel, _ struct{}, _ struct{}) error {
			if m.AttachedCW {
				return nil
			}
			m.AttachedCW = true
			if m.CanceledCW && m.Mode == streamOpen {
				m.Mode = streamHungUpAbortive
				m.HasPeekByte = false
				m.PeekByte = 0
			}
			return nil
		},
	)

	cancelCloseWithRule := stateful.StaticRule("CancelCloseWith", 3, gen.Const(struct{}{}),
		func(sut *streamSUT, _ struct{}) struct{} {
			sut.cancel()
			sut.mu.Lock()
			attached := sut.attachedCW
			sut.mu.Unlock()
			if attached {
				<-sut.closedCh
			}
			return struct{}{}
		},
		func(m *streamModel, _ struct{}, _ struct{}) error {
			m.CanceledCW = true
			if m.AttachedCW && m.Mode == streamOpen {
				m.Mode = streamHungUpAbortive
				m.HasPeekByte = false
				m.PeekByte = 0
			}
			return nil
		},
	)

	gracefulCloseRule := stateful.StaticRule("GracefulClose", 3, gen.Const(struct{}{}),
		func(sut *streamSUT, _ struct{}) error {
			return sut.s.Close()
		},
		func(m *streamModel, _ struct{}, err error) error {
			if err != nil {
				return fmt.Errorf("Close returned error: %v", err)
			}
			if m.Mode == streamOpen {
				m.Mode = streamClosedGraceful
				m.HasPeekByte = false
				m.PeekByte = 0
			}
			return nil
		},
	)

	abortiveHangupRule := stateful.StaticRule("AbortiveHangup", 3, gen.Const(struct{}{}),
		func(sut *streamSUT, _ struct{}) error {
			return sut.s.Hangup()
		},
		func(m *streamModel, _ struct{}, err error) error {
			if err != nil {
				return fmt.Errorf("Hangup returned error: %v", err)
			}
			if m.Mode == streamOpen {
				m.Mode = streamHungUpAbortive
				m.HasPeekByte = false
				m.PeekByte = 0
			}
			return nil
		},
	)

	stateful.RunParallel(t, stateful.ParallelConfig[*streamSUT, streamModel]{
		Config: stateful.Config[*streamSUT, streamModel]{
			NewSUT:   newStreamSUT,
			CloseSUT: func(s *streamSUT) { s.close() },
			NewModel: func() streamModel { return streamModel{} },
			Actions: []stateful.ActionSpec[*streamSUT, streamModel]{
				packRule,
				pushBackRule,
				readByteRule,
				sendRule,
				registerOnCloseRule,
				attachCloseWithRule,
				cancelCloseWithRule,
				gracefulCloseRule,
				abortiveHangupRule,
			},
		},
		Workers:          3,
		MaxPrefixSteps:   3,
		MaxParallelSteps: 4,
		ParallelRetries:  5,
		AttemptTimeout:   2 * time.Second,
		CloneModel:       cloneStreamModel,
		EqualModel:       equalStreamModel,
		HashModel:        hashStreamModel,
		FinalSnapshot: func(sut *streamSUT) func(streamModel) error {
			// CloseWith can still be running after the workers join. closedCh
			// signals the first hook, before the registered hooks have run.
			sut.mu.Lock()
			waitForClose := sut.attachedCW && sut.ctx.Err() != nil
			hooks := sut.hooks
			sut.mu.Unlock()
			if waitForClose {
				<-sut.closedCh
				timer := time.NewTimer(2 * time.Second)
				defer timer.Stop()
				for i, hook := range hooks {
					select {
					case <-hook.done:
					case <-timer.C:
						return func(streamModel) error {
							return fmt.Errorf("timed out waiting for stream hook[%d] to finish", i)
						}
					}
				}
			}
			closes := sut.rw.closes.Load()
			resets := sut.rw.resets.Load()
			hookRuns := make([]int32, len(hooks))
			for i, hook := range hooks {
				hookRuns[i] = hook.runs.Load()
			}

			// Also verify post-close guards if already closed.
			var postPushErr, postSendErr error
			if closes+resets > 0 {
				postPushErr = sut.s.PushBackByte('q')
				postSendErr = sut.s.Send(protocol.TypeOutput, "", &protocol.Output{SessionId: "s", Data: []byte("after")})
			}

			return func(finalM streamModel) error {
				if len(hookRuns) != finalM.HookCount {
					return fmt.Errorf("registered hooks=%d, want %d", len(hookRuns), finalM.HookCount)
				}
				switch finalM.Mode {
				case streamOpen:
					if closes != 0 || resets != 0 {
						return fmt.Errorf("open stream had closes=%d resets=%d, want 0, 0", closes, resets)
					}
					for i, n := range hookRuns {
						if n != 0 {
							return fmt.Errorf("open stream hook[%d] ran %d times, want 0", i, n)
						}
					}
				case streamClosedGraceful:
					if closes != 1 || resets != 0 {
						return fmt.Errorf("graceful close had closes=%d resets=%d, want 1, 0", closes, resets)
					}
					for i, n := range hookRuns {
						if n != 1 {
							return fmt.Errorf("closed stream hook[%d] ran %d times, want 1", i, n)
						}
					}
					if postPushErr == nil || postSendErr == nil {
						return fmt.Errorf("post-close ops must fail: pushErr=%v sendErr=%v", postPushErr, postSendErr)
					}
				case streamHungUpAbortive:
					if resets != 1 || closes != 0 {
						return fmt.Errorf("abortive hangup had resets=%d closes=%d, want 1, 0", resets, closes)
					}
					for i, n := range hookRuns {
						if n != 1 {
							return fmt.Errorf("hung-up stream hook[%d] ran %d times, want 1", i, n)
						}
					}
					if postPushErr == nil || postSendErr == nil {
						return fmt.Errorf("post-hangup ops must fail: pushErr=%v sendErr=%v", postPushErr, postSendErr)
					}
				}
				return nil
			}
		},
	}, homun.WithChecks(100), homun.WithPropID("transport_stream_lifecycle_parallel"))
}
