package mobile

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/app/mobiled"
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
		"github.com/ironpark/mako/internal/agent/metaprompt",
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

func TestCoalesceNetworkChangesScopeIsolation(t *testing.T) {
	// Unrelated "lan" reset=true must NOT turn a soft "@wan" event into reset=true.
	var pending []p2p.NetworkChange
	pending = coalesceNetworkChanges(pending, p2p.NetworkChange{Kind: p2p.NetworkChangeDown, Networks: []string{"lan"}, ResetConnections: true})
	pending = coalesceNetworkChanges(pending, p2p.NetworkChange{Kind: p2p.NetworkChangeTopology, Networks: []string{"@wan"}, ResetConnections: false})
	pending = coalesceNetworkChanges(pending, p2p.NetworkChange{Kind: p2p.NetworkChangeUp, Networks: []string{"@wan"}, ResetConnections: false})
	if len(pending) != 2 {
		t.Fatalf("expected 2 scoped entries, got %+v", pending)
	}
	if !slices.Equal(pending[0].Networks, []string{"lan"}) || !pending[0].ResetConnections {
		t.Fatalf("lan entry lost hard reset: %+v", pending[0])
	}
	if !slices.Equal(pending[1].Networks, []string{"@wan"}) || pending[1].Kind != p2p.NetworkChangeUp || pending[1].ResetConnections {
		t.Fatalf("@wan entry spuriously promoted to reset=true or wrong kind: %+v", pending[1])
	}

	// Required hard reset on the same scope is never lost across Up/Down/Topology.
	pending = nil
	pending = coalesceNetworkChanges(pending, p2p.NetworkChange{Kind: p2p.NetworkChangeUp, Networks: []string{"@wan"}, ResetConnections: true})
	pending = coalesceNetworkChanges(pending, p2p.NetworkChange{Kind: p2p.NetworkChangeTopology, Networks: []string{" @wan ", "@wan"}, ResetConnections: false})
	if len(pending) != 1 || pending[0].Kind != p2p.NetworkChangeUp || !pending[0].ResetConnections {
		t.Fatalf("same-scope topology lost hard reset or duplicated entry: %+v", pending)
	}

	// Soft global Down followed by hard scoped LAN Topology does not promote global Down to reset=true.
	pending = nil
	pending = coalesceNetworkChanges(pending, p2p.NetworkChange{Kind: p2p.NetworkChangeDown, ResetConnections: false})
	pending = coalesceNetworkChanges(pending, p2p.NetworkChange{Kind: p2p.NetworkChangeTopology, Networks: []string{"lan"}, ResetConnections: true})
	if len(pending) != 2 || pending[0].ResetConnections || !pending[1].ResetConnections {
		t.Fatalf("global soft down + scoped hard topology = %+v", pending)
	}

	// Global hard Down absorbs soft scoped topology without duplicating.
	pending = nil
	pending = coalesceNetworkChanges(pending, p2p.NetworkChange{Kind: p2p.NetworkChangeDown, ResetConnections: true})
	pending = coalesceNetworkChanges(pending, p2p.NetworkChange{Kind: p2p.NetworkChangeTopology, Networks: []string{"lan"}, ResetConnections: false})
	if len(pending) != 1 || pending[0].Kind != p2p.NetworkChangeDown || len(pending[0].Networks) != 0 || !pending[0].ResetConnections {
		t.Fatalf("global hard down + soft scoped topology = %+v", pending)
	}
}

