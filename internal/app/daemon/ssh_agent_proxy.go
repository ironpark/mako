package daemon

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

const (
	sshAgentProxySockName = "ssh-agent.sock"
	maxSSHAgentConns      = 32
	sshAgentIdleTimeout   = 30 * time.Second
	maxSSHAgentFrameSize  = 256 << 10 // 256 KiB
)

var (
	errSSHAgentSignDenied    = errors.New("ssh-agent proxy: signing payload denied by sandbox policy")
	errSSHAgentOpDenied      = errors.New("ssh-agent proxy: operation denied in sandbox")
	errSSHAgentNoUpstream    = errors.New("ssh-agent proxy: upstream SSH_AUTH_SOCK is unavailable")
	errSSHAgentFrameTooLarge = errors.New("ssh-agent proxy: invalid or oversized wire frame")
)

func sshAgentProxyPath(runDir string) string {
	return filepath.Join(runDir, sshAgentProxySockName)
}

type sshAgentProxy struct {
	agent        agent.ExtendedAgent
	sem          chan struct{}
	idleTimeout  time.Duration
	maxFrameSize uint32
}

func newSSHAgentProxy(ag agent.ExtendedAgent, maxConns int, idleTimeout time.Duration, maxFrameSize uint32) *sshAgentProxy {
	if maxConns <= 0 {
		maxConns = maxSSHAgentConns
	}
	if idleTimeout <= 0 {
		idleTimeout = sshAgentIdleTimeout
	}
	if maxFrameSize == 0 {
		maxFrameSize = maxSSHAgentFrameSize
	}
	return &sshAgentProxy{
		agent:        ag,
		sem:          make(chan struct{}, maxConns),
		idleTimeout:  idleTimeout,
		maxFrameSize: maxFrameSize,
	}
}

func (p *sshAgentProxy) serve(ctx context.Context, ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		select {
		case p.sem <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		go func(c net.Conn) {
			defer func() {
				_ = c.Close()
				<-p.sem
			}()
			stop := context.AfterFunc(ctx, func() { _ = c.Close() })
			defer stop()
			wrapped := newBoundedSSHAgentConn(c, p.idleTimeout, p.maxFrameSize)
			_ = agent.ServeAgent(p.agent, wrapped)
		}(conn)
	}
}

// boundedSSHAgentConn wraps a client net.Conn with per-operation idle
// read/write deadlines and a stateful SSH-agent wire-frame reader that checks
// every 4-byte big-endian uint32 message length prefix at message boundaries
// before passing it to agent.ServeAgent.
type boundedSSHAgentConn struct {
	net.Conn
	idleTimeout time.Duration
	maxFrame    uint32

	header     [4]byte
	headerHave int
	headerSent int
	remaining  uint32
	failed     bool
}

func newBoundedSSHAgentConn(conn net.Conn, idleTimeout time.Duration, maxFrame uint32) *boundedSSHAgentConn {
	return &boundedSSHAgentConn{
		Conn:        conn,
		idleTimeout: idleTimeout,
		maxFrame:    maxFrame,
	}
}

func (c *boundedSSHAgentConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if c.failed {
		return 0, errSSHAgentFrameTooLarge
	}
	if c.remaining == 0 && c.headerSent < 4 {
		for c.headerHave < 4 {
			if c.idleTimeout > 0 {
				_ = c.Conn.SetReadDeadline(time.Now().Add(c.idleTimeout))
			}
			n, err := c.Conn.Read(c.header[c.headerHave:4])
			c.headerHave += n
			if c.headerHave < 4 {
				if err != nil {
					if c.headerHave > 0 && errors.Is(err, io.EOF) {
						return 0, io.ErrUnexpectedEOF
					}
					return 0, err
				}
			}
		}
		frameLen := binary.BigEndian.Uint32(c.header[:])
		if frameLen == 0 || frameLen > c.maxFrame {
			c.failed = true
			_ = c.Conn.Close()
			return 0, errSSHAgentFrameTooLarge
		}
		c.remaining = frameLen
	}
	if c.headerSent < 4 {
		n := copy(p, c.header[c.headerSent:4])
		c.headerSent += n
		return n, nil
	}
	if c.idleTimeout > 0 {
		_ = c.Conn.SetReadDeadline(time.Now().Add(c.idleTimeout))
	}
	want := len(p)
	if uint64(want) > uint64(c.remaining) {
		want = int(c.remaining)
	}
	n, err := c.Conn.Read(p[:want])
	c.remaining -= uint32(n)
	if c.remaining == 0 {
		c.headerHave = 0
		c.headerSent = 0
	}
	return n, err
}

