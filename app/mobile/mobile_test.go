package mobile

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func setupMobileTestEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	makoHome, err := os.MkdirTemp("", "mako-mob-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if runDir, err := config.RunDir(makoHome); err == nil {
			_ = os.RemoveAll(runDir)
		}
		_ = os.RemoveAll(makoHome)
	})
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("MAKO_HOME", makoHome)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("SSH_AUTH_SOCK", "")
	return makoHome
}

func TestPeersAndRenameConfig(t *testing.T) {
	setupMobileTestEnv(t)

	peers, err := Peers()
	if err != nil {
		t.Fatalf("Peers() on fresh home: %v", err)
	}
	if peers != "" {
		t.Fatalf("expected empty peers on fresh home, got %q", peers)
	}

	if err := AddPeer("   "); err == nil || err.Error() != "no address" {
		t.Fatalf("AddPeer(blank) = %v, want error %q", err, "no address")
	}

	if err := AddPeer("node-a:4243"); err != nil {
		t.Fatalf("AddPeer(node-a): %v", err)
	}
	if err := AddPeer("  node-a:4243  "); err != nil {
		t.Fatalf("AddPeer(duplicate node-a): %v", err)
	}
	if err := AddPeer("node-b:4243"); err != nil {
		t.Fatalf("AddPeer(node-b): %v", err)
	}

	peers, err = Peers()
	if err != nil {
		t.Fatalf("Peers() after AddPeer: %v", err)
	}
	if want := "node-a:4243\nnode-b:4243"; peers != want {
		t.Fatalf("Peers() = %q, want %q", peers, want)
	}

	if err := RemovePeer("node-a:4243"); err != nil {
		t.Fatalf("RemovePeer(node-a): %v", err)
	}
	peers, err = Peers()
	if err != nil {
		t.Fatalf("Peers() after RemovePeer: %v", err)
	}
	if want := "node-b:4243"; peers != want {
		t.Fatalf("Peers() after remove = %q, want %q", peers, want)
	}

	if err := Rename("  phone-1  "); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if cfg.Name != "phone-1" {
		t.Fatalf("cfg.Name = %q, want %q", cfg.Name, "phone-1")
	}
}

func TestStopAndSocketWhenStopped(t *testing.T) {
	if got := Socket(); got != "" {
		t.Fatalf("Socket() when stopped = %q, want empty", got)
	}
	Stop()
	if got := Socket(); got != "" {
		t.Fatalf("Socket() after Stop() = %q, want empty", got)
	}
}

type fakeSocketBinder struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (f *fakeSocketBinder) BindSocket(fd int32, network, address string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, network+":"+address)
	return f.err
}

