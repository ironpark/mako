// Package openforward handles client-side execution of Mako open targets:
// automatic loopback TCP port forwarding for remote localhost and OAuth
// redirect_uri URLs, bounded remote file staging into 0700 temporary folders,
// passive-file allowlisting, and recursion-safe OS opener invocation.
package openforward

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

const (
	// DefaultIdleTimeout is how long an auto-forwarded loopback listener stays
	// open after its last active connection closes.
	DefaultIdleTimeout = 5 * time.Minute

	// DefaultDialTimeout bounds opening an upstream tunnel stream per connection.
	DefaultDialTimeout = 10 * time.Second

	// DefaultChunkSize is the raw ReadFile chunk size used when staging remote files.
	DefaultChunkSize = 2 << 20

	// DefaultMaxDownloadBytes caps remote OpenKindFile downloads (64 MiB).
	// Larger artifacts should be copied explicitly with `mako cp`.
	DefaultMaxDownloadBytes = 64 << 20

	// DefaultStageTTL is how long staged `mako-open-*` directories are retained
	// before opportunistic background sweeps remove them.
	DefaultStageTTL = 1 * time.Hour

	// DefaultMaxTunnels bounds the number of simultaneously forwarded ports on a
	// single Forwarder so a remote session cannot exhaust local loopback ports.
	DefaultMaxTunnels = 32

	// DefaultMaxConnsPerTunnel bounds concurrent in-flight TCP connections on one
	// forwarded port.
	DefaultMaxConnsPerTunnel = 64

	// OpenActiveEnv marks child desktop opener processes so recursive invocation
	// back into `mako open` / `mako-open` can be detected and refused.
	OpenActiveEnv = "MAKO_OPEN_ACTIVE"
)

// TunnelDialer opens a raw bidirectional stream to 127.0.0.1:port on nodeID.
type TunnelDialer func(ctx context.Context, nodeID string, port int) (io.ReadWriteCloser, error)

// ClientTunnelDialer returns a TunnelDialer backed by c.Tunnel.
func ClientTunnelDialer(c *client.Client) TunnelDialer {
	return func(ctx context.Context, nodeID string, port int) (io.ReadWriteCloser, error) {
		return c.Tunnel(ctx, &protocol.Tunnel{
			NodeId: nodeID,
			Port:   int32(port),
		})
	}
}

// IsLoopbackHost reports whether host names the machine's loopback (localhost,
// *.localhost, 127.0.0.0/8, ::1) or an unspecified bind address (0.0.0.0, ::).
func IsLoopbackHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

// IsSafeRemoteURL reports whether rawURL uses an allowlisted external scheme
// (http, https, or mailto) safe to pass to a desktop browser/opener when
// received from a session or remote node.
func IsSafeRemoteURL(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || strings.HasPrefix(trimmed, "-") {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return u.Host != ""
	case "mailto":
		return strings.TrimSpace(u.Opaque) != "" || u.Path != ""
	default:
		return false
	}
}

// IsSafeRemoteFile reports whether filename carries a passive media, document,
// or plain-text extension safe to open automatically without executing code or
// scripts on macOS, Windows, or Linux. Non-allowlisted files (such as
// .terminal, .command, .bat, .cmd, .exe, .vbs, .js, .py, .hta, .lnk, .desktop,
// .sh, .html, .svg, or extensionless binaries) must be revealed in the OS file
// manager instead of handed directly to the OS file handler.
func IsSafeRemoteFile(filename string) bool {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	switch ext {
	case ".pdf",
		".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp",
		".txt", ".md", ".log", ".csv", ".tsv", ".json",
		".mp3", ".wav", ".mp4", ".mov":
		return true
	default:
		return false
	}
}

// WebPort returns the target TCP port of u, falling back to its scheme default
// for http/https/ws/wss, or 0 for non-web schemes or invalid ports.
func WebPort(u *url.URL) int {
	if u == nil {
		return 0
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "ws", "wss":
	default:
		return 0
	}
	if rawPort := u.Port(); rawPort != "" {
		p, err := strconv.Atoi(rawPort)
		if err != nil || p <= 0 || p > 65535 {
			return 0
		}
		return p
	}
	switch scheme {
	case "https", "wss":
		return 443
	case "http", "ws":
		return 80
	default:
		return 0
	}
}

