package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/pkg/fsutil"
)

const (
	maxPendingRemoteForwardConns = 64
	remoteForwardAcceptTimeout   = 15 * time.Second
)

func newForwardToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("mako: no entropy for forward token: %v", err))
	}
	return hex.EncodeToString(b[:])
}

func isLocalhostName(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	return h == "localhost" || strings.HasSuffix(h, ".localhost")
}

func isForwardLoopbackHost(host string) bool {
	h := strings.TrimSpace(host)
	if h == "" || isLocalhostName(h) {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func validateUnixForwardPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", errors.New("unix socket path is empty")
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return "", errors.New("unix socket path contains control characters")
		}
	}
	p = fsutil.ExpandHome(p)
	if len(p) > 1024 {
		return "", errors.New("unix socket path is too long")
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return "", errors.New("unix socket path contains control characters")
		}
	}
	if !filepath.IsAbs(p) && !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("unix socket path %q must be absolute", p)
	}
	return filepath.Clean(p), nil
}

func canonicalizePathWithMissingTail(p string) string {
	clean := filepath.Clean(strings.TrimSpace(p))
	if clean == "" || clean == "." {
		return ""
	}
	cur := clean
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil && resolved != "" {
			out := filepath.Clean(resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return filepath.Clean(out)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func withinProtectedDir(cand, dir string) bool {
	if cand == "" || dir == "" {
		return false
	}
	if pathscope.Within(cand, dir) {
		return true
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return pathscope.Within(strings.ToLower(cand), strings.ToLower(dir))
	}
	return false
}

func sameProtectedPath(cand, file string) bool {
	if cand == "" || file == "" {
		return false
	}
	if cand == file {
		return true
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.EqualFold(cand, file)
	}
	return false
}

func (d *Daemon) protectedUnixPaths() (dirs, files []string) {
	addDir := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		c := filepath.Clean(p)
		if c != "" && c != "." && c != string(filepath.Separator) && !slices.Contains(dirs, c) {
			dirs = append(dirs, c)
		}
	}
	addFile := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		c := filepath.Clean(p)
		if c != "" && c != "." && !slices.Contains(files, c) {
			files = append(files, c)
		}
	}
	addRun := func(r string) {
		r = strings.TrimSpace(r)
		if r == "" {
			return
		}
		cleanRun := filepath.Clean(r)
		addDir(cleanRun)
		addDir(makoenv.CoreSocketDir(cleanRun))
		addDir(sessionSSHAgentDir(cleanRun))
		addFile(filepath.Join(cleanRun, "daemon.sock"))
		addFile(sshAgentProxyPath(cleanRun))
		addFile(filepath.Join(cleanRun, "hooks.sock"))
		addFile(filepath.Join(cleanRun, "live.sock"))
		addFile(filepath.Join(cleanRun, "agents.sock"))
		addFile(filepath.Join(cleanRun, agentCLISock))
	}

	var baseDirs []string
	if dir := d.syncDir(); dir != "" {
		baseDirs = append(baseDirs, dir)
	}
	if cfgDir, err := d.configDir(); err == nil && cfgDir != "" && !slices.Contains(baseDirs, cfgDir) {
		baseDirs = append(baseDirs, cfgDir)
	}
	for _, dir := range baseDirs {
		addDir(dir)
		if run, err := makoenv.RunDirPath(dir); err == nil && run != "" {
			addRun(run)
		}
		if legacy := makoenv.LegacyRunDir(dir); legacy != "" {
			addRun(legacy)
		}
	}

	addFile(d.socket)
	if d.socket != "" {
		sockDir := filepath.Clean(filepath.Dir(d.socket))
		if strings.HasPrefix(filepath.Base(sockDir), "mako-") || filepath.Base(sockDir) == "run" {
			addRun(sockDir)
		}
	}
	addFile(d.sshAgentProxy)
	if d.sshAgentProxy != "" {
		proxyDir := filepath.Clean(filepath.Dir(d.sshAgentProxy))
		if strings.HasPrefix(filepath.Base(proxyDir), "mako-") || filepath.Base(proxyDir) == "run" {
			addDir(proxyDir)
		}
	}
	addFile(d.liveSocket)
	addDir(d.liveRun)
	if d.liveRun != "" {
		addFile(filepath.Join(d.liveRun, "live.sock"))
	}
	addDir(d.hookRun)
	if d.hookRun != "" {
		addFile(filepath.Join(d.hookRun, "hooks.sock"))
	}
	addDir(d.projectAgents.tokenDir())
	addFile(d.projectAgents.socket)
	addFile(d.projectAgents.cliSocket)
	return dirs, files
}

func (d *Daemon) isProtectedDaemonUnixPath(candidate string) bool {
	cleanCand := filepath.Clean(strings.TrimSpace(candidate))
	if cleanCand == "" || cleanCand == "." {
		return false
	}
	canonCand := canonicalizePathWithMissingTail(cleanCand)
	protDirs, protFiles := d.protectedUnixPaths()

	for _, pfile := range protFiles {
		canonFile := canonicalizePathWithMissingTail(pfile)
		if sameProtectedPath(cleanCand, pfile) ||
			sameProtectedPath(canonCand, canonFile) ||
			sameProtectedPath(cleanCand, canonFile) ||
			sameProtectedPath(canonCand, pfile) {
			return true
		}
	}
	for _, pdir := range protDirs {
		canonDir := canonicalizePathWithMissingTail(pdir)
		if withinProtectedDir(cleanCand, pdir) ||
			withinProtectedDir(canonCand, canonDir) ||
			withinProtectedDir(cleanCand, canonDir) ||
			withinProtectedDir(canonCand, pdir) {
			return true
		}
	}

	// Enforce OS dev+inode SameFile checks against existing protected files,
	// socket entries inside protected directories, and existing protected
	// ancestor directories (defeating hardlinks, bind mounts, firmlinks, and
	// case-insensitive filesystems).
	var candInfos []os.FileInfo
	if fi, err := os.Lstat(cleanCand); err == nil {
		candInfos = append(candInfos, fi)
	}
	if fi, err := os.Stat(cleanCand); err == nil {
		candInfos = append(candInfos, fi)
	}
	if len(candInfos) > 0 {
		matchesCand := func(target os.FileInfo) bool {
			for _, ci := range candInfos {
				if os.SameFile(ci, target) {
					return true
				}
			}
			return false
		}
		for _, pfile := range protFiles {
			if pfi, err := os.Stat(pfile); err == nil && matchesCand(pfi) {
				return true
			}
		}
		for _, pdir := range protDirs {
			entries, err := os.ReadDir(pdir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if efi, err := os.Stat(filepath.Join(pdir, e.Name())); err == nil && matchesCand(efi) {
					return true
				}
			}
		}
	}

	var existingDirInfos []os.FileInfo
	for _, pdir := range protDirs {
		if pdi, err := os.Stat(pdir); err == nil {
			existingDirInfos = append(existingDirInfos, pdi)
		}
	}
	if len(existingDirInfos) > 0 {
		checkAncestors := func(start string) bool {
			cur := start
			for cur != "" {
				if afi, err := os.Stat(cur); err == nil {
					for _, pdi := range existingDirInfos {
						if os.SameFile(afi, pdi) {
							return true
						}
					}
				}
				parent := filepath.Dir(cur)
				if parent == cur {
					break
				}
				cur = parent
			}
			return false
		}
		if checkAncestors(cleanCand) || (canonCand != cleanCand && checkAncestors(canonCand)) {
			return true
		}
	}

	return false
}

// handleForwardDial connects stream to a loopback TCP endpoint or Unix domain
// socket on req.NodeId, sends ForwardConnected, and splices bytes end-to-end.
func (d *Daemon) handleForwardDial(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	req, err := protocol.Body[*protocol.ForwardDial](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	if isLocalOnlyAHP(ctx) && !d.local(req.GetNodeId()) {
		return fmt.Errorf("ahp scope is local; remote node %q is not allowed", req.GetNodeId())
	}

	unixRaw := strings.TrimSpace(req.GetUnixPath())
	port := int(req.GetPort())
	host := strings.TrimSpace(req.GetHost())
	if unixRaw != "" {
		if isExternalFrontEnd(ctx) {
			return errors.New("unix socket forwarding is not allowed on external front-ends")
		}
		if port != 0 || host != "" {
			return errors.New("forward_dial cannot specify both unix_path and TCP host/port")
		}
	} else {
		if port <= 0 || port > 65535 {
			return fmt.Errorf("%d is not a TCP port", port)
		}
		if !isForwardLoopbackHost(host) {
			return fmt.Errorf("forward target host %q must be a loopback address", host)
		}
	}

	if d.isDirectSSH(req.GetNodeId()) {
		if unixRaw != "" {
			return errors.New("unix socket forwarding requires makod on the target SSH host")
		}
		return d.handleDirectSSHForwardDial(ctx, stream, env, req.GetNodeId(), port)
	}
	if !d.local(req.GetNodeId()) {
		return d.relayToPeer(ctx, protocol.TypeForwardDial, req, stream)
	}

	var (
		conn         net.Conn
		connectedStr string
		resolvedUnix string
	)
	if unixRaw != "" {
		cleanUnix, verr := validateUnixForwardPath(unixRaw)
		if verr != nil {
			return verr
		}
		if fi, lerr := os.Lstat(cleanUnix); lerr == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing to forward symlink unix socket %q", cleanUnix)
			}
			if fi.Mode()&os.ModeSocket == 0 {
				return fmt.Errorf("unix forward target %q is not a socket", cleanUnix)
			}
		} else {
			return fmt.Errorf("dial unix socket %s: %w", cleanUnix, lerr)
		}
		if d.isProtectedDaemonUnixPath(cleanUnix) {
			return fmt.Errorf("refusing to forward protected daemon socket %q", cleanUnix)
		}
		canonUnix := canonicalizePathWithMissingTail(cleanUnix)
		if fi, lerr := os.Lstat(canonUnix); lerr != nil {
			return fmt.Errorf("dial unix socket %s: %w", canonUnix, lerr)
		} else if fi.Mode()&os.ModeSymlink != 0 || fi.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("refusing to forward non-socket path %q", canonUnix)
		}
		if d.isProtectedDaemonUnixPath(canonUnix) {
			return fmt.Errorf("refusing to forward protected daemon socket %q", cleanUnix)
		}
		dialer := net.Dialer{Timeout: tunnelDial}
		conn, err = dialer.DialContext(ctx, "unix", canonUnix)
		if err != nil {
			return fmt.Errorf("dial unix socket %s: %w", cleanUnix, err)
		}
		connectedStr = cleanUnix
		resolvedUnix = cleanUnix
	} else {
		conn, err = dialForwardLoopbackHost(ctx, host, port)
		if err != nil {
			return err
		}
		if conn.RemoteAddr() != nil {
			connectedStr = conn.RemoteAddr().String()
		} else {
			connectedStr = net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		}
	}

	if err := stream.Send(protocol.TypeForwardConnected, env.GetId(), &protocol.ForwardConnected{
		Addr:     connectedStr,
		UnixPath: resolvedUnix,
	}); err != nil {
		_ = conn.Close()
		return err
	}
	if err := transport.Splice(ctx, stream, conn); err != nil && !isClosed(err) {
		d.log.Debug("forward dial ended", "target", connectedStr, "err", err)
	}
	return io.EOF
}

