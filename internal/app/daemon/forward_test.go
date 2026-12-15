package daemon

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

var testValidSSHSIGPayload = []byte("SSHSIG\x00\x00\x00\x03git\x00\x00\x00\x00\x00\x00\x00\x06sha512\x00\x00\x00\x04hash")

func shortForwardSockDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		if dir, err := os.MkdirTemp("/tmp", "mf-*"); err == nil {
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			return dir
		}
	}
	return t.TempDir()
}

func startKeyringUnixSocket(t *testing.T, dir, name string, kr agent.Agent) string {
	t.Helper()
	sock := filepath.Join(dir, name)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen keyring %s: %v", sock, err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.Remove(sock)
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = agent.ServeAgent(kr, conn)
			}(c)
		}
	}()
	return sock
}

func generateTestEd25519Keyring(t *testing.T, comment string) (agent.ExtendedAgent, ssh.Signer) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	kr := agent.NewKeyring()
	if err := kr.Add(agent.AddedKey{PrivateKey: priv, Comment: comment}); err != nil {
		t.Fatal(err)
	}
	ext, ok := kr.(agent.ExtendedAgent)
	if !ok {
		t.Fatal("keyring does not implement agent.ExtendedAgent")
	}
	return ext, signer
}

func dialUnixAgentClient(t *testing.T, sock string) (agent.ExtendedAgent, func()) {
	t.Helper()
	conn, err := net.DialTimeout("unix", sock, 3*time.Second)
	if err != nil {
		t.Fatalf("dial ssh-agent socket %s: %v", sock, err)
	}
	return agent.NewClient(conn), func() { _ = conn.Close() }
}

func serveTestSSHAgentMuxClient(ctx context.Context, stream io.ReadWriteCloser, localSock string) error {
	var sessionsMu sync.Mutex
	sessions := make(map[uint32]net.Conn)
	closeAll := func() {
		sessionsMu.Lock()
		for id, c := range sessions {
			_ = c.Close()
			delete(sessions, id)
		}
		sessionsMu.Unlock()
	}
	stop := context.AfterFunc(ctx, func() {
		closeAll()
		_ = stream.Close()
	})
	defer func() {
		stop()
		closeAll()
		_ = stream.Close()
	}()

	for {
		sessionID, reqPayload, err := protocol.ReadSSHAgentMuxFrame(stream, protocol.MaxSSHAgentFrameSize)
		if err != nil {
			return err
		}
		if sessionID == 0 {
			if werr := protocol.WriteSSHAgentMuxFrame(stream, 0, nil, protocol.MaxSSHAgentFrameSize); werr != nil {
				return werr
			}
			continue
		}
		if len(reqPayload) == 0 {
			sessionsMu.Lock()
			c, ok := sessions[sessionID]
			if ok {
				delete(sessions, sessionID)
			}
			sessionsMu.Unlock()
			if ok {
				_ = c.Close()
			}
			continue
		}
		if !protocol.IsAllowedSSHAgentRequest(reqPayload) {
			if werr := protocol.WriteSSHAgentMuxFrame(stream, sessionID, []byte{protocol.SSHAgentMsgFailure}, protocol.MaxSSHAgentFrameSize); werr != nil {
				return werr
			}
			continue
		}

		sessionsMu.Lock()
		c := sessions[sessionID]
		sessionsMu.Unlock()
		if c == nil {
			dialer := net.Dialer{Timeout: 5 * time.Second}
			dialed, derr := dialer.DialContext(ctx, "unix", localSock)
			if derr != nil {
				if werr := protocol.WriteSSHAgentMuxFrame(stream, sessionID, []byte{protocol.SSHAgentMsgFailure}, protocol.MaxSSHAgentFrameSize); werr != nil {
					return werr
				}
				continue
			}
			sessionsMu.Lock()
			sessions[sessionID] = dialed
			sessionsMu.Unlock()
			c = dialed
		}

		rep, rerr := exchangeSSHAgentFrameOnConn(ctx, c, reqPayload)
		if rerr != nil || len(rep) == 0 {
			sessionsMu.Lock()
			if sessions[sessionID] == c {
				delete(sessions, sessionID)
			}
			sessionsMu.Unlock()
			_ = c.Close()
			rep = []byte{protocol.SSHAgentMsgFailure}
		}
		if werr := protocol.WriteSSHAgentMuxFrame(stream, sessionID, rep, protocol.MaxSSHAgentFrameSize); werr != nil {
			return werr
		}
	}
}

