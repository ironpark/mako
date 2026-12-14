package daemon

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func shortForwardSockDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" && len(os.TempDir()) > 40 {
		t.Setenv("TMPDIR", "/tmp")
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
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()
	defer stream.Close()
	for {
		reqID, reqPayload, err := protocol.ReadSSHAgentMuxFrame(stream, protocol.MaxSSHAgentFrameSize)
		if err != nil {
			return err
		}
		if reqID == 0 {
			continue
		}
		rep, rerr := roundTripUnixSSHAgent(ctx, localSock, reqPayload)
		if rerr != nil || len(rep) == 0 {
			rep = []byte{protocol.SSHAgentMsgFailure}
		}
		if werr := protocol.WriteSSHAgentMuxFrame(stream, reqID, rep, protocol.MaxSSHAgentFrameSize); werr != nil {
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
		// TCP ForwardDial
		_, stream, err := c.ForwardDial(ctx, &protocol.ForwardDial{
			NodeId: targetNode,
			Host:   "127.0.0.1",
			Port:   int32(tcpPort),
		})
		if err != nil {
			t.Fatalf("ForwardDial TCP (node=%q): %v", targetNode, err)
		}
		fmt.Fprintf(stream, "GET /ping HTTP/1.1\r\nHost: localhost\r\n\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(stream), nil)
		if err != nil {
			stream.Close()
			t.Fatalf("read TCP response (node=%q): %v", targetNode, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		stream.Close()
		if string(body) != "tcp-ok:/ping" {
			t.Fatalf("TCP body (node=%q) = %q, want %q", targetNode, string(body), "tcp-ok:/ping")
		}

		// Unix socket ForwardDial
		connected, uStream, err := c.ForwardDial(ctx, &protocol.ForwardDial{
			NodeId:   targetNode,
			UnixPath: unixTarget,
		})
		if err != nil {
			t.Fatalf("ForwardDial Unix (node=%q): %v", targetNode, err)
		}
		if connected.GetUnixPath() != unixTarget {
			uStream.Close()
			t.Fatalf("connected.UnixPath = %q, want %q", connected.GetUnixPath(), unixTarget)
		}
		fmt.Fprintf(uStream, "GET /containers/json HTTP/1.1\r\nHost: docker\r\n\r\n")
		uResp, err := http.ReadResponse(bufio.NewReader(uStream), nil)
		if err != nil {
			uStream.Close()
			t.Fatalf("read Unix response (node=%q): %v", targetNode, err)
		}
		uBody, _ := io.ReadAll(uResp.Body)
		uResp.Body.Close()
		uStream.Close()
		if string(uBody) != "unix-ok:/containers/json" {
			t.Fatalf("Unix body (node=%q) = %q, want %q", targetNode, string(uBody), "unix-ok:/containers/json")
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

	// 1. Remote TCP listener on node b (ephemeral port 0) + end-to-end splice + abrupt stream close cleanup.
	rfTCP, err := c.OpenRemoteForwardListen(ctx, &protocol.RemoteForwardListen{
		NodeId:   b.config().NodeID,
		BindHost: "127.0.0.1",
		BindPort: 0,
	})
	if err != nil {
		t.Fatalf("OpenRemoteForwardListen TCP: %v", err)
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

	// 2. Remote Unix socket listener on node b (0600 permissions) + end-to-end splice + orphan unlink on abrupt close.
	sockDir := shortForwardSockDir(t)
	remoteUnixPath := filepath.Join(sockDir, "remote-fwd.sock")
	rfUnix, err := c.OpenRemoteForwardListen(ctx, &protocol.RemoteForwardListen{
		NodeId:   b.config().NodeID,
		UnixPath: remoteUnixPath,
	})
	if err != nil {
		t.Fatalf("OpenRemoteForwardListen Unix: %v", err)
	}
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

	// Abruptly drop the control stream while leaving an unclaimed connection queued,
	// verifying both the pending connection and the Unix socket file are cleaned up!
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

func TestForwardPortParsersAndDetectSessionPorts(t *testing.T) {
	// 1. Pure parser unit tests covering Linux /proc/net/tcp{,6}, macOS lsof, Windows netstat, and screen regex.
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
		"  TCP    127.0.0.1:1111         0.0.0.0:0              LISTENING       444\r\n"
	gotNetstat := parseWindowsNetstatOutput(netstatOut, map[int]bool{333: true})
	if len(gotNetstat) != 1 || gotNetstat[0].port != 4321 || gotNetstat[0].pid != 333 {
		t.Fatalf("parseWindowsNetstatOutput = %+v", gotNetstat)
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

	// Pick a free port? Even better: have python3 or go test helper bind 127.0.0.1:0 and print the URL!
	// Let's also start a loopback listener in-process and echo its URL in a shell session to test screen detection,
	// AND if python3 is present, bind a child socket inside the session to test OS PID port discovery!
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

	// Set host SSH_AUTH_SOCK on peer node b before launching a live session there,
	// while accessing node b remotely through node a over P2P!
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

	// Launch a long-running shell session on remote node b that prints its live $SSH_AUTH_SOCK.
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

	assertActiveKey := func(wantSigner ssh.Signer, phase string) {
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
		payload := []byte("mako-dynamic-ssh-agent-sign-check-" + phase)
		sig, serr := ag.Sign(wantSigner.PublicKey(), payload)
		if serr != nil {
			t.Fatalf("%s: Sign() failed: %v", phase, serr)
		}
		if verr := wantSigner.PublicKey().Verify(payload, sig); verr != nil {
			t.Fatalf("%s: Verify() failed: %v", phase, verr)
		}
	}

	// Phase 1: Before attaching ForwardSSHAgent, the live session uses its original host SSH_AUTH_SOCK.
	assertActiveKey(hostSigner, "before-attach")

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

	// Without restarting the shell or changing $SSH_AUTH_SOCK, the session immediately uses forwardedKR!
	assertActiveKey(forwardedSigner, "during-attach")

	// Phase 3: Stop ForwardSSHAgent and verify atomic clean revert back to hostSigner!
	stopFwd()
	<-muxDone
	waitFor(t, "dynamic SSH-agent proxy reverted after detach", func() bool {
		ag, closeAg := dialUnixAgentClient(t, sessionSock)
		defer closeAg()
		keys, lerr := ag.List()
		return lerr == nil && len(keys) == 1 && bytes.Equal(keys[0].Blob, hostSigner.PublicKey().Marshal())
	})
	assertActiveKey(hostSigner, "after-revert")

	// Phase 4: Also verify a session started with NO host SSH_AUTH_SOCK returns 0 keys cleanly before/after attach!
	t.Setenv("SSH_AUTH_SOCK", "")
	_ = os.Unsetenv("SSH_AUTH_SOCK")
	envFile2 := filepath.Join(t.TempDir(), "ssh-sock-empty.txt")
	info2, err := c.Open(ctx, &protocol.OpenSession{
		NodeId:  b.config().NodeID,
		Agent:   agentspec.ShellName,
		Project: t.TempDir(),
		Args:    []string{"-c", fmt.Sprintf("printf '%%s' \"$SSH_AUTH_SOCK\" > %q; sleep 30", envFile2)},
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
	var sessionSock2 string
	waitFor(t, "second session exported dynamic SSH_AUTH_SOCK", func() bool {
		raw, rerr := os.ReadFile(envFile2)
		if rerr != nil || len(raw) == 0 {
			return false
		}
		sessionSock2 = strings.TrimSpace(string(raw))
		return sessionSock2 != ""
	})

	agEmpty, closeEmpty := dialUnixAgentClient(t, sessionSock2)
	emptyKeys, err := agEmpty.List()
	closeEmpty()
	if err != nil || len(emptyKeys) != 0 {
		t.Fatalf("empty fallback List() = (%v, %v), want 0 keys without error", emptyKeys, err)
	}

	fwdCtx2, stopFwd2 := context.WithCancel(ctx)
	_, stream2, err := c.ForwardSSHAgent(fwdCtx2, &protocol.ForwardSSHAgent{
		NodeId:    b.config().NodeID,
		SessionId: info2.GetId(),
	})
	if err != nil {
		stopFwd2()
		t.Fatalf("ForwardSSHAgent session 2: %v", err)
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

var _ = client.Client{}
var _ = transport.Stream{}