func dialForwardLoopbackHost(ctx context.Context, host string, port int) (net.Conn, error) {
	h := strings.TrimSpace(host)
	if h == "" || isLocalhostName(h) {
		return dialLoopback(ctx, port)
	}
	ip := net.ParseIP(h)
	if ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("forward target host %q must be a loopback address", host)
	}
	dialer := net.Dialer{Timeout: tunnelDial}
	addr := net.JoinHostPort(ip.String(), strconv.Itoa(port))
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("nothing answers on %s: %w", addr, err)
	}
	return conn, nil
}

func (d *Daemon) handleDirectSSHForwardDial(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, nodeID string, port int) error {
	host, ctrl, _, _, err := d.ssh.directConnInfo(ctx, nodeID)
	if err != nil {
		return err
	}
	conn, err := sshremote.OpenPortTunnel(ctx, host, ctrl, port)
	if err != nil {
		return err
	}
	defer conn.Close()
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	if err := stream.Send(protocol.TypeForwardConnected, env.GetId(), &protocol.ForwardConnected{
		Addr: addr,
	}); err != nil {
		return err
	}
	if err := transport.Splice(ctx, stream, conn); err != nil && !isClosed(err) {
		d.log.Debug("ssh forward dial ended", "host", host.DisplayName(), "port", port, "err", err)
	}
	return io.EOF
}

