package p2p

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"gosuda.org/ivnp"
	"gosuda.org/ivnp/foundation"
)

func TestDebouncedTriggerCoalescesAndDrainsOnStop(t *testing.T) {
	t.Parallel()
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

func TestDebouncedTriggerStopBlocksInFlightAndSurvivesPanic(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	release := make(chan struct{})
	d := newDebouncedTrigger(10*time.Millisecond, func() {
		close(started)
		<-release
	})
	d.Trigger()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for callback start")
	}
	stopDone := make(chan struct{})
	go func() {
		d.Stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
		t.Fatal("Stop returned while callback was still running")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not unblock after callback finished")
	}

	// Direct fire() panic must still clear running and wake Stop waiters.
	dp := newDebouncedTrigger(5*time.Millisecond, func() {
		panic("boom")
	})
	func() {
		defer func() { _ = recover() }()
		dp.mu.Lock()
		dp.gen++
		gen := dp.gen
		dp.mu.Unlock()
		dp.fire(gen)
	}()
	dp.Stop()

	// Continuous triggers shorter than delay must still flush within maxWait.
	var boundedFired atomic.Int32
	bounded := newDebouncedTriggerWithMax(80*time.Millisecond, 120*time.Millisecond, func() {
		boundedFired.Add(1)
	})
	defer bounded.Stop()
	deadline := time.Now().Add(400 * time.Millisecond)
	for boundedFired.Load() == 0 && time.Now().Before(deadline) {
		bounded.Trigger()
		time.Sleep(25 * time.Millisecond)
	}
	if boundedFired.Load() == 0 {
		t.Fatal("debouncer starved under continuous triggers without honoring maxWait")
	}
}