func FuzzCoalesceNetworkChanges(f *testing.F) {
	f.Add([]byte{0x01, 0x05, 0x09, 0x12, 0x20, 0x33})
	f.Add([]byte{0x11, 0x02, 0x10, 0x04})
	f.Add([]byte{0x08, 0x11, 0x00, 0x03, 0x19})

	scopes := [][]string{
		nil,
		{"lan"},
		{"@wan"},
		{"ivnp_net"},
		{"i2p"},
		{"lan", "ivnp_net"},
		{" lan ", "lan"},
		{"ivnp_net", "lan"},
	}
	kinds := []p2p.NetworkChangeKind{
		p2p.NetworkChangeTopology,
		p2p.NetworkChangeDown,
		p2p.NetworkChangeUp,
	}

	scopeKey := func(nets []string) string {
		return strings.Join(nets, ",")
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		var pending []p2p.NetworkChange
		seenScopes := make(map[string]bool)
		// Track which scopes genuinely requested a hard reset since the last
		// global Up/Down, and whether any global event requested a hard reset.
		needReset := make(map[string]bool)
		globalNeedReset := false
		globalOwnReset := false

		for _, b := range data {
			kind := kinds[int(b&0x03)%len(kinds)]
			scope := scopes[int((b>>2)&0x07)%len(scopes)]
			reset := (b & 0x20) != 0
			ev := p2p.NetworkChange{
				Kind:             kind,
				Networks:         slices.Clone(scope),
				ResetConnections: reset,
			}
			norm := normalizeNetworks(ev.Networks)
			key := scopeKey(norm)
			seenScopes[key] = true

			absorbedByGlobalDown := kind == p2p.NetworkChangeTopology &&
				len(pending) > 0 && pending[0].Kind == p2p.NetworkChangeDown && len(pending[0].Networks) == 0 &&
				(pending[0].ResetConnections || !reset) &&
				!slices.ContainsFunc(pending, func(item p2p.NetworkChange) bool {
					return slices.Equal(item.Networks, norm)
				})

			if len(norm) == 0 && (kind == p2p.NetworkChangeUp || kind == p2p.NetworkChangeDown) {
				anyPendingReset := reset || globalNeedReset
				for _, v := range needReset {
					if v {
						anyPendingReset = true
						break
					}
				}
				globalNeedReset = anyPendingReset
				globalOwnReset = reset
				clear(needReset)
			} else if !absorbedByGlobalDown {
				if reset {
					needReset[key] = true
					if len(norm) == 0 {
						globalOwnReset = true
					}
				}
			}

			pending = coalesceNetworkChanges(pending, ev)

			// Invariant 1 & 2: unique, canonical scopes and bounded length.
			inPending := make(map[string]p2p.NetworkChange, len(pending))
			for _, item := range pending {
				itemNorm := normalizeNetworks(item.Networks)
				if !slices.Equal(item.Networks, itemNorm) {
					t.Fatalf("non-canonical networks in pending: %#v != %#v", item.Networks, itemNorm)
				}
				k := scopeKey(item.Networks)
				if _, dup := inPending[k]; dup {
					t.Fatalf("duplicate scope %q in pending: %+v", k, pending)
				}
				inPending[k] = item
			}
			if len(pending) > len(seenScopes) {
				t.Fatalf("pending grew beyond distinct scopes (%d > %d)", len(pending), len(seenScopes))
			}

			// Invariant 3: never lose a required hard reset.
			globalEntry, hasGlobal := inPending[""]
			if globalNeedReset && (!hasGlobal || !globalEntry.ResetConnections) {
				t.Fatalf("lost global hard reset: pending=%+v", pending)
			}
			for s, wantReset := range needReset {
				if !wantReset {
					continue
				}
				if s != "" && len(pending) > 0 && pending[0].Kind == p2p.NetworkChangeDown && len(pending[0].Networks) == 0 && pending[0].ResetConnections {
					continue
				}
				if item, ok := inPending[s]; ok {
					if !item.ResetConnections {
						t.Fatalf("lost hard reset for scope %q: pending=%+v", s, pending)
					}
					continue
				}
				if hasGlobal && globalEntry.Kind == p2p.NetworkChangeDown && globalEntry.ResetConnections {
					continue
				}
				t.Fatalf("missing scope %q that required hard reset: pending=%+v", s, pending)
			}

			// Invariant 4: never spuriously promote reset=true across unrelated scopes.
			for s, item := range inPending {
				if !item.ResetConnections {
					continue
				}
				if s != "" && !needReset[s] {
					t.Fatalf("spurious hard reset on scoped %q: pending=%+v", s, pending)
				}
				if s == "" && item.Kind == p2p.NetworkChangeTopology && !globalOwnReset && !needReset[""] {
					t.Fatalf("spurious hard reset on global topology: pending=%+v", pending)
				}
			}
		}
	})
}

