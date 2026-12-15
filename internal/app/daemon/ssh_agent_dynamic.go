package daemon

import (
	"bytes"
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

const (
	maxSessionSSHAgentSocketBytes = 96
	sshAgentMuxRequestTimeout     = 60 * time.Second
)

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

func (m *dynamicSSHAgents) remove(sessionID string) *sessionSSHAgentProxy {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev := m.by[sessionID]
	delete(m.by, sessionID)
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
// for sessionID and starts serving it in the background.
func (d *Daemon) startSessionSSHAgentProxy(sessionID, fallbackSock, expectedPath string) (string, string, func(), error) {
	return d.startSessionSSHAgentProxyWithRun("", sessionID, fallbackSock, expectedPath)
}

// startSessionSSHAgentProxyWithRun binds a per-session dynamic SSH-agent Unix
// socket for sessionID. When expectedPath is non-empty (during reattach), it
// validates expectedPath against either the daemon's current runDir or
// altRunDir (for pre-unification legacy run directories) and binds that exact
// socket path so surviving processes keep a live $SSH_AUTH_SOCK.
func (d *Daemon) startSessionSSHAgentProxyWithRun(altRunDir, sessionID, fallbackSock, expectedPath string) (string, string, func(), error) {
	if runtime.GOOS == "windows" || strings.TrimSpace(sessionID) == "" {
		return "", "", nil, nil
	}
	run, err := d.runDir()
	if err != nil || run == "" {
		return "", "", nil, err
	}
	dir, sockPath := sessionSSHAgentSocketPath(run, sessionID)
	if expectedPath != "" {
		cleanExp := filepath.Clean(expectedPath)
		matched := cleanExp == filepath.Clean(sockPath)
		if !matched && altRunDir != "" {
			_, altSock := sessionSSHAgentSocketPath(altRunDir, sessionID)
			matched = cleanExp == filepath.Clean(altSock)
		}
		if !matched {
			return "", "", nil, nil
		}
		sockPath = cleanExp
		dir = filepath.Dir(cleanExp)
	}

	// Close any previous proxy for sessionID before binding sockPath so its
	// OwnListener unlinks the old socket inode before we bind the replacement.
	if prev := d.sessionSSHAgents.remove(sessionID); prev != nil {
		prev.close()
	}

	if err := ensureSecurePrivateDir(dir); err != nil {
		return "", "", nil, err
	}
	ln, err := prepareSafeUnixListener(sockPath)
	if err != nil {
		return "", "", nil, err
	}

	fallbackSock = strings.TrimSpace(fallbackSock)
	if fallbackSock != "" {
		if !filepath.IsAbs(fallbackSock) || filepath.Clean(fallbackSock) == filepath.Clean(sockPath) {
			envSock := strings.TrimSpace(os.Getenv("SSH_AUTH_SOCK"))
			if filepath.IsAbs(envSock) && filepath.Clean(envSock) != filepath.Clean(sockPath) {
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
		sockPath:     sockPath,
		fallbackSock: fallbackSock,
		ln:           ln,
		ctx:          pCtx,
		cancel:       pCancel,
		sem:          make(chan struct{}, maxSSHAgentConns),
	}
	proxy.mu.Lock()
	proxy.stopCtxWatch = context.AfterFunc(pCtx, func() { proxy.closeInternal(false) })
	proxy.mu.Unlock()

	if prev := d.sessionSSHAgents.set(sessionID, proxy); prev != nil {
		prev.close()
	}
	go proxy.serve()

	stop := func() {
		d.sessionSSHAgents.removeIf(sessionID, proxy)
		proxy.close()
	}
	return sockPath, fallbackSock, stop, nil
}

type sessionSSHAgentProxy struct {
	sessionID    string
	sockPath     string
	fallbackSock string
	ln           net.Listener
	ctx          context.Context
	cancel       context.CancelFunc
	sem          chan struct{}

	mu           sync.RWMutex
	closed       bool
	stopCtxWatch func() bool
	activeMux    *sshAgentStreamMux

	closeOnce sync.Once
}

func (p *sessionSSHAgentProxy) close() {
	p.closeInternal(true)
}

func (p *sessionSSHAgentProxy) closeInternal(stopWatch bool) {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		stop := p.stopCtxWatch
		p.stopCtxWatch = nil
		mux := p.activeMux
		p.activeMux = nil
		p.mu.Unlock()

		if stopWatch && stop != nil {
			stop()
		}
		p.cancel()
		if mux != nil {
			mux.close()
		}
		if p.ln != nil {
			_ = p.ln.Close()
		}
	})
}

func (p *sessionSSHAgentProxy) attachMux(mux *sshAgentStreamMux) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return fmt.Errorf("session %q SSH-agent proxy is closed", p.sessionID)
	}
	if p.activeMux != nil && !p.activeMux.isClosed() {
		return &protocol.CodedError{
			Code:    protocol.CodeConflict,
			Message: fmt.Sprintf("session %q already has an active SSH-agent forward attached", p.sessionID),
		}
	}
	p.activeMux = mux
	return nil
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
	if p.closed {
		return nil
	}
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

func isSessionBindExtensionFrame(payload []byte) bool {
	return len(payload) > 5 && payload[0] == protocol.SSHAgentMsgExtension &&
		bytes.HasPrefix(payload[1:], []byte{0, 0, 0, 24}) &&
		string(payload[5:29]) == "session-bind@openssh.com"
}

func (p *sessionSSHAgentProxy) serveConn(conn net.Conn) {
	var (
		boundMux      *sshAgentStreamMux
		muxSessionID  uint32
		fallbackConn  net.Conn
		fallbackBound bool
	)
	closeFallback := func() {
		if fallbackConn != nil {
			_ = fallbackConn.Close()
			fallbackConn = nil
		}
		fallbackBound = false
	}
	closeMuxSession := func() {
		if boundMux != nil && muxSessionID != 0 {
			boundMux.closeSession(muxSessionID)
		}
		boundMux = nil
		muxSessionID = 0
	}
	defer func() {
		closeMuxSession()
		closeFallback()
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
		replyPayload := p.dispatchConnFrame(p.ctx, reqPayload, &boundMux, &muxSessionID, &fallbackConn, &fallbackBound, closeFallback, closeMuxSession)
		_ = conn.SetWriteDeadline(time.Now().Add(sshAgentIdleTimeout))
		if err := protocol.WriteSSHAgentFrame(conn, replyPayload, maxSSHAgentFrameSize); err != nil {
			return
		}
	}
}

func (p *sessionSSHAgentProxy) dispatchConnFrame(
	ctx context.Context,
	reqPayload []byte,
	boundMux **sshAgentStreamMux,
	muxSessionID *uint32,
	fallbackConn *net.Conn,
	fallbackBound *bool,
	closeFallback func(),
	closeMuxSession func(),
) []byte {
	if !protocol.IsAllowedSSHAgentRequest(reqPayload) {
		return []byte{protocol.SSHAgentMsgFailure}
	}
	if mux := p.currentMux(); mux != nil {
		closeFallback()
		if *boundMux != mux {
			closeMuxSession()
			*boundMux = mux
			*muxSessionID = mux.allocSessionID()
		}
		rep, err := mux.roundTrip(ctx, *muxSessionID, reqPayload)
		if err == nil && len(rep) > 0 {
			return rep
		}
		if mux.isClosed() {
			p.detachMux(mux)
			*boundMux = nil
			*muxSessionID = 0
		} else {
			closeMuxSession()
			return []byte{protocol.SSHAgentMsgFailure}
		}
	} else if *boundMux != nil {
		*boundMux = nil
		*muxSessionID = 0
	}

	if p.fallbackSock != "" {
		rep, err := roundTripPersistentUnixSSHAgent(ctx, p.fallbackSock, fallbackConn, fallbackBound, reqPayload)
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

func roundTripPersistentUnixSSHAgent(
	ctx context.Context,
	sockPath string,
	connPtr *net.Conn,
	hadSessionBind *bool,
	reqPayload []byte,
) ([]byte, error) {
	for attempt := 0; attempt < 2; attempt++ {
		reused := *connPtr != nil
		if !reused {
			dialer := net.Dialer{Timeout: 5 * time.Second}
			c, err := dialer.DialContext(ctx, "unix", sockPath)
			if err != nil {
				return nil, err
			}
			*connPtr = c
			*hadSessionBind = false
		}
		c := *connPtr
		rep, err := exchangeSSHAgentFrameOnConn(ctx, c, reqPayload)
		if err == nil {
			if isSessionBindExtensionFrame(reqPayload) && len(rep) > 0 && rep[0] != protocol.SSHAgentMsgFailure {
				*hadSessionBind = true
			}
			return rep, nil
		}
		_ = c.Close()
		*connPtr = nil
		wasBound := *hadSessionBind
		*hadSessionBind = false
		if !reused || wasBound || ctx.Err() != nil {
			return nil, err
		}
	}
	return nil, errors.New("ssh-agent upstream closed")
}

func exchangeSSHAgentFrameOnConn(ctx context.Context, c net.Conn, reqPayload []byte) ([]byte, error) {
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	_ = c.SetDeadline(time.Now().Add(sshAgentMuxRequestTimeout))
	if err := protocol.WriteSSHAgentFrame(c, reqPayload, maxSSHAgentFrameSize); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	rep, err := protocol.ReadSSHAgentFrame(c, maxSSHAgentFrameSize)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return rep, nil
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

func (m *sshAgentStreamMux) allocSessionID() uint32 {
	id := m.nextID.Add(1)
	if id == 0 {
		id = m.nextID.Add(1)
	}
	return id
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

func (m *sshAgentStreamMux) closeSession(sessionID uint32) {
	if sessionID == 0 || m.isClosed() {
		return
	}
	m.writeMu.Lock()
	werr := protocol.WriteSSHAgentMuxFrame(m.stream, sessionID, nil, maxSSHAgentFrameSize)
	m.writeMu.Unlock()
	if werr != nil {
		m.close()
	}
}

func (m *sshAgentStreamMux) roundTrip(ctx context.Context, sessionID uint32, reqPayload []byte) ([]byte, error) {
	if sessionID == 0 {
		sessionID = m.allocSessionID()
	}
	ch := make(chan []byte, 1)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errSSHAgentMuxClosed
	}
	m.pending[sessionID] = ch
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		if cur, ok := m.pending[sessionID]; ok && cur == ch {
			delete(m.pending, sessionID)
		}
		m.mu.Unlock()
	}()

	m.writeMu.Lock()
	werr := protocol.WriteSSHAgentMuxFrame(m.stream, sessionID, reqPayload, maxSSHAgentFrameSize)
	m.writeMu.Unlock()
	if werr != nil {
		m.close()
		return nil, werr
	}

	timer := time.NewTimer(sshAgentMuxRequestTimeout)
	defer timer.Stop()
	select {
	case rep := <-ch:
		return rep, nil
	case <-m.done:
		return nil, errSSHAgentMuxClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, context.DeadlineExceeded
	}
}

func (m *sshAgentStreamMux) serveReplies(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { m.close() })
	defer stop()
	defer m.close()

	for {
		sessionID, payload, err := protocol.ReadSSHAgentMuxFrame(m.stream, maxSSHAgentFrameSize)
		if err != nil {
			return err
		}
		if sessionID == 0 || len(payload) == 0 {
			continue
		}
		m.mu.Lock()
		ch, ok := m.pending[sessionID]
		if ok {
			delete(m.pending, sessionID)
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
