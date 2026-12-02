package p2p

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"gosuda.org/ivnp"
	"gosuda.org/ivnp/foundation"
)

func TestDebouncedTriggerCoalescesAndDrainsOnStop(t *testing.T) {
	var (
		calls    atomic.Int32
		active   atomic.Int32
		overlap  atomic.Bool
		started  = make(chan struct{}, 4)
		release  = make(chan struct{})
		gateOnce sync.Once
	)
	d := newDebouncedTrigger(20*time.Millisecond, func() {
		if active.Add(1) > 1 {
			overlap.Store(true)
		}
		defer active.Add(-1)
		n := calls.Add(1)
		if n == 1 {
			started <- struct{}{}
			<-release
		}
	})

	// Burst of rapid triggers coalesces into a single execution.
	for range 20 {
		d.Trigger()
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first debounced callback")
	}

	// Trigger arriving while callback is running queues exactly one follow-up.
	d.Trigger()
	d.Trigger()
	gateOnce.Do(func() { close(release) })

	waitFor(t, "follow-up debounced callback", func() bool {
		return calls.Load() == 2
	})
	if overlap.Load() {
		t.Fatal("debounced callbacks overlapped concurrently")
	}

	// Stop cancels pending timer and prevents subsequent callbacks.
	d.Trigger()
	d.Stop()
	d.Trigger()
	time.Sleep(50 * time.Millisecond)
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls after Stop = %d, want 2", got)
	}
}

func TestStartOSNetWatcherLifecycle(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	// Exercise repeated start/stop cycles and context cancellation to verify
	// clean teardown without callback-table or descriptor leaks.
	for i := range 5 {
		ctx, cancel := context.WithCancel(context.Background())
		stop, active := startOSNetWatcher(ctx, log, func() {})
		if runtime.GOOS == "darwin" && !active {
			cancel()
			t.Fatalf("iteration %d: expected macOS NWPathMonitor watcher to activate", i)
		}
		if i%2 == 0 {
			stop()
			cancel()
		} else {
			cancel()
			stop()
		}
	}
}