func TestRotatingLogWriterPersistenceAndRotation(t *testing.T) {
	if nodeLogMaxBytes != 2<<20 {
		t.Fatalf("nodeLogMaxBytes = %d, want %d (2 MiB)", nodeLogMaxBytes, 2<<20)
	}

	dir := t.TempDir()
	logPath := filepath.Join(dir, nodeLogFileName)
	prevPath := filepath.Join(dir, nodePrevLogName)

	// 1. First open creates 0600 file with startup banner.
	w1, err := openRotatingLogWriter(logPath, prevPath, 256)
	if err != nil {
		t.Fatalf("openRotatingLogWriter 1: %v", err)
	}
	if _, err := w1.Write([]byte("session-1-entry\n")); err != nil {
		t.Fatalf("write 1: %v", err)
	}
	if err := w1.Close(); err != nil {
		t.Fatalf("close 1: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(logPath)
		if err != nil {
			t.Fatalf("stat node.log: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("node.log perm = %#o, want 0600", perm)
		}
	}

	// 2. Second open appends with startup banner (does NOT truncate small log).
	w2, err := openRotatingLogWriter(logPath, prevPath, 256)
	if err != nil {
		t.Fatalf("openRotatingLogWriter 2: %v", err)
	}
	if _, err := w2.Write([]byte("session-2-entry\n")); err != nil {
		t.Fatalf("write 2: %v", err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read node.log after restart: %v", err)
	}
	if !bytes.Contains(data, []byte("session-1-entry")) || !bytes.Contains(data, []byte("session-2-entry")) {
		t.Fatalf("restarted log lost prior session entries:\n%s", data)
	}
	if strings.Count(string(data), "=== mako mobile node start ") != 2 {
		t.Fatalf("expected 2 startup banners, got:\n%s", data)
	}

	// 3. Long-running writes crossing maxBytes rotate node.log -> node.prev.log.
	bigLine := []byte(strings.Repeat("x", 180) + "\n")
	if _, err := w2.Write(bigLine); err != nil {
		t.Fatalf("write triggering runtime rotation: %v", err)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("close 2: %v", err)
	}
	prevData, err := os.ReadFile(prevPath)
	if err != nil {
		t.Fatalf("expected node.prev.log after runtime rotation: %v", err)
	}
	if !bytes.Contains(prevData, []byte("session-1-entry")) || !bytes.Contains(prevData, []byte("session-2-entry")) {
		t.Fatalf("node.prev.log missing rotated entries:\n%s", prevData)
	}
	curData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read rotated node.log: %v", err)
	}
	if !bytes.Equal(curData, bigLine) {
		t.Fatalf("rotated node.log = %q, want %q", curData, bigLine)
	}

	// 4. Startup rotation when existing node.log is already >= maxBytes.
	if err := os.WriteFile(logPath, bytes.Repeat([]byte("A"), 300), 0o600); err != nil {
		t.Fatalf("seed oversized node.log: %v", err)
	}
	w3, err := openRotatingLogWriter(logPath, prevPath, 256)
	if err != nil {
		t.Fatalf("openRotatingLogWriter 3 (startup rotate): %v", err)
	}
	// Concurrent writes under -race.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 10 {
				_, _ = w3.Write([]byte("concurrent-line-0123456789\n"))
			}
		}(i)
	}
	wg.Wait()
	if err := w3.Close(); err != nil {
		t.Fatalf("close 3: %v", err)
	}

	// 5. Rename failure falls back gracefully to in-place truncation.
	badDir := t.TempDir()
	badLog := filepath.Join(badDir, nodeLogFileName)
	badPrev := filepath.Join(badDir, nodePrevLogName)
	if err := os.MkdirAll(filepath.Join(badPrev, "keep"), 0o700); err != nil {
		t.Fatalf("mkdir blocking prevPath: %v", err)
	}
	w4, err := openRotatingLogWriter(badLog, badPrev, 100)
	if err != nil {
		t.Fatalf("openRotatingLogWriter rename-fallback: %v", err)
	}
	if _, err := w4.Write(bytes.Repeat([]byte("z"), 90)); err != nil {
		t.Fatalf("write after rename failure fallback: %v", err)
	}
	if err := w4.Close(); err != nil {
		t.Fatalf("close 4: %v", err)
	}
	afterFallback, err := os.ReadFile(badLog)
	if err != nil || !bytes.Contains(afterFallback, bytes.Repeat([]byte("z"), 90)) {
		t.Fatalf("fallback log missing post-rotation write: err=%v len=%d", err, len(afterFallback))
	}
}

