package sshremote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// DaemonTunnel maintains an OpenSSH forwarded tunnel (`ssh -N -L`) to a
// remote makod daemon running on an SSH host. On Unix it forwards to a local
// Unix domain socket (LocalNet == "unix"); on Windows it forwards to a local
// 127.0.0.1 ephemeral TCP port (LocalNet == "tcp") because Win32-OpenSSH does
// not support local Unix-socket path specs containing drive letters.
type DaemonTunnel struct {
	Host       config.SSHHost
	LocalNet   string // "unix" (default when empty) or "tcp"
	LocalSock  string // local Unix socket path or "127.0.0.1:<port>"
	RemoteSock string
	RemoteNode *protocol.Node

	mu     sync.Mutex
	cmd    *exec.Cmd
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

// ensureRemoteMakodScript starts makod in the background on the remote host if
// its daemon socket is not already listening, then prints the daemon socket path.
func ensureRemoteMakodScript(makodPath string) string {
	// Resolve remote config/run dir the same way internal/config does on Linux/macOS:
	// macOS: ~/Library/Application Support/mako/run/daemon.sock (or /tmp/mako-... if long)
	// Linux: ${XDG_CONFIG_HOME:-$HOME/.config}/mako/run/daemon.sock
	// When no running makod is found, launch makod with MAKO_HOME="$HOME/.mako-ssh"
	// so its socket path is always short (< 100 bytes) and predictable.
	// Never unlink an existing socket before starting makod: makod itself holds an
	// exclusive lock on MAKO_HOME and replaces dead sockets inside transport.Listen.
	var b strings.Builder
	b.WriteString(RemotePathPrelude)
	b.WriteString("; ")
	fmt.Fprintf(&b, "_bin=%s; ", ShellQuote(makodPath))
	b.WriteString(`_os="$(uname -s 2>/dev/null)"; `)
	b.WriteString(`if [ "$_os" = "Darwin" ]; then _cfg="$HOME/Library/Application Support/mako"; else _cfg="${XDG_CONFIG_HOME:-$HOME/.config}/mako"; fi; `)
	b.WriteString(`_sock_of() { _r="$1/run"; if [ "${#_r}" -gt 88 ] && command -v python3 >/dev/null 2>&1; then python3 -c 'import hashlib,os,sys,tempfile; d=sys.argv[1]; name=f"mako-{os.getuid()}-{hashlib.sha256(d.encode()).hexdigest()[:12]}"; r=os.path.join(tempfile.gettempdir(),name); r=f"/tmp/{name}" if len(r)>88 else r; print(r+"/daemon.sock")' "$1" 2>/dev/null && return 0; fi; printf '%s/daemon.sock\n' "$_r"; }; `)
	// _sock_try reports whether a makod socket is present and takes a
	// connection, in $2 attempts of $3 seconds each.
	b.WriteString(`_sock_try() { [ -S "$1" ] || return 1; `)
	b.WriteString(`if command -v python3 >/dev/null 2>&1; then python3 -c 'import socket,sys,time
p, tries, wait = sys.argv[1], int(sys.argv[2]), float(sys.argv[3])
for i in range(tries):
    s = socket.socket(socket.AF_UNIX)
    s.settimeout(wait)
    try:
        s.connect(p)
        s.close()
        sys.exit(0)
    except Exception:
        s.close()
        if i + 1 < tries:
            time.sleep(0.2)
sys.exit(1)
' "$1" "$2" "$3" >/dev/null 2>&1; return $?; fi; `)
	b.WriteString(`if command -v lsof >/dev/null 2>&1; then lsof -U -- "$1" >/dev/null 2>&1; return $?; fi; `)
	b.WriteString(`return 0; }; `)
	// Before starting a makod, a socket is tried twice, so a brief remote load
	// spike never looks like a dead daemon. While waiting for one to start, it
	// is tried once and briefly, so a stale socket does not slow the wait.
	b.WriteString(`_sock_alive() { _sock_try "$1" 2 3; }; `)
	b.WriteString(`_sock_probe() { _sock_try "$1" 1 1; }; `)
	// _lock_held reports whether a makod holds the lock of the MAKO_HOME $1, as
	// one does from before it reads the login shell's environment until it exits.
	b.WriteString(`_lock_held() { command -v python3 >/dev/null 2>&1 || return 1; python3 -c 'import fcntl,sys
try:
    f = open(sys.argv[1], "r+")
except OSError:
    sys.exit(1)
try:
    fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
except OSError:
    sys.exit(0)
sys.exit(1)
' "$1/makod.lock" >/dev/null 2>&1; }; `)
	b.WriteString(`_sock="$(_sock_of "$_cfg")"; `)
	b.WriteString(`if _sock_alive "$_sock"; then printf 'SOCK=%s\n' "$_sock"; exit 0; fi; `)
	b.WriteString(`_alt="$HOME/.mako-ssh"; _altsock="$(_sock_of "$_alt")"; `)
	b.WriteString(`if _sock_alive "$_altsock"; then printf 'SOCK=%s\n' "$_altsock"; exit 0; fi; `)
	b.WriteString(`mkdir -p "$_alt" "$(dirname "$_altsock")" && chmod 700 "$_alt" "$(dirname "$_altsock")"; `)
	b.WriteString(`MAKO_HOME="$_alt" nohup "$_bin" >>"$_alt/makod.log" 2>&1 </dev/null & _pid=$!; `)
	// The wait is 15 seconds by the clock, not by a count of probes, which a
	// slow probe would stretch past the caller's timeout. A makod that exits
	// because another holds the lock is not a failure: two connections started
	// one each, and the other is still on its way to opening the socket.
	b.WriteString(`_end=$(( $(date +%s) + 15 )); _gone=0; while [ "$(date +%s)" -lt "$_end" ]; do `)
	b.WriteString(`_sock_probe "$_altsock" && { printf 'SOCK=%s\n' "$_altsock"; exit 0; }; `)
	b.WriteString(`if [ "$_gone" = 0 ] && ! kill -0 "$_pid" 2>/dev/null; then _gone=1; `)
	b.WriteString(`_lock_held "$_alt" || { _sock_probe "$_altsock" && { printf 'SOCK=%s\n' "$_altsock"; exit 0; }; break; }; fi; `)
	b.WriteString(`sleep 0.1; done; `)
	b.WriteString(`echo "remote makod did not open its socket" >&2; [ -f "$_alt/makod.log" ] && tail -n 5 "$_alt/makod.log" >&2; exit 1`)
	return b.String()
}

// StartDaemonTunnel ensures makod is running on the remote host, starts an SSH
// local forwarder to it, and verifies the forwarded daemon responds to a mako
// protocol Hello/Welcome handshake.
func StartDaemonTunnel(ctx context.Context, h config.SSHHost, makodPath, controlPath, localSock string, hello *protocol.Hello) (*DaemonTunnel, error) {
	return startDaemonTunnel(ctx, h, makodPath, controlPath, localSock, hello, runtime.GOOS == "windows")
}

func startDaemonTunnel(ctx context.Context, h config.SSHHost, makodPath, controlPath, localSock string, hello *protocol.Hello, useTCP bool) (*DaemonTunnel, error) {
	if makodPath == "" {
		return nil, errors.New("remote makod binary not found")
	}
	// Step 1: Ensure remote makod is running and discover its Unix socket path.
	ensureArgs, err := BaseArgs(h, Options{ControlPath: controlPath})
	if err != nil {
		return nil, err
	}
	ensureArgs = append(ensureArgs, "sh -c "+ShellQuote(ensureRemoteMakodScript(makodPath)))
	var stdout, stderr bytes.Buffer
	ensureCmd := exec.CommandContext(ctx, SSHBinary, ensureArgs...)
	ensureCmd.Stdout = &stdout
	ensureCmd.Stderr = &stderr
	if err := safeexec.Run(ensureCmd); err != nil {
		return nil, fmt.Errorf("start remote makod: %s", CleanSSHError(stderr.String(), err))
	}
	var remoteSock string
	for line := range strings.SplitSeq(stdout.String(), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "SOCK="); ok {
			remoteSock = strings.TrimSpace(v)
			break
		}
	}
	if remoteSock == "" {
		return nil, errors.New("remote makod did not report its socket path")
	}

	// Step 2: Start `ssh -N -L <local>:<remoteSock>`.
	localNet := "unix"
	localAddr := localSock
	if useTCP {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, fmt.Errorf("allocate local tunnel port: %w", err)
		}
		localAddr = ln.Addr().String()
		_ = ln.Close()
		localNet = "tcp"
	} else {
		_ = os.Remove(localAddr)
	}
	fwdArgs, err := BaseArgs(h, Options{NoControlMaster: true})
	if err != nil {
		return nil, err
	}
	// Prepend tunnel options before the base args.
	fullArgs := append([]string{
		"-N",
		"-o", "ExitOnForwardFailure=yes",
		"-L", localAddr + ":" + remoteSock,
	}, fwdArgs...)

	tctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(tctx, SSHBinary, fullArgs...)
	var tunStderr bytes.Buffer
	cmd.Stderr = &tunStderr
	if err := safeexec.Start(cmd); err != nil {
		cancel()
		return nil, fmt.Errorf("start ssh tunnel: %w", err)
	}

	tun := &DaemonTunnel{
		Host:       h,
		LocalNet:   localNet,
		LocalSock:  localAddr,
		RemoteSock: remoteSock,
		cmd:        cmd,
		cancel:     cancel,
		done:       make(chan struct{}),
	}
	go func() {
		err := cmd.Wait()
		tun.mu.Lock()
		tun.err = err
		tun.mu.Unlock()
		if localNet == "unix" {
			_ = os.Remove(localAddr)
		}
		close(tun.done)
	}()

	// Step 3: Wait for the forwarded endpoint to become dialable and complete
	// the mako Hello/Welcome handshake.
	deadline := time.Now().Add(10 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-tun.done:
			tun.mu.Lock()
			werr := tun.err
			tun.mu.Unlock()
			return nil, fmt.Errorf("ssh tunnel exited: %s", CleanSSHError(tunStderr.String(), werr))
		case <-ctx.Done():
			tun.Close()
			return nil, ctx.Err()
		default:
		}
		ready := true
		if localNet == "unix" {
			_, err := os.Stat(localAddr)
			ready = err == nil
		}
		if ready {
			dialCtx, dialCancel := context.WithTimeout(ctx, 3*time.Second)
			s, node, err := dialGreeted(dialCtx, localNet, localAddr, hello)
			dialCancel()
			if err == nil {
				_ = s.Close()
				tun.RemoteNode = node
				return tun, nil
			}
			lastErr = err
		}
		time.Sleep(80 * time.Millisecond)
	}
	tun.Close()
	if lastErr != nil {
		return nil, fmt.Errorf("ssh tunnel to remote makod failed: %w", lastErr)
	}
	return nil, errors.New("timed out waiting for ssh tunnel socket")
}

