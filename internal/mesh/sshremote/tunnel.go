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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// DaemonTunnel maintains an SSH tunnel to a remote makod daemon running on an
// SSH host. On Unix with a `-L`-safe remote socket path it forwards to a local
// 0600 Unix domain socket (LocalNet == "unix"). On Windows (or when a remote
// socket path cannot be expressed safely in OpenSSH `-L` grammar), it runs a
// private multiplexed stdio bridge over the SSH process's stdin/stdout pipes
// (LocalNet == "stdio") so no local TCP port is ever exposed to other accounts.
type DaemonTunnel struct {
	Host       config.SSHHost
	LocalNet   string // "unix" (default when empty) or "stdio"
	LocalSock  string // local Unix socket path (empty for "stdio")
	RemoteSock string
	RemoteNode *protocol.Node
	// LegacyHome is the MAKO_HOME of a makod an older build started on the
	// host for SSH alone and that still runs there, "" for none.
	LegacyHome string

	mu     sync.Mutex
	cmd    *exec.Cmd
	mux    *muxClient
	job    io.Closer
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

// validateRemoteSockPath rejects empty, relative, overly long, or
// control-character socket paths returned by a remote host.
func validateRemoteSockPath(p string) error {
	if p == "" {
		return errors.New("remote makod did not report its socket path")
	}
	if !strings.HasPrefix(p, "/") {
		return fmt.Errorf("remote makod socket path %q is not absolute", p)
	}
	if len(p) > 1024 {
		return errors.New("remote makod socket path is too long")
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return errors.New("remote makod socket path contains control characters")
		}
	}
	return nil
}

// safeForSSHLocalForward reports whether p can be embedded verbatim as the
// remote socket operand of OpenSSH `-L <local>:<remote>` without triggering
// token/environment expansion or host:port splitting.
func safeForSSHLocalForward(p string) bool {
	if err := validateRemoteSockPath(p); err != nil {
		return false
	}
	return !strings.ContainsAny(p, "%$:\\")
}