func TestForwardDialTCPAndUnixAcrossMesh(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket forwarding test")
	}
	// 1. Start a TCP HTTP server on loopback.
	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcpSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		fmt.Fprintf(w, "tcp-ok:%s", r.URL.Path)
	})}
	go tcpSrv.Serve(tcpLn)
	t.Cleanup(func() { _ = tcpSrv.Close() })
	tcpPort := tcpLn.Addr().(*net.TCPAddr).Port

	// 2. Start a Unix domain socket echo/HTTP server (simulating Docker socket).
	sockDir := shortForwardSockDir(t)
	unixTarget := filepath.Join(sockDir, "docker.sock")
	unixLn, err := net.Listen("unix", unixTarget)
	if err != nil {
		t.Fatal(err)
	}
	unixSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		fmt.Fprintf(w, "unix-ok:%s", r.URL.Path)
	})}
	go unixSrv.Serve(unixLn)
	t.Cleanup(func() {
		_ = unixSrv.Close()
		_ = os.Remove(unixTarget)
	})

	// Also place a Unix socket under fake HOME to verify ~/... expansion on local & IVNP mesh nodes.
	fakeHome := shortForwardSockDir(t)
	t.Setenv("HOME", fakeHome)
	homeSock := filepath.Join(fakeHome, "home-svc.sock")
	homeLn, err := net.Listen("unix", homeSock)
	if err != nil {
		t.Fatal(err)
	}
	go unixSrv.Serve(homeLn)
	t.Cleanup(func() {
		_ = homeLn.Close()
		_ = os.Remove(homeSock)
	})

	// 3. Link two mesh daemons a <-> b.
	a := meshDaemon(t, "a")
	b := meshDaemon(t, "b", p2pAddr(a))
	letIn(t, a, b)
	letIn(t, b, a)
	c := dialDaemon(t, a)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	waitFor(t, "a linked to b", func() bool {
		n := nodeOf(ctx, t, c, b.config().NodeID)
		return n != nil && n.GetTrustsUs()
	})

	for _, targetNode := range []string{"", b.config().NodeID} {
		// TCP ForwardDial (including *.localhost resolution strictly to loopback without OS DNS)
		for _, hostName := range []string{"127.0.0.1", "app.dev.localhost"} {
			_, stream, err := c.ForwardDial(ctx, &protocol.ForwardDial{
				NodeId: targetNode,
				Host:   hostName,
				Port:   int32(tcpPort),
			})
			if err != nil {
				t.Fatalf("ForwardDial TCP (node=%q host=%q): %v", targetNode, hostName, err)
			}
			fmt.Fprintf(stream, "GET /ping HTTP/1.1\r\nHost: localhost\r\n\r\n")
			resp, err := http.ReadResponse(bufio.NewReader(stream), nil)
			if err != nil {
				stream.Close()
				t.Fatalf("read TCP response (node=%q host=%q): %v", targetNode, hostName, err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			stream.Close()
			if string(body) != "tcp-ok:/ping" {
				t.Fatalf("TCP body (node=%q host=%q) = %q, want %q", targetNode, hostName, string(body), "tcp-ok:/ping")
			}
		}

		// Unix socket ForwardDial (both absolute and ~/... home-relative)
		for _, uPath := range []string{unixTarget, "~/home-svc.sock"} {
			connected, uStream, err := c.ForwardDial(ctx, &protocol.ForwardDial{
				NodeId:   targetNode,
				UnixPath: uPath,
			})
			if err != nil {
				t.Fatalf("ForwardDial Unix (node=%q path=%q): %v", targetNode, uPath, err)
			}
			if connected.GetUnixPath() == "" || strings.HasPrefix(connected.GetUnixPath(), "~") {
				uStream.Close()
				t.Fatalf("connected.UnixPath = %q, expected expanded absolute path", connected.GetUnixPath())
			}
			fmt.Fprintf(uStream, "GET /containers/json HTTP/1.1\r\nHost: docker\r\n\r\n")
			uResp, err := http.ReadResponse(bufio.NewReader(uStream), nil)
			if err != nil {
				uStream.Close()
				t.Fatalf("read Unix response (node=%q path=%q): %v", targetNode, uPath, err)
			}
			uBody, _ := io.ReadAll(uResp.Body)
			uResp.Body.Close()
			uStream.Close()
			if string(uBody) != "unix-ok:/containers/json" {
				t.Fatalf("Unix body (node=%q path=%q) = %q, want %q", targetNode, uPath, string(uBody), "unix-ok:/containers/json")
			}
		}
	}

	// Non-loopback TCP target host must be rejected.
	if _, s, err := c.ForwardDial(ctx, &protocol.ForwardDial{
		NodeId: b.config().NodeID,
		Host:   "8.8.8.8",
		Port:   80,
	}); err == nil {
		s.Close()
		t.Fatal("expected non-loopback ForwardDial host to be rejected")
	}
}

func TestRemoteForwardTCPAndUnixWithOrphanCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket remote forward test")
	}
	fakeHome := shortForwardSockDir(t)
	t.Setenv("HOME", fakeHome)

	a := meshDaemon(t, "a")
	b := meshDaemon(t, "b", p2pAddr(a))
	letIn(t, a, b)
	letIn(t, b, a)
	c := dialDaemon(t, a)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	waitFor(t, "a linked to b", func() bool {
		n := nodeOf(ctx, t, c, b.config().NodeID)
		return n != nil && n.GetTrustsUs()
	})

	// 1. Remote TCP listener on node b (using *.localhost to verify strict 127.0.0.1 bind without DNS).
	rfTCP, err := c.OpenRemoteForwardListen(ctx, &protocol.RemoteForwardListen{
		NodeId:   b.config().NodeID,
		BindHost: "api.localhost",
		BindPort: 0,
	})
	if err != nil {
		t.Fatalf("OpenRemoteForwardListen TCP: %v", err)
	}
	if rfTCP.Ready().GetBoundAddr() != "127.0.0.1" {
		rfTCP.Close()
		t.Fatalf("BoundAddr for *.localhost = %q, want 127.0.0.1", rfTCP.Ready().GetBoundAddr())
	}
	boundPort := int(rfTCP.Ready().GetBoundPort())
	if boundPort <= 0 {
		rfTCP.Close()
		t.Fatalf("expected ephemeral bound port > 0, got %d", boundPort)
	}
	remoteTCPAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(boundPort))

	acceptDone := make(chan error, 1)
	go func() {
		ev, rerr := rfTCP.Recv()
		if rerr != nil {
			acceptDone <- rerr
			return
		}
		_, stream, aerr := c.RemoteForwardAccept(ctx, &protocol.RemoteForwardAccept{
			NodeId:     b.config().NodeID,
			ListenerId: ev.GetListenerId(),
			AcceptId:   ev.GetAcceptId(),
		})
		if aerr != nil {
			acceptDone <- aerr
			return
		}
		defer stream.Close()
		buf := make([]byte, 4)
		if _, rerr := io.ReadFull(stream, buf); rerr != nil {
			acceptDone <- rerr
			return
		}
		_, werr := stream.Write(append([]byte("ack:"), buf...))
		acceptDone <- werr
	}()

	remoteClient, err := net.DialTimeout("tcp", remoteTCPAddr, 3*time.Second)
	if err != nil {
		rfTCP.Close()
		t.Fatalf("dial remote forwarded TCP port %s: %v", remoteTCPAddr, err)
	}
	if _, err := remoteClient.Write([]byte("ping")); err != nil {
		remoteClient.Close()
		rfTCP.Close()
		t.Fatal(err)
	}
	reply, err := io.ReadAll(remoteClient)
	remoteClient.Close()
	if err != nil || string(reply) != "ack:ping" {
		rfTCP.Close()
		t.Fatalf("remote TCP client got %q (%v), want %q", string(reply), err, "ack:ping")
	}
	if aerr := <-acceptDone; aerr != nil {
		rfTCP.Close()
		t.Fatalf("accept handler error: %v", aerr)
	}

	// Abruptly close the control stream and verify the remote TCP listener closes immediately.
	_ = rfTCP.Close()
	waitFor(t, "remote TCP listener closed on control stream drop", func() bool {
		probe, derr := net.DialTimeout("tcp", remoteTCPAddr, 150*time.Millisecond)
		if derr == nil {
			_ = probe.Close()
			return false
		}
		return true
	})

	// 2. Remote Unix socket listener on node b via ~/... home expansion (0600 permissions) + orphan unlink on abrupt close.
	rfUnix, err := c.OpenRemoteForwardListen(ctx, &protocol.RemoteForwardListen{
		NodeId:   b.config().NodeID,
		UnixPath: "~/remote-fwd.sock",
	})
	if err != nil {
		t.Fatalf("OpenRemoteForwardListen Unix: %v", err)
	}
	remoteUnixPath := rfUnix.Ready().GetUnixPath()
	st, err := os.Lstat(remoteUnixPath)
	if err != nil {
		rfUnix.Close()
		t.Fatalf("stat remote unix socket: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		rfUnix.Close()
		t.Fatalf("remote unix socket permissions = %o, want 0600", st.Mode().Perm())
	}

	unixAcceptDone := make(chan error, 1)
	go func() {
		ev, rerr := rfUnix.Recv()
		if rerr != nil {
			unixAcceptDone <- rerr
			return
		}
		_, stream, aerr := c.RemoteForwardAccept(ctx, &protocol.RemoteForwardAccept{
			NodeId:     b.config().NodeID,
			ListenerId: ev.GetListenerId(),
			AcceptId:   ev.GetAcceptId(),
		})
		if aerr != nil {
			unixAcceptDone <- aerr
			return
		}
		defer stream.Close()
		msg, rerr := io.ReadAll(stream)
		if rerr != nil {
			unixAcceptDone <- rerr
			return
		}
		_, werr := stream.Write(bytes.ToUpper(msg))
		unixAcceptDone <- werr
	}()

	uConn, err := net.DialTimeout("unix", remoteUnixPath, 3*time.Second)
	if err != nil {
		rfUnix.Close()
		t.Fatalf("dial remote unix socket: %v", err)
	}
	_, _ = uConn.Write([]byte("hello-unix"))
	if cw, ok := uConn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	uReply, err := io.ReadAll(uConn)
	uConn.Close()
	if err != nil || string(uReply) != "HELLO-UNIX" {
		rfUnix.Close()
		t.Fatalf("remote Unix client got %q (%v), want HELLO-UNIX", string(uReply), err)
	}
	if aerr := <-unixAcceptDone; aerr != nil {
		rfUnix.Close()
		t.Fatalf("unix accept handler: %v", aerr)
	}

	unclaimed, err := net.DialTimeout("unix", remoteUnixPath, 2*time.Second)
	if err == nil {
		defer unclaimed.Close()
	}
	_ = rfUnix.Close()
	waitFor(t, "orphan remote unix socket unlinked after abrupt close", func() bool {
		_, serr := os.Lstat(remoteUnixPath)
		return os.IsNotExist(serr)
	})
}