func dialGreeted(ctx context.Context, network, addr string, hello *protocol.Hello) (*transport.Stream, *protocol.Node, error) {
	if network == "" || network == "unix" {
		return transport.Dial(ctx, addr, hello)
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, nil, fmt.Errorf("dial %s: %w", addr, err)
	}
	s := transport.NewStream(conn)
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	node, err := transport.Greet(s, hello)
	_ = conn.SetDeadline(time.Time{})
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return s, node, nil
}

// Dial opens a raw stream to the forwarded remote makod.
func (t *DaemonTunnel) Dial(ctx context.Context) (*transport.Stream, error) {
	network := t.LocalNet
	if network == "" {
		network = "unix"
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, network, t.LocalSock)
	if err != nil {
		return nil, err
	}
	return transport.NewPeerStream(conn), nil
}

// Done is closed when the SSH tunnel process exits.
func (t *DaemonTunnel) Done() <-chan struct{} { return t.done }

// Err returns the tunnel exit error after Done is closed.
func (t *DaemonTunnel) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

// Close terminates the SSH tunnel process and removes the local Unix socket
// when Unix-socket forwarding is used.
func (t *DaemonTunnel) Close() error {
	t.cancel()
	select {
	case <-t.done:
	case <-time.After(2 * time.Second):
	}
	if t.LocalNet == "" || t.LocalNet == "unix" {
		_ = os.Remove(t.LocalSock)
	}
	return nil
}

