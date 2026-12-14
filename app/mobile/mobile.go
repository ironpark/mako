// Package mobile runs a mako node inside the Android app: the same daemon
// makod is, with its configuration in the app's own files, so the phone
// joins the mesh over IVNP as any machine does. The app then talks to it
// on its socket, in the protocol's frames, as the desktop app does to its
// own. gomobile binds it (`make android` in app/), which limits what it
// exports to strings, errors and the like.
package mobile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ironpark/mako/internal/app/mobiled"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// SocketBinder binds newly created OS socket file descriptors to a platform
// network (for example via Android's android.net.Network.bindSocket). Returning
// a non-nil error rejects the socket creation; nil leaves the socket on the
// bound network or system default.
type SocketBinder interface {
	BindSocket(fd int32, network, address string) error
}

type activeNode struct {
	daemon *mobiled.Daemon
	ctx    context.Context
}

var (
	mu      sync.Mutex
	stop    context.CancelFunc
	stopped chan struct{}
	socket  string
	name    string
	logFile *os.File

	activeMu sync.RWMutex
	active   *activeNode

	binderMu     sync.RWMutex
	socketBinder SocketBinder

	netChanges = newNetworkChangeCoalescer(250*time.Millisecond, 5*time.Second, defaultDispatchNetworkChange)
)

// SetSocketBinder registers (or clears, when nil) the platform socket binder
// applied to newly opened IVNP transport and local probe sockets.
func SetSocketBinder(binder SocketBinder) {
	binderMu.Lock()
	socketBinder = binder
	binderMu.Unlock()
}

func currentSocketBinder() SocketBinder {
	binderMu.RLock()
	b := socketBinder
	binderMu.RUnlock()
	return b
}

func mobileSocketControl(network, address string, c syscall.RawConn) error {
	if isLoopbackAddress(address) {
		return nil
	}
	binder := currentSocketBinder()
	if binder == nil {
		return nil
	}
	var bindErr error
	ctrlErr := c.Control(func(fd uintptr) {
		if fd > math.MaxInt32 {
			bindErr = errors.New("mobile: socket descriptor out of int32 range")
			return
		}
		bindErr = binder.BindSocket(int32(fd), network, address)
	})
	if ctrlErr != nil {
		return ctrlErr
	}
	return bindErr
}

