// Package openforward handles client-side execution of Mako open targets:
// automatic loopback TCP port forwarding for remote localhost OAuth URLs,
// chunked remote file staging into 0700 temporary folders, and recursion-safe
// OS opener invocation.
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
	u, err := url.Parse(strings.TrimSpace(rawURL))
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
	closeOnce    sync.Once
	closedCh     chan struct{}
}

func (t *activeTunnel) touch() {
	t.lastActivity.Store(time.Now().UnixNano())
}

func (t *activeTunnel) close() {
	t.closeOnce.Do(func() {
		for _, ln := range t.listeners {
			_ = ln.Close()
		}
		close(t.closedCh)
	})
}

// Options configures a Forwarder.
type Options struct {
	Dial        TunnelDialer
	IdleTimeout time.Duration // <= 0 disables automatic idle closing; 0 defaults to DefaultIdleTimeout unless DisableIdleTimeout is true
	DisableIdle bool
	DialTimeout time.Duration
	CheckPeriod time.Duration // optional override for tests
}

// Forwarder manages local loopback TCP forwarders for remote localhost URLs.
type Forwarder struct {
	dial        TunnelDialer
	idleTimeout time.Duration
	dialTimeout time.Duration
	checkPeriod time.Duration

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
	empty := make(chan struct{})
	close(empty)
	return &Forwarder{
		dial:        opts.Dial,
		idleTimeout: idle,
		dialTimeout: dialTimeout,
		checkPeriod: checkPeriod,
		tunnels:     map[tunnelKey]*activeTunnel{},
		allEmpty:    empty,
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

// ForwardURL inspects rawURL from originNodeID. When originNodeID is remote,
// noTunnel is false, and rawURL targets a loopback web port, it ensures a local
// loopback listener forwarding to originNodeID:port (preferring the exact same
// port on 127.0.0.1 whenever free) and returns the URL to open locally.
func (f *Forwarder) ForwardURL(ctx context.Context, localNodeID, originNodeID, rawURL string, noTunnel bool) (TunnelResult, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return TunnelResult{}, errors.New("empty URL")
	}
	isRemote := originNodeID != "" && originNodeID != localNodeID
	if noTunnel || !isRemote {
		return TunnelResult{URL: rawURL}, nil
	}
	u, remotePort, ok := LoopbackWebPort(rawURL)
	if !ok {
		return TunnelResult{URL: rawURL}, nil
	}
	localPort, hasIPv6, err := f.EnsureTunnel(ctx, originNodeID, remotePort)
	if err != nil {
		return TunnelResult{}, err
	}

	host := u.Hostname()
	lowerHost := strings.ToLower(host)
	preserveExact := localPort == remotePort && u.Port() != "" &&
		(lowerHost == "localhost" || lowerHost == "127.0.0.1" || strings.HasSuffix(lowerHost, ".localhost") || (lowerHost == "::1" && hasIPv6))
	outURL := rawURL
	if !preserveExact {
		outHost := host
		switch lowerHost {
		case "::1":
			if !hasIPv6 {
				outHost = "127.0.0.1"
			}
		case "0.0.0.0", "::":
			outHost = "127.0.0.1"
		}
		u.Host = net.JoinHostPort(outHost, strconv.Itoa(localPort))
		outURL = u.String()
	}
	return TunnelResult{
		URL:        outURL,
		Tunneled:   true,
		RemoteNode: originNodeID,
		RemotePort: remotePort,
		LocalPort:  localPort,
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

	listeners, localPort, hasIPv6, err := listenLoopbackPreferPort(remotePort)
	if err != nil {
		return 0, false, err
	}

	if len(f.tunnels) == 0 {
		f.allEmpty = make(chan struct{})
	}
	tun := &activeTunnel{
		key:       key,
		localPort: localPort,
		hasIPv6:   hasIPv6,
		listeners: listeners,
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

func isAddrInUse(err error) bool {
	if errors.Is(err, syscall.EADDRINUSE) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "address already in use")
}

func listenLoopbackPreferPort(wantPort int) (listeners []net.Listener, localPort int, hasIPv6 bool, err error) {
	ln4, err4 := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(wantPort)))
	if err4 == nil {
		port := ln4.Addr().(*net.TCPAddr).Port
		ln6, err6 := net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(port)))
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

	ln4, err = net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, 0, false, err
	}
	port := ln4.Addr().(*net.TCPAddr).Port
	if ln6, err6 := net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(port))); err6 == nil {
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
		tun.activeConns.Add(1)
		tun.touch()
		f.wg.Add(1)
		go func() {
			defer f.wg.Done()
			defer func() {
				tun.touch()
				tun.activeConns.Add(-1)
				_ = conn.Close()
			}()
			dialCtx, cancel := context.WithTimeout(context.Background(), f.dialTimeout)
			far, derr := f.dial(dialCtx, tun.key.node, tun.key.port)
			cancel()
			if derr != nil {
				return
			}
			stopOnClose := make(chan struct{})
			go func() {
				select {
				case <-tun.closedCh:
					_ = conn.Close()
					_ = far.Close()
				case <-stopOnClose:
				}
			}()
			_ = transport.Splice(context.Background(), conn, far)
			close(stopOnClose)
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
			last := time.Unix(0, tun.lastActivity.Load())
			if time.Since(last) >= f.idleTimeout {
				f.removeTunnel(tun)
				return
			}
		}
	}
}