// remoteForwards tracks active RemoteForwardListen listeners and their pending
// unclaimed client connections so stream closure or daemon shutdown cleans up
// every listener, pending socket, and Unix domain socket file immediately.
type remoteForwards struct {
	mu        sync.Mutex
	listeners map[string]*remoteForwardListener
}

type pendingRemoteConn struct {
	conn     net.Conn
	peerAddr string
	timer    *time.Timer
}

type remoteForwardListener struct {
	id        string
	ln        net.Listener
	boundAddr string
	boundPort int32
	unixPath  string

	mu      sync.Mutex
	closed  bool
	pending map[string]*pendingRemoteConn
}

func (rf *remoteForwardListener) addPending(conn net.Conn, onExpire func(string)) (string, bool) {
	acceptID := newForwardToken()
	peerAddr := ""
	if conn.RemoteAddr() != nil {
		peerAddr = conn.RemoteAddr().String()
	}
	rf.mu.Lock()
	defer rf.mu.Unlock()
	if rf.closed || len(rf.pending) >= maxPendingRemoteForwardConns {
		return "", false
	}
	if rf.pending == nil {
		rf.pending = make(map[string]*pendingRemoteConn)
	}
	timer := time.AfterFunc(remoteForwardAcceptTimeout, func() {
		if onExpire != nil {
			onExpire(acceptID)
		}
	})
	rf.pending[acceptID] = &pendingRemoteConn{
		conn:     conn,
		peerAddr: peerAddr,
		timer:    timer,
	}
	return acceptID, true
}