func isLoopbackAddress(address string) bool {
	if address == "" {
		return false
	}
	host := strings.TrimSpace(address)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

// RefreshDiscovery asks the running node to look for missing LAN peers on resume.
func RefreshDiscovery() {
	activeMu.RLock()
	defer activeMu.RUnlock()
	if active != nil && active.daemon != nil {
		active.daemon.RefreshDiscovery()
	}
}

// NotifyNetworkChange queues a debounced OS network transition event for the
// running mobile daemon's embedded IVNP router.
//
// kind must be one of "topology", "up", or "down" (case-insensitive).
// networks is an optional comma-separated list of IVNP network names (for
// example "lan" or "ivnp_net,i2p"); "@wan" alone targets all non-LAN
// networks and empty targets all router networks.
// When resetConnections is true, stale transport sessions on affected networks
// are reset immediately without waiting for streaming RTO expiry.
func NotifyNetworkChange(kind, networks string, resetConnections bool) error {
	change, err := parseNetworkChange(kind, networks, resetConnections)
	if err != nil {
		return err
	}
	netChanges.enqueue(change)
	return nil
}

func parseNetworkChange(kind, networks string, resetConnections bool) (p2p.NetworkChange, error) {
	var parsedKind p2p.NetworkChangeKind
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "topology":
		parsedKind = p2p.NetworkChangeTopology
	case "up":
		parsedKind = p2p.NetworkChangeUp
	case "down":
		parsedKind = p2p.NetworkChangeDown
	default:
		return p2p.NetworkChange{}, fmt.Errorf("unknown network change kind %q", kind)
	}
	var nets []string
	if strings.TrimSpace(networks) != "" {
		seen := make(map[string]struct{})
		for part := range strings.SplitSeq(networks, ",") {
			name := strings.TrimSpace(part)
			if name == "" {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			nets = append(nets, name)
		}
		slices.Sort(nets)
	}
	return p2p.NetworkChange{
		Kind:             parsedKind,
		Networks:         nets,
		ResetConnections: resetConnections,
	}, nil
}

func defaultDispatchNetworkChange(ctx context.Context, timeout time.Duration, change p2p.NetworkChange) {
	activeMu.RLock()
	cur := active
	activeMu.RUnlock()
	if cur == nil || cur.daemon == nil {
		return
	}
	if ctx == nil {
		ctx = cur.ctx
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_ = cur.daemon.NotifyNetworkChange(reqCtx, change)
}

type networkChangeDispatchFn func(ctx context.Context, timeout time.Duration, change p2p.NetworkChange)

const defaultNetworkChangeMaxWait = 2 * time.Second

type networkChangeCoalescer struct {
	mu        sync.Mutex
	cond      *sync.Cond
	debounce  time.Duration
	maxWait   time.Duration
	timeout   time.Duration
	dispatch  networkChangeDispatchFn
	timer     *time.Timer
	firstAt   time.Time
	gen       uint64
	pending   []p2p.NetworkChange
	running   bool
	resetting int
}

func newNetworkChangeCoalescer(debounce, timeout time.Duration, dispatch networkChangeDispatchFn) *networkChangeCoalescer {
	c := &networkChangeCoalescer{
		debounce: debounce,
		maxWait:  defaultNetworkChangeMaxWait,
		timeout:  timeout,
		dispatch: dispatch,
	}
	c.cond = sync.NewCond(&c.mu)
	return c
}

func (c *networkChangeCoalescer) configure(debounce time.Duration, dispatch networkChangeDispatchFn) (time.Duration, networkChangeDispatchFn) {
	c.mu.Lock()
	prevDelay, prevDispatch := c.debounce, c.dispatch
	if debounce > 0 {
		c.debounce = debounce
	}
	if dispatch != nil {
		c.dispatch = dispatch
	}
	c.mu.Unlock()
	return prevDelay, prevDispatch
}

func (c *networkChangeCoalescer) armLocked() {
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	wait := c.debounce
	if c.maxWait > 0 && !c.firstAt.IsZero() {
		rem := c.maxWait - time.Since(c.firstAt)
		wait = min(wait, max(rem, 0))
	}
	c.gen++
	gen := c.gen
	c.timer = time.AfterFunc(wait, func() { c.flush(gen) })
}

func (c *networkChangeCoalescer) enqueue(change p2p.NetworkChange) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.resetting > 0 {
		return
	}
	c.pending = coalesceNetworkChanges(c.pending, change)
	if c.running {
		return
	}
	if c.firstAt.IsZero() {
		c.firstAt = time.Now()
	}
	c.armLocked()
}

func (c *networkChangeCoalescer) flush(gen uint64) {
	c.mu.Lock()
	if c.running || c.resetting > 0 || gen != c.gen || len(c.pending) == 0 {
		c.mu.Unlock()
		return
	}
	c.timer = nil
	c.firstAt = time.Time{}
	c.running = true
	batch := c.pending
	c.pending = nil
	dispatch := c.dispatch
	timeout := c.timeout
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		c.running = false
		if c.resetting == 0 && len(c.pending) > 0 {
			c.firstAt = time.Now()
			c.armLocked()
		}
		c.cond.Broadcast()
		c.mu.Unlock()
	}()

	activeMu.RLock()
	cur := active
	activeMu.RUnlock()
	var baseCtx context.Context
	if cur != nil {
		baseCtx = cur.ctx
	}
	for _, change := range batch {
		if baseCtx != nil && baseCtx.Err() != nil {
			break
		}
		if dispatch != nil {
			dispatch(baseCtx, timeout, change)
		}
	}
}