func TestStartOSNetWatcherLifecycle(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
			// Verify real ivnp.NewRouter validation accepts WithAllNetworks(WithSocketControl)
			// on both SharedPorts and PortGroup configurations.
			netAOpts := []ivnp.NetworkOption{
				ivnp.WithListen(netip.MustParseAddrPort("127.0.0.1:0")),
				ivnp.WithDisableReseed(),
			}
			netBOpts := []ivnp.NetworkOption{
				ivnp.WithListen(netip.MustParseAddrPort("127.0.0.1:0")),
				ivnp.WithDisableReseed(),
			}
			if !explicit {
				netAOpts = append(netAOpts, ivnp.WithPortGroup("overlay"))
				netBOpts = append(netBOpts, ivnp.WithPortGroup("overlay"))
			}
			valCfg := ivnp.NewRouterConfig(
				ivnp.NewDirectNetwork("net_a", 120, netAOpts...),
				ivnp.NewDirectNetwork("net_b", 121, netBOpts...),
			).With(ivnp.WithAllNetworks(ivnp.WithSocketControl(ivnp.SocketControlFunc(controlFn))))
			valCfg.SharedPorts = explicit
			valCfg.Logger = discardLogger()
			r, err := ivnp.NewRouter(context.Background(), valCfg)
			if err != nil {
				t.Fatalf("ivnp.NewRouter(%s with shared SocketControl): %v", name, err)
			}
			_ = r.Close()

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
	origSnap := networkSnapshotFunc
	t.Cleanup(func() {
		selectLANAddrsFunc = origSelect
		networkSnapshotFunc = origSnap
	})

	var (
		ipMu       sync.Mutex
		curLAN     = netip.MustParseAddr("192.168.10.20")
		curTS      = netip.MustParseAddr("100.64.10.20")
		curSnap    = "en0=4:192.168.10.20"
		lanChanges atomic.Int32
		netChanges atomic.Int32
	)
	selectLANAddrsFunc = func() (netip.Addr, netip.Addr) {
		ipMu.Lock()
		defer ipMu.Unlock()
		return curLAN, curTS
	}
	networkSnapshotFunc = func() string {
		ipMu.Lock()
		defer ipMu.Unlock()
		return curSnap
	}

	h, err := New(context.Background(), Config{
		Dir:     t.TempDir(),
		Host:    "127.0.0.1",
		Node:    "lan-refresh-node",
		Name:    "lan-refresh-node",
		LANOnly: true,
		OnLANChange: func() {
			lanChanges.Add(1)
		},
		OnNetworkChange: func() {
			netChanges.Add(1)
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	// Record bound per-transport TCP/UDP ports so we can assert UpdateAdvertisedAddrs
	// with port 0 preserves each transport's distinct ephemeral port.
	listenAddrs, err := h.router.ListenAddrs(lanNetworkName)
	if err != nil {
		t.Fatalf("ListenAddrs: %v", err)
	}

	// Enable dynamic LAN and snapshot tracking against our fake selectors under lanRefreshMu.
	h.lanRefreshMu.Lock()
	h.lanDynamic = true
	h.lanLastPrimary = curLAN
	h.lanLastTailscale = curTS
	h.lastNetSnap = curSnap
	h.netSnapInit = true
	h.lanRefreshMu.Unlock()

	// Unchanged periodic tick and unchanged OS watcher tick must not trigger callbacks.
	h.refreshLANAddrs(false)
	if got := lanChanges.Load(); got != 0 {
		t.Fatalf("lanChanges on unchanged periodic tick = %d, want 0", got)
	}
	h.refreshLANAddrs(true)
	if got := lanChanges.Load(); got != 0 {
		t.Fatalf("lanChanges on unchanged OS watcher tick = %d, want 0", got)
	}
	if got := netChanges.Load(); got != 0 {
		t.Fatalf("netChanges on unchanged OS watcher tick = %d, want 0", got)
	}

	// Changing OS interface snapshot fires both OnLANChange and OnNetworkChange.
	ipMu.Lock()
	curSnap = "en0=4:192.168.10.20,6:2001:db8:1::/64"
	ipMu.Unlock()
	h.refreshLANAddrs(true)
	if got := lanChanges.Load(); got != 1 {
		t.Fatalf("lanChanges on snapshot change = %d, want 1", got)
	}
	if got := netChanges.Load(); got != 1 {
		t.Fatalf("netChanges on snapshot change = %d, want 1", got)
	}

	// Changing LAN and Tailscale IPs updates the signed "lan" RouterInfo while
	// preserving each transport's distinct TCP/UDP bound port.
	newLAN := netip.MustParseAddr("10.20.30.40")
	newTS := netip.MustParseAddr("100.88.1.2")
	ipMu.Lock()
	curLAN, curTS = newLAN, newTS
	curSnap = "en0=4:10.20.30.40;utun3=4:100.88.1.2"
	ipMu.Unlock()

	h.refreshLANAddrs(false)
	if got := lanChanges.Load(); got != 2 {
		t.Fatalf("lanChanges after IP update = %d, want 2", got)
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
	var verifiedPorts int
	addrs := ri.Addresses()
	for {
		addr, ok, iterErr := addrs.Next()
		if iterErr != nil {
			t.Fatalf("iterate RouterInfo addresses: %v", iterErr)
		}
		if !ok {
			break
		}
		style := string(addr.TransportStyle)
		var hostVal, portVal string
		it := addr.Options.Iterator()
		for {
			k, v, more, mErr := it.Next()
			if mErr != nil {
				t.Fatalf("iterate RouterInfo options: %v", mErr)
			}
			if !more {
				break
			}
			switch string(k) {
			case "host":
				hostVal = string(v)
			case "port":
				portVal = string(v)
			}
		}
		switch hostVal {
		case newLAN.String():
			sawNewLAN = true
		case newTS.String():
			sawNewTS = true
		}
		for _, la := range listenAddrs {
			if strings.EqualFold(string(la.Transport), style) && portVal != "" {
				wantPort := strconv.Itoa(int(la.Addr.Port()))
				if portVal != wantPort {
					t.Fatalf("transport %s advertised port %s, want bound port %s", style, portVal, wantPort)
				}
				verifiedPorts++
			}
		}
	}
	if !sawNewLAN || !sawNewTS || verifiedPorts < len(listenAddrs) {
		t.Fatalf("updated lan RouterInfo incomplete (sawNewLAN=%v sawNewTS=%v verifiedPorts=%d/%d)", sawNewLAN, sawNewTS, verifiedPorts, len(listenAddrs))
	}

	// Losing all LAN IPs (while snapshot stays non-empty) emits LAN Down without
	// triggering OnLANChange, and regaining them emits LAN Up and fires OnLANChange.
	ipMu.Lock()
	curLAN, curTS = netip.Addr{}, netip.Addr{}
	ipMu.Unlock()
	h.refreshLANAddrs(false)
	if got := lanChanges.Load(); got != 2 {
		t.Fatalf("lanChanges when LAN disappeared = %d, want 2", got)
	}

	ipMu.Lock()
	curLAN = netip.MustParseAddr("192.168.50.10")
	ipMu.Unlock()
	h.refreshLANAddrs(false)
	if got := lanChanges.Load(); got != 3 {
		t.Fatalf("lanChanges when LAN returned = %d, want 3", got)
	}

	// Total offline transition suppresses callbacks, and repeated OS watcher
	// updates while still offline must not fall through and fire callbacks.
	ipMu.Lock()
	curLAN, curTS = netip.Addr{}, netip.Addr{}
	curSnap = ""
	ipMu.Unlock()
	netBeforeOffline := netChanges.Load()
	h.refreshLANAddrs(true)
	if got := lanChanges.Load(); got != 3 {
		t.Fatalf("lanChanges when offline = %d, want 3", got)
	}
	if got := netChanges.Load(); got != netBeforeOffline {
		t.Fatalf("netChanges when offline = %d, want %d", got, netBeforeOffline)
	}
	h.refreshLANAddrs(true)
	if got := lanChanges.Load(); got != 3 {
		t.Fatalf("lanChanges on repeated offline OS watcher = %d, want 3", got)
	}
	if got := netChanges.Load(); got != netBeforeOffline {
		t.Fatalf("netChanges on repeated offline OS watcher = %d, want %d", got, netBeforeOffline)
	}

	ipMu.Lock()
	curLAN = netip.MustParseAddr("192.168.50.11")
	curSnap = "en0=4:192.168.50.11"
	ipMu.Unlock()
	h.refreshLANAddrs(true)
	if got := lanChanges.Load(); got != 4 {
		t.Fatalf("lanChanges when recovered online = %d, want 4", got)
	}

	// Concurrent refreshLANAddrs calls serialize cleanly without races.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ipMu.Lock()
			curLAN = netip.AddrFrom4([4]byte{10, 1, 2, byte(10 + i)})
			curSnap = "en0=4:" + curLAN.String()
			ipMu.Unlock()
			h.refreshLANAddrs(i%2 == 0)
		}(i)
	}
	wg.Wait()

	// ProbeInfoWithControl error propagation check.
	boom := errors.New("socket bind refused")
	if _, err := ProbeInfoWithControl(context.Background(), h.HostPort(), func(string, string, syscall.RawConn) error {
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("ProbeInfoWithControl error = %v, want %v", err, boom)
	}
}

func TestTopologyTargetsPreserveStableLAN(t *testing.T) {
	t.Parallel()
	primary := netip.MustParseAddr("192.168.1.20")
	h := &Host{lanLastPrimary: primary, networkNames: []string{"lan", "ivnp_net", "private"}}
	for _, tc := range []struct {
		name          string
		ip            netip.Addr
		lan, snapshot bool
		want          string
	}{
		{"secondary interface", primary, false, true, "ivnp_net,private"},
		{"tailscale rotation", primary, true, true, "ivnp_net,private"},
		{"primary renumbered", netip.MustParseAddr("192.168.1.22"), true, true, "ivnp_net,private,lan"},
		{"primary only", netip.MustParseAddr("192.168.1.24"), true, false, "lan"},
		{"tailscale only host", netip.Addr{}, true, false, "lan"},
	} {
		if got := strings.Join(h.topologyTargets(tc.ip, tc.lan, tc.snapshot), ","); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	h.networkNames = []string{"lan"}
	if got := h.topologyTargets(primary, false, true); len(got) != 0 {
		t.Fatalf("LAN-only snapshot reset %v", got)
	}
}