func TestNotifyNetworkChangeParsingAndDebouncing(t *testing.T) {
	if err := NotifyNetworkChange("bogus", "", true); err == nil {
		t.Fatal("expected error for invalid network change kind")
	}

	var (
		mu       sync.Mutex
		received []p2p.NetworkChange
		doneCh   = make(chan struct{}, 16)
	)
	origDelay, origDispatch := netChanges.configure(25*time.Millisecond, func(_ context.Context, _ time.Duration, change p2p.NetworkChange) {
		mu.Lock()
		received = append(received, change)
		mu.Unlock()
		select {
		case doneCh <- struct{}{}:
		default:
		}
	})
	t.Cleanup(func() {
		netChanges.reset()
		netChanges.configure(origDelay, origDispatch)
	})

	// Wi-Fi loss burst: down("lan") + duplicate topology coalesces to [down(lan), topology("")].
	if err := NotifyNetworkChange("DOWN", " lan , lan ", true); err != nil {
		t.Fatalf("NotifyNetworkChange(down lan): %v", err)
	}
	if err := NotifyNetworkChange("topology", "", false); err != nil {
		t.Fatalf("NotifyNetworkChange(topology 1): %v", err)
	}
	if err := NotifyNetworkChange("topology", "", true); err != nil {
		t.Fatalf("NotifyNetworkChange(topology 2): %v", err)
	}

	waitReceived := func(want int) {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			mu.Lock()
			n := len(received)
			mu.Unlock()
			if n >= want {
				return
			}
			select {
			case <-doneCh:
			case <-deadline:
				t.Fatalf("timed out waiting for %d dispatched changes (got %d)", want, n)
			}
		}
	}

	waitReceived(2)
	mu.Lock()
	firstBatch := append([]p2p.NetworkChange(nil), received...)
	received = nil
	mu.Unlock()

	if len(firstBatch) != 2 ||
		firstBatch[0].Kind != p2p.NetworkChangeDown || !slices.Equal(firstBatch[0].Networks, []string{"lan"}) || !firstBatch[0].ResetConnections ||
		firstBatch[1].Kind != p2p.NetworkChangeTopology || len(firstBatch[1].Networks) != 0 || !firstBatch[1].ResetConnections {
		t.Fatalf("unexpected first coalesced batch: %+v", firstBatch)
	}

	// Rapid Wi-Fi flap (down lan -> global up) collapses to a single global up with reset=true.
	if err := NotifyNetworkChange("down", "lan", true); err != nil {
		t.Fatalf("NotifyNetworkChange(flap down): %v", err)
	}
	if err := NotifyNetworkChange("up", "", false); err != nil {
		t.Fatalf("NotifyNetworkChange(flap up): %v", err)
	}
	waitReceived(1)
	mu.Lock()
	secondBatch := append([]p2p.NetworkChange(nil), received...)
	received = nil
	mu.Unlock()
	if len(secondBatch) != 1 || secondBatch[0].Kind != p2p.NetworkChangeUp || len(secondBatch[0].Networks) != 0 || !secondBatch[0].ResetConnections {
		t.Fatalf("unexpected flap coalesced batch: %+v", secondBatch)
	}

	// Symmetric coalescing: scoped Down clears queued scoped Up/Topology on same network,
	// and Topology after global Down preserves global Down.
	if err := NotifyNetworkChange("up", "lan", false); err != nil {
		t.Fatalf("NotifyNetworkChange(scoped up): %v", err)
	}
	if err := NotifyNetworkChange("down", "lan", true); err != nil {
		t.Fatalf("NotifyNetworkChange(scoped down): %v", err)
	}
	waitReceived(1)
	mu.Lock()
	thirdBatch := append([]p2p.NetworkChange(nil), received...)
	received = nil
	mu.Unlock()
	if len(thirdBatch) != 1 || thirdBatch[0].Kind != p2p.NetworkChangeDown || !slices.Equal(thirdBatch[0].Networks, []string{"lan"}) || !thirdBatch[0].ResetConnections {
		t.Fatalf("unexpected scoped up->down batch: %+v", thirdBatch)
	}

	if err := NotifyNetworkChange("down", "", false); err != nil {
		t.Fatalf("NotifyNetworkChange(global down): %v", err)
	}
	if err := NotifyNetworkChange("topology", "", true); err != nil {
		t.Fatalf("NotifyNetworkChange(topology after down): %v", err)
	}
	waitReceived(1)
	mu.Lock()
	fourthBatch := append([]p2p.NetworkChange(nil), received...)
	received = nil
	mu.Unlock()
	if len(fourthBatch) != 1 || fourthBatch[0].Kind != p2p.NetworkChangeDown || len(fourthBatch[0].Networks) != 0 || !fourthBatch[0].ResetConnections {
		t.Fatalf("unexpected global down+topology batch: %+v", fourthBatch)
	}

	// Reset cancels queued events before flush.
	if err := NotifyNetworkChange("topology", "", true); err != nil {
		t.Fatalf("NotifyNetworkChange(before reset): %v", err)
	}
	netChanges.reset()
	time.Sleep(60 * time.Millisecond)
	mu.Lock()
	afterReset := len(received)
	mu.Unlock()
	if afterReset != 0 {
		t.Fatalf("expected 0 events after reset, got %d", afterReset)
	}
}