func TestProtectedDaemonUnixPathsAllBypassVectors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket path protection and symlink bypass test")
	}

	a := meshDaemon(t, "a")
	b := meshDaemon(t, "b", p2pAddr(a))
	letIn(t, a, b)
	letIn(t, b, a)
	c := dialDaemon(t, a)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	waitFor(t, "a linked to b", func() bool {
		n := nodeOf(ctx, t, c, b.config().NodeID)
		return n != nil && n.GetTrustsUs()
	})

	bDir, err := b.configDir()
	if err != nil {
		t.Fatal(err)
	}
	bRun, err := b.runDir()
	if err != nil {
		t.Fatal(err)
	}
	bDaemonSock := b.Socket()
	if bDaemonSock == "" {
		t.Fatal("expected non-empty daemon socket on b")
	}

	extDir := shortForwardSockDir(t)

	// 1. Direct symlink to daemon.sock
	symToDaemon := filepath.Join(extDir, "sym-daemon.sock")
	if err := os.Symlink(bDaemonSock, symToDaemon); err != nil {
		t.Fatal(err)
	}

	// 2. Symlinked parent directory pointing at bRun
	symRunDir := filepath.Join(extDir, "sym-run")
	if err := os.Symlink(bRun, symRunDir); err != nil {
		t.Fatal(err)
	}

	// 3. Hardlink to daemon.sock (where supported on same filesystem)
	hardlinkToDaemon := filepath.Join(filepath.Dir(bDaemonSock), "..", filepath.Base(bRun)+"-hl.sock")
	hardlinkToDaemon = filepath.Clean(hardlinkToDaemon)
	hasHardlink := os.Link(bDaemonSock, hardlinkToDaemon) == nil
	if hasHardlink {
		t.Cleanup(func() { _ = os.Remove(hardlinkToDaemon) })
	}

	// 4. Long config dir forcing /tmp fallback for RunDir, CoreSocketDir, LegacyRunDir, and sessionSSHAgentDir.
	longParent := t.TempDir()
	longMakoDir := filepath.Join(longParent, strings.Repeat("long-mako-home-", 7))
	if err := os.MkdirAll(longMakoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	longRun, err := makoenv.RunDirPath(longMakoDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(longRun) })
	longCoreSockDir := makoenv.CoreSocketDir(longRun)
	longSADir := sessionSSHAgentDir(longRun)
	t.Cleanup(func() {
		_ = os.RemoveAll(longCoreSockDir)
		_ = os.RemoveAll(longSADir)
	})

	// Configure a standalone Daemon instance with longMakoDir + custom TMPDIR so LegacyRunDir is non-empty too!
	shortLegacyBase := shortForwardSockDir(t)
	t.Setenv("TMPDIR", shortLegacyBase)
	legacyRun := makoenv.LegacyRunDir(longMakoDir)
	if legacyRun == "" {
		t.Fatalf("expected non-empty LegacyRunDir for longMakoDir=%q with short TMPDIR=%q", longMakoDir, shortLegacyBase)
	}
	proxyDir := shortForwardSockDir(t)
	proxySock := filepath.Join(proxyDir, "mako-custom-ssh-agent.sock")

	dCheck := New(config.Default(), nil)
	dCheck.dir = longMakoDir
	dCheck.sshAgentProxy = proxySock
	dCheck.socket = filepath.Join(longRun, "daemon.sock")

	mustProtected := []struct {
		name string
		path string
	}{
		{"config_dir_sock", filepath.Join(longMakoDir, "inside.sock")},
		{"run_daemon_sock", filepath.Join(longRun, "daemon.sock")},
		{"core_socket_dir", filepath.Join(longCoreSockDir, "0123456789abcdef0123456789abcdef.sock")},
		{"legacy_run_dir", filepath.Join(legacyRun, "daemon.sock")},
		{"legacy_core_dir", filepath.Join(makoenv.CoreSocketDir(legacyRun), "core.sock")},
		{"session_sa_dir", filepath.Join(longSADir, "sa-sess1.sock")},
		{"ssh_agent_proxy", proxySock},
		{"hooks_sock", filepath.Join(longRun, "hooks.sock")},
		{"live_sock", filepath.Join(longRun, "live.sock")},
		{"agents_sock", filepath.Join(longRun, "agents.sock")},
	}
	if runtime.GOOS == "darwin" {
		// /tmp <-> /private/tmp alias + uppercase Daemon.sock on case-insensitive APFS!
		if after, ok := strings.CutPrefix(longRun, "/tmp/"); ok {
			mustProtected = append(mustProtected,
				struct{ name, path string }{"private_tmp_run_alias", filepath.Join("/private/tmp", after, "daemon.sock")},
				struct{ name, path string }{"uppercase_daemon_sock", filepath.Join("/private/tmp", after, "Daemon.SOCK")},
			)
		}
		if after, ok := strings.CutPrefix(longCoreSockDir, "/tmp/"); ok {
			mustProtected = append(mustProtected,
				struct{ name, path string }{"private_tmp_core_alias", filepath.Join("/private/tmp", after, "core.sock")},
			)
		}
		mustProtected = append(mustProtected,
			struct{ name, path string }{"uppercase_ssh_agent_proxy", filepath.Join(proxyDir, "MAKO-CUSTOM-SSH-AGENT.SOCK")},
		)
	}
	for _, tc := range mustProtected {
		if !dCheck.isProtectedDaemonUnixPath(tc.path) {
			t.Fatalf("isProtectedDaemonUnixPath(%s = %q) = false, want true", tc.name, tc.path)
		}
	}

	// Verify live remote peer ForwardDial & RemoteForwardListen reject EVERY bypass vector against node b!
	peerAttackPaths := []struct {
		name string
		path string
	}{
		{"direct_daemon_sock", bDaemonSock},
		{"symlink_to_daemon_sock", symToDaemon},
		{"symlinked_parent_daemon_sock", filepath.Join(symRunDir, "daemon.sock")},
		{"symlinked_parent_new_sock", filepath.Join(symRunDir, "injected.sock")},
		{"b_config_dir_sock", filepath.Join(bDir, "evil.sock")},
		{"b_core_socket_dir", filepath.Join(makoenv.CoreSocketDir(bRun), "evil.sock")},
		{"b_session_sa_dir", filepath.Join(sessionSSHAgentDir(bRun), "sa-evil.sock")},
		{"b_hooks_sock", filepath.Join(bRun, "hooks.sock")},
		{"b_ssh_agent_proxy", cmp.Or(b.sshAgentProxy, sshAgentProxyPath(bRun))},
	}
	if hasHardlink {
		peerAttackPaths = append(peerAttackPaths, struct{ name, path string }{"hardlink_to_daemon_sock", hardlinkToDaemon})
	}
	if runtime.GOOS == "darwin" {
		upperDaemon := filepath.Join(filepath.Dir(bDaemonSock), "Daemon.SOCK")
		peerAttackPaths = append(peerAttackPaths, struct{ name, path string }{"darwin_uppercase_daemon_sock", upperDaemon})
		if after, ok := strings.CutPrefix(bDaemonSock, "/tmp/"); ok {
			peerAttackPaths = append(peerAttackPaths, struct{ name, path string }{"darwin_private_tmp_daemon_sock", filepath.Join("/private/tmp", after)})
		} else if after, ok := strings.CutPrefix(bDaemonSock, "/private/tmp/"); ok {
			peerAttackPaths = append(peerAttackPaths, struct{ name, path string }{"darwin_tmp_daemon_sock", filepath.Join("/tmp", after)})
		}
	}

	for _, tc := range peerAttackPaths {
		if _, s, err := c.ForwardDial(ctx, &protocol.ForwardDial{
			NodeId:   b.config().NodeID,
			UnixPath: tc.path,
		}); err == nil {
			_ = s.Close()
			t.Fatalf("peer ForwardDial unexpectedly allowed protected vector %s (%q)!", tc.name, tc.path)
		}
		if rf, err := c.OpenRemoteForwardListen(ctx, &protocol.RemoteForwardListen{
			NodeId:   b.config().NodeID,
			UnixPath: tc.path,
		}); err == nil {
			_ = rf.Close()
			t.Fatalf("peer OpenRemoteForwardListen unexpectedly allowed protected vector %s (%q)!", tc.name, tc.path)
		}
	}

	// Verify OwnListener + prepareSafeUnixListener behavior (Finding 5 & Inline #6):
	// (a) Closing an older listener MUST NOT delete a newer replacement socket at the same path.
	safeDir := shortForwardSockDir(t)
	sharedSock := filepath.Join(safeDir, "replace.sock")
	ln1, err := prepareSafeUnixListener(sharedSock)
	if err != nil {
		t.Fatalf("prepareSafeUnixListener ln1: %v", err)
	}
	// Simulate replacement taking over sharedSock while ln1 hasn't closed yet.
	_ = os.Remove(sharedSock)
	ln2, err := net.Listen("unix", sharedSock)
	if err != nil {
		_ = ln1.Close()
		t.Fatalf("replacement listen: %v", err)
	}
	defer ln2.Close()
	_ = ln1.Close()
	if _, err := os.Lstat(sharedSock); err != nil {
		t.Fatalf("OwnListener deleted replacement socket on close: %v", err)
	}

	// (b) prepareSafeUnixListener MUST NOT unlink a unixgram (datagram) socket or regular file.
	regFile := filepath.Join(safeDir, "regular.txt")
	if err := os.WriteFile(regFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ln, err := prepareSafeUnixListener(regFile); err == nil {
		_ = ln.Close()
		t.Fatal("expected prepareSafeUnixListener to refuse regular file")
	}
	dgramSock := filepath.Join(safeDir, "dgram.sock")
	dgramConn, err := net.ListenPacket("unixgram", dgramSock)
	if err == nil {
		defer func() {
			_ = dgramConn.Close()
			_ = os.Remove(dgramSock)
		}()
		if ln, err := prepareSafeUnixListener(dgramSock); err == nil {
			_ = ln.Close()
			t.Fatal("expected prepareSafeUnixListener to refuse active unixgram socket")
		}
		if _, err := os.Lstat(dgramSock); err != nil {
			t.Fatalf("prepareSafeUnixListener unlinked unixgram socket: %v", err)
		}
	}

	// (c) prepareSafeUnixListener DOES unlink a genuinely stale stream socket (ECONNREFUSED).
	staleSock := filepath.Join(safeDir, "stale.sock")
	rawStale, err := net.Listen("unix", staleSock)
	if err != nil {
		t.Fatal(err)
	}
	if uln, ok := rawStale.(*net.UnixListener); ok {
		uln.SetUnlinkOnClose(false)
	}
	_ = rawStale.Close()
	rebound, err := prepareSafeUnixListener(staleSock)
	if err != nil {
		t.Fatalf("prepareSafeUnixListener failed to replace stale stream socket: %v", err)
	}
	_ = rebound.Close()
}

func TestSessionSSHAgentProxyAfterFuncCancelRace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix SSH-agent proxy race test")
	}
	dir := shortForwardSockDir(t)
	for i := range 200 {
		ctx, cancel := context.WithCancel(context.Background())
		d := New(config.Default(), nil)
		d.dir = dir
		d.ctx = ctx

		var wg sync.WaitGroup
		wg.Add(1)
		go func(iter int) {
			defer wg.Done()
			if iter%2 == 0 {
				cancel()
			}
		}(i)

		_, _, stop, err := d.startSessionSSHAgentProxy(fmt.Sprintf("race-%d", i%8), "", "")
		cancel()
		if err == nil && stop != nil {
			stop()
		}
		d.sessionSSHAgents.closeAll()
		wg.Wait()
	}
}