// LoopbackWebPort parses rawURL and returns its parsed URL and loopback TCP
// port when rawURL is an http/https/ws/wss URL targeting a loopback host.
func LoopbackWebPort(rawURL string) (*url.URL, int, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return nil, 0, false
	}
	if !IsLoopbackHost(u.Hostname()) {
		return nil, 0, false
	}
	port := WebPort(u)
	if port <= 0 {
		return nil, 0, false
	}
	return u, port, true
}

func isCallbackQueryParam(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "redirect_uri",
		"redirect_url",
		"callback",
		"callback_url",
		"return_to",
		"return_url",
		"next",
		"login_redirect_uri",
		"post_logout_redirect_uri",
		"reply_url",
		"wreply":
		return true
	default:
		return false
	}
}

func rewriteLoopbackTarget(u *url.URL, rawURL string, remotePort, localPort int, hasIPv6 bool) string {
	host := u.Hostname()
	lowerHost := strings.ToLower(host)
	preserveExact := localPort == remotePort && u.Port() != "" &&
		(lowerHost == "localhost" || lowerHost == "127.0.0.1" || strings.HasSuffix(lowerHost, ".localhost") || (lowerHost == "::1" && hasIPv6))
	if preserveExact {
		return rawURL
	}
	outHost := host
	if ip := net.ParseIP(lowerHost); ip != nil {
		if ip.Equal(net.IPv6loopback) && hasIPv6 {
			outHost = "::1"
		} else {
			// Listeners bind 127.0.0.1 (and optionally ::1), so rewrite 127.0.0.2,
			// 0.0.0.0, ::, or ::1-without-IPv6 to 127.0.0.1.
			outHost = "127.0.0.1"
		}
	}
	cp := *u
	cp.Host = net.JoinHostPort(outHost, strconv.Itoa(localPort))
	return cp.String()
}

type tunnelKey struct {
	node string
	port int
}

type activeTunnel struct {
	key          tunnelKey
	localPort    int
	hasIPv6      bool
	listeners    []net.Listener
	activeConns  atomic.Int64
	lastActivity atomic.Int64 // UnixNano
	ctx          context.Context
	cancel       context.CancelFunc
	closeOnce    sync.Once
	closedCh     chan struct{}
}

func (t *activeTunnel) touch() {
	t.lastActivity.Store(time.Now().UnixNano())
}

func (t *activeTunnel) close() {
	t.closeOnce.Do(func() {
		t.cancel()
		for _, ln := range t.listeners {
			_ = ln.Close()
		}
		close(t.closedCh)
	})
}

// Options configures a Forwarder.
type Options struct {
	Dial              TunnelDialer
	IdleTimeout       time.Duration // <= 0 disables automatic idle closing; 0 defaults to DefaultIdleTimeout unless DisableIdle is true
	DisableIdle       bool
	DialTimeout       time.Duration
	CheckPeriod       time.Duration                                    // optional override for tests
	MaxTunnels        int                                              // 0 defaults to DefaultMaxTunnels
	MaxConnsPerTunnel int                                              // 0 defaults to DefaultMaxConnsPerTunnel
	Listen            func(network, addr string) (net.Listener, error) // optional listener factory; defaults to net.Listen
}

// Forwarder manages local loopback TCP forwarders for remote localhost URLs.
type Forwarder struct {
	dial              TunnelDialer
	listen            func(network, addr string) (net.Listener, error)
	idleTimeout       time.Duration
	dialTimeout       time.Duration
	checkPeriod       time.Duration
	maxTunnels        int
	maxConnsPerTunnel int

	mu       sync.Mutex
	closed   bool
	tunnels  map[tunnelKey]*activeTunnel
	allEmpty chan struct{}
	wg       sync.WaitGroup
}

