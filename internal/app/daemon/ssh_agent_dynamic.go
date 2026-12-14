package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

const maxSessionSSHAgentSocketBytes = 96

var errSSHAgentMuxClosed = errors.New("ssh-agent stream mux closed")

// dynamicSSHAgents tracks live per-session dynamic SSH-agent proxies by session ID.
type dynamicSSHAgents struct {
	mu sync.Mutex
	by map[string]*sessionSSHAgentProxy
}

func (m *dynamicSSHAgents) get(sessionID string) (*sessionSSHAgentProxy, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.by[sessionID]
	return p, ok
}

func (m *dynamicSSHAgents) set(sessionID string, p *sessionSSHAgentProxy) *sessionSSHAgentProxy {
	m.mu.Lock()
	prev := m.by[sessionID]
	if m.by == nil {
		m.by = make(map[string]*sessionSSHAgentProxy)
	}
	m.by[sessionID] = p
	m.mu.Unlock()
	return prev
}

func (m *dynamicSSHAgents) removeIf(sessionID string, p *sessionSSHAgentProxy) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.by[sessionID]; ok && cur == p {
		delete(m.by, sessionID)
		return true
	}
	return false
}

func (m *dynamicSSHAgents) closeAll() {
	m.mu.Lock()
	all := make([]*sessionSSHAgentProxy, 0, len(m.by))
	for _, p := range m.by {
		all = append(all, p)
	}
	clear(m.by)
	m.mu.Unlock()
	for _, p := range all {
		p.close()
	}
}

func sessionSSHAgentFileName(sessionID string) (string, string) {
	safe := len(sessionID) > 0 && len(sessionID) <= 20
	for i := 0; safe && i < len(sessionID); i++ {
		c := sessionID[i]
		safe = (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' || c == '_'
	}
	if safe {
		return "sa-" + sessionID + ".sock", sessionID
	}
	sum := sha256.Sum256([]byte(sessionID))
	key := hex.EncodeToString(sum[:8])
	return "sa-" + key + ".sock", key
}

// sessionSSHAgentDir returns the directory holding per-session dynamic
// SSH-agent Unix sockets for runDir, falling back to a short user-owned /tmp
// path whenever runDir would push socket paths near the 104-byte sun_path limit.
func sessionSSHAgentDir(runDir string) string {
	cleanRun := filepath.Clean(runDir)
	inRun := filepath.Join(cleanRun, "sa")
	if runtime.GOOS == "windows" {
		return inRun
	}
	sample := filepath.Join(inRun, "sa-0123456789abcdef0123.sock")
	if len(sample) <= maxSessionSSHAgentSocketBytes {
		return inRun
	}
	sum := sha256.Sum256([]byte(cleanRun))
	return filepath.Join("/tmp", fmt.Sprintf("mako-sa-%d-%s", os.Getuid(), hex.EncodeToString(sum[:3])))
}

func sessionSSHAgentSocketPath(runDir, sessionID string) (dir, sockPath string) {
	dir = sessionSSHAgentDir(runDir)
	name, _ := sessionSSHAgentFileName(sessionID)
	return dir, filepath.Join(dir, name)
}

func ensureSecurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("unsafe socket dir %q: not a regular directory", dir)
	}
	if runtime.GOOS != "windows" {
		if !dirOwnedByCurrentUser(st) {
			return fmt.Errorf("unsafe socket dir %q: not owned by current user", dir)
		}
		if st.Mode().Perm() != 0o700 {
			if err := os.Chmod(dir, 0o700); err != nil {
				return err
			}
		}
	}
	return nil
}