func TestCoalescerResetDuringInFlightFlushLeavesCleanState(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var count int
	var mu sync.Mutex
	c := newNetworkChangeCoalescer(10*time.Millisecond, time.Second, func(_ context.Context, _ time.Duration, _ p2p.NetworkChange) {
		mu.Lock()
		count++
		n := count
		mu.Unlock()
		if n == 1 {
			close(started)
			<-release
		}
	})

	c.enqueue(p2p.NetworkChange{Kind: p2p.NetworkChangeTopology, ResetConnections: true})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for flush to start")
	}

	resetDone := make(chan struct{})
	go func() {
		c.reset()
		close(resetDone)
	}()

	// Enqueue concurrently while flush is running and reset is waiting.
	time.Sleep(15 * time.Millisecond)
	c.enqueue(p2p.NetworkChange{Kind: p2p.NetworkChangeUp, ResetConnections: true})
	close(release)

	select {
	case <-resetDone:
	case <-time.After(2 * time.Second):
		t.Fatal("reset did not finish after flush unblocked")
	}

	time.Sleep(40 * time.Millisecond)
	mu.Lock()
	got := count
	mu.Unlock()
	if got != 1 {
		t.Fatalf("dispatch count after reset = %d, want 1 (no leaked follow-up batch)", got)
	}
}

func TestSocketBinderControlAndLoopbackExclusion(t *testing.T) {
	t.Cleanup(func() { SetSocketBinder(nil) })

	// Create a real rawConn via a temporary local TCP listener so c.Control runs with a real fd.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	rawConn, err := ln.(*net.TCPListener).SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn: %v", err)
	}

	// Nil binder is a no-op.
	SetSocketBinder(nil)
	if err := mobileSocketControl("tcp4", "203.0.113.10:443", rawConn); err != nil {
		t.Fatalf("nil binder returned error: %v", err)
	}

	binder := &fakeSocketBinder{}
	SetSocketBinder(binder)

	// Loopback addresses (including bare bracketed IPv6) are never bound to a platform network.
	for _, addr := range []string{"127.0.0.1:4243", "[::1]:4243", "[::1]", "::1", "localhost:4243"} {
		if err := mobileSocketControl("tcp", addr, rawConn); err != nil {
			t.Fatalf("loopback %s returned error: %v", addr, err)
		}
	}
	if len(binder.calls) != 0 {
		t.Fatalf("expected loopback addresses to skip binder, got %v", binder.calls)
	}

	// Non-loopback addresses invoke BindSocket with the socket fd.
	if err := mobileSocketControl("tcp4", "192.168.1.50:4243", rawConn); err != nil {
		t.Fatalf("non-loopback bind returned error: %v", err)
	}
	if !slices.Equal(binder.calls, []string{"tcp4:192.168.1.50:4243"}) {
		t.Fatalf("binder calls = %v, want [tcp4:192.168.1.50:4243]", binder.calls)
	}

	// Binder error propagates cleanly.
	boom := errors.New("bind failed")
	binder.err = boom
	if err := mobileSocketControl("udp4", "203.0.113.10:443", rawConn); !errors.Is(err, boom) {
		t.Fatalf("binder error = %v, want %v", err, boom)
	}
}