// New creates a Forwarder with the given options.
func New(opts Options) *Forwarder {
	idle := opts.IdleTimeout
	if !opts.DisableIdle && idle == 0 {
		idle = DefaultIdleTimeout
	}
	dialTimeout := cmp.Or(opts.DialTimeout, DefaultDialTimeout)
	checkPeriod := opts.CheckPeriod
	if checkPeriod <= 0 {
		checkPeriod = time.Second
		if idle > 0 && idle < 2*time.Second {
			checkPeriod = max(idle/4, 10*time.Millisecond)
		}
	}
	maxTunnels := opts.MaxTunnels
	if maxTunnels <= 0 {
		maxTunnels = DefaultMaxTunnels
	}
	maxConns := opts.MaxConnsPerTunnel
	if maxConns <= 0 {
		maxConns = DefaultMaxConnsPerTunnel
	}
	empty := make(chan struct{})
	close(empty)
	listenFn := opts.Listen
	if listenFn == nil {
		listenFn = net.Listen
	}
	return &Forwarder{
		dial:              opts.Dial,
		listen:            listenFn,
		idleTimeout:       idle,
		dialTimeout:       dialTimeout,
		checkPeriod:       checkPeriod,
		maxTunnels:        maxTunnels,
		maxConnsPerTunnel: maxConns,
		tunnels:           map[tunnelKey]*activeTunnel{},
		allEmpty:          empty,
	}
}

// TunnelResult describes how ForwardURL resolved a URL.
type TunnelResult struct {
	URL        string
	Tunneled   bool
	RemoteNode string
	RemotePort int
	LocalPort  int
}

// ForwardURL inspects rawURL from originNodeID. When originNodeID is remote and
// noTunnel is false, it forwards either:
//  1. a direct loopback web URL (http://localhost:<port>/...), or
//  2. an external OAuth/login URL carrying a loopback callback URL in query
//     parameters such as redirect_uri=http%3A%2F%2Flocalhost%3A<port>%2F...
//
// In both cases it binds the exact same port locally whenever free (keeping
// OAuth redirect_uri byte-for-byte unchanged) and rewrites only on fallback.
func (f *Forwarder) ForwardURL(ctx context.Context, localNodeID, originNodeID, rawURL string, noTunnel bool) (TunnelResult, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return TunnelResult{}, errors.New("empty URL")
	}
	isRemote := originNodeID != "" && originNodeID != localNodeID
	if noTunnel || !isRemote {
		return TunnelResult{URL: rawURL}, nil
	}
	if u, remotePort, ok := LoopbackWebPort(rawURL); ok {
		localPort, hasIPv6, err := f.EnsureTunnel(ctx, originNodeID, remotePort)
		if err != nil {
			return TunnelResult{}, err
		}
		return TunnelResult{
			URL:        rewriteLoopbackTarget(u, rawURL, remotePort, localPort, hasIPv6),
			Tunneled:   true,
			RemoteNode: originNodeID,
			RemotePort: remotePort,
			LocalPort:  localPort,
		}, nil
	}

	outer, err := url.Parse(rawURL)
	if err != nil || outer.Host == "" || outer.RawQuery == "" {
		return TunnelResult{URL: rawURL}, nil
	}
	switch strings.ToLower(outer.Scheme) {
	case "http", "https":
	default:
		return TunnelResult{URL: rawURL}, nil
	}

	tokens := strings.Split(outer.RawQuery, "&")
	var (
		anyTunneled     bool
		anyRewritten    bool
		firstRemotePort int
		firstLocalPort  int
	)
	for i, tok := range tokens {
		rawKey, rawVal, hasEq := strings.Cut(tok, "=")
		if !hasEq || rawVal == "" {
			continue
		}
		key, kerr := url.QueryUnescape(rawKey)
		if kerr != nil || !isCallbackQueryParam(key) {
			continue
		}
		val, verr := url.QueryUnescape(rawVal)
		if verr != nil {
			continue
		}
		cbURL, remotePort, ok := LoopbackWebPort(val)
		if !ok {
			continue
		}
		localPort, hasIPv6, terr := f.EnsureTunnel(ctx, originNodeID, remotePort)
		if terr != nil {
			return TunnelResult{}, terr
		}
		if !anyTunneled {
			anyTunneled = true
			firstRemotePort = remotePort
			firstLocalPort = localPort
		}
		rewrittenCB := rewriteLoopbackTarget(cbURL, val, remotePort, localPort, hasIPv6)
		if rewrittenCB != val {
			tokens[i] = rawKey + "=" + url.QueryEscape(rewrittenCB)
			anyRewritten = true
		}
	}
	if !anyTunneled {
		return TunnelResult{URL: rawURL}, nil
	}
	outURL := rawURL
	if anyRewritten {
		cp := *outer
		cp.RawQuery = strings.Join(tokens, "&")
		outURL = cp.String()
	}
	return TunnelResult{
		URL:        outURL,
		Tunneled:   true,
		RemoteNode: originNodeID,
		RemotePort: firstRemotePort,
		LocalPort:  firstLocalPort,
	}, nil
}