// pythonStdioMuxScript is a compact Python 3 fallback for remote hosts running
// an older makod binary that does not yet implement `makod ssh-bridge`. It
// keeps the rules of ServeSocketMux.
const pythonStdioMuxScript = `import socket,struct,sys,threading
sock_path=sys.argv[1]
inp,out=sys.stdin.buffer,sys.stdout.buffer
wlock=threading.Lock()
slock=threading.Lock()
streams={}
INIT_WIN,WIN_STEP,MAX_PAY=262144,65536,32768
def send(op,sid,arg=0,data=b""):
    hdr=struct.pack("!BII",op,sid,arg)
    with wlock:
        out.write(hdr)
        if data: out.write(data)
        out.flush()
def read_exact(n):
    buf=bytearray()
    while len(buf)<n:
        chunk=inp.read(n-len(buf))
        if not chunk: return None
        buf.extend(chunk)
    return bytes(buf)
class S:
    def __init__(self,sid):
        self.sid,self.conn=sid,None
        self.cond=threading.Condition()
        self.win=self.credit=INIT_WIN
        self.buf=bytearray()
        self.eof=self.closed=False
    def close(self):
        with self.cond:
            if self.closed: return False
            self.closed=True
            conn=self.conn
            self.cond.notify_all()
        if conn: hang_up(conn)
        with slock: streams.pop(self.sid,None)
        return True
    def push(self,data):
        with self.cond:
            if len(data)>self.credit: return False
            if not self.closed and not self.eof:
                self.credit-=len(data)
                self.buf+=data
                self.cond.notify_all()
            return True
def hang_up(conn):
    try: conn.shutdown(socket.SHUT_RDWR)
    except Exception: pass
    conn.close()
def writer(st):
    unacked=0
    while True:
        with st.cond:
            while not st.buf and not st.eof and not st.closed: st.cond.wait()
            if st.closed: return
            chunk,st.buf=st.buf,bytearray()
        if not chunk:
            try: st.conn.shutdown(socket.SHUT_WR)
            except Exception: pass
            return
        for i in range(0,len(chunk),MAX_PAY):
            piece=chunk[i:i+MAX_PAY]
            try: st.conn.sendall(piece)
            except Exception:
                if st.close():
                    try: send(6,st.sid)
                    except Exception: pass
                return
            unacked+=len(piece)
            if unacked>=WIN_STEP:
                with st.cond: st.credit+=unacked
                try: send(4,st.sid,unacked)
                except Exception: return
                unacked=0
def opener(st):
    sid=st.sid
    c=socket.socket(socket.AF_UNIX,socket.SOCK_STREAM)
    c.settimeout(5.0)
    try:
        c.connect(sock_path)
        c.settimeout(None)
    except Exception as e:
        c.close()
        msg=str(e).encode("utf-8","replace")[:MAX_PAY]
        if st.close():
            try: send(7,sid,len(msg),msg)
            except Exception: pass
        return
    with st.cond:
        st.conn=c
        closed=st.closed
    if closed:
        hang_up(c); return
    try: send(2,sid)
    except Exception:
        st.close(); return
    threading.Thread(target=writer,args=(st,),daemon=True).start()
    while True:
        with st.cond:
            while st.win<=0 and not st.closed: st.cond.wait()
            if st.closed: return
            n=min(MAX_PAY,st.win)
        try: data=c.recv(n)
        except Exception: data=b""
        if data:
            with st.cond:
                st.win-=len(data)
                if st.closed: return
            try: send(3,sid,len(data),data)
            except Exception:
                st.close(); return
        else:
            if not st.closed:
                try: send(5,sid)
                except Exception: pass
            return
with wlock:
    out.write(b"MKMUX01\n"); out.flush()
try:
    while True:
        hdr=read_exact(9)
        if not hdr: break
        op,sid,arg=struct.unpack("!BII",hdr)
        payload=b""
        if op in (3,7):
            if arg>MAX_PAY: break
            if arg:
                payload=read_exact(arg)
                if payload is None: break
        with slock: st=streams.get(sid)
        if op==1:
            if st is not None: break
            st=S(sid)
            with slock: streams[sid]=st
            threading.Thread(target=opener,args=(st,),daemon=True).start()
        elif st is None: continue
        elif op==3:
            if not st.push(payload):
                st.close()
                try: send(6,sid)
                except Exception: pass
        elif op==4:
            with st.cond:
                st.win+=arg; st.cond.notify_all()
        elif op==5:
            with st.cond:
                st.eof=True; st.cond.notify_all()
        elif op==6: st.close()
finally:
    with slock: rem=list(streams.values())
    for st in rem: st.close()
`

func stdioBridgeScript(makodPath, remoteSock string) string {
	var b strings.Builder
	b.WriteString(RemotePathPrelude)
	b.WriteString("; ")
	fmt.Fprintf(&b, "_bin=%s; _sock=%s; ", ShellQuote(makodPath), ShellQuote(remoteSock))
	fmt.Fprintf(&b, `if "$_bin" %s >/dev/null 2>&1; then exec "$_bin" %s "$_sock"; fi; `,
		ShellQuote(protocol.ArgSSHBridgeCheck), ShellQuote(protocol.ArgSSHBridge))
	fmt.Fprintf(&b, `if command -v python3 >/dev/null 2>&1; then exec python3 -u -c %s "$_sock"; fi; `,
		ShellQuote(pythonStdioMuxScript))
	b.WriteString(`echo "remote host needs updated makod or python3 for SSH stdio bridge" >&2; exit 1`)
	return b.String()
}

// legacyHomeName is the MAKO_HOME, under the remote user's home, that builds
// before SSH hosts shared the default one started a makod of their own in.
const legacyHomeName = ".mako-ssh"

