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
	"unicode"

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
	log    *slog.Logger
}

var (
	mu      sync.Mutex
	stop    context.CancelFunc
	stopped chan struct{}
	socket  string
	name    string
	logFile io.Closer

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

func networkChangeKindName(kind p2p.NetworkChangeKind) string {
	switch kind {
	case p2p.NetworkChangeTopology:
		return "topology"
	case p2p.NetworkChangeDown:
		return "down"
	case p2p.NetworkChangeUp:
		return "up"
	default:
		return fmt.Sprintf("unknown(%d)", kind)
	}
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
	if err := cur.daemon.NotifyNetworkChange(reqCtx, change); err != nil && !errors.Is(err, context.Canceled) {
		logger := cur.log
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("mobile network change dispatch failed",
			"kind", networkChangeKindName(change.Kind),
			"networks", change.Networks,
			"reset", change.ResetConnections,
			"err", err,
		)
	}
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

func normalizeNetworks(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	seen := make(map[string]struct{}, len(raw))
	for _, s := range raw {
		name := strings.TrimSpace(s)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return out
}

func coalesceNetworkChanges(pending []p2p.NetworkChange, next p2p.NetworkChange) []p2p.NetworkChange {
	next.Networks = normalizeNetworks(next.Networks)
	// Global Up or Down supersedes all earlier queued transitions in the same burst,
	// carrying forward any pending hard reset so none is dropped.
	if len(next.Networks) == 0 && (next.Kind == p2p.NetworkChangeUp || next.Kind == p2p.NetworkChangeDown) {
		for _, item := range pending {
			if item.ResetConnections {
				next.ResetConnections = true
				break
			}
		}
		return []p2p.NetworkChange{next}
	}
	// Scoped Up/Down symmetrically replaces any earlier queued transition on the
	// exact same network scope, preserving ResetConnections strictly for that scope.
	if len(next.Networks) > 0 && (next.Kind == p2p.NetworkChangeUp || next.Kind == p2p.NetworkChangeDown) {
		filtered := make([]p2p.NetworkChange, 0, len(pending)+1)
		for _, item := range pending {
			if slices.Equal(item.Networks, next.Networks) {
				next.ResetConnections = next.ResetConnections || item.ResetConnections
				continue
			}
			filtered = append(filtered, item)
		}
		return append(filtered, next)
	}
	// Topology merges into an existing transition on the exact same scope
	// (preserving its Kind and OR-ing ResetConnections for that scope only), or
	// is absorbed by a leading global Down when it adds no new per-scope reset.
	if next.Kind == p2p.NetworkChangeTopology {
		for i := range pending {
			if slices.Equal(pending[i].Networks, next.Networks) {
				pending[i].ResetConnections = pending[i].ResetConnections || next.ResetConnections
				if i == 0 && pending[0].Kind == p2p.NetworkChangeDown && len(pending[0].Networks) == 0 && pending[0].ResetConnections {
					// Upgrading a leading global Down to ResetConnections=true subsumes
					// any queued scoped Topology transitions on still-down scopes.
					pending = slices.DeleteFunc(pending, func(item p2p.NetworkChange) bool {
						return item.Kind == p2p.NetworkChangeTopology && len(item.Networks) > 0
					})
				}
				return pending
			}
		}
		if len(pending) > 0 && pending[0].Kind == p2p.NetworkChangeDown && len(pending[0].Networks) == 0 &&
			(pending[0].ResetConnections || !next.ResetConnections) {
			return pending
		}
		return append(pending, next)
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
	logger := slog.New(slog.NewTextHandler(logOut(), nil))
	d := mobiled.New(cfg, logger)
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
	active = &activeNode{daemon: d, ctx: ctx, log: logger}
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

// PairingCode is whom a pairing code's link joins, to be shown before it is
// joined. The name is what the link says; the ID is what the node joined
// must prove to be.
type PairingCode struct {
	Name string
	ID   string
}

// maxCodeName is the most of a pairing code's name that is shown, in runes.
const maxCodeName = 64

// ReadPairingCode reads a pairing code's link as joining it does, without
// joining it. Whoever made the link chose its name, so what could disguise
// the rest of what is shown is left out: characters that do not print, or
// that turn the direction of text, and all past a computer's name's length.
func ReadPairingCode(link string) (*PairingCode, error) {
	p, err := p2p.ParsePairing(link)
	if err != nil {
		return nil, err
	}
	name := []rune(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, p.Name))
	if len(name) > maxCodeName {
		name = append(name[:maxCodeName], '…')
	}
	return &PairingCode{Name: strings.TrimSpace(string(name)), ID: p.ID}, nil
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

const (
	nodeLogMaxBytes int64 = 2 << 20 // 2 MiB
	nodeLogFileName       = "node.log"
	nodePrevLogName       = "node.prev.log"
)

// nodeLogReopenEvery is how often a writer whose file could not be reopened
// after a rotation tries again.
const nodeLogReopenEvery = 5 * time.Second

// rotatingLogWriter appends to path, moving it to prevPath once it would grow
// past maxBytes, so the two together hold at most 2*maxBytes.
type rotatingLogWriter struct {
	mu       sync.Mutex
	path     string
	prevPath string
	maxBytes int64
	file     *os.File // nil while a failed reopen waits for retryAt
	size     int64
	closed   bool
	retryAt  time.Time
	now      func() time.Time // time.Now but in tests
}

func openRotatingLogWriter(path, prevPath string, maxBytes int64) (*rotatingLogWriter, error) {
	if maxBytes <= 0 {
		maxBytes = nodeLogMaxBytes
	}
	f, size, err := openLogFile(path, prevPath, maxBytes, 0, false)
	if err != nil {
		return nil, err
	}
	w := &rotatingLogWriter{
		path:     path,
		prevPath: prevPath,
		maxBytes: maxBytes,
		file:     f,
		size:     size,
		now:      time.Now,
	}
	banner := fmt.Sprintf("=== mako mobile node start %s ===\n", time.Now().UTC().Format(time.RFC3339))
	if size > 0 {
		banner = "\n" + banner
	}
	_, _ = w.Write([]byte(banner))
	return w, nil
}

// openLogFile opens path for appending and returns it with its size, first
// moving it to prevPath when rotate is set or it holds too much to take need
// more bytes within maxBytes. A rename that fails truncates path in place
// instead.
func openLogFile(path, prevPath string, maxBytes, need int64, rotate bool) (*os.File, int64, error) {
	if !rotate {
		if info, err := os.Stat(path); err == nil && info.Size() > 0 {
			rotate = info.Size() >= maxBytes || info.Size()+need > maxBytes
		}
	}
	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if rotate {
		if err := os.Rename(path, prevPath); err != nil {
			flags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
		}
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, 0, err
	}
	var size int64
	if info, err := f.Stat(); err == nil {
		size = info.Size()
	}
	return f, size, nil
}

// Write appends p, rotating first if it would not fit. A record longer than
// maxBytes is cut to its first maxBytes, so no write breaks the budget. While
// the file cannot be reopened after a rotation, records are dropped and the
// open is tried again every nodeLogReopenEvery.
func (w *rotatingLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}
	n := len(p)
	if int64(len(p)) > w.maxBytes {
		p = p[:w.maxBytes]
	}
	rotate := w.file != nil && w.size > 0 && w.size+int64(len(p)) > w.maxBytes
	if rotate {
		_ = w.file.Close()
		w.file = nil
	}
	if w.file == nil {
		if err := w.reopenLocked(rotate, int64(len(p))); err != nil {
			return 0, err
		}
	}
	written, err := w.file.Write(p)
	w.size += int64(written)
	if err != nil {
		return written, err
	}
	return n, nil
}

// reopenLocked opens the file again to take need more bytes, rotating it if
// asked or if it is too full, unless a failed open still waits for retryAt.
func (w *rotatingLogWriter) reopenLocked(rotate bool, need int64) error {
	now := w.now()
	if !rotate && now.Before(w.retryAt) {
		return errNodeLogUnavailable
	}
	f, size, err := openLogFile(w.path, w.prevPath, w.maxBytes, need, rotate)
	if err != nil {
		w.retryAt = now.Add(nodeLogReopenEvery)
		return fmt.Errorf("%w: %w", errNodeLogUnavailable, err)
	}
	w.file, w.size, w.retryAt = f, size, time.Time{}
	return nil
}

var errNodeLogUnavailable = errors.New("node log unavailable")

func (w *rotatingLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// logOut opens the persistent rotating node.log beside the node's
// configuration (appending across restarts and rotating to node.prev.log at
// 2 MiB), or returns io.Discard on failure; mu is held.
func logOut() io.Writer {
	dir, err := config.Dir()
	if err != nil {
		return io.Discard
	}
	w, err := openRotatingLogWriter(
		filepath.Join(dir, nodeLogFileName),
		filepath.Join(dir, nodePrevLogName),
		nodeLogMaxBytes,
	)
	if err != nil {
		return io.Discard
	}
	logFile = w
	return w
}