func (rf *remoteForwardListener) takePending(acceptID string) (net.Conn, string, bool) {
	rf.mu.Lock()
	entry, ok := rf.pending[acceptID]
	if ok {
		delete(rf.pending, acceptID)
	}
	rf.mu.Unlock()
	if !ok || entry == nil {
		return nil, "", false
	}
	if entry.timer != nil {
		entry.timer.Stop()
	}
	return entry.conn, entry.peerAddr, true
}

func (rf *remoteForwardListener) dropPending(acceptID string) {
	if conn, _, ok := rf.takePending(acceptID); ok && conn != nil {
		_ = conn.Close()
	}
}

func (rf *remoteForwardListener) close() {
	rf.mu.Lock()
	if rf.closed {
		rf.mu.Unlock()
		return
	}
	rf.closed = true
	pending := rf.pending
	rf.pending = nil
	rf.mu.Unlock()

	if rf.ln != nil {
		_ = rf.ln.Close()
	}
	for _, entry := range pending {
		if entry.timer != nil {
			entry.timer.Stop()
		}
		if entry.conn != nil {
			_ = entry.conn.Close()
		}
	}
}

func (f *remoteForwards) register(rf *remoteForwardListener) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listeners == nil {
		f.listeners = make(map[string]*remoteForwardListener)
	}
	f.listeners[rf.id] = rf
}

func (f *remoteForwards) closeListener(rf *remoteForwardListener) {
	if rf == nil {
		return
	}
	f.mu.Lock()
	if cur, ok := f.listeners[rf.id]; ok && cur == rf {
		delete(f.listeners, rf.id)
	}
	f.mu.Unlock()
	rf.close()
}