// lockHeldShellFunc defines POSIX sh `_lock_held <home>`, which reports whether
// a makod holds the lock of the MAKO_HOME $1, as one does from before it reads
// the login shell's environment until it exits. Exit 0 from python3 means
// locked, exit 3 means definitely unlocked, and any other exit status (such as
// a broken python3 stub) falls back to flock, where only exit code 1 means lock
// contention.
const lockHeldShellFunc = `_lock_held() { [ -f "$1/makod.lock" ] || return 1;
  if command -v python3 >/dev/null 2>&1; then python3 -c 'import errno,fcntl,sys
try:
    f = open(sys.argv[1], "r+")
except OSError:
    sys.exit(3)
try:
    fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
except OSError as e:
    sys.exit(0 if e.errno in (errno.EWOULDBLOCK, errno.EAGAIN) else 3)
sys.exit(3)
' "$1/makod.lock" >/dev/null 2>&1; case $? in 0) return 0 ;; 3) return 1 ;; esac; fi;
  if command -v flock >/dev/null 2>&1; then flock -n "$1/makod.lock" true >/dev/null 2>&1; [ $? -eq 1 ]; return $?; fi;
  return 1; }; `

// ensureRemoteMakodScript starts makod in the background on the remote host if
// its daemon socket is not already listening, then prints the daemon socket
// path as SOCK=, after a LEGACY= line naming the home of a makod an older
// build left running there, if one is.
func ensureRemoteMakodScript(makodPath string) string {
	// Resolve remote config/run dir the same way internal/sys/makoenv does on
	// Linux/macOS:
	// - MAKO_HOME when explicitly set in the remote environment
	// - macOS: ~/Library/Application Support/mako
	// - Linux: ${XDG_CONFIG_HOME:-$HOME/.config}/mako
	// Long run directories (> 88 bytes) fall back to /tmp/mako-<uid>-<hash>,
	// matching makoenv.RunDir regardless of $TMPDIR.
	// Launch makod under the same default MAKO_HOME so local GUI/CLI and remote
	// SSH clients always share a single daemon and session list.
	// Never unlink an existing socket before starting makod: makod itself holds an
	// exclusive lock on MAKO_HOME and replaces dead sockets inside transport.Listen.
	var b strings.Builder
	b.WriteString(RemotePathPrelude)
	b.WriteString("; ")
	fmt.Fprintf(&b, "_bin=%s; ", ShellQuote(makodPath))
	b.WriteString(`_os="$(uname -s 2>/dev/null)"; `)
	b.WriteString(`_trim_slash() { _p="$1"; while [ "$_p" != "/" ] && [ "${_p%/}" != "$_p" ]; do _p="${_p%/}"; done; printf '%s' "$_p"; }; `)
	b.WriteString(`_norm_path() { if command -v python3 >/dev/null 2>&1; then python3 -c 'import os,sys; print(os.path.normpath(os.path.abspath(sys.argv[1])))' "$1" 2>/dev/null && return 0; fi; _p="$1"; case "$_p" in /*) ;; *) _p="$PWD/$_p" ;; esac; _p="$(printf '%s' "$_p" | sed -e 's#//*#/#g' -e 's#/\./#/#g' -e 's#/\.$##')"; _trim_slash "$_p"; }; `)
	b.WriteString(`_hash12() { if command -v sha256sum >/dev/null 2>&1; then printf '%s' "$1" | sha256sum | cut -c1-12; elif command -v shasum >/dev/null 2>&1; then printf '%s' "$1" | shasum -a 256 | cut -c1-12; elif command -v sha256 >/dev/null 2>&1; then printf '%s' "$1" | sha256 -q | cut -c1-12; elif command -v openssl >/dev/null 2>&1; then printf '%s' "$1" | openssl dgst -sha256 2>/dev/null | sed 's/^.*= //' | cut -c1-12; elif command -v python3 >/dev/null 2>&1; then python3 -c 'import hashlib,sys; print(hashlib.sha256(sys.argv[1].encode()).hexdigest()[:12])' "$1" 2>/dev/null; fi; }; `)
	b.WriteString(`_sock_of() { if [ "$1" = "/" ]; then _r="/run"; else _r="$1/run"; fi; _rlen="$(printf '%s' "$_r" | LC_ALL=C wc -c | tr -d '[:space:]')"; if [ "$_rlen" -gt 88 ]; then _h="$(_hash12 "$1")"; if [ -z "$_h" ]; then echo "cannot hash long MAKO_HOME without sha256sum, shasum, sha256, openssl, or python3" >&2; return 1; fi; printf '/tmp/mako-%s-%s/daemon.sock\n' "$(id -u)" "$_h"; return 0; fi; printf '%s/daemon.sock\n' "$_r"; }; `)
	b.WriteString(`_cfg=""; _sock=""; _lsock=""; `)
	b.WriteString(`if _pout="$("$_bin" -print-paths 2>/dev/null)"; then _cfg="$(printf '%s\n' "$_pout" | sed -n 's/^HOME=//p' | head -n 1)"; _sock="$(printf '%s\n' "$_pout" | sed -n 's/^SOCK=//p' | head -n 1)"; _lsock="$(printf '%s\n' "$_pout" | sed -n 's/^LEGACY_SOCK=//p' | head -n 1)"; fi; `)
	b.WriteString(`if [ -z "$_cfg" ] || [ -z "$_sock" ]; then `)
	b.WriteString(`if [ -n "${MAKO_HOME:-}" ]; then _cfg="$(_norm_path "$MAKO_HOME")"; elif [ "$_os" = "Darwin" ]; then _h="$(_trim_slash "$HOME")"; [ "$_h" = "/" ] && _h=""; _cfg="$(_norm_path "$_h/Library/Application Support/mako")"; else if [ -n "${XDG_CONFIG_HOME:-}" ]; then _x="$(_trim_slash "$XDG_CONFIG_HOME")"; else _h="$(_trim_slash "$HOME")"; [ "$_h" = "/" ] && _h=""; _x="$_h/.config"; fi; [ "$_x" = "/" ] && _x=""; _cfg="$(_norm_path "$_x/mako")"; fi; `)
	b.WriteString(`_sock="$(_sock_of "$_cfg")" || exit 1; `)
	b.WriteString(`if [ -n "${TMPDIR:-}" ]; then _td="$(_trim_slash "$TMPDIR")"; if [ "$_td" != "/tmp" ] && [ "$_sock" != "$_cfg/run/daemon.sock" ]; then _bn="$(basename -- "$(dirname -- "$_sock")")"; _cand="$_td/$_bn"; _clen="$(printf '%s' "$_cand" | LC_ALL=C wc -c | tr -d '[:space:]')"; [ "$_clen" -le 88 ] && _lsock="$_cand/daemon.sock"; fi; fi; `)
	b.WriteString(`fi; `)
	// _sock_try reports whether a makod socket owned by the current user (in a
	// real directory owned by the current user) is present and takes a
	// connection, in $2 attempts of $3 seconds each.
	b.WriteString(`_sock_try() { _dir="$(dirname -- "$1")"; [ -d "$_dir" ] && [ ! -L "$_dir" ] && [ -O "$_dir" ] || return 1; [ -S "$1" ] && [ ! -L "$1" ] && [ -O "$1" ] || return 1; `)
	b.WriteString(`if command -v python3 >/dev/null 2>&1; then python3 -c 'import os,socket,stat,sys,time
p, tries, wait = sys.argv[1], int(sys.argv[2]), float(sys.argv[3])
uid = os.getuid()
try:
    ds = os.lstat(os.path.dirname(p))
    ss = os.lstat(p)
except OSError:
    sys.exit(3)
if not stat.S_ISDIR(ds.st_mode) or ds.st_uid != uid:
    sys.exit(3)
if not stat.S_ISSOCK(ss.st_mode) or ss.st_uid != uid:
    sys.exit(3)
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
sys.exit(3)
' "$1" "$2" "$3" >/dev/null 2>&1; case $? in 0) return 0 ;; 3) return 1 ;; esac; fi; `)
	b.WriteString(`if command -v lsof >/dev/null 2>&1; then lsof -U -- "$1" >/dev/null 2>&1; return $?; fi; `)
	b.WriteString(`return 0; }; `)
	// Before starting a makod, a socket is tried twice, so a brief remote load
	// spike never looks like a dead daemon. While waiting for one to start, it
	// is tried once and briefly, so a stale socket does not slow the wait.
	b.WriteString(`_sock_alive() { _sock_try "$1" 2 3; }; `)
	b.WriteString(`_sock_probe() { _sock_try "$1" 1 1; }; `)
	b.WriteString(lockHeldShellFunc)
	// A build before SSH hosts shared the default MAKO_HOME started a makod of
	// its own under legacyHomeName. One still running keeps its sessions out
	// of reach, the IVNP port from the makod tunneled to, and its place on the
	// mesh as a node that lets no one in. It is named, never stopped: its
	// sessions are the user's to end.
	b.WriteString(`_real_dir() { ( CDPATH= cd -P -- "$1" 2>/dev/null && pwd -P ); }; `)
	fmt.Fprintf(&b, `_legacy=""; if [ -n "${HOME:-}" ]; then _lh="$(_trim_slash "$HOME")"; [ "$_lh" = "/" ] && _lh=""; _legacy="$_lh/%s"; fi; `, legacyHomeName)
	b.WriteString(`if [ -n "$_legacy" ] && [ -d "$_legacy" ] && [ ! -L "$_legacy" ]; then _lreal="$(_real_dir "$_legacy")"; if [ -n "$_lreal" ] && [ "$_lreal" != "$(_real_dir "$_cfg")" ] && _lock_held "$_legacy"; then printf 'LEGACY=%s\n' "$_legacy"; fi; fi; `)
	b.WriteString(`_sdir="$(dirname -- "$_sock")"; `)
	b.WriteString(`if _sock_alive "$_sock"; then printf 'SOCK=%s\n' "$_sock"; exit 0; fi; `)
	b.WriteString(`if [ -n "$_lsock" ] && _sock_alive "$_lsock"; then printf 'SOCK=%s\n' "$_lsock"; exit 0; fi; `)
	b.WriteString(`if [ -z "${MAKO_HOME:-}" ] && [ ! -e "$_cfg" ]; then _sanbo="$(dirname -- "$_cfg")/sanbo"; [ -d "$_sanbo" ] && [ ! -L "$_sanbo" ] && mv -- "$_sanbo" "$_cfg" 2>/dev/null || true; fi; `)
	b.WriteString(`if [ ! -e "$_cfg" ] && [ ! -L "$_cfg" ]; then (umask 077 && mkdir -p -- "$_cfg") || exit 1; fi; `)
	b.WriteString(`[ -d "$_cfg" ] && [ ! -L "$_cfg" ] || { echo "unsafe config dir: $_cfg" >&2; exit 1; }; `)
	b.WriteString(`if [ ! -e "$_sdir" ] && [ ! -L "$_sdir" ]; then (umask 077 && mkdir -p -- "$_sdir") || exit 1; fi; `)
	b.WriteString(`[ -d "$_sdir" ] && [ ! -L "$_sdir" ] && [ -O "$_sdir" ] || { echo "unsafe run dir: $_sdir" >&2; exit 1; }; `)
	b.WriteString(`chmod 700 "$_sdir" || exit 1; `)
	b.WriteString(`MAKO_HOME="$_cfg" nohup env -u SSH_AUTH_SOCK -u SSH_CONNECTION -u SSH_CLIENT -u SSH_TTY "$_bin" >>"$_cfg/makod.log" 2>&1 </dev/null & _pid=$!; `)
	// The wait is 15 seconds by the clock, not by a count of probes, which a
	// slow probe would stretch past the caller's timeout. A makod that exits
	// because another holds the lock is not a failure: two connections started
	// one each, and the other is still on its way to opening the socket.
	b.WriteString(`_end=$(( $(date +%s) + 15 )); _gone=0; while [ "$(date +%s)" -lt "$_end" ]; do `)
	b.WriteString(`_sock_probe "$_sock" && { printf 'SOCK=%s\n' "$_sock"; exit 0; }; `)
	b.WriteString(`if [ "$_gone" = 0 ] && ! kill -0 "$_pid" 2>/dev/null; then _gone=1; `)
	b.WriteString(`_lock_held "$_cfg" || { _sock_probe "$_sock" && { printf 'SOCK=%s\n' "$_sock"; exit 0; }; break; }; fi; `)
	b.WriteString(`sleep 0.1; done; `)
	b.WriteString(`echo "remote makod did not open its socket" >&2; [ -f "$_cfg/makod.log" ] && tail -n 5 "$_cfg/makod.log" >&2; exit 1`)
	return b.String()
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// StartDaemonTunnel ensures makod is running on the remote host, starts an SSH
// tunnel to it, and verifies the forwarded daemon responds to a mako protocol
// Hello/Welcome handshake.
func StartDaemonTunnel(ctx context.Context, h config.SSHHost, makodPath, controlPath, localSock string, hello *protocol.Hello) (*DaemonTunnel, error) {
	return startDaemonTunnel(ctx, h, makodPath, controlPath, localSock, hello, runtime.GOOS == "windows")
}

func startDaemonTunnel(ctx context.Context, h config.SSHHost, makodPath, controlPath, localSock string, hello *protocol.Hello, forceStdio bool) (*DaemonTunnel, error) {
	if makodPath == "" {
		return nil, errors.New("remote makod binary not found")
	}
	// Step 1: Ensure remote makod is running and discover its Unix socket path.
	ensureArgs, err := BaseArgs(h, Options{ControlPath: controlPath})
	if err != nil {
		return nil, err
	}
	ensureArgs = append(ensureArgs, RemoteCommand(ensureRemoteMakodScript(makodPath)))
	var stdout, stderr bytes.Buffer
	ensureCmd := exec.CommandContext(ctx, SSHBinary, ensureArgs...)
	ensureCmd.Stdout = &stdout
	ensureCmd.Stderr = &stderr
	if err := safeexec.Run(ensureCmd); err != nil {
		return nil, fmt.Errorf("start remote makod: %s", CleanSSHError(stderr.String(), err))
	}
	remoteSock, legacyHome := parseEnsureOutput(stdout.String())
	if err := validateRemoteSockPath(remoteSock); err != nil {
		return nil, err
	}

	// Step 2: Use private multiplexed stdio on Windows, or on Unix whenever the
	// remote socket path cannot be safely embedded in OpenSSH's `-L` grammar.
	var tun *DaemonTunnel
	if forceStdio || !safeForSSHLocalForward(remoteSock) {
		tun, err = startStdioDaemonTunnel(ctx, h, makodPath, remoteSock, hello)
	} else {
		tun, err = startUnixDaemonTunnel(ctx, h, localSock, remoteSock, hello)
	}
	if err != nil {
		return nil, err
	}
	tun.LegacyHome = legacyHome
	return tun, nil
}

// parseEnsureOutput reads what ensureRemoteMakodScript printed: the remote
// daemon socket, and the home of a makod an older build left running, "" for
// none. A home that is not a plain absolute path is dropped: it is shown to
// the user as the host gave it.
func parseEnsureOutput(out string) (remoteSock, legacyHome string) {
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "LEGACY="); ok {
			legacyHome = ""
			if validLegacyHome(v) {
				legacyHome = v
			}
			continue
		}
		if v, ok := strings.CutPrefix(line, "SOCK="); ok {
			return strings.TrimSpace(v), legacyHome
		}
	}
	return "", legacyHome
}