// stdioConn adapts an exec.Cmd's stdin/stdout (such as `ssh -W host:port`)
// into an io.ReadWriteCloser for port-forwarding tunnels.
type stdioConn struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	once   sync.Once
}

func (c *stdioConn) Read(p []byte) (int, error)  { return c.stdout.Read(p) }
func (c *stdioConn) Write(p []byte) (int, error) { return c.stdin.Write(p) }

func (c *stdioConn) Close() error {
	c.once.Do(func() {
		_ = c.stdin.Close()
		_ = c.stdout.Close()
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
		_ = c.cmd.Wait()
	})
	return nil
}

// OpenPortTunnel opens a TCP forwarding stream to 127.0.0.1:<port> on the SSH
// host using OpenSSH's `-W` stdio forwarding.
func OpenPortTunnel(ctx context.Context, h config.SSHHost, controlPath string, port int) (io.ReadWriteCloser, error) {
	if port <= 0 || port > 65535 {
		return nil, fmt.Errorf("%d is not a TCP port", port)
	}
	base, err := BaseArgs(h, Options{ControlPath: controlPath})
	if err != nil {
		return nil, err
	}
	args := append([]string{"-W", fmt.Sprintf("127.0.0.1:%d", port)}, base...)
	cmd := exec.CommandContext(ctx, SSHBinary, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := safeexec.Start(cmd); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	return &stdioConn{cmd: cmd, stdin: stdin, stdout: stdout}, nil
}