func TestMobileNotifyNetworkChangeWhileRunning(t *testing.T) {
	makoHome := setupMobileTestEnv(t)
	cache := t.TempDir()

	cfgJSON := `{"node_id":"mobile-roam-node","name":"roam-phone","p2p":{"disabled":true},"discovery":{"mdns":false,"tailscale":false}}`
	if err := os.WriteFile(filepath.Join(makoHome, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	origDelay, origDispatch := netChanges.configure(15*time.Millisecond, nil)
	t.Cleanup(func() {
		Stop()
		netChanges.configure(origDelay, origDispatch)
	})

	if err := Start(makoHome, cache, "roam-phone"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := NotifyNetworkChange("topology", "", true); err != nil {
		t.Fatalf("NotifyNetworkChange while running: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	Stop()
	// Calling NotifyNetworkChange after Stop must remain a safe no-op.
	if err := NotifyNetworkChange("down", "", true); err != nil {
		t.Fatalf("NotifyNetworkChange after Stop: %v", err)
	}
	netChanges.reset()
}

func TestStartSocketRestartAndStop(t *testing.T) {
	makoHome := setupMobileTestEnv(t)
	cache := t.TempDir()

	cfgJSON := `{"node_id":"mobile-test-node","name":"init-phone","p2p":{"disabled":true},"discovery":{"mdns":false,"tailscale":false}}`
	if err := os.WriteFile(filepath.Join(makoHome, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	t.Cleanup(Stop)

	if err := Start(makoHome, cache, "ignored-when-config-exists"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	sock := Socket()
	if sock == "" {
		t.Fatal("Socket() is empty after Start")
	}
	if _, err := os.Stat(sock); err != nil {
		t.Fatalf("stat socket %q: %v", sock, err)
	}

	// Second Start while already running is a no-op.
	if err := Start(makoHome, cache, "other"); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	if got := Socket(); got != sock {
		t.Fatalf("Socket() changed on second Start: got %q, want %q", got, sock)
	}

	// Rename while running updates live without restarting the node or changing the socket.
	if err := Rename("renamed-phone"); err != nil {
		t.Fatalf("Rename while running: %v", err)
	}
	if got := Socket(); got != sock {
		t.Fatalf("Socket() changed on live Rename: got %q, want %q", got, sock)
	}

	Stop()
	if got := Socket(); got != "" {
		t.Fatalf("Socket() after Stop = %q, want empty", got)
	}
}

func TestDecompressFrame(t *testing.T) {
	plain := []byte(strings.Repeat("hello compressed mako frame! ", 64))
	packed := protocol.Compress(plain)
	got, err := DecompressFrame(packed)
	if err != nil {
		t.Fatalf("DecompressFrame: %v", err)
	}
	if string(got) != string(plain) {
		t.Fatalf("DecompressFrame roundtrip mismatch: got %d bytes, want %d", len(got), len(plain))
	}
	if _, err := DecompressFrame([]byte("not valid zstd")); err == nil {
		t.Fatal("expected error for invalid zstd payload")
	}
}

func TestMobileBinaryExcludesDesktopRuntimes(t *testing.T) {
	cmd := exec.Command("go", "list", "-deps", ".")
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps .: %v\n%s", err, out)
	}
	forbidden := []string{
		"modernc.org/sqlite",
		"github.com/ironpark/wasmtime-pure-go",
		"github.com/ironpark/qngg",
		"github.com/ironpark/gostty",
		"github.com/ironpark/acp-go",
		"github.com/go-git/go-git/v5",
		"github.com/modelcontextprotocol/go-sdk",
		"github.com/ironpark/mako/internal/plugin",
		"github.com/ironpark/mako/internal/app/daemon",
		"github.com/ironpark/mako/internal/agent/session",
		"github.com/ironpark/mako/internal/agent/registry",
		"github.com/ironpark/mako/internal/agent/prompttmpl",
		"github.com/ironpark/mako/internal/dev/gitops",
		"github.com/ironpark/mako/internal/dev/forge",
		"github.com/ironpark/mako/internal/dev/zedhost",
		"github.com/ironpark/mako/internal/dev/mcp/resolver",
	}
	for dep := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		for _, bad := range forbidden {
			if dep == bad || strings.HasPrefix(dep, bad+"/") {
				t.Errorf("app/mobile transitively imports forbidden desktop runtime %q via %q", bad, dep)
			}
		}
	}
}