func (c *networkChangeCoalescer) reset() {
	c.mu.Lock()
	c.resetting++
	c.pending = nil
	c.firstAt = time.Time{}
	c.gen++
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	for c.running {
		c.cond.Wait()
	}
	c.pending = nil
	c.gen++
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.resetting--
	c.mu.Unlock()
}

func coalesceNetworkChanges(pending []p2p.NetworkChange, next p2p.NetworkChange) []p2p.NetworkChange {
	anyReset := next.ResetConnections
	for _, item := range pending {
		if item.ResetConnections {
			anyReset = true
			break
		}
	}
	// Global Up or Down supersedes all earlier queued transitions in the same burst.
	if len(next.Networks) == 0 && (next.Kind == p2p.NetworkChangeUp || next.Kind == p2p.NetworkChangeDown) {
		next.ResetConnections = anyReset
		return []p2p.NetworkChange{next}
	}
	// Once a global Down is queued in the burst, subsequent Topology events do
	// not restore connectivity; keep the global Down with merged reset flag.
	if next.Kind == p2p.NetworkChangeTopology && len(pending) == 1 &&
		pending[0].Kind == p2p.NetworkChangeDown && len(pending[0].Networks) == 0 {
		pending[0].ResetConnections = pending[0].ResetConnections || next.ResetConnections
		return pending
	}
	// Scoped Up/Down symmetrically clears conflicting queued transitions on the
	// same network set within the same burst.
	if len(next.Networks) > 0 && (next.Kind == p2p.NetworkChangeUp || next.Kind == p2p.NetworkChangeDown) {
		filtered := pending[:0]
		for _, item := range pending {
			if slices.Equal(item.Networks, next.Networks) &&
				(item.Kind == p2p.NetworkChangeUp || item.Kind == p2p.NetworkChangeDown || item.Kind == p2p.NetworkChangeTopology) {
				next.ResetConnections = next.ResetConnections || item.ResetConnections
				continue
			}
			filtered = append(filtered, item)
		}
		return append(filtered, next)
	}
	for i := range pending {
		if pending[i].Kind == next.Kind && slices.Equal(pending[i].Networks, next.Networks) {
			pending[i].ResetConnections = pending[i].ResetConnections || next.ResetConnections
			return pending
		}
	}
	return append(pending, next)
}