func startStdioDaemonTunnel(ctx context.Context, h config.SSHHost, makodPath, remoteSock string, hello *protocol.Hello) (*DaemonTunnel, error) {
	fwdArgs, err := BaseArgs(h, Options{NoControlMaster: true})
	if err != nil {
		return nil, err
	}
	fullArgs := append(fwdArgs, RemoteCommand(stdioBridgeScript(makodPath, remoteSock)))

	tctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(tctx, SSHBinary, fullArgs...)
	if err := safeexec.Preflight(cmd); err != nil {
		cancel()
		return nil, fmt.Errorf("start ssh stdio bridge: %w", err)
	}
	safeexec.HideConsole(cmd)
	var tunStderr syncBuffer
	cmd.Stderr = &tunStderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("start ssh stdio bridge: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		cancel()
		return nil, fmt.Errorf("start ssh stdio bridge: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		cancel()
		return nil, fmt.Errorf("start ssh stdio bridge: %w", err)
	}
	job, _ := attachKillOnCloseJob(cmd)

	tun := &DaemonTunnel{
		Host:       h,
		LocalNet:   "stdio",
		RemoteSock: remoteSock,
		cmd:        cmd,
		job:        job,
		cancel:     cancel,
		done:       make(chan struct{}),
	}
	go func() {
		err := cmd.Wait()
		tun.mu.Lock()
		tun.err = err
		tun.mu.Unlock()
		close(tun.done)
	}()

	setupCtx, setupCancel := context.WithTimeout(ctx, 10*time.Second)
	defer setupCancel()

	mux, err := newMuxClient(setupCtx, stdout, stdin, h.DisplayName())
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		tun.Close()
		if msg := CleanSSHError(tunStderr.String(), err); msg != "" {
			return nil, fmt.Errorf("ssh stdio bridge failed: %s", msg)
		}
		return nil, fmt.Errorf("ssh stdio bridge failed: %w", err)
	}
	tun.mu.Lock()
	tun.mux = mux
	tun.mu.Unlock()

	dialCtx, dialCancel := context.WithTimeout(setupCtx, 5*time.Second)
	s, node, err := tun.dialGreeted(dialCtx, hello)
	dialCancel()
	if err != nil {
		tun.Close()
		if msg := CleanSSHError(tunStderr.String(), err); msg != "" {
			return nil, fmt.Errorf("ssh tunnel to remote makod failed: %s", msg)
		}
		return nil, fmt.Errorf("ssh tunnel to remote makod failed: %w", err)
	}
	_ = s.Close()
	tun.RemoteNode = node
	return tun, nil
}