// EnsureTunnel starts (or reuses) a local loopback listener forwarding to
// nodeID:remotePort, returning the bound local port and whether IPv6 [::1] is
// also bound on that port.
func (f *Forwarder) EnsureTunnel(ctx context.Context, nodeID string, remotePort int) (int, bool, error) {
	if f == nil || f.dial == nil {
		return 0, false, errors.New("openforward: tunnel dialer is not configured")
	}
	if remotePort <= 0 || remotePort > 65535 {
		return 0, false, fmt.Errorf("invalid TCP port %d", remotePort)
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}

	var expired []*activeTunnel
	defer func() {
		for _, old := range expired {
			old.close()
		}
	}()

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, false, net.ErrClosed
	}
	key := tunnelKey{node: nodeID, port: remotePort}
	if existing, ok := f.tunnels[key]; ok {
		existing.touch()
		return existing.localPort, existing.hasIPv6, nil
	}

	if f.idleTimeout > 0 && len(f.tunnels) >= f.maxTunnels {
		now := time.Now()
		for k, cand := range f.tunnels {
			if cand.activeConns.Load() == 0 && now.Sub(time.Unix(0, cand.lastActivity.Load())) >= f.idleTimeout {
				delete(f.tunnels, k)
				expired = append(expired, cand)
			}
		}
	}
	if len(f.tunnels) >= f.maxTunnels {
		if len(f.tunnels) == 0 {
			f.signalAllEmptyLocked()
		}
		return 0, false, fmt.Errorf("openforward: maximum active forwarded ports (%d) reached", f.maxTunnels)
	}

	listeners, localPort, hasIPv6, err := listenLoopbackPreferPort(f.listen, remotePort)
	if err != nil {
		if len(f.tunnels) == 0 {
			f.signalAllEmptyLocked()
		}
		return 0, false, err
	}

	if len(f.tunnels) == 0 {
		f.allEmpty = make(chan struct{})
	}
	tunCtx, tunCancel := context.WithCancel(context.Background())
	tun := &activeTunnel{
		key:       key,
		localPort: localPort,
		hasIPv6:   hasIPv6,
		listeners: listeners,
		ctx:       tunCtx,
		cancel:    tunCancel,
		closedCh:  make(chan struct{}),
	}
	tun.touch()
	f.tunnels[key] = tun

	for _, ln := range listeners {
		f.wg.Add(1)
		go f.serveListener(ln, tun)
	}
	if f.idleTimeout > 0 {
		f.wg.Add(1)
		go f.reapIdle(tun)
	}
	return localPort, hasIPv6, nil
}

func (f *Forwarder) signalAllEmptyLocked() {
	select {
	case <-f.allEmpty:
	default:
		close(f.allEmpty)
	}
}

func isAddrInUse(err error) bool {
	if errors.Is(err, syscall.EADDRINUSE) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "address already in use")
}

func listenerPort(ln net.Listener) (int, error) {
	if ta, ok := ln.Addr().(*net.TCPAddr); ok {
		return ta.Port, nil
	}
	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(portStr)
}