func TestReattachRestoresDynamicSSHAgentSocketPTYAndACP(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix SSH_AUTH_SOCK reattach test")
	}
	coreBin := testMakoCore(t)
	mockACP := testMockACP(t)

	sockDir := shortForwardSockDir(t)
	hostKR, hostSigner := generateTestEd25519Keyring(t, "reattach-host-key")
	fwdKR, fwdSigner := generateTestEd25519Keyring(t, "reattach-forwarded-key")
	hostSock := startKeyringUnixSocket(t, sockDir, "host.sock", hostKR)
	fwdSock := startKeyringUnixSocket(t, sockDir, "fwd.sock", fwdKR)
	t.Setenv("SSH_AUTH_SOCK", hostSock)

	agents := map[string]agentspec.Agent{
		"acp-mock": {
			Protocol: "acp",
			Command:  []string{mockACP, "--mode", "v1-only"},
			ACP:      &agentspec.ACPSettings{Version: "v1"},
		},
	}
	d1, project := newACPTestDaemon(t, agents)
	d1.coreBinary = coreBin
	run, err := d1.runDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer ccancel()
		_, _ = corewire.CloseAllInDir(cctx, run, time.Second)
	})

	// 1. Start a live PTY shell session printing its $SSH_AUTH_SOCK.
	ptySockFile := filepath.Join(t.TempDir(), "pty-sock.txt")
	ptySess, err := d1.openSession(t.Context(), &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: project,
		Args:    []string{"-c", fmt.Sprintf("printf '%%s' \"$SSH_AUTH_SOCK\" > %q; sleep 30", ptySockFile)},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("open PTY session: %v", err)
	}
	ptyID := ptySess.ID()

	var ptySock string
	waitForWithin(t, 5*time.Second, "PTY wrote SSH_AUTH_SOCK", func() bool {
		b, rerr := os.ReadFile(ptySockFile)
		if rerr != nil || len(b) == 0 {
			return false
		}
		ptySock = strings.TrimSpace(string(b))
		return ptySock != ""
	})
	if ptySock == hostSock {
		t.Fatalf("PTY session inherited raw host sock %q instead of dynamic proxy", ptySock)
	}

	// 2. Start a live stdio ACP session hosted by mako-core.
	acpSess, err := d1.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "acp-mock",
		Project: project,
	})
	if err != nil {
		t.Fatalf("open ACP session: %v", err)
	}
	acpID := acpSess.ID()
	acpProxy1, ok := d1.sessionSSHAgents.get(acpID)
	if !ok || acpProxy1 == nil || acpProxy1.sockPath == "" {
		t.Fatalf("expected active dynamic SSH-agent proxy for ACP session %q", acpID)
	}
	acpSock := acpProxy1.sockPath

	verifySockKey := func(sock string, want ssh.Signer, label string) {
		t.Helper()
		ag, cl := dialUnixAgentClient(t, sock)
		defer cl()
		keys, lerr := ag.List()
		if lerr != nil || len(keys) != 1 || !bytes.Equal(keys[0].Blob, want.PublicKey().Marshal()) {
			t.Fatalf("%s: List() = (%v, %v)", label, keys, lerr)
		}
		sig, serr := ag.Sign(want.PublicKey(), testValidSSHSIGPayload)
		if serr != nil {
			t.Fatalf("%s: Sign() failed: %v", label, serr)
		}
		if verr := want.PublicKey().Verify(testValidSSHSIGPayload, sig); verr != nil {
			t.Fatalf("%s: Verify() failed: %v", label, verr)
		}
	}

	verifySockKey(ptySock, hostSigner, "pty-before-restart")
	verifySockKey(acpSock, hostSigner, "acp-before-restart")

	// 3. Simulate daemon shutdown: close all dynamic SSH-agent sockets and detach cores!
	d1.sessionSSHAgents.closeAll()
	d1.detachAllACPBridges()
	d1.sessions.detachAll()
	d1.waitSessionCleanup(ptySess)
	d1.conversations.stopAndWait()

	// Sockets were unlinked by shutdown.
	if _, err := os.Lstat(ptySock); !os.IsNotExist(err) {
		t.Fatalf("expected ptySock %q unlinked on shutdown, got err=%v", ptySock, err)
	}
	if _, err := os.Lstat(acpSock); !os.IsNotExist(err) {
		t.Fatalf("expected acpSock %q unlinked on shutdown, got err=%v", acpSock, err)
	}

	// Unset SSH_AUTH_SOCK in d2's process env to prove corewire.Metadata persisted SSHAgentFallback!
	t.Setenv("SSH_AUTH_SOCK", "")
	_ = os.Unsetenv("SSH_AUTH_SOCK")

	// 4. Restart daemon and reattach cores!
	d2 := restartACPTestDaemon(t, d1)
	defer d2.sessionSSHAgents.closeAll()
	defer d2.closeAllACPBridges()
	defer d2.sessions.closeAll()

	live, _, quarantine, err := d2.reattachCores(t.Context(), run)
	if err != nil || !live[ptyID] || !live[acpID] || len(quarantine) != 0 {
		t.Fatalf("reattachCores: live=%v quarantine=%v err=%v", live, quarantine, err)
	}

	// 5. Both surviving PTY and ACP sessions immediately have their exact SSH_AUTH_SOCK rebound!
	verifySockKey(ptySock, hostSigner, "pty-after-reattach")
	verifySockKey(acpSock, hostSigner, "acp-after-reattach")
	acpBr := d2.acpBridge(acpID)
	if acpBr == nil {
		t.Fatalf("missing restored ACP bridge for %q", acpID)
	}
	acpLaunch := acpBr.Launch()
	if acpLaunch.SSHAgentSock != acpSock || acpLaunch.SSHAgentFallback != hostSock || acpLaunch.Env["SSH_AUTH_SOCK"] != acpSock {
		t.Fatalf("restored ACP launch SSH-agent metadata = (sock=%q fallback=%q env=%q), want (sock=%q fallback=%q)",
			acpLaunch.SSHAgentSock, acpLaunch.SSHAgentFallback, acpLaunch.Env["SSH_AUTH_SOCK"], acpSock, hostSock)
	}

	// 6. Attach ForwardSSHAgent over a local client stream to BOTH reattached sessions!
	listenSock := filepath.Join(sockDir, "d2-daemon.sock")
	d2Ln, err := transport.Listen(listenSock)
	if err != nil {
		t.Fatal(err)
	}
	d2.ln = d2Ln
	d2.setSocketPath(listenSock)
	defer d2Ln.Close()
	serveCtx, cancelServe := context.WithCancel(t.Context())
	defer cancelServe()
	go d2.serve(serveCtx)

	c2, err := client.Dial(serveCtx, listenSock)
	if err != nil {
		t.Fatalf("client.Dial d2: %v", err)
	}
	defer c2.Close()

	for _, tc := range []struct {
		label string
		id    string
		sock  string
	}{
		{"pty", ptyID, ptySock},
		{"acp", acpID, acpSock},
	} {
		fwdCtx, stopFwd := context.WithCancel(serveCtx)
		connected, stream, ferr := c2.ForwardSSHAgent(fwdCtx, &protocol.ForwardSSHAgent{SessionId: tc.id})
		if ferr != nil {
			stopFwd()
			t.Fatalf("ForwardSSHAgent after reattach (%s): %v", tc.label, ferr)
		}
		if connected.GetUnixPath() != tc.sock {
			stopFwd()
			_ = stream.Close()
			t.Fatalf("ForwardSSHAgent(%s) UnixPath = %q, want %q", tc.label, connected.GetUnixPath(), tc.sock)
		}
		done := make(chan error, 1)
		go func() { done <- serveTestSSHAgentMuxClient(fwdCtx, stream, fwdSock) }()

		verifySockKey(tc.sock, fwdSigner, tc.label+"-forwarded-after-reattach")

		stopFwd()
		<-done
		waitForWithin(t, 5*time.Second, tc.label+" reverted to persisted fallback after detach", func() bool {
			ag, cl := dialUnixAgentClient(t, tc.sock)
			defer cl()
			ks, lerr := ag.List()
			return lerr == nil && len(ks) == 1 && bytes.Equal(ks[0].Blob, hostSigner.PublicKey().Marshal())
		})
	}
}

func TestSSHAgentSessionBindConnectionContinuity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix SSH-agent session-bind continuity test")
	}

	sockDir := shortForwardSockDir(t)
	kr, signer := generateTestEd25519Keyring(t, "dest-restricted-key")

	// Build a stateful mock OpenSSH agent Unix socket that requires
	// session-bind@openssh.com on the SAME Unix connection before Sign succeeds,
	// and counts active & closed upstream Unix connections.
	var activeConns, closedConns, totalAccepts atomic.Int32
	upstreamSock := filepath.Join(sockDir, "session-bind-agent.sock")
	uln, err := net.Listen("unix", upstreamSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = uln.Close()
		_ = os.Remove(upstreamSock)
	})

	go func() {
		for {
			c, aerr := uln.Accept()
			if aerr != nil {
				return
			}
			totalAccepts.Add(1)
			activeConns.Add(1)
			go func(conn net.Conn) {
				defer func() {
					_ = conn.Close()
					activeConns.Add(-1)
					closedConns.Add(1)
				}()
				sessionBound := false
				for {
					frame, rerr := protocol.ReadSSHAgentFrame(conn, protocol.MaxSSHAgentFrameSize)
					if rerr != nil {
						return
					}
					switch frame[0] {
					case protocol.SSHAgentMsgExtension:
						if protocol.IsSSHSessionBindExtensionFrame(frame) {
							sessionBound = true
							_ = protocol.WriteSSHAgentFrame(conn, []byte{protocol.SSHAgentMsgSuccess}, protocol.MaxSSHAgentFrameSize)
						} else {
							_ = protocol.WriteSSHAgentFrame(conn, []byte{protocol.SSHAgentMsgFailure}, protocol.MaxSSHAgentFrameSize)
						}
					case protocol.SSHAgentMsgSignRequest:
						if !sessionBound {
							_ = protocol.WriteSSHAgentFrame(conn, []byte{protocol.SSHAgentMsgFailure}, protocol.MaxSSHAgentFrameSize)
							continue
						}
						// Delegate actual signing to kr over an in-memory pipe.
						p1, p2 := net.Pipe()
						go func() {
							defer p2.Close()
							_ = agent.ServeAgent(kr, p2)
						}()
						_ = protocol.WriteSSHAgentFrame(p1, frame, protocol.MaxSSHAgentFrameSize)
						rep, perr := protocol.ReadSSHAgentFrame(p1, protocol.MaxSSHAgentFrameSize)
						_ = p1.Close()
						if perr != nil {
							rep = []byte{protocol.SSHAgentMsgFailure}
						}
						_ = protocol.WriteSSHAgentFrame(conn, rep, protocol.MaxSSHAgentFrameSize)
					default:
						p1, p2 := net.Pipe()
						go func() {
							defer p2.Close()
							_ = agent.ServeAgent(kr, p2)
						}()
						_ = protocol.WriteSSHAgentFrame(p1, frame, protocol.MaxSSHAgentFrameSize)
						rep, perr := protocol.ReadSSHAgentFrame(p1, protocol.MaxSSHAgentFrameSize)
						_ = p1.Close()
						if perr != nil {
							rep = []byte{protocol.SSHAgentMsgFailure}
						}
						_ = protocol.WriteSSHAgentFrame(conn, rep, protocol.MaxSSHAgentFrameSize)
					}
				}
			}(c)
		}
	}()

	a := meshDaemon(t, "a")
	c := dialDaemon(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Start session with fallback = upstreamSock first to test fallback continuity, then test mux continuity!
	t.Setenv("SSH_AUTH_SOCK", upstreamSock)
	envFile := filepath.Join(t.TempDir(), "sb-sock.txt")
	info, err := c.Open(ctx, &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: t.TempDir(),
		Args:    []string{"-c", fmt.Sprintf("printf '%%s' \"$SSH_AUTH_SOCK\" > %q; sleep 30", envFile)},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer kcancel()
		_ = c.Kill(kctx, &protocol.CloseSession{SessionId: info.GetId()})
	})

	var sessionSock string
	waitFor(t, "session wrote SSH_AUTH_SOCK", func() bool {
		b, rerr := os.ReadFile(envFile)
		if rerr != nil || len(b) == 0 {
			return false
		}
		sessionSock = strings.TrimSpace(string(b))
		return sessionSock != ""
	})

	verifySessionBindFlow := func(mode string) {
		t.Helper()
		beforeAccepts := totalAccepts.Load()

		// Connection 1: sends session-bind@openssh.com, then List, then Sign on the SAME client conn -> MUST SUCCEED on 1 upstream conn!
		ag1, close1 := dialUnixAgentClient(t, sessionSock)
		if _, err := ag1.Extension("session-bind@openssh.com", []byte("hostkey-and-sid")); err != nil {
			close1()
			t.Fatalf("%s: session-bind extension failed: %v", mode, err)
		}
		keys, err := ag1.List()
		if err != nil || len(keys) != 1 {
			close1()
			t.Fatalf("%s: List after session-bind = (%v, %v)", mode, keys, err)
		}
		sig, err := ag1.Sign(signer.PublicKey(), testValidSSHSIGPayload)
		if err != nil {
			close1()
			t.Fatalf("%s: Sign after session-bind failed (upstream connection was not preserved!): %v", mode, err)
		}
		if err := signer.PublicKey().Verify(testValidSSHSIGPayload, sig); err != nil {
			close1()
			t.Fatalf("%s: Verify failed: %v", mode, err)
		}
		if got := totalAccepts.Load() - beforeAccepts; got != 1 {
			close1()
			t.Fatalf("%s: upstream accept delta = %d for 3 frames on 1 client conn, want 1", mode, got)
		}

		// Connection 2 (concurrent, WITHOUT session-bind): Sign MUST FAIL (isolated upstream connection!).
		ag2, close2 := dialUnixAgentClient(t, sessionSock)
		if _, err := ag2.Sign(signer.PublicKey(), testValidSSHSIGPayload); err == nil {
			close2()
			close1()
			t.Fatalf("%s: second connection signed without its own session-bind!", mode)
		}
		close2()
		close1()

		// Both upstream connections must close promptly when clients disconnect!
		waitFor(t, mode+" upstream connections closed on client disconnect", func() bool {
			return activeConns.Load() == 0
		})
	}

	// 1. Verify persistent connection continuity in fallbackSock mode.
	verifySessionBindFlow("fallback-mode")

	// 2. Attach ForwardSSHAgent mux and verify persistent connection continuity across mux frames!
	fwdCtx, stopFwd := context.WithCancel(ctx)
	defer stopFwd()
	_, stream, err := c.ForwardSSHAgent(fwdCtx, &protocol.ForwardSSHAgent{SessionId: info.GetId()})
	if err != nil {
		t.Fatalf("ForwardSSHAgent: %v", err)
	}
	go func() { _ = serveTestSSHAgentMuxClient(fwdCtx, stream, upstreamSock) }()

	verifySessionBindFlow("mux-mode")
}