func TestHostNotifyNetworkChangeAndSocketControl(t *testing.T) {
	var controlCalls atomic.Int32
	controlFn := func(network, address string, c syscall.RawConn) error {
		controlCalls.Add(1)
		return nil
	}

	h, err := New(context.Background(), Config{
		Dir:           t.TempDir(),
		Host:          "127.0.0.1",
		Node:          "netchange-node",
		Name:          "netchange-node",
		LANOnly:       true,
		SocketControl: controlFn,
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New with SocketControl: %v", err)
	}
	defer h.Close()

	if controlCalls.Load() == 0 {
		t.Fatal("expected SocketControl to be invoked while opening router transport sockets")
	}

	ctx := context.Background()
	if err := h.NotifyNetworkChange(ctx, NetworkChange{
		Kind:             NetworkChangeTopology,
		ResetConnections: true,
	}); err != nil {
		t.Fatalf("NotifyNetworkChange(topology): %v", err)
	}
	if err := h.NotifyNetworkChange(ctx, NetworkChange{
		Kind:             NetworkChangeDown,
		ResetConnections: true,
	}); err != nil {
		t.Fatalf("NotifyNetworkChange(down empty networks): %v", err)
	}
	if err := h.NotifyNetworkChange(ctx, NetworkChange{
		Kind:             NetworkChangeUp,
		Networks:         []string{lanNetworkName, lanNetworkName, "unknown_net"},
		ResetConnections: true,
	}); err != nil {
		t.Fatalf("NotifyNetworkChange(up dedupe+filter): %v", err)
	}
	if err := h.NotifyNetworkChange(ctx, NetworkChange{
		Kind:     NetworkChangeDown,
		Networks: []string{"nonexistent"},
	}); err != nil {
		t.Fatalf("NotifyNetworkChange(down unknown network) = %v, want nil", err)
	}
	if err := h.NotifyNetworkChange(ctx, NetworkChange{
		Kind: NetworkChangeKind(99),
	}); err == nil {
		t.Fatal("expected error for unknown NetworkChangeKind")
	}

	// ProbeInfoWithControl must also route probe dials through the socket control hook.
	before := controlCalls.Load()
	res, err := ProbeInfoWithControl(ctx, h.HostPort(), controlFn)
	if err != nil {
		t.Fatalf("ProbeInfoWithControl: %v", err)
	}
	if res.ID != h.ID() {
		t.Fatalf("ProbeInfoWithControl ID = %s, want %s", res.ID, h.ID())
	}
	if controlCalls.Load() <= before {
		t.Fatal("expected ProbeInfoWithControl to invoke SocketControl")
	}
}

func TestSharedPortGroupAcceptsSocketControl(t *testing.T) {
	ident, err := ivnp.GenerateIdentity()
	if err != nil {
		t.Fatalf("GenerateIdentity: %v", err)
	}
	controlFn := func(string, string, syscall.RawConn) error { return nil }
	for _, explicit := range []bool{false, true} {
		name := "port_group"
		if explicit {
			name = "shared_ports"
		}
		t.Run(name, func(t *testing.T) {
			h := &Host{
				log: slog.New(slog.NewTextHandler(io.Discard, nil)),
				cfg: Config{
					Dir:            t.TempDir(),
					LAN:            true,
					I2PFallback:    true,
					ExplicitListen: explicit,
					Host:           "127.0.0.1",
					Port:           0,
					Participation:  "light",
					SocketControl:  controlFn,
					NoNAT:          true,
				},
			}
			var cleanups []func()
			t.Cleanup(func() {
				for _, fn := range cleanups {
					fn()
				}
			})
			rCfg, _, err := h.buildRouterAndDestConfig(ident, &cleanups)
			if err != nil {
				t.Fatalf("buildRouterAndDestConfig: %v", err)
			}
			if len(rCfg.Networks) < 3 {
				t.Fatalf("expected >= 3 networks, got %d", len(rCfg.Networks))
			}
			// Verify mobile LAN also gets 16-session cap across all 4 transports.
			hm := &Host{
				log: slog.New(slog.NewTextHandler(io.Discard, nil)),
				cfg: Config{
					Dir:           t.TempDir(),
					LAN:           true,
					I2PFallback:   true,
					Mobile:        true,
					SocketControl: controlFn,
					NoNAT:         true,
				},
			}
			var mCleanups []func()
			t.Cleanup(func() {
				for _, fn := range mCleanups {
					fn()
				}
			})
			mrCfg, _, err := hm.buildRouterAndDestConfig(ident, &mCleanups)
			if err != nil {
				t.Fatalf("mobile buildRouterAndDestConfig: %v", err)
			}
			for _, nc := range mrCfg.Networks {
				if nc.Name != lanNetworkName {
					continue
				}
				if !nc.NTCP2.OutboundOnly || nc.NTCP2.MaxSessions != 16 ||
					!nc.SSU2.OutboundOnly || nc.SSU2.MaxSessions != 16 ||
					!nc.VTLS.OutboundOnly || nc.VTLS.MaxSessions != 16 ||
					!nc.VQUIC.OutboundOnly || nc.VQUIC.MaxSessions != 16 {
					t.Fatalf("mobile lan transport caps not enforced: %+v", nc)
				}
			}
		})
	}
}

func TestRefreshLANAddrsUpdatesRouterInfoAndNotifiesCallback(t *testing.T) {
	origSelect := selectLANAddrsFunc
	t.Cleanup(func() { selectLANAddrsFunc = origSelect })

	var (
		ipMu    sync.Mutex
		curLAN  = netip.MustParseAddr("192.168.10.20")
		curTS   = netip.MustParseAddr("100.64.10.20")
		changes atomic.Int32
	)
	selectLANAddrsFunc = func() (netip.Addr, netip.Addr) {
		ipMu.Lock()
		defer ipMu.Unlock()
		return curLAN, curTS
	}

	h, err := New(context.Background(), Config{
		Dir:     t.TempDir(),
		Host:    "127.0.0.1",
		Node:    "lan-refresh-node",
		Name:    "lan-refresh-node",
		LANOnly: true,
		OnLANChange: func() {
			changes.Add(1)
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	// Enable dynamic LAN tracking against our fake interface selector.
	h.lanDynamic = true
	h.lanAddrMu.Lock()
	h.lanLastPrimary = curLAN
	h.lanLastTailscale = curTS
	h.lanAddrMu.Unlock()

	// Unchanged periodic tick must not trigger OnLANChange.
	h.refreshLANAddrs(false)
	if got := changes.Load(); got != 0 {
		t.Fatalf("changes on unchanged periodic tick = %d, want 0", got)
	}

	// OS watcher trigger with unchanged IPs still fires OnLANChange so mDNS refreshes.
	h.refreshLANAddrs(true)
	if got := changes.Load(); got != 1 {
		t.Fatalf("changes on OS watcher tick = %d, want 1", got)
	}

	// Changing LAN and Tailscale IPs updates the signed "lan" RouterInfo and fires OnLANChange.
	newLAN := netip.MustParseAddr("10.20.30.40")
	newTS := netip.MustParseAddr("100.88.1.2")
	ipMu.Lock()
	curLAN, curTS = newLAN, newTS
	ipMu.Unlock()

	h.refreshLANAddrs(false)
	if got := changes.Load(); got != 2 {
		t.Fatalf("changes after IP update = %d, want 2", got)
	}

	rawRI, err := h.router.ExportLocalRouterInfo(lanNetworkName)
	if err != nil {
		t.Fatalf("ExportLocalRouterInfo: %v", err)
	}
	ri, err := foundation.NetworkDatabaseParseRouterInfo(rawRI)
	if err != nil {
		t.Fatalf("ParseRouterInfo: %v", err)
	}
	var sawNewLAN, sawNewTS bool
	addrs := ri.Addresses()
	for {
		addr, ok, iterErr := addrs.Next()
		if iterErr != nil {
			t.Fatalf("iterate RouterInfo addresses: %v", iterErr)
		}
		if !ok {
			break
		}
		it := addr.Options.Iterator()
		for {
			k, v, more, mErr := it.Next()
			if mErr != nil {
				t.Fatalf("iterate RouterInfo options: %v", mErr)
			}
			if !more {
				break
			}
			if string(k) != "host" {
				continue
			}
			switch string(v) {
			case newLAN.String():
				sawNewLAN = true
			case newTS.String():
				sawNewTS = true
			}
		}
	}
	if !sawNewLAN || !sawNewTS {
		t.Fatalf("updated lan RouterInfo missing expected hosts (sawNewLAN=%v sawNewTS=%v)", sawNewLAN, sawNewTS)
	}

	// ProbeInfoWithControl error propagation check.
	boom := errors.New("socket bind refused")
	if _, err := ProbeInfoWithControl(context.Background(), h.HostPort(), func(string, string, syscall.RawConn) error {
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("ProbeInfoWithControl error = %v, want %v", err, boom)
	}
}