func listenLoopbackPreferPort(listenFn func(network, addr string) (net.Listener, error), wantPort int) (listeners []net.Listener, localPort int, hasIPv6 bool, err error) {
	ln4, err4 := listenFn("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(wantPort)))
	if err4 == nil {
		port, perr := listenerPort(ln4)
		if perr != nil {
			_ = ln4.Close()
			return nil, 0, false, perr
		}
		ln6, err6 := listenFn("tcp6", net.JoinHostPort("::1", strconv.Itoa(port)))
		if err6 == nil {
			return []net.Listener{ln4, ln6}, port, true, nil
		}
		if !isAddrInUse(err6) {
			// IPv6 loopback is unavailable on this host; 127.0.0.1 alone owns the port.
			return []net.Listener{ln4}, port, false, nil
		}
		// Another local process already holds [::1]:wantPort; fall back to an ephemeral port
		// so http://localhost:<port> cannot hit the wrong local server over IPv6.
		_ = ln4.Close()
	}

	ln4, err = listenFn("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, 0, false, err
	}
	port, perr := listenerPort(ln4)
	if perr != nil {
		_ = ln4.Close()
		return nil, 0, false, perr
	}
	if ln6, err6 := listenFn("tcp6", net.JoinHostPort("::1", strconv.Itoa(port))); err6 == nil {
		return []net.Listener{ln4, ln6}, port, true, nil
	}
	return []net.Listener{ln4}, port, false, nil
}

func (f *Forwarder) serveListener(ln net.Listener, tun *activeTunnel) {
	defer f.wg.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		if tun.activeConns.Add(1) > int64(f.maxConnsPerTunnel) {
			tun.activeConns.Add(-1)
			_ = conn.Close()
			continue
		}
		tun.touch()
		f.wg.Add(1)
		go func() {
			defer f.wg.Done()
			defer func() {
				tun.touch()
				tun.activeConns.Add(-1)
				_ = conn.Close()
			}()
			dialCtx, cancel := context.WithTimeout(tun.ctx, f.dialTimeout)
			far, derr := f.dial(dialCtx, tun.key.node, tun.key.port)
			cancel()
			if derr != nil {
				return
			}
			stopClose := context.AfterFunc(tun.ctx, func() {
				_ = conn.Close()
				_ = far.Close()
			})
			defer stopClose()
			_ = transport.Splice(tun.ctx, conn, far)
		}()
	}
}

func (f *Forwarder) reapIdle(tun *activeTunnel) {
	defer f.wg.Done()
	tick := time.NewTicker(f.checkPeriod)
	defer tick.Stop()
	for {
		select {
		case <-tun.closedCh:
			return
		case <-tick.C:
			if tun.activeConns.Load() > 0 {
				tun.touch()
				continue
			}
			if f.tryReapIdleTunnel(tun) {
				return
			}
		}
	}
}

// tryReapIdleTunnel atomically verifies under f.mu that tun is still registered,
// has zero active connections, and has exceeded f.idleTimeout, removing it from
// f.tunnels before releasing f.mu and closing its listeners. This prevents any
// concurrent EnsureTunnel call from observing an already-closing tunnel.
func (f *Forwarder) tryReapIdleTunnel(tun *activeTunnel) bool {
	f.mu.Lock()
	cur, ok := f.tunnels[tun.key]
	if !ok || cur != tun {
		f.mu.Unlock()
		return true
	}
	if tun.activeConns.Load() > 0 {
		tun.touch()
		f.mu.Unlock()
		return false
	}
	last := time.Unix(0, tun.lastActivity.Load())
	if time.Since(last) < f.idleTimeout {
		f.mu.Unlock()
		return false
	}
	delete(f.tunnels, tun.key)
	if len(f.tunnels) == 0 {
		f.signalAllEmptyLocked()
	}
	f.mu.Unlock()

	tun.close()
	return true
}

// ActiveCount returns the number of currently active forwarded ports.
func (f *Forwarder) ActiveCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.tunnels)
}