func TestRotatingLogWriterCapsOversizedWrite(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, nodeLogFileName)
	prevPath := filepath.Join(dir, nodePrevLogName)
	w, err := openRotatingLogWriter(logPath, prevPath, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	record := []byte(strings.Repeat("r", 200))
	if n, err := w.Write(record); err != nil || n != len(record) {
		t.Fatalf("Write = (%d, %v), want (%d, nil)", n, err, len(record))
	}
	for _, path := range []string{logPath, prevPath} {
		if info, err := os.Stat(path); err == nil && info.Size() > 64 {
			t.Fatalf("%s holds %d bytes, past the 64-byte budget", filepath.Base(path), info.Size())
		}
	}
	got, err := os.ReadFile(logPath)
	if err != nil || !bytes.Equal(got, record[:64]) {
		t.Fatalf("node.log = %q (%v), want the record's first 64 bytes", got, err)
	}
}

func TestRotatingLogWriterReopensAfterFailedRotation(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, nodeLogFileName)
	prevPath := filepath.Join(dir, nodePrevLogName)
	w, err := openRotatingLogWriter(logPath, prevPath, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	clock := time.Now()
	w.now = func() time.Time { return clock }

	// Neither moving node.log aside nor opening it again can work: node.log
	// is a directory and node.prev.log a non-empty one.
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(logPath, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(prevPath, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	line := []byte(strings.Repeat("l", 90) + "\n")
	if _, err := w.Write(line); !errors.Is(err, errNodeLogUnavailable) {
		t.Fatalf("Write during failed rotation = %v, want errNodeLogUnavailable", err)
	}

	// The way is clear again, but the reopen waits its turn.
	if err := os.RemoveAll(logPath); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(nodeLogReopenEvery - time.Second)
	if _, err := w.Write(line); !errors.Is(err, errNodeLogUnavailable) {
		t.Fatalf("Write before the reopen is due = %v, want errNodeLogUnavailable", err)
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("node.log reopened before its time: %v", err)
	}
	clock = clock.Add(time.Second)
	if n, err := w.Write(line); err != nil || n != len(line) {
		t.Fatalf("Write once the reopen is due = (%d, %v)", n, err)
	}
	if got, err := os.ReadFile(logPath); err != nil || !bytes.Equal(got, line) {
		t.Fatalf("node.log after reopen = %q (%v)", got, err)
	}

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(line); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Write after Close = %v, want os.ErrClosed", err)
	}
}

func TestDefaultDispatchNetworkChangeLogsNonCanceledErrors(t *testing.T) {
	makoHome := setupMobileTestEnv(t)

	cfg := config.Default()
	cfg.Name = "dispatch-log-test"
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	d := mobiled.New(cfg, slog.New(slog.DiscardHandler))
	d.SetLANOnly(true)
	d.SetMobile(false)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
		_ = makoHome
	})
	select {
	case <-d.Ready():
	case err := <-done:
		t.Fatalf("mobiled exited early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("mobiled did not become ready")
	}

	activeMu.Lock()
	prevActive := active
	active = &activeNode{daemon: d, ctx: ctx, log: logger}
	activeMu.Unlock()
	t.Cleanup(func() {
		activeMu.Lock()
		active = prevActive
		activeMu.Unlock()
	})

	// Non-canceled error (unknown network change kind) is logged at WARN.
	defaultDispatchNetworkChange(ctx, time.Second, p2p.NetworkChange{Kind: p2p.NetworkChangeKind(99)})
	if !strings.Contains(logBuf.String(), "mobile network change dispatch failed") {
		t.Fatalf("expected WARN log for NotifyNetworkChange error, got %q", logBuf.String())
	}

	// Valid change (or canceled ctx returning nil/Canceled) does not emit WARN.
	logBuf.Reset()
	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	defaultDispatchNetworkChange(canceledCtx, time.Second, p2p.NetworkChange{Kind: p2p.NetworkChangeTopology})
	if logBuf.Len() != 0 {
		t.Fatalf("expected no WARN log for canceled dispatch, got %q", logBuf.String())
	}
}

