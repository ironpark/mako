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

	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/config"
)

func TestRunMDNSAdvertiserRefreshesAndShutsDown(t *testing.T) {
	origMin := mdnsAdvMinLifetime
	origRetryMin := mdnsAdvRetryMin
	origRetryMax := mdnsAdvRetryMax
	mdnsAdvMinLifetime = 30 * time.Millisecond
	mdnsAdvRetryMin = 25 * time.Millisecond
	mdnsAdvRetryMax = 50 * time.Millisecond
	t.Cleanup(func() {
		mdnsAdvMinLifetime = origMin
		mdnsAdvRetryMin = origRetryMin
		mdnsAdvRetryMax = origRetryMax
	})

	// Cancelled ctx skips initial advertise entirely.
	preCanceled, preCancel := context.WithCancel(context.Background())
	preCancel()
	var preCalls atomic.Int32
	runMDNSAdvertiser(preCanceled, make(chan struct{}, 1), func() (func(), error) {
		preCalls.Add(1)
		return func() {}, nil
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if got := preCalls.Load(); got != 0 {
		t.Fatalf("advertise calls on pre-cancelled ctx = %d, want 0", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	refresh := make(chan struct{}, 1)
	// Pre-buffer a stale refresh token before runMDNSAdvertiser starts; it must be
	// drained instead of immediately tearing down the initial advertisement.
	refresh <- struct{}{}

	var (
		starts      atomic.Int32
		shutdowns   atomic.Int32
		failNext    atomic.Bool
		started     = make(chan int32, 8)
		lastShutGap atomic.Int64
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
			regNano := time.Now().UnixNano()
			return func() {
				lastShutGap.Store(time.Now().UnixNano() - regNano)
				shutdowns.Add(1)
			}, nil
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

	// Transient advertise failure shuts down old and automatically retries via backoff.
	failNext.Store(true)
	refresh <- struct{}{}
	waitStart(3)
	if got := shutdowns.Load(); got != 2 {
		t.Fatalf("shutdowns after failed refresh = %d, want 2", got)
	}
	// Backoff retry recovers automatically without requiring another refresh signal.
	waitStart(4)

	// Cancelling ctx immediately after registration must still honor mdnsAdvMinLifetime
	// before calling shutdown (preventing zeroconf's WaitGroup Add/Wait race).
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runMDNSAdvertiser shutdown")
	}
	if got := shutdowns.Load(); got != 3 {
		t.Fatalf("shutdowns after ctx cancel = %d, want 3", got)
	}
	if gap := time.Duration(lastShutGap.Load()); gap < mdnsAdvMinLifetime-5*time.Millisecond {
		t.Fatalf("shutdown ran %v after register on ctx cancel, want >= %v", gap, mdnsAdvMinLifetime)
	}
}

func TestDaemonNotifyNetworkChangeAndSocketControl(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "daemon-roam-node"
	cfg.Name = "daemon-roam-node"
	cfg.P2P.Listen = "127.0.0.1:0"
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

	if p2pErr := d.p2pErr.Load(); p2pErr != nil {
		t.Fatalf("daemon P2P failed to start: %s", *p2pErr)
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
	fails := d.linking["peer-backoff"].fails
	d.mu.Unlock()
	if !next.IsZero() || fails != 0 {
		t.Fatalf("expected peer relink backoff and fails to be cleared, got next=%v fails=%d", next, fails)
	}

	// An in-flight link attempt (busy=true) must record relink=true when a network
	// transition arrives so its stale failure does not reinstall old backoff.
	d.mu.Lock()
	d.linking["peer-busy"] = &linkTry{busy: true, fails: 5, next: time.Now().Add(time.Minute)}
	d.mu.Unlock()
	if err := d.NotifyNetworkChange(ctx, p2p.NetworkChange{
		Kind:     p2p.NetworkChangeTopology,
		Networks: []string{"ivnp_net"},
	}); err != nil {
		t.Fatalf("Daemon.NotifyNetworkChange(busy peer): %v", err)
	}
	d.mu.Lock()
	busyTry := d.linking["peer-busy"]
	gotRelink, gotFails := busyTry.relink, busyTry.fails
	d.mu.Unlock()
	if !gotRelink || gotFails != 0 {
		t.Fatalf("busy linkTry after network change: relink=%v fails=%d, want relink=true fails=0", gotRelink, gotFails)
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