func TestDuplicateForwardSSHAgentConflictAndClosedProxyAndSandboxIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix SSH-agent conflict and sandbox isolation test")
	}

	// 1. Verify attachMux immediately rejects closed proxies instead of hanging.
	dir := shortForwardSockDir(t)
	dUnit := New(config.Default(), nil)
	dUnit.dir = dir
	_, _, stopProxy, err := dUnit.startSessionSSHAgentProxy("closed-check", "", "")
	if err != nil {
		t.Fatal(err)
	}
	proxy, ok := dUnit.sessionSSHAgents.get("closed-check")
	if !ok || proxy == nil {
		t.Fatal("missing proxy")
	}
	stopProxy()
	p1, p2 := net.Pipe()
	defer p1.Close()
	defer p2.Close()
	if err := proxy.attachMux(newSSHAgentStreamMux(transport.NewStream(p1))); err == nil {
		t.Fatal("expected attachMux on closed proxy to fail")
	}

	// 2. Verify sandboxSpec hides both in-run <run>/sa and /tmp/mako-sa-* fallback directories.
	for _, makoHome := range []string{
		shortForwardSockDir(t),
		filepath.Join(t.TempDir(), strings.Repeat("sandbox-long-home-", 7)),
	} {
		if err := os.MkdirAll(makoHome, 0o700); err != nil {
			t.Fatal(err)
		}
		ds := New(config.Default(), nil)
		ds.dir = makoHome
		run, err := ds.runDir()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.RemoveAll(run)
			_ = os.RemoveAll(makoenv.CoreSocketDir(run))
			_ = os.RemoveAll(sessionSSHAgentDir(run))
		})
		saDir := sessionSSHAgentDir(run)
		spec, err := ds.sandboxSpec("sb-sess", agentspec.ShellName, agentspec.SandboxWorkspace, []string{t.TempDir()}, t.TempDir())
		if err != nil {
			t.Fatalf("sandboxSpec(%q): %v", makoHome, err)
		}
		if !slices.ContainsFunc(spec.Hidden, func(h string) bool { return pathscope.Within(saDir, h) }) {
			t.Fatalf("sandboxSpec.Hidden %v does not hide sessionSSHAgentDir %q", spec.Hidden, saDir)
		}
		if !slices.Contains(spec.Hidden, filepath.Join(run, "sa")) {
			t.Fatalf("sandboxSpec.Hidden %v missing explicit <run>/sa", spec.Hidden)
		}
		// Unknown session IDs fail closed in ds.sandboxed.
		if !ds.sandboxed("unknown-unregistered-session") {
			t.Fatal("expected ds.sandboxed to fail closed (true) for unknown session ID")
		}
	}

	// 3. Verify duplicate concurrent ForwardSSHAgent returns CodeConflict without flapping the active stream.
	a := meshDaemon(t, "a")
	c := dialDaemon(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	info, err := c.Open(ctx, &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: t.TempDir(),
		Args:    []string{"-c", "sleep 30"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer kcancel()
		_ = c.Kill(kctx, &protocol.CloseSession{SessionId: info.GetId()})
	})

	_, stream1, err := c.ForwardSSHAgent(ctx, &protocol.ForwardSSHAgent{SessionId: info.GetId()})
	if err != nil {
		t.Fatalf("first ForwardSSHAgent: %v", err)
	}
	defer stream1.Close()

	_, stream2, err2 := c.ForwardSSHAgent(ctx, &protocol.ForwardSSHAgent{SessionId: info.GetId()})
	if err2 == nil {
		_ = stream2.Close()
		t.Fatal("expected second concurrent ForwardSSHAgent to fail with CodeConflict")
	}
	if !protocol.HasCode(err2, protocol.CodeConflict) {
		t.Fatalf("second ForwardSSHAgent error = %v, want CodeConflict", err2)
	}

	// Once stream1 closes, attaching a new stream succeeds cleanly.
	_ = stream1.Close()
	waitFor(t, "subsequent ForwardSSHAgent succeeds after first detaches", func() bool {
		_, s3, err3 := c.ForwardSSHAgent(ctx, &protocol.ForwardSSHAgent{SessionId: info.GetId()})
		if err3 == nil {
			_ = s3.Close()
			return true
		}
		return false
	})
}