func (c *boundedSSHAgentConn) Write(p []byte) (int, error) {
	if c.idleTimeout > 0 {
		_ = c.Conn.SetWriteDeadline(time.Now().Add(c.idleTimeout))
	}
	return c.Conn.Write(p)
}

// listenSSHAgentProxy serves the daemon's filtered SSH-agent proxy on
// <runDir>/ssh-agent.sock (0600 inside 0700 runDir) until ctx ends.
// Sandboxed sessions in workspace-ssh mode connect here instead of to the
// host's raw SSH_AUTH_SOCK, preventing forged Mako node-certificate signatures
// and mutating agent operations.
func (d *Daemon) listenSSHAgentProxy(ctx context.Context, runDir string) {
	ln, path, err := listenUnix(runDir, sshAgentProxySockName)
	if err != nil {
		d.log.Warn("ssh-agent proxy: not listening", "err", err)
		return
	}
	if err := os.Chmod(path, 0o600); err != nil {
		d.log.Warn("ssh-agent proxy: chmod failed", "path", path, "err", err)
		_ = ln.Close()
		return
	}
	d.sshAgentProxy = path
	context.AfterFunc(ctx, func() { _ = ln.Close() })

	filtered := newFilteredSSHAgent(path, func() string { return os.Getenv("SSH_AUTH_SOCK") })
	srv := newSSHAgentProxy(filtered, maxSSHAgentConns, sshAgentIdleTimeout, maxSSHAgentFrameSize)
	go srv.serve(ctx, ln)
}

// filteredSSHAgent proxies read-only key listing and strictly allowlisted
// signing requests to an upstream SSH agent while blocking mutating operations
// and arbitrary data signing (such as Mako node certificates).
type filteredSSHAgent struct {
	proxyPath string
	upstream  func() string
}

var _ agent.ExtendedAgent = (*filteredSSHAgent)(nil)

func newFilteredSSHAgent(proxyPath string, upstream func() string) *filteredSSHAgent {
	return &filteredSSHAgent{
		proxyPath: proxyPath,
		upstream:  upstream,
	}
}

func (f *filteredSSHAgent) dialUpstream() (net.Conn, error) {
	sock := ""
	if f.upstream != nil {
		sock = f.upstream()
	}
	if sock == "" || !filepath.IsAbs(sock) {
		return nil, errSSHAgentNoUpstream
	}
	if f.proxyPath != "" && filepath.Clean(sock) == filepath.Clean(f.proxyPath) {
		return nil, errSSHAgentNoUpstream
	}
	conn, err := net.DialTimeout("unix", sock, 5*time.Second)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(sshAgentIdleTimeout))
	return conn, nil
}

func (f *filteredSSHAgent) List() ([]*agent.Key, error) {
	conn, err := f.dialUpstream()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return agent.NewClient(conn).List()
}

func (f *filteredSSHAgent) Sign(key ssh.PublicKey, data []byte) (*ssh.Signature, error) {
	if !isAllowedSSHSignData(data) {
		return nil, errSSHAgentSignDenied
	}
	conn, err := f.dialUpstream()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return agent.NewClient(conn).Sign(key, data)
}

func (f *filteredSSHAgent) SignWithFlags(key ssh.PublicKey, data []byte, flags agent.SignatureFlags) (*ssh.Signature, error) {
	if !isAllowedSSHSignData(data) {
		return nil, errSSHAgentSignDenied
	}
	conn, err := f.dialUpstream()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return agent.NewClient(conn).SignWithFlags(key, data, flags)
}