func (f *remoteForwards) claim(listenerID, acceptID string) (net.Conn, string, error) {
	if strings.TrimSpace(acceptID) == "" {
		return nil, "", errors.New("missing accept_id")
	}
	f.mu.Lock()
	var candidates []*remoteForwardListener
	if listenerID != "" {
		if rf, ok := f.listeners[listenerID]; ok {
			candidates = []*remoteForwardListener{rf}
		}
	} else {
		candidates = make([]*remoteForwardListener, 0, len(f.listeners))
		for _, rf := range f.listeners {
			candidates = append(candidates, rf)
		}
	}
	f.mu.Unlock()

	for _, rf := range candidates {
		if conn, peerAddr, ok := rf.takePending(acceptID); ok {
			return conn, peerAddr, nil
		}
	}
	return nil, "", fmt.Errorf("remote forward connection %q is no longer pending", acceptID)
}

func (f *remoteForwards) closeAll() {
	f.mu.Lock()
	all := make([]*remoteForwardListener, 0, len(f.listeners))
	for _, rf := range f.listeners {
		all = append(all, rf)
	}
	clear(f.listeners)
	f.mu.Unlock()
	for _, rf := range all {
		rf.close()
	}
}

func isStaleUnixSocketDialError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ECONNREFUSED) || os.IsNotExist(err) {
		return true
	}
	if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(10061)) {
		return true
	}
	return false
}

func prepareSafeUnixListener(cleanUnix string) (net.Listener, error) {
	if st, err := os.Lstat(cleanUnix); err == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing to overwrite symlink %q", cleanUnix)
		}
		if st.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("refusing to overwrite non-socket path %q", cleanUnix)
		}
		probe, derr := net.DialTimeout("unix", cleanUnix, 200*time.Millisecond)
		if derr == nil {
			_ = probe.Close()
			return nil, fmt.Errorf("unix socket %q is already listening", cleanUnix)
		}
		if !isStaleUnixSocketDialError(derr) {
			return nil, fmt.Errorf("refusing to unlink active or non-stream unix socket %q: %w", cleanUnix, derr)
		}
		if rerr := os.Remove(cleanUnix); rerr != nil && !os.IsNotExist(rerr) {
			return nil, rerr
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	ln, err := net.Listen("unix", cleanUnix)
	if err != nil {
		return nil, err
	}
	owned := transport.OwnListener(ln, cleanUnix)
	if runtime.GOOS != "windows" {
		if cerr := os.Chmod(cleanUnix, 0o600); cerr != nil {
			_ = owned.Close()
			return nil, cerr
		}
	}
	return owned, nil
}