func (f *Forwarder) removeTunnel(tun *activeTunnel) {
	tun.close()
	f.mu.Lock()
	if cur, ok := f.tunnels[tun.key]; ok && cur == tun {
		delete(f.tunnels, tun.key)
		if len(f.tunnels) == 0 {
			select {
			case <-f.allEmpty:
			default:
				close(f.allEmpty)
			}
		}
	}
	f.mu.Unlock()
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
	select {
	case <-f.allEmpty:
	default:
		close(f.allEmpty)
	}
	f.mu.Unlock()
	for _, tun := range list {
		tun.close()
	}
	f.wg.Wait()
	return nil
}

// RemoteBaseName extracts the clean base filename of a Unix or Windows remote
// path, rejecting root or directory-traversal names.
func RemoteBaseName(remotePath string) (string, error) {
	trimmed := strings.TrimSpace(remotePath)
	if trimmed == "" {
		return "", errors.New("remote file path is empty")
	}
	norm := strings.ReplaceAll(trimmed, `\`, `/`)
	norm = strings.TrimRight(norm, "/")
	if norm == "" || (len(norm) == 2 && norm[1] == ':') {
		return "", fmt.Errorf("remote path %q does not name a file", remotePath)
	}
	base := path.Base(norm)
	if base == "" || base == "." || base == ".." || base == "/" || strings.ContainsAny(base, `/\`) {
		return "", fmt.Errorf("invalid remote filename in %q", remotePath)
	}
	return base, nil
}

// DownloadRemoteFile downloads remotePath from nodeID using chunked
// ReadFile(raw=true) into a fresh 0700 temporary directory under tempRoot
// (os.TempDir() when empty), preserving its base filename.
func DownloadRemoteFile(ctx context.Context, c *client.Client, nodeID, remotePath, tempRoot string, chunkSize int64) (localPath string, err error) {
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
		piece, rerr := c.ReadFile(ctx, &protocol.ReadFile{
			NodeId: nodeID,
			Path:   remotePath,
			Offset: off,
			Raw:    true,
			Max:    chunkSize,
		})
		if rerr != nil {
			return "", rerr
		}
		if expectedSize < 0 {
			expectedSize = piece.GetSize()
		} else if piece.GetSize() != expectedSize {
			return "", fmt.Errorf("remote file %s changed size during download (%d -> %d)", base, expectedSize, piece.GetSize())
		}
		data := piece.GetData()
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

// SanitizeOpenerEnv strips BROWSER entries that invoke mako so desktop openers
// such as xdg-open can never recursively re-enter `mako open`.
func SanitizeOpenerEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, "BROWSER") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// OpenWithOS launches target in the local OS default browser or file handler.
// Tests MUST inject a custom opener function instead of calling OpenWithOS.
func OpenWithOS(ctx context.Context, target string) error {
	target = strings.TrimSpace(target)
	if target == "" {
		return errors.New("empty target to open")
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "open", target)
	case "windows":
		cmd = exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", target)
	default:
		cmd = exec.CommandContext(ctx, "xdg-open", target)
	}
	cmd.Env = SanitizeOpenerEnv(os.Environ())
	return cmd.Start()
}