func startUnixDaemonTunnel(ctx context.Context, h config.SSHHost, localSock, remoteSock string, hello *protocol.Hello) (*DaemonTunnel, error) {
	_ = os.Remove(localSock)
	fwdArgs, err := BaseArgs(h, Options{NoControlMaster: true})
	if err != nil {
		return nil, err
	}
	// Prepend tunnel options before the base args.
	fullArgs := append([]string{
		"-N",
		"-o", "ExitOnForwardFailure=yes",
		"-L", localSock + ":" + remoteSock,
	}, fwdArgs...)

	tctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(tctx, SSHBinary, fullArgs...)
	var tunStderr syncBuffer
	cmd.Stderr = &tunStderr
	if err := safeexec.Start(cmd); err != nil {
		cancel()
		return nil, fmt.Errorf("start ssh tunnel: %w", err)
	}
	job, _ := attachKillOnCloseJob(cmd)

	tun := &DaemonTunnel{
		Host:       h,
		LocalNet:   "unix",
		LocalSock:  localSock,
		RemoteSock: remoteSock,
		cmd:        cmd,
		job:        job,
		cancel:     cancel,
		done:       make(chan struct{}),
	}
	go func() {
		err := cmd.Wait()
		tun.mu.Lock()
		tun.err = err
		tun.mu.Unlock()
		_ = os.Remove(localSock)
		close(tun.done)
	}()

	// Wait for the forwarded Unix socket to become dialable and complete the
	// mako Hello/Welcome handshake.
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
		if _, err := os.Stat(localSock); err == nil {
			dialCtx, dialCancel := context.WithTimeout(ctx, 3*time.Second)
			s, node, err := transport.Dial(dialCtx, localSock, hello)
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

func (t *DaemonTunnel) dialGreeted(ctx context.Context, hello *protocol.Hello) (*transport.Stream, *protocol.Node, error) {
	if t.LocalNet == "" || t.LocalNet == "unix" {
		return transport.Dial(ctx, t.LocalSock, hello)
	}
	t.mu.Lock()
	mux := t.mux
	t.mu.Unlock()
	if mux == nil {
		return nil, nil, errMuxClosed
	}
	conn, err := mux.Dial(ctx)
	if err != nil {
		return nil, nil, err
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
	if t.LocalNet == "stdio" {
		t.mu.Lock()
		mux := t.mux
		t.mu.Unlock()
		if mux == nil {
			return nil, errMuxClosed
		}
		conn, err := mux.Dial(ctx)
		if err != nil {
			return nil, err
		}
		return transport.NewPeerStream(conn), nil
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", t.LocalSock)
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

// Close terminates the SSH tunnel process, closes any private stdio mux and OS
// job object, and removes the local Unix socket when Unix forwarding is used.
func (t *DaemonTunnel) Close() error {
	t.mu.Lock()
	mux := t.mux
	job := t.job
	t.job = nil
	t.mu.Unlock()
	if mux != nil {
		_ = mux.Close()
	}
	t.cancel()
	select {
	case <-t.done:
	case <-time.After(2 * time.Second):
	}
	if job != nil {
		_ = job.Close()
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
	job    io.Closer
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
		if c.job != nil {
			_ = c.job.Close()
		}
	})
	return nil
}

// OpenPortTunnel opens a TCP forwarding stream to 127.0.0.1:<port> on the SSH
// host using OpenSSH's `-W` stdio forwarding.
func OpenPortTunnel(ctx context.Context, h config.SSHHost, controlPath string, port int) (io.ReadWriteCloser, error) {
	conn, _, err := OpenLoopbackTunnel(ctx, h, controlPath, "127.0.0.1", port)
	return conn, err
}

// OpenLoopbackTunnel opens a TCP forwarding stream to a validated loopback
// target (<targetHost>:<port>) on the SSH host using OpenSSH's `-W` stdio
// forwarding and returns both the stream and the normalized host:port target.
// An empty or *.localhost targetHost normalizes to "localhost:<port>" so remote
// sshd resolves both IPv4 (127.0.0.1) and IPv6 (::1) loopback listeners.
func OpenLoopbackTunnel(ctx context.Context, h config.SSHHost, controlPath, targetHost string, port int) (io.ReadWriteCloser, string, error) {
	if port <= 0 || port > 65535 {
		return nil, "", fmt.Errorf("%d is not a TCP port", port)
	}
	th := strings.TrimSpace(targetHost)
	if strings.HasPrefix(th, "[") && strings.HasSuffix(th, "]") {
		th = strings.TrimSpace(th[1 : len(th)-1])
	}
	lower := strings.ToLower(strings.TrimSuffix(th, "."))
	switch {
	case th == "" || lower == "localhost" || strings.HasSuffix(lower, ".localhost"):
		th = "localhost"
	default:
		ip := net.ParseIP(th)
		if ip == nil || !ip.IsLoopback() {
			return nil, "", fmt.Errorf("forward target host %q must be a loopback address", targetHost)
		}
		th = ip.String()
	}
	target := net.JoinHostPort(th, strconv.Itoa(port))

	base, err := BaseArgs(h, Options{ControlPath: controlPath})
	if err != nil {
		return nil, "", err
	}
	args := append([]string{"-W", target}, base...)
	cmd := exec.CommandContext(ctx, SSHBinary, args...)
	if err := safeexec.Preflight(cmd); err != nil {
		return nil, "", err
	}
	safeexec.HideConsole(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, "", err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, "", err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, "", err
	}
	job, _ := attachKillOnCloseJob(cmd)
	return &stdioConn{cmd: cmd, stdin: stdin, stdout: stdout, job: job}, target, nil
}