// handleRemoteForwardListen binds a remote loopback TCP port or 0600 Unix
// socket on req.NodeId for the lifetime of stream, emitting RemoteForwardEvent
// notifications and tearing everything down immediately when stream closes.
func (d *Daemon) handleRemoteForwardListen(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	req, err := protocol.Body[*protocol.RemoteForwardListen](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	if isExternalFrontEnd(ctx) {
		return errors.New("remote_forward_listen is not allowed on external front-ends")
	}
	if d.isDirectSSH(req.GetNodeId()) {
		return errors.New("remote forwarding requires makod on the target SSH host")
	}
	if !d.local(req.GetNodeId()) {
		return d.relayToPeer(ctx, protocol.TypeRemoteForwardListen, req, stream)
	}

	unixRaw := strings.TrimSpace(req.GetUnixPath())
	bindHost := strings.TrimSpace(req.GetBindHost())
	bindPort := int(req.GetBindPort())

	var (
		ln        net.Listener
		boundAddr string
		boundPort int32
		cleanUnix string
	)
	if unixRaw != "" {
		if bindPort != 0 || bindHost != "" {
			return errors.New("remote_forward_listen cannot specify both unix_path and TCP bind_host/bind_port")
		}
		cleanUnix, err = validateUnixForwardPath(unixRaw)
		if err != nil {
			return err
		}
		if fi, lerr := os.Lstat(cleanUnix); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to bind symlink unix socket path %q", cleanUnix)
		}
		if d.isProtectedDaemonUnixPath(cleanUnix) {
			return fmt.Errorf("refusing to bind protected daemon socket path %q", cleanUnix)
		}
		canonUnix := canonicalizePathWithMissingTail(cleanUnix)
		if fi, lerr := os.Lstat(canonUnix); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to bind symlink unix socket path %q", canonUnix)
		}
		if d.isProtectedDaemonUnixPath(canonUnix) {
			return fmt.Errorf("refusing to bind protected daemon socket path %q", cleanUnix)
		}
		ln, err = prepareSafeUnixListener(canonUnix)
		if err != nil {
			return err
		}
		cleanUnix = canonUnix
		boundAddr = canonUnix
	} else {
		if bindPort < 0 || bindPort > 65535 {
			return fmt.Errorf("%d is not a valid TCP bind port", bindPort)
		}
		if !isForwardLoopbackHost(bindHost) {
			return fmt.Errorf("remote forward bind host %q must be a loopback address", bindHost)
		}
		listenHost := "127.0.0.1"
		if bindHost != "" && !isLocalhostName(bindHost) {
			ip := net.ParseIP(bindHost)
			if ip == nil || !ip.IsLoopback() {
				return fmt.Errorf("remote forward bind host %q must be a loopback address", bindHost)
			}
			listenHost = ip.String()
		}
		ln, err = net.Listen("tcp", net.JoinHostPort(listenHost, strconv.Itoa(bindPort)))
		if err != nil {
			return err
		}
		if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
			boundAddr = tcpAddr.IP.String()
			boundPort = int32(tcpAddr.Port)
		} else {
			boundAddr = ln.Addr().String()
		}
	}

	rf := &remoteForwardListener{
		id:        newForwardToken(),
		ln:        ln,
		boundAddr: boundAddr,
		boundPort: boundPort,
		unixPath:  cleanUnix,
	}
	d.forwards.register(rf)
	defer d.forwards.closeListener(rf)

	if err := stream.Send(protocol.TypeRemoteForwardEvent, env.GetId(), &protocol.RemoteForwardEvent{
		ListenerId: rf.id,
		BoundAddr:  rf.boundAddr,
		BoundPort:  rf.boundPort,
		UnixPath:   rf.unixPath,
	}); err != nil {
		return err
	}

	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			acceptID, ok := rf.addPending(conn, func(expiredID string) {
				rf.dropPending(expiredID)
			})
			if !ok {
				_ = conn.Close()
				continue
			}
			peerAddr := ""
			if conn.RemoteAddr() != nil {
				peerAddr = conn.RemoteAddr().String()
			}
			if serr := stream.Send(protocol.TypeRemoteForwardEvent, env.GetId(), &protocol.RemoteForwardEvent{
				ListenerId: rf.id,
				BoundAddr:  rf.boundAddr,
				BoundPort:  rf.boundPort,
				UnixPath:   rf.unixPath,
				AcceptId:   acceptID,
				PeerAddr:   peerAddr,
			}); serr != nil {
				rf.dropPending(acceptID)
				_ = stream.Close()
				return
			}
		}
	}()

	drain(ctx, stream, nil)
	return io.EOF
}

