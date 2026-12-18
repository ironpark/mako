//go:build homun_inject

package webproxy

import (
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sched"
)

type noopMemListener struct {
	closedCh chan struct{}
	once     sync.Once
}

func newNoopMemListener() *noopMemListener {
	return &noopMemListener{closedCh: make(chan struct{})}
}

func (l *noopMemListener) Accept() (net.Conn, error) {
	<-l.closedCh
	return nil, net.ErrClosed
}

func (l *noopMemListener) Close() error {
	l.once.Do(func() { close(l.closedCh) })
	return nil
}

type noopAddr struct{}

func (noopAddr) Network() string { return "tcp" }
func (noopAddr) String() string  { return "127.0.0.1:18080" }

func (l *noopMemListener) Addr() net.Addr { return noopAddr{} }

type trackedCloser struct {
	closed atomic.Bool
}

func (c *trackedCloser) Close() error {
	c.closed.Store(true)
	return nil
}

func TestWebProxyDisconnectAndCloseRaceSchedHomun(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		nDialers := t.Draw("dialers", gen.IntRange(2, 4))
		doToggle := t.Draw("toggle_disconnect", gen.Bool())

		var sawTracked, sawRejectedDisconn, sawAllowPort atomic.Bool
		var vioMu sync.Mutex
		var violation string
		setVio := func(msg string) {
			vioMu.Lock()
			if violation == "" {
				violation = msg
			}
			vioMu.Unlock()
		}

		sched.Run(t, sched.Config{PCTDepth: 3, MaxSteps: 15_000}, func(ctx context.Context) {
			srv, err := New(Config{
				NodeID:       "node-sched",
				Policy:       PolicyAgentVerify,
				AllowedPorts: map[int]bool{3000: true},
				Listener:     newNoopMemListener(),
				DialTimeout:  100 * time.Millisecond,
				DialNode: func(dctx context.Context, nodeID string, port int) (io.ReadWriteCloser, error) {
					sched.Yield()
					return nil, io.EOF
				},
			})
			if err != nil {
				setVio("New: " + err.Error())
				return
			}

			var closersMu sync.Mutex
			var allClosers []*trackedCloser
			var wg sync.WaitGroup

			// Concurrent workers simulating dial + trackConn + release racing with SetDisconnected & Close.
			for i := range nDialers {
				port := 3000
				if i%2 == 1 {
					port = 4000
				}
				wg.Add(1)
				go func(p int) {
					defer wg.Done()
					route := srv.resolvePolicy(SyntheticHost("node-sched"), p)
					if route.kind != routeNodeTunnel {
						return
					}
					c := &trackedCloser{}
					closersMu.Lock()
					allClosers = append(allClosers, c)
					closersMu.Unlock()

					sched.Yield()
					cleanup, ok := srv.trackConn(c, true)
					if !ok {
						sawRejectedDisconn.Store(true)
						if !c.closed.Load() {
							setVio("trackConn returned ok=false without closing conn")
						}
						return
					}
					sawTracked.Store(true)
					sched.Yield()
					cleanup()
				}(port)
			}

			// Concurrent AllowPort(4000) worker.
			wg.Add(1)
			go func() {
				defer wg.Done()
				sched.Yield()
				srv.AllowPort(4000)
				sawAllowPort.Store(true)
			}()

			// Concurrent SetDisconnected toggling worker.
			if doToggle {
				wg.Add(1)
				go func() {
					defer wg.Done()
					srv.SetDisconnected(true)
					sched.Yield()
					srv.SetDisconnected(false)
					sched.Yield()
					srv.SetDisconnected(true)
				}()
			}

			sched.Yield()
			_ = srv.Close()
			wg.Wait()

			// After Close() + wg.Wait(), activeConns MUST be empty and EVERY closer MUST be closed.
			srv.mu.Lock()
			rem := len(srv.activeConns)
			srv.mu.Unlock()
			if rem != 0 {
				setVio("activeConns non-empty after Close()")
			}
			closersMu.Lock()
			for _, c := range allClosers {
				if !c.closed.Load() {
					setVio("tracked connection was never closed")
					break
				}
			}
			closersMu.Unlock()
		})

		vioMu.Lock()
		v := violation
		vioMu.Unlock()
		if v != "" {
			t.Fatalf("invariant violation: %s", v)
		}
		t.Cover("webproxy:sched_tracked", 25, sawTracked.Load())
		t.Cover("webproxy:sched_rejected", 25, sawRejectedDisconn.Load())
		t.Cover("webproxy:sched_allow_port", 40, sawAllowPort.Load())
	}, homun.WithWorkers(1), homun.WithChecks(60))
}