func TestForwardPortParsersAndDetectSessionPorts(t *testing.T) {
	// 1. Pure parser unit tests covering Linux /proc/net/tcp{,6}, macOS lsof, Windows netstat (IPv4 + IPv6), and screen regex.
	procTCP := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		"   0: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 42424 1 00000000 100 0 0 10 0\n"
	gotProc4 := parseProcNetTCP(procTCP, map[string]int{"42424": 777})
	if len(gotProc4) != 1 || gotProc4[0].port != 8080 || gotProc4[0].host != "127.0.0.1" || gotProc4[0].pid != 777 {
		t.Fatalf("parseProcNetTCP IPv4 = %+v", gotProc4)
	}

	procTCP6 := "  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		"   0: 00000000000000000000000001000000:0BB8 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 52525 1 00000000 100 0 0 10 0\n"
	gotProc6 := parseProcNetTCP(procTCP6, map[string]int{"52525": 888})
	if len(gotProc6) != 1 || gotProc6[0].port != 3000 || gotProc6[0].host != "::1" || gotProc6[0].pid != 888 {
		t.Fatalf("parseProcNetTCP IPv6 = %+v", gotProc6)
	}

	lsofOut := "p101\ncnode\nn127.0.0.1:5173\nn*:9000\np202\ncother\nn127.0.0.1:9999\n"
	gotLsof := parseLsofFieldOutput(lsofOut, map[int]bool{101: true})
	if len(gotLsof) != 2 || gotLsof[0].port != 5173 || gotLsof[0].process != "node" || gotLsof[1].port != 9000 {
		t.Fatalf("parseLsofFieldOutput = %+v", gotLsof)
	}

	netstatOut := "  Proto  Local Address          Foreign Address        State           PID\r\n" +
		"  TCP    127.0.0.1:4321         0.0.0.0:0              LISTENING       333\r\n" +
		"  TCP    [::1]:5173             [::]:0                 LISTENING       333\r\n" +
		"  TCP    [::]:8088              [::]:0                 LISTENING       333\r\n" +
		"  UDP    127.0.0.1:5353         *:*                                    333\r\n" +
		"  TCP    127.0.0.1:1111         0.0.0.0:0              LISTENING       444\r\n"
	gotNetstat := parseWindowsNetstatOutput(netstatOut, map[int]bool{333: true})
	if len(gotNetstat) != 3 ||
		gotNetstat[0].port != 4321 || gotNetstat[0].host != "127.0.0.1" ||
		gotNetstat[1].port != 5173 || gotNetstat[1].host != "::1" ||
		gotNetstat[2].port != 8088 || gotNetstat[2].host != "127.0.0.1" {
		t.Fatalf("parseWindowsNetstatOutput (IPv4+IPv6) = %+v", gotNetstat)
	}

	screenHits := scanScreenListeningPorts("old: http://localhost:3000\nready at http://127.0.0.1:5173/app\n")
	if len(screenHits) != 2 || screenHits[0].port != 5173 || screenHits[1].port != 3000 {
		t.Fatalf("scanScreenListeningPorts = %+v", screenHits)
	}

	// 2. Live session port detection end-to-end (real child listener + screen URL).
	if runtime.GOOS == "windows" {
		return
	}
	a := meshDaemon(t, "a")
	c := dialDaemon(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	fallbackLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer fallbackLn.Close()
	fallbackPort := fallbackLn.Addr().(*net.TCPAddr).Port

	script := fmt.Sprintf(`if command -v python3 >/dev/null 2>&1; then
python3 -u -c 'import socket,time
s=socket.socket()
s.bind(("127.0.0.1",0))
s.listen(4)
p=s.getsockname()[1]
print("CHILD_PORT=" + str(p) + " URL=http://localhost:" + str(p), flush=True)
time.sleep(30)
'
else
printf 'CHILD_PORT=%%d URL=http://localhost:%%d\n' %d %d
sleep 30
fi`, fallbackPort, fallbackPort)

	info, err := c.Open(ctx, &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: t.TempDir(),
		Args:    []string{"-c", script},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("Open session: %v", err)
	}
	t.Cleanup(func() {
		kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer kcancel()
		_ = c.Kill(kctx, &protocol.CloseSession{SessionId: info.GetId()})
	})

	var expectedPort int
	waitFor(t, "session printed listening URL", func() bool {
		capRes, cerr := c.Capture(ctx, &protocol.CaptureSession{SessionId: info.GetId(), Format: protocol.CaptureFormatText})
		if cerr != nil {
			return false
		}
		for _, word := range strings.Fields(capRes.GetText()) {
			if raw, ok := strings.CutPrefix(word, "CHILD_PORT="); ok {
				if p, perr := strconv.Atoi(raw); perr == nil && p > 0 {
					expectedPort = p
					return true
				}
			}
		}
		return false
	})

	var detected *protocol.DetectedSessionPorts
	waitFor(t, "DetectSessionPorts discovers session port", func() bool {
		res, derr := c.DetectSessionPorts(ctx, &protocol.DetectSessionPorts{SessionId: info.GetId()})
		if derr != nil || len(res.GetPorts()) == 0 {
			return false
		}
		for _, p := range res.GetPorts() {
			if int(p.GetPort()) == expectedPort {
				detected = res
				return true
			}
		}
		return false
	})
	if detected == nil {
		t.Fatal("expected detected ports")
	}
}

func TestDynamicSSHAgentForwardLiveAttachAndCleanRevert(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix SSH_AUTH_SOCK dynamic forwarding test")
	}

	sockDir := shortForwardSockDir(t)
	hostKR, hostSigner := generateTestEd25519Keyring(t, "host-default-key")
	forwardedKR, forwardedSigner := generateTestEd25519Keyring(t, "forwarded-cli-key")

	hostSock := startKeyringUnixSocket(t, sockDir, "host-agent.sock", hostKR)
	forwardedSock := startKeyringUnixSocket(t, sockDir, "cli-agent.sock", forwardedKR)

	t.Setenv("SSH_AUTH_SOCK", hostSock)

	a := meshDaemon(t, "a")
	b := meshDaemon(t, "b", p2pAddr(a))
	letIn(t, a, b)
	letIn(t, b, a)
	c := dialDaemon(t, a)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	waitFor(t, "a linked to b", func() bool {
		n := nodeOf(ctx, t, c, b.config().NodeID)
		return n != nil && n.GetTrustsUs()
	})

	envFile := filepath.Join(t.TempDir(), "ssh-sock.txt")
	info, err := c.Open(ctx, &protocol.OpenSession{
		NodeId:  b.config().NodeID,
		Agent:   agentspec.ShellName,
		Project: t.TempDir(),
		Args:    []string{"-c", fmt.Sprintf("printf '%%s' \"$SSH_AUTH_SOCK\" > %q; sleep 30", envFile)},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("Open remote session: %v", err)
	}
	sid := info.GetId()
	t.Cleanup(func() {
		kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer kcancel()
		_ = c.Kill(kctx, &protocol.CloseSession{NodeId: b.config().NodeID, SessionId: sid})
	})

	var sessionSock string
	waitFor(t, "session exported dynamic SSH_AUTH_SOCK", func() bool {
		raw, rerr := os.ReadFile(envFile)
		if rerr != nil || len(raw) == 0 {
			return false
		}
		sessionSock = strings.TrimSpace(string(raw))
		return sessionSock != ""
	})
	if sessionSock == hostSock {
		t.Fatalf("session inherited raw host SSH_AUTH_SOCK %q instead of per-session dynamic proxy", sessionSock)
	}
	if len(sessionSock) >= 104 {
		t.Fatalf("session SSH_AUTH_SOCK %q (%d bytes) exceeds 104-byte sun_path limit", sessionSock, len(sessionSock))
	}

	_, roguePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rogueSigner, err := ssh.NewSignerFromKey(roguePriv)
	if err != nil {
		t.Fatal(err)
	}

	assertActiveKey := func(wantSigner ssh.Signer, muxAttached bool, phase string) {
		t.Helper()
		ag, closeAg := dialUnixAgentClient(t, sessionSock)
		defer closeAg()
		keys, lerr := ag.List()
		if lerr != nil || len(keys) != 1 {
			t.Fatalf("%s: List() = (%v, %v), want 1 key", phase, keys, lerr)
		}
		if !bytes.Equal(keys[0].Blob, wantSigner.PublicKey().Marshal()) {
			t.Fatalf("%s: listed key mismatch (got comment %q)", phase, keys[0].Comment)
		}
		sig, serr := ag.Sign(wantSigner.PublicKey(), testValidSSHSIGPayload)
		if serr != nil {
			t.Fatalf("%s: Sign(SSHSIG) failed: %v", phase, serr)
		}
		if verr := wantSigner.PublicKey().Verify(testValidSSHSIGPayload, sig); verr != nil {
			t.Fatalf("%s: Verify(SSHSIG) failed: %v", phase, verr)
		}

		if muxAttached {
			// When a remote ForwardSSHAgent mux is attached, Mako node-cert forgery and mutating ops MUST be denied!
			if _, err := ag.Sign(wantSigner.PublicKey(), []byte("mako-node-cert/1\x00peer-attacker\x009999999999")); err == nil {
				t.Fatalf("%s: dynamic proxy signed mako-node-cert payload over forwarded mux!", phase)
			}
			if err := ag.Add(agent.AddedKey{PrivateKey: roguePriv}); err == nil {
				t.Fatalf("%s: dynamic proxy allowed ssh-add mutation over forwarded mux!", phase)
			}
			if err := ag.RemoveAll(); err == nil {
				t.Fatalf("%s: dynamic proxy allowed ssh-add -D RemoveAll over forwarded mux!", phase)
			}
			if err := ag.Lock([]byte("pw")); err == nil {
				t.Fatalf("%s: dynamic proxy allowed ssh-add -x Lock over forwarded mux!", phase)
			}
		} else {
			// When mux == nil on an unsandboxed local session, frames pass through raw to fallbackSock
			// so ssh-add / ssh-add -d work natively!
			if err := ag.Add(agent.AddedKey{PrivateKey: roguePriv, Comment: "local-added"}); err != nil {
				t.Fatalf("%s: raw fallbackSock rejected local ssh-add: %v", phase, err)
			}
			afterAdd, aerr := ag.List()
			if aerr != nil || len(afterAdd) != 2 {
				t.Fatalf("%s: expected 2 keys after local ssh-add, got (%v, %v)", phase, afterAdd, aerr)
			}
			if err := ag.Remove(rogueSigner.PublicKey()); err != nil {
				t.Fatalf("%s: raw fallbackSock rejected local ssh-add -d: %v", phase, err)
			}
		}
	}

	// Phase 1: Before attaching ForwardSSHAgent, the live session uses its original host SSH_AUTH_SOCK with raw passthrough.
	assertActiveKey(hostSigner, false, "before-attach")

	// Phase 2: Attach ForwardSSHAgent over the mesh (a -> b) to the already-running session!
	fwdCtx, stopFwd := context.WithCancel(ctx)
	connected, stream, err := c.ForwardSSHAgent(fwdCtx, &protocol.ForwardSSHAgent{
		NodeId:    b.config().NodeID,
		SessionId: sid,
	})
	if err != nil {
		stopFwd()
		t.Fatalf("ForwardSSHAgent: %v", err)
	}
	if connected.GetUnixPath() != sessionSock {
		stopFwd()
		stream.Close()
		t.Fatalf("ForwardConnected.UnixPath = %q, want %q", connected.GetUnixPath(), sessionSock)
	}
	muxDone := make(chan error, 1)
	go func() {
		muxDone <- serveTestSSHAgentMuxClient(fwdCtx, stream, forwardedSock)
	}()

	assertActiveKey(forwardedSigner, true, "during-attach")

	// Phase 3: Stop ForwardSSHAgent and verify atomic clean revert back to hostSigner with raw passthrough!
	stopFwd()
	<-muxDone
	waitFor(t, "dynamic SSH-agent proxy reverted after detach", func() bool {
		ag, closeAg := dialUnixAgentClient(t, sessionSock)
		defer closeAg()
		keys, lerr := ag.List()
		return lerr == nil && len(keys) == 1 && bytes.Equal(keys[0].Blob, hostSigner.PublicKey().Marshal())
	})
	assertActiveKey(hostSigner, false, "after-revert")

	// Phase 4: Session started with NO host SSH_AUTH_SOCK leaves $SSH_AUTH_SOCK unset at launch
	// (so shell rc `[ -z "$SSH_AUTH_SOCK" ]` checks still run), while ForwardSSHAgent binds the
	// dynamic proxy socket on demand and reverts to 0 keys on detach!
	t.Setenv("SSH_AUTH_SOCK", "")
	_ = os.Unsetenv("SSH_AUTH_SOCK")
	envFile2 := filepath.Join(t.TempDir(), "ssh-sock-empty.txt")
	info2, err := c.Open(ctx, &protocol.OpenSession{
		NodeId:  b.config().NodeID,
		Agent:   agentspec.ShellName,
		Project: t.TempDir(),
		Args:    []string{"-c", fmt.Sprintf("printf '%%s' \"${SSH_AUTH_SOCK-__UNSET__}\" > %q; sleep 30", envFile2)},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("Open second session: %v", err)
	}
	t.Cleanup(func() {
		kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer kcancel()
		_ = c.Kill(kctx, &protocol.CloseSession{NodeId: b.config().NodeID, SessionId: info2.GetId()})
	})
	waitFor(t, "second session recorded unset SSH_AUTH_SOCK", func() bool {
		raw, rerr := os.ReadFile(envFile2)
		return rerr == nil && strings.TrimSpace(string(raw)) == "__UNSET__"
	})
	if _, ok := b.sessionSSHAgents.get(info2.GetId()); ok {
		t.Fatalf("session %q should not pre-start an empty SSH-agent proxy when host SSH_AUTH_SOCK is empty", info2.GetId())
	}

	fwdCtx2, stopFwd2 := context.WithCancel(ctx)
	connected2, stream2, err := c.ForwardSSHAgent(fwdCtx2, &protocol.ForwardSSHAgent{
		NodeId:    b.config().NodeID,
		SessionId: info2.GetId(),
	})
	if err != nil {
		stopFwd2()
		t.Fatalf("ForwardSSHAgent session 2: %v", err)
	}
	sessionSock2 := connected2.GetUnixPath()
	if sessionSock2 == "" {
		stopFwd2()
		_ = stream2.Close()
		t.Fatal("ForwardSSHAgent on-demand UnixPath is empty")
	}
	muxDone2 := make(chan error, 1)
	go func() {
		muxDone2 <- serveTestSSHAgentMuxClient(fwdCtx2, stream2, forwardedSock)
	}()

	agLive, closeLive := dialUnixAgentClient(t, sessionSock2)
	liveKeys, err := agLive.List()
	closeLive()
	if err != nil || len(liveKeys) != 1 || !bytes.Equal(liveKeys[0].Blob, forwardedSigner.PublicKey().Marshal()) {
		stopFwd2()
		t.Fatalf("attached List() on empty-fallback session = (%v, %v)", liveKeys, err)
	}

	stopFwd2()
	<-muxDone2
	waitFor(t, "empty-fallback session reverted to 0 keys", func() bool {
		ag, cl := dialUnixAgentClient(t, sessionSock2)
		defer cl()
		ks, lerr := ag.List()
		return lerr == nil && len(ks) == 0
	})
}

func TestRound2SSHAgentPassthroughBoundsInheritedSockAndDirectSSHHost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix SSH-agent & fake ssh script regression test")
	}

	t.Run("fallback_raw_passthrough_vs_mux_filter", func(t *testing.T) {
		sockDir := shortForwardSockDir(t)
		hostKr := agent.NewKeyring()
		hostSock := startKeyringUnixSocket(t, sockDir, "host-rw.sock", hostKr)
		fwdKr, fwdSigner := generateTestEd25519Keyring(t, "forwarded-key")
		fwdSock := startKeyringUnixSocket(t, sockDir, "fwd-ro.sock", fwdKr)

		t.Setenv("SSH_AUTH_SOCK", hostSock)
		d := meshDaemon(t, "passthrough")
		c := dialDaemon(t, d)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		info, err := c.Open(ctx, &protocol.OpenSession{
			Agent:   agentspec.ShellName,
			Project: t.TempDir(),
			Args:    []string{"-c", "sleep 30"},
			Cols:    80,
			Rows:    24,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		sid := info.GetId()
		t.Cleanup(func() {
			kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer kcancel()
			_ = c.Kill(kctx, &protocol.CloseSession{SessionId: sid})
		})

		proxy, ok := d.sessionSSHAgents.get(sid)
		if !ok || proxy == nil || proxy.sockPath == "" {
			t.Fatalf("missing sessionSSHAgentProxy for %q", sid)
		}

		_, addPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		addSigner, err := ssh.NewSignerFromKey(addPriv)
		if err != nil {
			t.Fatal(err)
		}

		// 1. mux == nil: SSH_AGENTC_ADD_IDENTITY and SSH_AGENTC_REMOVE_ALL_IDENTITIES succeed against fallbackSock!
		ag, cl := dialUnixAgentClient(t, proxy.sockPath)
		if err := ag.Add(agent.AddedKey{PrivateKey: addPriv, Comment: "added-via-fallback"}); err != nil {
			cl()
			t.Fatalf("Add() with mux==nil failed: %v", err)
		}
		ks, err := ag.List()
		if err != nil || len(ks) != 1 || !bytes.Equal(ks[0].Blob, addSigner.PublicKey().Marshal()) {
			cl()
			t.Fatalf("List() after Add() = (%v, %v)", ks, err)
		}
		if err := ag.RemoveAll(); err != nil {
			cl()
			t.Fatalf("RemoveAll() with mux==nil failed: %v", err)
		}
		ks, err = ag.List()
		cl()
		if err != nil || len(ks) != 0 {
			t.Fatalf("List() after RemoveAll() = (%v, %v), want 0 keys", ks, err)
		}

		// 2. mux != nil: SSH_AGENTC_ADD_IDENTITY and SSH_AGENTC_REMOVE_ALL_IDENTITIES are rejected!
		fwdCtx, stopFwd := context.WithCancel(ctx)
		defer stopFwd()
		_, stream, err := c.ForwardSSHAgent(fwdCtx, &protocol.ForwardSSHAgent{SessionId: sid})
		if err != nil {
			t.Fatalf("ForwardSSHAgent: %v", err)
		}
		muxDone := make(chan error, 1)
		go func() { muxDone <- serveTestSSHAgentMuxClient(fwdCtx, stream, fwdSock) }()

		ag2, cl2 := dialUnixAgentClient(t, proxy.sockPath)
		if err := ag2.Add(agent.AddedKey{PrivateKey: addPriv, Comment: "blocked"}); err == nil {
			cl2()
			t.Fatal("Add() with mux!=nil unexpectedly succeeded")
		}
		if err := ag2.RemoveAll(); err == nil {
			cl2()
			t.Fatal("RemoveAll() with mux!=nil unexpectedly succeeded")
		}
		ks2, err := ag2.List()
		cl2()
		if err != nil || len(ks2) != 1 || !bytes.Equal(ks2[0].Blob, fwdSigner.PublicKey().Marshal()) {
			t.Fatalf("forwarded keyring altered or unreadable after rejected mutations: (%v, %v)", ks2, err)
		}
		stopFwd()
		<-muxDone
	})

	t.Run("truncated_session_bind_6_to_28_bytes_no_panic", func(t *testing.T) {
		sockDir := shortForwardSockDir(t)
		hostKr, _ := generateTestEd25519Keyring(t, "host")
		hostSock := startKeyringUnixSocket(t, sockDir, "host-bounds.sock", hostKr)
		fwdKr, _ := generateTestEd25519Keyring(t, "fwd")
		fwdSock := startKeyringUnixSocket(t, sockDir, "fwd-bounds.sock", fwdKr)

		t.Setenv("SSH_AUTH_SOCK", hostSock)
		d := meshDaemon(t, "bounds")
		c := dialDaemon(t, d)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		info, err := c.Open(ctx, &protocol.OpenSession{
			Agent:   agentspec.ShellName,
			Project: t.TempDir(),
			Args:    []string{"-c", "sleep 30"},
			Cols:    80,
			Rows:    24,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		sid := info.GetId()
		t.Cleanup(func() {
			kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer kcancel()
			_ = c.Kill(kctx, &protocol.CloseSession{SessionId: sid})
		})

		proxy, ok := d.sessionSSHAgents.get(sid)
		if !ok || proxy == nil {
			t.Fatalf("missing proxy for %q", sid)
		}

		sendTruncatedFrames := func(label string) {
			t.Helper()
			full := append([]byte{protocol.SSHAgentMsgExtension, 0, 0, 0, 24}, []byte("session-bind@openssh.com")...)
			for n := 6; n <= 28; n++ {
				conn, derr := net.DialTimeout("unix", proxy.sockPath, 3*time.Second)
				if derr != nil {
					t.Fatalf("%s len=%d dial: %v", label, n, derr)
				}
				_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
				if werr := protocol.WriteSSHAgentFrame(conn, full[:n], protocol.MaxSSHAgentFrameSize); werr != nil {
					_ = conn.Close()
					t.Fatalf("%s len=%d write: %v", label, n, werr)
				}
				rep, rerr := protocol.ReadSSHAgentFrame(conn, protocol.MaxSSHAgentFrameSize)
				_ = conn.Close()
				if rerr != nil || len(rep) == 0 {
					t.Fatalf("%s len=%d read = (%x, %v)", label, n, rep, rerr)
				}
			}
		}

		// Test on fallbackSock (mux == nil) where raw frames bypass IsAllowedSSHAgentRequest!
		sendTruncatedFrames("fallback-mux-nil")

		// Test on attached ForwardSSHAgent mux (mux != nil).
		fwdCtx, stopFwd := context.WithCancel(ctx)
		defer stopFwd()
		_, stream, err := c.ForwardSSHAgent(fwdCtx, &protocol.ForwardSSHAgent{SessionId: sid})
		if err != nil {
			t.Fatalf("ForwardSSHAgent: %v", err)
		}
		muxDone := make(chan error, 1)
		go func() { muxDone <- serveTestSSHAgentMuxClient(fwdCtx, stream, fwdSock) }()

		sendTruncatedFrames("forwarded-mux-attached")
		stopFwd()
		<-muxDone
	})

	t.Run("daemon_never_adopts_inherited_mako_sa_sock", func(t *testing.T) {
		sockDir := shortForwardSockDir(t)
		staleKr, _ := generateTestEd25519Keyring(t, "session-a-key")
		var inheritedSock string
		var symlinkSock string

		d := meshDaemonPrepared(t, "inherited-sa", nil, func(d *Daemon) {
			runDir, err := makoenv.RunDirPath(d.dir)
			if err != nil {
				t.Fatal(err)
			}
			saDir := sessionSSHAgentDir(runDir)
			if err := os.MkdirAll(saDir, 0o700); err != nil {
				t.Fatal(err)
			}
			inheritedSock = startKeyringUnixSocket(t, saDir, "sa-sessionA.sock", staleKr)
			symlinkSock = filepath.Join(sockDir, "alias-to-sa.sock")
			if err := os.Symlink(inheritedSock, symlinkSock); err != nil {
				t.Fatal(err)
			}
			t.Setenv("SSH_AUTH_SOCK", inheritedSock)
		})

		if got := d.hostSSHAuthSock(); got != "" {
			t.Fatalf("d.hostSSHAuthSock() with inherited sa-sessionA.sock = %q, want empty", got)
		}
		t.Setenv("SSH_AUTH_SOCK", symlinkSock)
		if got := d.hostSSHAuthSock(); got != "" {
			t.Fatalf("d.hostSSHAuthSock() with symlink to sa-sessionA.sock = %q, want empty", got)
		}
		t.Setenv("SSH_AUTH_SOCK", inheritedSock)

		// Sandbox filtered SSH-agent proxy must also refuse to adopt sa-sessionA.sock!
		if d.sshAgentProxy != "" {
			agSandbox, clSandbox := dialUnixAgentClient(t, d.sshAgentProxy)
			_, lerr := agSandbox.List()
			clSandbox()
			if lerr == nil {
				t.Fatal("sandbox sshAgentProxy dialed inherited sa-sessionA.sock instead of reporting no upstream")
			}
		}

		// Opening a new session must NOT adopt sa-sessionA.sock as fallbackSock or set SSH_AUTH_SOCK!
		c := dialDaemon(t, d)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		outFile := filepath.Join(t.TempDir(), "child-sock.txt")
		info, err := c.Open(ctx, &protocol.OpenSession{
			Agent:   agentspec.ShellName,
			Project: t.TempDir(),
			Args:    []string{"-c", fmt.Sprintf("printf '%%s' \"${SSH_AUTH_SOCK-__UNSET__}\" > %q; sleep 30", outFile)},
			Cols:    80,
			Rows:    24,
		})
		if err != nil {
			t.Fatalf("Open session: %v", err)
		}
		t.Cleanup(func() {
			kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer kcancel()
			_ = c.Kill(kctx, &protocol.CloseSession{SessionId: info.GetId()})
		})
		waitFor(t, "child recorded unset SSH_AUTH_SOCK", func() bool {
			raw, rerr := os.ReadFile(outFile)
			return rerr == nil && strings.TrimSpace(string(raw)) == "__UNSET__"
		})
		if proxy, ok := d.sessionSSHAgents.get(info.GetId()); ok && proxy != nil {
			t.Fatalf("unexpected sessionSSHAgentProxy %+v (fallback=%q) created from inherited sa-sessionA.sock", proxy.sockPath, proxy.fallbackSock)
		}

		// When a core metadata file records the real host fallback for sa-sessionA.sock, hostSSHAuthSock resolves back to it!
		realKr, _ := generateTestEd25519Keyring(t, "real-host")
		realHostSock := startKeyringUnixSocket(t, sockDir, "real-host.sock", realKr)
		runDir, err := d.runDir()
		if err != nil {
			t.Fatal(err)
		}
		metaPath, err := corewire.MetadataPath(runDir, "sessionA", "0123456789abcdef")
		if err != nil {
			t.Fatal(err)
		}
		if err := corewire.WriteMetadataAtomic(metaPath, corewire.Metadata{
			ProtoVersion:     corewire.ProtoVersion,
			SessionID:        "sessionA",
			RunID:            "0123456789abcdef",
			SSHAgentSock:     inheritedSock,
			SSHAgentFallback: realHostSock,
		}); err != nil {
			t.Fatal(err)
		}
		if got := d.hostSSHAuthSock(); got != realHostSock {
			t.Fatalf("d.hostSSHAuthSock() with recorded core fallback = %q, want %q", got, realHostSock)
		}
	})

	t.Run("direct_ssh_forward_dial_preserves_loopback_target_host", func(t *testing.T) {
		fakeSSH := filepath.Join(t.TempDir(), "fake-ssh")
		script := "#!/bin/sh\n" +
			"wtarget=\"\"\n" +
			"while [ $# -gt 0 ]; do\n" +
			"  if [ \"$1\" = \"-W\" ]; then\n" +
			"    wtarget=\"$2\"\n" +
			"    shift 2\n" +
			"    continue\n" +
			"  fi\n" +
			"  shift\n" +
			"done\n" +
			"printf 'W=%s\\n' \"$wtarget\"\n"
		if err := os.WriteFile(fakeSSH, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		oldBin := sshremote.SSHBinary
		sshremote.SSHBinary = fakeSSH
		t.Cleanup(func() { sshremote.SSHBinary = oldBin })

		d := meshDaemon(t, "direct-ssh-fwd")
		sshNodeID := "ssh:box"
		d.ssh.entries[sshNodeID] = &sshEntry{
			host: config.SSHHost{
				ID:   "box",
				Name: "Box",
				Host: "box.example.internal",
				User: "dev",
				Mode: config.SSHModeDirect,
			},
			nodeID:     sshNodeID,
			activeMode: sshremote.FeatureSSHDirect,
			link:       protocol.LinkUp,
		}
		d.ssh.order = []string{sshNodeID}

		c := dialDaemon(t, d)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		for _, tc := range []struct {
			reqHost  string
			reqPort  int32
			wantAddr string
		}{
			{"::1", 3000, "[::1]:3000"},
			{"[::1]", 3000, "[::1]:3000"},
			{"127.0.0.1", 3000, "127.0.0.1:3000"},
			{"", 3000, "localhost:3000"},
			{"localhost", 5173, "localhost:5173"},
		} {
			connected, stream, err := c.ForwardDial(ctx, &protocol.ForwardDial{
				NodeId: sshNodeID,
				Host:   tc.reqHost,
				Port:   tc.reqPort,
			})
			if err != nil {
				t.Fatalf("ForwardDial(host=%q, port=%d): %v", tc.reqHost, tc.reqPort, err)
			}
			if connected.GetAddr() != tc.wantAddr {
				_ = stream.Close()
				t.Fatalf("ForwardConnected.Addr for host=%q = %q, want %q", tc.reqHost, connected.GetAddr(), tc.wantAddr)
			}
			line, rerr := bufio.NewReader(stream).ReadString('\n')
			_ = stream.Close()
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				t.Fatalf("read fake ssh output for host=%q: %v", tc.reqHost, rerr)
			}
			if got := strings.TrimSpace(line); got != "W="+tc.wantAddr {
				t.Fatalf("fake ssh -W arg for host=%q = %q, want %q", tc.reqHost, got, "W="+tc.wantAddr)
			}
		}
	})
}

func FuzzParseProcNetTCP(f *testing.F) {
	f.Add("sl local_address rem_address st\n0: 0100007F:1F90 00000000:0000 0A 0 0 0 1000 0 42424\n")
	f.Add("sl local_address rem_address st\n0: 00000000000000000000000001000000:0BB8 00000000000000000000000000000000:0000 0A 0 0 0 1000 0 52525\n")
	f.Add("garbage\n0: ZZZZ:GGGG 0 0A 0 0 0 0 0 42424\n")
	inodes := map[string]int{"42424": 100, "52525": 200, "1": 300}
	f.Fuzz(func(t *testing.T, content string) {
		got := parseProcNetTCP(content, inodes)
		for _, item := range got {
			if item.port <= 0 || item.port > 65535 {
				t.Fatalf("out-of-range port %d from %q", item.port, content)
			}
		}
	})
}

func FuzzParseWindowsNetstat(f *testing.F) {
	f.Add("  Proto  Local Address          Foreign Address        State           PID\r\n  TCP    127.0.0.1:3000         0.0.0.0:0              LISTENING       333\r\n")
	f.Add("  TCP    [::1]:5173             [::]:0                 LISTENING       333\r\n")
	f.Add("  TCP    [::]:0                 [::]:0                 LISTENING       -1\r\n")
	allowed := map[int]bool{333: true, 1: true}
	f.Fuzz(func(t *testing.T, out string) {
		got := parseWindowsNetstatOutput(out, allowed)
		for _, item := range got {
			if item.port <= 0 || item.port > 65535 {
				t.Fatalf("out-of-range port %d from %q", item.port, out)
			}
			if !allowed[item.pid] {
				t.Fatalf("unexpected pid %d", item.pid)
			}
		}
		_ = parseLsofFieldOutput(out, allowed)
		_ = scanScreenListeningPorts(out)
	})
}