// handleRemoteForwardAccept claims an accepted net.Conn waiting under
// req.AcceptId, replies ForwardConnected, and splices bytes end-to-end.
func (d *Daemon) handleRemoteForwardAccept(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	req, err := protocol.Body[*protocol.RemoteForwardAccept](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	if isExternalFrontEnd(ctx) {
		return errors.New("remote_forward_accept is not allowed on external front-ends")
	}
	if d.isDirectSSH(req.GetNodeId()) {
		return errors.New("remote forwarding requires makod on the target SSH host")
	}
	if !d.local(req.GetNodeId()) {
		return d.relayToPeer(ctx, protocol.TypeRemoteForwardAccept, req, stream)
	}

	conn, peerAddr, err := d.forwards.claim(req.GetListenerId(), req.GetAcceptId())
	if err != nil {
		return err
	}
	if err := stream.Send(protocol.TypeForwardConnected, env.GetId(), &protocol.ForwardConnected{
		Addr: peerAddr,
	}); err != nil {
		_ = conn.Close()
		return err
	}
	if err := transport.Splice(ctx, stream, conn); err != nil && !isClosed(err) {
		d.log.Debug("remote forward accept ended", "peer", peerAddr, "err", err)
	}
	return io.EOF
}

// handleDetectSessionPorts inspects a running session's process tree and
// terminal screen to return listening TCP ports.
func (d *Daemon) handleDetectSessionPorts(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	if isLocalOnlyAHP(ctx) {
		if req, err := protocol.Body[*protocol.DetectSessionPorts](env); err == nil && !d.local(req.GetNodeId()) {
			return fmt.Errorf("ahp scope is local; remote node %q is not allowed", req.GetNodeId())
		}
	}
	return serveWithDirectCtx(d, ctx, stream, env, protocol.TypeDetectedSessionPorts, func(reqCtx context.Context, r *protocol.DetectSessionPorts) (*protocol.DetectedSessionPorts, error) {
		s, ok := d.scopedSession(r.GetNodeId(), r.GetSessionId())
		if !ok {
			if _, saved := d.scopedSavedRecord(r.GetNodeId(), r.GetSessionId()); saved {
				return nil, fmt.Errorf("session %q is stopped", r.GetSessionId())
			}
			return nil, fmt.Errorf("unknown session %q", r.GetSessionId())
		}
		if err := d.denyPeerSession(reqCtx, r.GetNodeId(), r.GetSessionId(), s.Info()); err != nil {
			return nil, err
		}
		if isLocalOnlyAHP(reqCtx) && !d.local(s.Info().GetNodeId()) {
			return nil, fmt.Errorf("ahp scope is local; remote node %q is not allowed", s.Info().GetNodeId())
		}
		ports := d.detectSessionListeningPorts(reqCtx, s)
		return &protocol.DetectedSessionPorts{
			SessionId: s.ID(),
			Ports:     ports,
		}, nil
	})
}

// handleForwardSSHAgent attaches a multiplexed SSH-agent stream to a live
// session's dynamic SSH-agent proxy socket and reverts cleanly when the stream
// closes.
func (d *Daemon) handleForwardSSHAgent(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	req, err := protocol.Body[*protocol.ForwardSSHAgent](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	if isExternalFrontEnd(ctx) {
		return errors.New("forward_ssh_agent is not allowed on external front-ends")
	}
	if !d.local(req.GetNodeId()) {
		if d.isDirectSSH(req.GetNodeId()) || d.ownsLocalSSHSession(req.GetNodeId(), req.GetSessionId()) {
			return errors.New("dynamic SSH agent forwarding requires makod on the target SSH host")
		}
		return d.relayToPeer(ctx, protocol.TypeForwardSSHAgent, req, stream)
	}

	s, ok := d.scopedSession(req.GetNodeId(), req.GetSessionId())
	if !ok {
		if _, saved := d.scopedSavedRecord(req.GetNodeId(), req.GetSessionId()); saved {
			return fmt.Errorf("session %q is stopped", req.GetSessionId())
		}
		return fmt.Errorf("unknown session %q", req.GetSessionId())
	}
	if err := d.denyPeerSession(ctx, req.GetNodeId(), req.GetSessionId(), s.Info()); err != nil {
		return err
	}
	if d.isLocalSSHSession(s.ID()) {
		return errors.New("dynamic SSH agent forwarding requires makod on the target SSH host")
	}
	if d.sandboxed(s.ID()) {
		return errors.New("cannot forward SSH agent into a sandboxed session")
	}
	switch s.Info().GetState() {
	case protocol.StateExited, protocol.StateStopped:
		return fmt.Errorf("session %q is not running", s.ID())
	}

	proxy, ok := d.sessionSSHAgents.get(s.ID())
	if !ok || proxy == nil {
		return fmt.Errorf("session %q has no dynamic SSH-agent socket", s.ID())
	}

	mux := newSSHAgentStreamMux(stream)
	if err := proxy.attachMux(mux); err != nil {
		return err
	}
	defer proxy.detachMux(mux)

	if err := stream.Send(protocol.TypeForwardConnected, env.GetId(), &protocol.ForwardConnected{
		Addr:     proxy.sockPath,
		UnixPath: proxy.sockPath,
	}); err != nil {
		return err
	}

	if err := mux.serveReplies(ctx); err != nil && !isClosed(err) {
		d.log.Debug("ssh-agent forward stream ended", "session", s.ID(), "err", err)
	}
	return io.EOF
}