// Wait blocks until all active tunnels have closed (e.g. via idle timeout) or
// ctx ends.
func (f *Forwarder) Wait(ctx context.Context) error {
	f.mu.Lock()
	empty := f.allEmpty
	f.mu.Unlock()
	select {
	case <-empty:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close stops all forwarded listeners and waits for active tunnel goroutines.
func (f *Forwarder) Close() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	f.closed = true
	list := make([]*activeTunnel, 0, len(f.tunnels))
	for k, tun := range f.tunnels {
		list = append(list, tun)
		delete(f.tunnels, k)
	}
	f.signalAllEmptyLocked()
	f.mu.Unlock()
	for _, tun := range list {
		tun.close()
	}
	f.wg.Wait()
	return nil
}

// RemoteBaseName extracts the clean base filename of a Unix or Windows remote
// path, rejecting root, colon/drive, NUL, or directory-traversal names.
func RemoteBaseName(remotePath string) (string, error) {
	trimmed := strings.TrimSpace(remotePath)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return "", errors.New("remote file path is empty or invalid")
	}
	norm := strings.ReplaceAll(trimmed, `\`, `/`)
	norm = strings.TrimRight(norm, "/")
	if norm == "" || (len(norm) == 2 && norm[1] == ':') {
		return "", fmt.Errorf("remote path %q does not name a file", remotePath)
	}
	base := path.Base(norm)
	if base == "" || base == "." || base == ".." || base == "/" || strings.ContainsAny(base, "/\\:\x00") {
		return "", fmt.Errorf("invalid remote filename in %q", remotePath)
	}
	return base, nil
}

var (
	stagedMu   sync.Mutex
	stagedDirs = map[string]time.Time{}
)

func trackStagedDir(dir string, now time.Time) {
	stagedMu.Lock()
	stagedDirs[dir] = now
	stagedMu.Unlock()
}

// SweepExpiredStagedDirs deletes tracked `mako-open-*` staging directories older
// than ttl (and any stale `mako-open-*` siblings in tempRoot older than ttl).
func SweepExpiredStagedDirs(tempRoot string, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	now := time.Now()
	var toRemove []string

	stagedMu.Lock()
	for dir, created := range stagedDirs {
		if now.Sub(created) >= ttl {
			toRemove = append(toRemove, dir)
			delete(stagedDirs, dir)
		}
	}
	stagedMu.Unlock()

	for _, dir := range toRemove {
		_ = os.RemoveAll(dir)
	}

	root := tempRoot
	if root == "" {
		root = os.TempDir()
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "mako-open-") {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil || now.Sub(info.ModTime()) < ttl {
			continue
		}
		_ = os.RemoveAll(filepath.Join(root, e.Name()))
	}
}

// CleanupAllStagedDirs removes all staged temporary directories tracked by this
// process (called when long-running listeners such as mako-gui or mako open
// --listen exit).
func CleanupAllStagedDirs() {
	stagedMu.Lock()
	dirs := make([]string, 0, len(stagedDirs))
	for dir := range stagedDirs {
		dirs = append(dirs, dir)
		delete(stagedDirs, dir)
	}
	stagedMu.Unlock()

	for _, dir := range dirs {
		_ = os.RemoveAll(dir)
	}
}

// DownloadRemoteFile downloads remotePath from nodeID using chunked
// ReadFile(raw=true) into a fresh 0700 temporary directory under tempRoot
// (os.TempDir() when empty), preserving its base filename and enforcing
// DefaultMaxDownloadBytes.
func DownloadRemoteFile(ctx context.Context, c *client.Client, nodeID, remotePath, tempRoot string, chunkSize int64) (localPath string, err error) {
	return DownloadRemoteFileWithLimit(ctx, c, nodeID, remotePath, tempRoot, chunkSize, DefaultMaxDownloadBytes)
}

// DownloadRemoteFileWithLimit is DownloadRemoteFile with an explicit maximum
// file size ceiling in bytes (<= 0 defaults to DefaultMaxDownloadBytes).
func DownloadRemoteFileWithLimit(ctx context.Context, c *client.Client, nodeID, remotePath, tempRoot string, chunkSize, maxBytes int64) (localPath string, err error) {
	if c == nil {
		return "", errors.New("nil daemon client")
	}
	base, err := RemoteBaseName(remotePath)
	if err != nil {
		return "", err
	}
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSize
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDownloadBytes
	}

	SweepExpiredStagedDirs(tempRoot, DefaultStageTTL)

	// Probe the first chunk before creating files on disk when possible, or clean
	// up the staging directory immediately on size-cap overflow.
	dir, err := os.MkdirTemp(tempRoot, "mako-open-*")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", err
	}

	dstPath := filepath.Join(dir, base)
	f, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()

	var (
		off          int64
		expectedSize int64 = -1
	)
	for {
		reqMax := min(chunkSize, maxBytes-off+1)
		if reqMax <= 0 {
			reqMax = 1
		}
		piece, rerr := c.ReadFile(ctx, &protocol.ReadFile{
			NodeId: nodeID,
			Path:   remotePath,
			Offset: off,
			Raw:    true,
			Max:    reqMax,
		})
		if rerr != nil {
			return "", rerr
		}
		if piece.GetSize() > maxBytes {
			return "", fmt.Errorf("remote file %s (%d bytes) exceeds %d bytes open limit; use `mako cp` instead", base, piece.GetSize(), maxBytes)
		}
		if expectedSize < 0 {
			expectedSize = piece.GetSize()
		} else if piece.GetSize() != expectedSize {
			return "", fmt.Errorf("remote file %s changed size during download (%d -> %d)", base, expectedSize, piece.GetSize())
		}
		data := piece.GetData()
		if off+int64(len(data)) > maxBytes {
			return "", fmt.Errorf("remote file %s exceeds %d bytes open limit; use `mako cp` instead", base, maxBytes)
		}
		if len(data) > 0 {
			if _, werr := f.Write(data); werr != nil {
				return "", werr
			}
			off += int64(len(data))
		}
		if !piece.GetTruncated() {
			break
		}
		if len(data) == 0 {
			return "", fmt.Errorf("unexpected empty chunk reading %s at offset %d", base, off)
		}
	}
	if expectedSize >= 0 && off != expectedSize {
		return "", fmt.Errorf("incomplete download of %s: got %d bytes, expected %d", base, off, expectedSize)
	}
	if serr := f.Sync(); serr != nil {
		return "", serr
	}
	closeFile := f
	f = nil
	if cerr := closeFile.Close(); cerr != nil {
		return "", cerr
	}
	trackStagedDir(dir, time.Now())
	return dstPath, nil
}

// HasDesktopOpener reports whether the current OS environment has a local GUI
// desktop opener available (always true on darwin/windows; requires DISPLAY or
// WAYLAND_DISPLAY on Unix).
func HasDesktopOpener(goos string, getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	switch goos {
	case "darwin", "windows":
		return true
	default:
		return strings.TrimSpace(getenv("DISPLAY")) != "" || strings.TrimSpace(getenv("WAYLAND_DISPLAY")) != ""
	}
}

// SanitizeOpenerEnv strips BROWSER entries (and any inherited OpenActiveEnv)
// so desktop openers such as xdg-open can never recursively re-enter `mako open`
// or `mako-open`.
func SanitizeOpenerEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if ok && (strings.EqualFold(k, "BROWSER") || strings.EqualFold(k, OpenActiveEnv)) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func startAndReapLauncher(cmd *exec.Cmd) error {
	cmd.Env = append(SanitizeOpenerEnv(os.Environ()), OpenActiveEnv+"=1")
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(250 * time.Millisecond):
		// Detached launcher is still running; the background Wait goroutine
		// reaps it on exit without SIGKILLing it when a short-lived CLI exits.
		return nil
	}
}

// OpenWithOS launches target in the local OS default browser or file handler.
// Tests MUST inject a custom opener function instead of calling OpenWithOS.
func OpenWithOS(ctx context.Context, target string) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return errors.New("empty target to open")
	}
	if strings.HasPrefix(target, "-") {
		return fmt.Errorf("refusing target with leading '-': %q", target)
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", "--", target)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
	default:
		cmd = exec.Command("xdg-open", target)
	}
	return startAndReapLauncher(cmd)
}

// RevealWithOS reveals filePath in the local OS file manager without executing
// or opening the file itself.
func RevealWithOS(ctx context.Context, filePath string) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return errors.New("empty file path to reveal")
	}
	if strings.HasPrefix(filePath, "-") {
		return fmt.Errorf("refusing path with leading '-': %q", filePath)
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", "-R", "--", filePath)
	case "windows":
		cmd = exec.Command("explorer.exe", "/select,"+filepath.Clean(filePath))
	default:
		dir := filepath.Dir(filePath)
		if strings.HasPrefix(dir, "-") {
			dir = "." + string(filepath.Separator) + dir
		}
		cmd = exec.Command("xdg-open", dir)
	}
	return startAndReapLauncher(cmd)
}