// startSessionSSHAgentProxy binds a per-session dynamic SSH-agent Unix socket
// for sessionID and starts serving it in the background. When expectedPath is
// non-empty (such as during PTY reattach), it only binds if expectedPath
// matches the session's canonical dynamic proxy socket path.
func (d *Daemon) startSessionSSHAgentProxy(sessionID, fallbackSock, expectedPath string) (string, func(), error) {
	if runtime.GOOS == "windows" || strings.TrimSpace(sessionID) == "" {
		return "", nil, nil
	}
	run, err := d.runDir()
	if err != nil || run == "" {
		return "", nil, err
	}
	dir, sockPath := sessionSSHAgentSocketPath(run, sessionID)
	if expectedPath != "" && filepath.Clean(expectedPath) != filepath.Clean(sockPath) {
		return "", nil, nil
	}
	if err := ensureSecurePrivateDir(dir); err != nil {
		return "", nil, err
	}
	ln, boundPath, err := listenUnix(dir, filepath.Base(sockPath))
	if err != nil {
		return "", nil, err
	}
	if err := os.Chmod(boundPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(boundPath)
		return "", nil, err
	}

	fallbackSock = strings.TrimSpace(fallbackSock)
	if fallbackSock != "" {
		if !filepath.IsAbs(fallbackSock) || filepath.Clean(fallbackSock) == filepath.Clean(boundPath) {
			envSock := strings.TrimSpace(os.Getenv("SSH_AUTH_SOCK"))
			if filepath.IsAbs(envSock) && filepath.Clean(envSock) != filepath.Clean(boundPath) {
				fallbackSock = envSock
			} else {
				fallbackSock = ""
			}
		}
	}

	baseCtx := d.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	pCtx, pCancel := context.WithCancel(baseCtx)
	proxy := &sessionSSHAgentProxy{
		sessionID:    sessionID,
		sockPath:     boundPath,
		fallbackSock: fallbackSock,
		ln:           ln,
		ctx:          pCtx,
		cancel:       pCancel,
		sem:          make(chan struct{}, maxSSHAgentConns),
	}
	stopOnCtx := context.AfterFunc(pCtx, func() { proxy.close() })
	proxy.stopCtxWatch = stopOnCtx

	if prev := d.sessionSSHAgents.set(sessionID, proxy); prev != nil {
		prev.close()
	}
	go proxy.serve()

	stop := func() {
		d.sessionSSHAgents.removeIf(sessionID, proxy)
		proxy.close()
	}
	return boundPath, stop, nil
}

type sessionSSHAgentProxy struct {
	sessionID    string
	sockPath     string
	fallbackSock string
	ln           net.Listener
	ctx          context.Context
	cancel       context.CancelFunc
	stopCtxWatch func() bool
	sem          chan struct{}

	mu        sync.RWMutex
	activeMux *sshAgentStreamMux

	closeOnce sync.Once
}

func (p *sessionSSHAgentProxy) close() {
	p.closeOnce.Do(func() {
		if p.stopCtxWatch != nil {
			p.stopCtxWatch()
		}
		p.cancel()
		p.mu.Lock()
		mux := p.activeMux
		p.activeMux = nil
		p.mu.Unlock()
		if mux != nil {
			mux.close()
		}
		if p.ln != nil {
			_ = p.ln.Close()
		}
		if p.sockPath != "" {
			_ = os.Remove(p.sockPath)
		}
	})
}

func (p *sessionSSHAgentProxy) attachMux(mux *sshAgentStreamMux) {
	p.mu.Lock()
	prev := p.activeMux
	p.activeMux = mux
	p.mu.Unlock()
	if prev != nil && prev != mux {
		prev.close()
	}
}

func (p *sessionSSHAgentProxy) detachMux(mux *sshAgentStreamMux) {
	p.mu.Lock()
	if p.activeMux == mux {
		p.activeMux = nil
	}
	p.mu.Unlock()
	if mux != nil {
		mux.close()
	}
}

func (p *sessionSSHAgentProxy) currentMux() *sshAgentStreamMux {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.activeMux
}

func (p *sessionSSHAgentProxy) serve() {
	for {
		conn, err := p.ln.Accept()
		if err != nil {
			return
		}
		select {
		case p.sem <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		go p.serveConn(conn)
	}
}

func (p *sessionSSHAgentProxy) serveConn(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		<-p.sem
	}()
	stop := context.AfterFunc(p.ctx, func() { _ = conn.Close() })
	defer stop()

	for {
		_ = conn.SetReadDeadline(time.Now().Add(sshAgentIdleTimeout))
		reqPayload, err := protocol.ReadSSHAgentFrame(conn, maxSSHAgentFrameSize)
		if err != nil {
			return
		}
		replyPayload := p.dispatchFrame(p.ctx, reqPayload)
		_ = conn.SetWriteDeadline(time.Now().Add(sshAgentIdleTimeout))
		if err := protocol.WriteSSHAgentFrame(conn, replyPayload, maxSSHAgentFrameSize); err != nil {
			return
		}
	}
}