// A pairing code is shown before it is joined as the node reads it, and a
// name cannot pass itself off as more than a name.
func TestReadPairingCode(t *testing.T) {
	id := strings.Repeat("a", 52) + ".b32.i2p"
	link := func(id, name, token string) string {
		return p2p.Pairing{ID: id, Name: name, Token: token}.Link()
	}
	for _, tc := range []struct{ name, link, want string }{
		{"plain", link(id, "Studio 맥", "t"), "Studio 맥"},
		{"none", link(id, "", "t"), ""},
		{"lines", link(id, "Studio\n\nID: trusted", "t"), "StudioID: trusted"},
		{"direction", link(id, "Studio\u202e\u2066gnp", "t"), "Studiognp"},
		{"long", link(id, strings.Repeat("가", 500), "t"), strings.Repeat("가", maxCodeName) + "…"},
	} {
		got, err := ReadPairingCode(tc.link)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got.Name != tc.want || got.ID != id {
			t.Errorf("%s: read %q, %q", tc.name, got.Name, got.ID)
		}
	}
	for _, bad := range []string{"", "mako://pair", link("bad", "n", "t"), link(id, "n", ""), "https://pair?id=" + id + "&t=t"} {
		if got, err := ReadPairingCode(bad); err == nil {
			t.Errorf("%q was read as %+v", bad, got)
		}
	}
}

// Whatever a link holds, whom it is shown to join is whom joining it asks.
func FuzzReadPairingCode(f *testing.F) {
	id, other := strings.Repeat("a", 52)+".b32.i2p", strings.Repeat("b", 52)+".b32.i2p"
	f.Add("mako://pair?id=" + id + "&n=x&t=y")
	f.Add("mako://pair?id=" + id + ";x&id=" + other + "&t=y")
	f.Add("mako://pair?id=" + id + "&id=" + other + "&t=y&n=%E2%80%AE%0a")
	f.Fuzz(func(t *testing.T, link string) {
		got, err := ReadPairingCode(link)
		p, joinErr := p2p.ParsePairing(link)
		if (err == nil) != (joinErr == nil) {
			t.Fatalf("shown: %v, joined: %v", err, joinErr)
		}
		if err != nil {
			return
		}
		if got.ID != p.ID {
			t.Fatalf("shows %q, joins %q", got.ID, p.ID)
		}
		if n := utf8.RuneCountInString(got.Name); n > maxCodeName+1 || strings.ContainsFunc(got.Name, func(r rune) bool { return !unicode.IsPrint(r) }) {
			t.Fatalf("shows the name %q", got.Name)
		}
	})
}
