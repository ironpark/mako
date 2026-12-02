package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/p2p"
)

func TestRunMDNSAdvertiserRefreshesAndShutsDown(t *testing.T) {
	origMin := mdnsAdvMinLifetime
	mdnsAdvMinLifetime = 10 * time.Millisecond
	t.Cleanup(func() { mdnsAdvMinLifetime = origMin })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	refresh := make(chan struct{}, 1)
	// Pre-buffer a stale refresh token before runMDNSAdvertiser starts; it must be
	// drained instead of immediately tearing down the initial advertisement.
	refresh <- struct{}{}

	var (
		starts    atomic.Int32
		shutdowns atomic.Int32
		failNext  atomic.Bool
		started   = make(chan int32, 8)
	)

	done := make(chan struct{})
	go func() {
		defer close(done)
		runMDNSAdvertiser(ctx, refresh, func() (func(), error) {
			n := starts.Add(1)
			started <- n
			if failNext.Swap(false) {
				return nil, errors.New("transient interface error")
			}
			return func() { shutdowns.Add(1) }, nil
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	waitStart := func(want int32) {
		t.Helper()
		select {
		case got := <-started:
			if got != want {
				t.Fatalf("advertise start = %d, want %d", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for advertise start %d", want)
		}
	}

	// Initial registration.
	waitStart(1)
	if got := shutdowns.Load(); got != 0 {
		t.Fatalf("shutdowns after initial start = %d, want 0", got)
	}

	// LAN change refreshes advertisement (shuts down old, starts new).
	refresh <- struct{}{}
	waitStart(2)
	if got := shutdowns.Load(); got != 1 {
		t.Fatalf("shutdowns after refresh = %d, want 1", got)
	}

	// Transient advertise failure shuts down old and survives until next refresh.
	failNext.Store(true)
	refresh <- struct{}{}
	waitStart(3)
	if got := shutdowns.Load(); got != 2 {
		t.Fatalf("shutdowns after failed refresh = %d, want 2", got)
	}

	// Subsequent refresh succeeds and shuts down cleanly on ctx cancel.
	refresh <- struct{}{}
	waitStart(4)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runMDNSAdvertiser shutdown")
	}
	if got := shutdowns.Load(); got != 3 {
		t.Fatalf("shutdowns after ctx cancel = %d, want 3", got)
	}
}

func TestDaemonNotifyNetworkChangeAndSocketControl(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "daemon-roam-node"
	cfg.Name = "daemon-roam-node"
	cfg.Discovery.MDNS = false
	cfg.Discovery.Tailscale = false

	var controlCalls atomic.Int32
	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = dir
	d.SetLANOnly(true)
	d.SetSocketControl(func(string, string, syscall.RawConn) error {
		controlCalls.Add(1)
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-errCh
	})

	select {
	case <-d.Ready():
	case err := <-errCh:
		t.Fatalf("daemon exited before ready: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for daemon ready")
	}

	if controlCalls.Load() == 0 {
		t.Fatal("expected Daemon.SetSocketControl hook to run during P2P startup")
	}

	// Seed a failed peer relink entry with future backoff and verify Up clears it,
	// wakes staticWakeCh, and signals both mDNS refresh channels.
	d.mu.Lock()
	d.linking["peer-backoff"] = &linkTry{fails: 3, next: time.Now().Add(time.Minute)}
	d.mu.Unlock()
	wakeBefore := d.staticWakeCh()

	if err := d.NotifyNetworkChange(ctx, p2p.NetworkChange{
		Kind:             p2p.NetworkChangeUp,
		ResetConnections: true,
	}); err != nil {
		t.Fatalf("Daemon.NotifyNetworkChange(up): %v", err)
	}

	select {
	case <-wakeBefore:
	default:
		t.Fatal("expected staticWakeCh to be closed on NetworkChangeUp")
	}
	select {
	case <-d.mdnsAdvRefresh:
	default:
		t.Fatal("expected mdnsAdvRefresh signal on NetworkChangeUp")
	}
	select {
	case <-d.mdnsBrowseRefresh:
	default:
		t.Fatal("expected mdnsBrowseRefresh signal on NetworkChangeUp")
	}
	d.mu.Lock()
	next := d.linking["peer-backoff"].next
	d.mu.Unlock()
	if !next.IsZero() {
		t.Fatalf("expected peer relink backoff to be cleared, got %v", next)
	}

	// A non-LAN scoped network change clears relink backoff without restarting mDNS.
	d.mu.Lock()
	d.linking["peer-backoff"] = &linkTry{fails: 2, next: time.Now().Add(time.Minute)}
	d.mu.Unlock()
	if err := d.NotifyNetworkChange(ctx, p2p.NetworkChange{
		Kind:     p2p.NetworkChangeTopology,
		Networks: []string{"ivnp_net"},
	}); err != nil {
		t.Fatalf("Daemon.NotifyNetworkChange(non-lan topology): %v", err)
	}
	select {
	case <-d.mdnsAdvRefresh:
		t.Fatal("did not expect mdnsAdvRefresh for non-LAN network change")
	default:
	}

	// A cancelled context must not trigger mDNS refresh or relink wakeups.
	canceledCtx, cancelReq := context.WithCancel(context.Background())
	cancelReq()
	wakeCanceled := d.staticWakeCh()
	_ = d.NotifyNetworkChange(canceledCtx, p2p.NetworkChange{
		Kind:             p2p.NetworkChangeUp,
		ResetConnections: true,
	})
	select {
	case <-wakeCanceled:
		t.Fatal("did not expect staticWakeCh close on cancelled NotifyNetworkChange")
	default:
	}
}