func (p *sessionSSHAgentProxy) dispatchFrame(ctx context.Context, reqPayload []byte) []byte {
	if mux := p.currentMux(); mux != nil {
		rep, err := mux.roundTrip(ctx, reqPayload)
		if err == nil && len(rep) > 0 {
			return rep
		}
		if mux.isClosed() {
			p.detachMux(mux)
		} else {
			return []byte{protocol.SSHAgentMsgFailure}
		}
	}
	if p.fallbackSock != "" {
		rep, err := roundTripUnixSSHAgent(ctx, p.fallbackSock, reqPayload)
		if err == nil && len(rep) > 0 {
			return rep
		}
	}
	return emptySSHAgentReply(reqPayload)
}

func emptySSHAgentReply(reqPayload []byte) []byte {
	if len(reqPayload) > 0 && reqPayload[0] == protocol.SSHAgentMsgRequestIdentities {
		return []byte{protocol.SSHAgentMsgIdentitiesAnswer, 0, 0, 0, 0}
	}
	return []byte{protocol.SSHAgentMsgFailure}
}

func roundTripUnixSSHAgent(ctx context.Context, sockPath string, reqPayload []byte) ([]byte, error) {
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(sshAgentIdleTimeout))
	if err := protocol.WriteSSHAgentFrame(conn, reqPayload, maxSSHAgentFrameSize); err != nil {
		return nil, err
	}
	return protocol.ReadSSHAgentFrame(conn, maxSSHAgentFrameSize)
}

type sshAgentStreamMux struct {
	stream  *transport.Stream
	writeMu sync.Mutex

	mu      sync.Mutex
	closed  bool
	done    chan struct{}
	nextID  atomic.Uint32
	pending map[uint32]chan []byte
}

func newSSHAgentStreamMux(stream *transport.Stream) *sshAgentStreamMux {
	return &sshAgentStreamMux{
		stream:  stream,
		done:    make(chan struct{}),
		pending: make(map[uint32]chan []byte),
	}
}

func (m *sshAgentStreamMux) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

func (m *sshAgentStreamMux) close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	close(m.done)
	clear(m.pending)
	m.mu.Unlock()
	_ = m.stream.Close()
}

func (m *sshAgentStreamMux) roundTrip(ctx context.Context, reqPayload []byte) ([]byte, error) {
	id := m.nextID.Add(1)
	if id == 0 {
		id = m.nextID.Add(1)
	}
	ch := make(chan []byte, 1)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errSSHAgentMuxClosed
	}
	m.pending[id] = ch
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.pending, id)
		m.mu.Unlock()
	}()

	m.writeMu.Lock()
	werr := protocol.WriteSSHAgentMuxFrame(m.stream, id, reqPayload, maxSSHAgentFrameSize)
	m.writeMu.Unlock()
	if werr != nil {
		m.close()
		return nil, werr
	}

	timer := time.NewTimer(sshAgentIdleTimeout)
	defer timer.Stop()
	select {
	case rep := <-ch:
		return rep, nil
	case <-m.done:
		return nil, errSSHAgentMuxClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return []byte{protocol.SSHAgentMsgFailure}, nil
	}
}

func (m *sshAgentStreamMux) serveReplies(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { m.close() })
	defer stop()
	defer m.close()

	for {
		reqID, payload, err := protocol.ReadSSHAgentMuxFrame(m.stream, maxSSHAgentFrameSize)
		if err != nil {
			return err
		}
		if reqID == 0 {
			// Reply to keepalive ping if needed or ignore empty ack.
			continue
		}
		m.mu.Lock()
		ch, ok := m.pending[reqID]
		if ok {
			delete(m.pending, reqID)
		}
		m.mu.Unlock()
		if ok {
			select {
			case ch <- payload:
			default:
			}
		}
	}
}

func gcSessionSSHAgentSockets(runDir string, keepSessionIDs map[string]bool) error {
	if runtime.GOOS == "windows" || runDir == "" {
		return nil
	}
	dir := sessionSSHAgentDir(runDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	keepFiles := make(map[string]bool, len(keepSessionIDs))
	for id := range keepSessionIDs {
		name, _ := sessionSSHAgentFileName(id)
		keepFiles[name] = true
	}
	var errs []error
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "sa-") || !strings.HasSuffix(name, ".sock") || keepFiles[name] {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