func (f *filteredSSHAgent) Add(agent.AddedKey) error       { return errSSHAgentOpDenied }
func (f *filteredSSHAgent) Remove(ssh.PublicKey) error     { return errSSHAgentOpDenied }
func (f *filteredSSHAgent) RemoveAll() error               { return errSSHAgentOpDenied }
func (f *filteredSSHAgent) Lock([]byte) error              { return errSSHAgentOpDenied }
func (f *filteredSSHAgent) Unlock([]byte) error            { return errSSHAgentOpDenied }
func (f *filteredSSHAgent) Signers() ([]ssh.Signer, error) { return nil, errSSHAgentOpDenied }
func (f *filteredSSHAgent) Extension(string, []byte) ([]byte, error) {
	return nil, errSSHAgentOpDenied
}

// isAllowedSSHSignData enforces an explicit denylist for Mako domain-separated
// payloads (such as "mako-node-cert/1\x00...") and a positive structural
// allowlist accepting ONLY:
//  1. RFC 4252 §7 SSH_MSG_USERAUTH_REQUEST publickey signing payloads (including
//     OpenSSH publickey-hostbound-v00@openssh.com), or
//  2. OpenSSH SSHSIG payloads (used by git commit -S / ssh-keygen -Y sign).
func isAllowedSSHSignData(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	if bytes.HasPrefix(data, []byte("mako-")) {
		return false
	}
	if isOpenSSHSSHSIGSignData(data) {
		return true
	}
	return isRFC4252UserauthSignData(data)
}

// isOpenSSHSSHSIGSignData validates the OpenSSH PROTOCOL.sshsig signing blob:
// "SSHSIG" || string(namespace) || string(reserved) || string(hash_algorithm) || string(H(message)).
func isOpenSSHSSHSIGSignData(data []byte) bool {
	rest, ok := bytes.CutPrefix(data, []byte("SSHSIG"))
	if !ok {
		return false
	}
	namespace, rest, ok := readSSHWireString(rest)
	if !ok || len(namespace) == 0 {
		return false
	}
	reserved, rest, ok := readSSHWireString(rest)
	if !ok || len(reserved) != 0 {
		return false
	}
	hashAlgo, rest, ok := readSSHWireString(rest)
	if !ok {
		return false
	}
	switch string(hashAlgo) {
	case "sha256", "sha512":
	default:
		return false
	}
	hash, rest, ok := readSSHWireString(rest)
	if !ok || len(hash) == 0 {
		return false
	}
	return len(rest) == 0
}

func isRFC4252UserauthSignData(data []byte) bool {
	sessionID, rest, ok := readSSHWireString(data)
	if !ok || len(sessionID) < 1 || len(sessionID) > 256 || len(rest) == 0 {
		return false
	}
	// RFC 4252 §7: SSH_MSG_USERAUTH_REQUEST == 50.
	if rest[0] != 50 {
		return false
	}
	rest = rest[1:]

	username, rest, ok := readSSHWireString(rest)
	if !ok || len(username) == 0 {
		return false
	}
	service, rest, ok := readSSHWireString(rest)
	if !ok {
		return false
	}
	switch string(service) {
	case "ssh-connection", "ssh-userauth":
	default:
		return false
	}
	method, rest, ok := readSSHWireString(rest)
	if !ok {
		return false
	}
	hostBound := false
	switch string(method) {
	case "publickey":
	case "publickey-hostbound-v00@openssh.com":
		hostBound = true
	default:
		return false
	}
	// boolean TRUE (1)
	if len(rest) == 0 || rest[0] != 1 {
		return false
	}
	rest = rest[1:]

	algo, rest, ok := readSSHWireString(rest)
	if !ok || len(algo) == 0 {
		return false
	}
	pubKeyBlob, rest, ok := readSSHWireString(rest)
	if !ok || len(pubKeyBlob) == 0 {
		return false
	}
	if hostBound {
		hostKeyBlob, rest2, ok := readSSHWireString(rest)
		if !ok || len(hostKeyBlob) == 0 {
			return false
		}
		rest = rest2
	}
	return len(rest) == 0
}

func readSSHWireString(b []byte) (val, rest []byte, ok bool) {
	if len(b) < 4 {
		return nil, nil, false
	}
	n := binary.BigEndian.Uint32(b[:4])
	if uint64(n) > uint64(len(b)-4) {
		return nil, nil, false
	}
	return b[4 : 4+n], b[4+n:], true
}