// Start runs the node, with its configuration in dir and its temporary
// files in cache, under name the first time it runs. It returns once the
// node listens on its socket. A node already running is left as it is.
func Start(dir, cache, nodeName string) error {
	mu.Lock()
	defer mu.Unlock()
	if stop != nil {
		return nil
	}
	// A phone has no home or temporary directory of its own: the app's
	// stand in, which only the app can reach.
	for k, v := range map[string]string{"MAKO_HOME": dir, "HOME": dir, "TMPDIR": cache} {
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	name = nodeName
	return start()
}

// start runs the node from its configuration as it is saved; mu is held.
func start() error {
	path, err := config.Path()
	if err != nil {
		return err
	}
	_, err = os.Stat(path)
	first := errors.Is(err, os.ErrNotExist)
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if first { // named after the phone, which Android calls localhost
		cfg.Name = name
		if err := config.Save(cfg); err != nil {
			return err
		}
	}
	netChanges.reset()
	ctx, cancel := context.WithCancel(context.Background())
	d := mobiled.New(cfg, slog.New(slog.NewTextHandler(logOut(), nil)))
	d.SetMobile(true)
	d.SetSocketControl(mobileSocketControl)
	done := make(chan struct{})
	failed := make(chan error, 1)
	go func() {
		defer close(done)
		failed <- d.Run(ctx)
	}()
	select {
	case <-d.Ready():
	case err := <-failed:
		cancel()
		// halt, which closes the log, is not called for a node that never
		// ran.
		if logFile != nil {
			logFile.Close()
			logFile = nil
		}
		if err == nil {
			err = errors.New("the node stopped as it started")
		}
		return err
	}
	activeMu.Lock()
	active = &activeNode{daemon: d, ctx: ctx}
	activeMu.Unlock()
	stop, stopped, socket = cancel, done, d.Socket()
	return nil
}

// Stop stops the node, and waits for it to.
func Stop() {
	mu.Lock()
	defer mu.Unlock()
	halt()
}

// halt stops the node; mu is held.
func halt() {
	if stop == nil {
		return
	}
	activeMu.Lock()
	active = nil
	activeMu.Unlock()
	stop()
	netChanges.reset()
	<-stopped
	stop, stopped, socket = nil, nil, ""
	if logFile != nil {
		logFile.Close()
		logFile = nil
	}
}

// Socket is the socket the node listens on for the app, "" while it is
// not running.
func Socket() string {
	mu.Lock()
	defer mu.Unlock()
	return socket
}

// Peers is the addresses the node always links to, a line each. It reads
// the configuration under mu, as Start and the edits write it: Start points
// the configuration's home at the app's files and names a new node, and a
// read between could make, and so claim, the configuration first.
func Peers() (string, error) {
	mu.Lock()
	defer mu.Unlock()
	cfg, err := config.Load()
	if err != nil {
		return "", err
	}
	return strings.Join(cfg.Peers, "\n"), nil
}

// DecompressFrame decompresses a zstd-packed Mako protocol frame payload,
// enforcing protocol.MaxFrameSize.
func DecompressFrame(data []byte) ([]byte, error) {
	return protocol.Decompress(data)
}

// AddPeer has the node link to addr: an IVNP .b32.i2p address, or a local
// host with its port (or the default port). Applied live when running so
// existing peer links and streams stay up.
func AddPeer(addr string) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return errors.New("no address")
	}
	return changeLive(
		func(cfg *config.Config) {
			if !slices.Contains(cfg.Peers, addr) {
				cfg.Peers = append(cfg.Peers, addr)
			}
		},
		func(d *mobiled.Daemon) { d.AddPeer(addr) },
	)
}

// RemovePeer stops the node linking to addr, which AddPeer added.
func RemovePeer(addr string) error {
	addr = strings.TrimSpace(addr)
	return changeLive(
		func(cfg *config.Config) {
			cfg.Peers = slices.DeleteFunc(cfg.Peers, func(p string) bool { return strings.TrimSpace(p) == addr })
		},
		func(d *mobiled.Daemon) { d.RemovePeer(addr) },
	)
}

// Rename names the node, as the mesh shows it, updating live peers without
// restarting the IVNP node.
func Rename(nodeName string) error {
	trimmed := strings.TrimSpace(nodeName)
	return changeLive(
		func(cfg *config.Config) { cfg.Name = trimmed },
		func(d *mobiled.Daemon) { d.Rename(trimmed) },
	)
}

// changeLive edits the saved configuration and applies the change directly to
// a running node without tearing down its IVNP router or active streams.
func changeLive(edit func(*config.Config), apply func(*mobiled.Daemon)) error {
	mu.Lock()
	defer mu.Unlock()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	edit(cfg)
	if err := config.Save(cfg); err != nil {
		return err
	}
	activeMu.RLock()
	cur := active
	activeMu.RUnlock()
	if cur != nil && cur.daemon != nil && apply != nil {
		apply(cur.daemon)
	}
	return nil
}

// logOut is where the node logs: node.log beside its configuration, begun
// again each time it starts, or nowhere; mu is held.
func logOut() io.Writer {
	dir, err := config.Dir()
	if err != nil {
		return io.Discard
	}
	f, err := os.OpenFile(filepath.Join(dir, "node.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return io.Discard
	}
	logFile = f
	return f
}
