//go:build homun_inject

package openforward

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sched"
)

type memAddr string

func (a memAddr) Network() string { return "tcp" }
func (a memAddr) String() string  { return string(a) }

type memListener struct {
	addr     memAddr
	acceptCh chan net.Conn
	closedCh chan struct{}
	once     sync.Once
}

func newMemListener(addr string) *memListener {
	return &memListener{
		addr:     memAddr(addr),
		acceptCh: make(chan net.Conn, 8),
		closedCh: make(chan struct{}),
	}
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.acceptCh:
		return c, nil
	case <-l.closedCh:
		return nil, net.ErrClosed
	}
}

func (l *memListener) Close() error {
	l.once.Do(func() { close(l.closedCh) })
	return nil
}

func (l *memListener) Addr() net.Addr { return l.addr }

func (l *memListener) inject(c net.Conn) bool {
	select {
	case <-l.closedCh:
		_ = c.Close()
		return false
	case l.acceptCh <- c:
		return true
	default:
		_ = c.Close()
		return false
	}
}

func TestOpenForwardLifecycleSchedHomun(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		nOpeners := t.Draw("openers", gen.IntRange(2, 3))
		idleSleep := t.Draw("idle_sleep", gen.Bool())
		maxTunnels := t.Draw("max_tunnels", gen.IntRange(1, 2))

		var lnMu sync.Mutex
		listeners := map[int]*memListener{}
		var nextEphem atomic.Int32
		nextEphem.Store(42000)

		var sawTunnel, sawConn, sawWaitDone atomic.Bool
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
			fwd := New(Options{
				IdleTimeout:       120 * time.Millisecond,
				CheckPeriod:       30 * time.Millisecond,
				DialTimeout:       100 * time.Millisecond,
				MaxTunnels:        maxTunnels,
				MaxConnsPerTunnel: 2,
				Dial: func(dctx context.Context, nodeID string, port int) (io.ReadWriteCloser, error) {
					sched.Yield()
					if dctx.Err() != nil {
						return nil, dctx.Err()
					}
					a, b := net.Pipe()
					go func() {
						defer b.Close()
						buf := make([]byte, 32)
						n, err := b.Read(buf)
						if err == nil && n > 0 {
							_, _ = b.Write(buf[:n])
						}
					}()
					return a, nil
				},
				Listen: func(network, addr string) (net.Listener, error) {
					if network == "tcp6" {
						return nil, errors.New("ipv6 disabled")
					}
					_, portStr, err := net.SplitHostPort(addr)
					if err != nil {
						return nil, err
					}
					p, err := strconv.Atoi(portStr)
					if err != nil {
						return nil, err
					}
					if p == 0 {
						p = int(nextEphem.Add(1))
					}
					ln := newMemListener(fmt.Sprintf("127.0.0.1:%d", p))
					lnMu.Lock()
					listeners[p] = ln
					lnMu.Unlock()
					return ln, nil
				},
			})

			var wg sync.WaitGroup
			ports := []int{3001, 3002, 3003}

			for i := range nOpeners {
				port := ports[i%len(ports)]
				wg.Add(1)
				go func(rp int) {
					defer wg.Done()
					lp, _, err := fwd.EnsureTunnel(ctx, "remote-1", rp)
					if err != nil {
						return
					}
					sawTunnel.Store(true)
					if fwd.ActiveCount() > maxTunnels {
						setVio("ActiveCount exceeded maxTunnels")
					}
					lnMu.Lock()
					ln := listeners[lp]
					lnMu.Unlock()
					if ln == nil {
						return
					}
					clientEnd, serverEnd := net.Pipe()
					if !ln.inject(serverEnd) {
						_ = clientEnd.Close()
						return
					}
					sawConn.Store(true)
					_ = clientEnd.SetDeadline(time.Now().Add(80 * time.Millisecond))
					_, _ = clientEnd.Write([]byte("hi"))
					buf := make([]byte, 8)
					_, _ = clientEnd.Read(buf)
					_ = clientEnd.Close()
				}(port)
			}

			// Concurrent Wait(ctx) observer.
			wg.Add(1)
			go func() {
				defer wg.Done()
				wctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
				defer cancel()
				if err := fwd.Wait(wctx); err == nil {
					sawWaitDone.Store(true)
				}
			}()

			// Optional virtual-time sleep to let reapIdle race with Close().
			if idleSleep {
				time.Sleep(160 * time.Millisecond)
			} else {
				sched.Yield()
			}
			_ = fwd.Close()
			wg.Wait()

			if fwd.ActiveCount() != 0 {
				setVio(fmt.Sprintf("ActiveCount=%d after Close()", fwd.ActiveCount()))
			}
		})

		vioMu.Lock()
		v := violation
		vioMu.Unlock()
		if v != "" {
			t.Fatalf("invariant violation: %s", v)
		}
		t.Cover("openforward:sched_tunnel", 40, sawTunnel.Load())
		t.Cover("openforward:sched_conn", 30, sawConn.Load())
		t.Cover("openforward:sched_wait", 25, sawWaitDone.Load())
	}, homun.WithWorkers(1), homun.WithChecks(60))
}
