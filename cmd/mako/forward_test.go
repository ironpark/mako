package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func shortCLISockDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" && len(os.TempDir()) > 40 {
		t.Setenv("TMPDIR", "/tmp")
	}
	return t.TempDir()
}

func TestParseForwardSpecAllCombinations(t *testing.T) {
	cases := []struct {
		name        string
		raw         string
		localListen bool
		wantListen  forwardEndpoint
		wantDial    forwardEndpoint
		wantErr     bool
	}{
		{
			name:        "tcp_short",
			raw:         "8080:8080",
			localListen: true,
			wantListen:  forwardEndpoint{host: "127.0.0.1", port: 8080},
			wantDial:    forwardEndpoint{host: "127.0.0.1", port: 8080},
		},
		{
			name:        "tcp_3part",
			raw:         "8080:127.0.0.1:3000",
			localListen: true,
			wantListen:  forwardEndpoint{host: "127.0.0.1", port: 8080},
			wantDial:    forwardEndpoint{host: "127.0.0.1", port: 3000},
		},
		{
			name:        "tcp_4part",
			raw:         "127.0.0.1:8080:127.0.0.1:3000",
			localListen: true,
			wantListen:  forwardEndpoint{host: "127.0.0.1", port: 8080},
			wantDial:    forwardEndpoint{host: "127.0.0.1", port: 3000},
		},
		{
			name:        "tcp_ipv6_brackets",
			raw:         "[::1]:0:[::1]:3000",
			localListen: true,
			wantListen:  forwardEndpoint{host: "::1", port: 0},
			wantDial:    forwardEndpoint{host: "::1", port: 3000},
		},
		{
			name:        "unix_to_unix_local",
			raw:         "/tmp/a.sock:/var/run/docker.sock",
			localListen: true,
			wantListen:  forwardEndpoint{unixPath: filepath.Clean("/tmp/a.sock")},
			wantDial:    forwardEndpoint{unixPath: "/var/run/docker.sock"},
		},
		{
			name:        "tcp_to_unix",
			raw:         "2375:/var/run/docker.sock",
			localListen: true,
			wantListen:  forwardEndpoint{host: "127.0.0.1", port: 2375},
			wantDial:    forwardEndpoint{unixPath: "/var/run/docker.sock"},
		},
		{
			name:        "unix_to_tcp",
			raw:         "/tmp/pg.sock:127.0.0.1:5432",
			localListen: true,
			wantListen:  forwardEndpoint{unixPath: filepath.Clean("/tmp/pg.sock")},
			wantDial:    forwardEndpoint{host: "127.0.0.1", port: 5432},
		},
		{
			name:        "remote_unix_to_local_tcp",
			raw:         "/tmp/remote.sock:127.0.0.1:9000",
			localListen: false,
			wantListen:  forwardEndpoint{unixPath: "/tmp/remote.sock"},
			wantDial:    forwardEndpoint{host: "127.0.0.1", port: 9000},
		},
		{
			name:        "invalid_empty",
			raw:         "",
			localListen: true,
			wantErr:     true,
		},
		{
			name:        "invalid_dial_port_zero",
			raw:         "8080:0",
			localListen: true,
			wantErr:     true,
		},
		{
			name:        "invalid_port_range",
			raw:         "8080:70000",
			localListen: true,
			wantErr:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && (tc.wantListen.isUnix() || tc.wantDial.isUnix()) {
				t.Skip("Unix socket path normalization check")
			}
			got, err := parseForwardSpec(tc.raw, tc.localListen)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseForwardSpec(%q) succeeded (%+v), want error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseForwardSpec(%q) error: %v", tc.raw, err)
			}
			if got.listen != tc.wantListen || got.dial != tc.wantDial {
				t.Fatalf("parseForwardSpec(%q) = (listen=%+v, dial=%+v), want (listen=%+v, dial=%+v)",
					tc.raw, got.listen, got.dial, tc.wantListen, tc.wantDial)
			}
		})
	}
}

func TestCLIForwardLocalAndRemoteTCPAndUnixEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket CLI forward test")
	}
	c, daemonSock := startTerminalTestDaemon(t)
	sockDir := shortCLISockDir(t)

	// Target remote TCP service.
	remoteTCPLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	remoteTCPSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		fmt.Fprintf(w, "remote-tcp:%s", r.URL.Path)
	})}
	go remoteTCPSrv.Serve(remoteTCPLn)
	t.Cleanup(func() { _ = remoteTCPSrv.Close() })
	remoteTCPPort := remoteTCPLn.Addr().(*net.TCPAddr).Port

	// Target remote Unix service.
	remoteUnixSvc := filepath.Join(sockDir, "svc.sock")
	remoteUnixLn, err := net.Listen("unix", remoteUnixSvc)
	if err != nil {
		t.Fatal(err)
	}
	remoteUnixSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		fmt.Fprintf(w, "remote-unix:%s", r.URL.Path)
	})}
	go remoteUnixSrv.Serve(remoteUnixLn)
	t.Cleanup(func() {
		_ = remoteUnixSrv.Close()
		_ = os.Remove(remoteUnixSvc)
	})

	// Local TCP service exposed via -R.
	localSvcLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	localSvcSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		fmt.Fprintf(w, "local-svc:%s", r.URL.Path)
	})}
	go localSvcSrv.Serve(localSvcLn)
	t.Cleanup(func() { _ = localSvcSrv.Close() })
	localSvcPort := localSvcLn.Addr().(*net.TCPAddr).Port

	localUnixBind := filepath.Join(sockDir, "l-unix.sock")
	remoteUnixBind := filepath.Join(sockDir, "r-unix.sock")

	var eventsMu sync.Mutex
	var events []forwardEvent

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()

	var stdout, stderr syncBuf
	done := make(chan error, 1)
	go func() {
		done <- runForwardCmdWithDeps(runCtx, c, "", []string{
			"--json",
			"-L", fmt.Sprintf("0:127.0.0.1:%d", remoteTCPPort),
			"-L", fmt.Sprintf("0:%s", remoteUnixSvc),
			"-L", fmt.Sprintf("%s:127.0.0.1:%d", localUnixBind, remoteTCPPort),
			"-R", fmt.Sprintf("0:127.0.0.1:%d", localSvcPort),
			"-R", fmt.Sprintf("%s:127.0.0.1:%d", remoteUnixBind, localSvcPort),
		}, forwardDeps{
			dialClient:       func(dctx context.Context) (*client.Client, error) { return client.Dial(dctx, daemonSock) },
			openBrowser:      func(string) error { t.Error("unexpected browser open"); return nil },
			reconnectBackoff: 25 * time.Millisecond,
			onEvent: func(ev forwardEvent) {
				eventsMu.Lock()
				events = append(events, ev)
				eventsMu.Unlock()
			},
		}, &stdout, &stderr)
	}()

	waitCondition(t, 8*time.Second, "all 5 forward listeners ready", func() bool {
		eventsMu.Lock()
		defer eventsMu.Unlock()
		ready := 0
		for _, ev := range events {
			if ev.Status == "listening" {
				ready++
			}
		}
		return ready == 5
	})

	eventsMu.Lock()
	snapshot := append([]forwardEvent(nil), events...)
	eventsMu.Unlock()

	var lTCPPort, lTCPToUnixPort, rTCPPort int
	for _, ev := range snapshot {
		switch {
		case ev.Direction == "local" && ev.LocalPort > 0 && ev.RemotePort == remoteTCPPort:
			lTCPPort = ev.LocalPort
		case ev.Direction == "local" && ev.LocalPort > 0 && ev.RemoteUnix == remoteUnixSvc:
			lTCPToUnixPort = ev.LocalPort
		case ev.Direction == "remote" && ev.RemotePort > 0:
			rTCPPort = ev.RemotePort
		}
	}
	if lTCPPort == 0 || lTCPToUnixPort == 0 || rTCPPort == 0 {
		t.Fatalf("missing bound ports in events: %+v", snapshot)
	}

	// Verify -L TCP -> TCP
	if body := mustHTTPGetAddr(t, "tcp", fmt.Sprintf("127.0.0.1:%d", lTCPPort), "/l-tcp"); body != "remote-tcp:/l-tcp" {
		t.Fatalf("-L TCP->TCP got %q", body)
	}
	// Verify -L TCP -> Unix
	if body := mustHTTPGetAddr(t, "tcp", fmt.Sprintf("127.0.0.1:%d", lTCPToUnixPort), "/l-tcp-unix"); body != "remote-unix:/l-tcp-unix" {
		t.Fatalf("-L TCP->Unix got %q", body)
	}
	// Verify -L Unix -> TCP
	if body := mustHTTPGetAddr(t, "unix", localUnixBind, "/l-unix-tcp"); body != "remote-tcp:/l-unix-tcp" {
		t.Fatalf("-L Unix->TCP got %q", body)
	}
	// Verify -R TCP -> TCP
	if body := mustHTTPGetAddr(t, "tcp", fmt.Sprintf("127.0.0.1:%d", rTCPPort), "/r-tcp"); body != "local-svc:/r-tcp" {
		t.Fatalf("-R TCP->TCP got %q", body)
	}
	// Verify -R Unix -> TCP
	if body := mustHTTPGetAddr(t, "unix", remoteUnixBind, "/r-unix-tcp"); body != "local-svc:/r-unix-tcp" {
		t.Fatalf("-R Unix->TCP got %q", body)
	}

	// Stop forward command and verify both local and remote Unix sockets are unlinked cleanly!
	cancelRun()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("forward exited with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for forward shutdown")
	}

	waitCondition(t, 5*time.Second, "local and remote Unix sockets unlinked", func() bool {
		_, err1 := os.Lstat(localUnixBind)
		_, err2 := os.Lstat(remoteUnixBind)
		return os.IsNotExist(err1) && os.IsNotExist(err2)
	})
}

func TestCLIForwardAutoReconnectAfterStreamInterruption(t *testing.T) {
	c, daemonSock := startTerminalTestDaemon(t)

	localSvcLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	localSvcSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		fmt.Fprintf(w, "reconnect-ok:%s", r.URL.Path)
	})}
	go localSvcSrv.Serve(localSvcLn)
	t.Cleanup(func() { _ = localSvcSrv.Close() })
	localSvcPort := localSvcLn.Addr().(*net.TCPAddr).Port

	var mu sync.Mutex
	var listeningPorts []int
	reconnectingSeen := false

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()

	var stdout, stderr syncBuf
	done := make(chan error, 1)
	go func() {
		done <- runForwardCmdWithDeps(runCtx, c, "", []string{
			"-R", fmt.Sprintf("0:127.0.0.1:%d", localSvcPort),
		}, forwardDeps{
			dialClient:       func(dctx context.Context) (*client.Client, error) { return client.Dial(dctx, daemonSock) },
			openBrowser:      func(string) error { return nil },
			reconnectBackoff: 20 * time.Millisecond,
			onEvent: func(ev forwardEvent) {
				mu.Lock()
				defer mu.Unlock()
				if ev.Status == "listening" && ev.RemotePort > 0 {
					listeningPorts = append(listeningPorts, ev.RemotePort)
				}
				if ev.Status == "reconnecting" {
					reconnectingSeen = true
				}
			},
		}, &stdout, &stderr)
	}()

	waitCondition(t, 5*time.Second, "initial -R listening", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(listeningPorts) >= 1
	})
	mu.Lock()
	firstPort := listeningPorts[0]
	mu.Unlock()

	if body := mustHTTPGetAddr(t, "tcp", fmt.Sprintf("127.0.0.1:%d", firstPort), "/before"); body != "reconnect-ok:/before" {
		t.Fatalf("before interruption got %q", body)
	}

	// Simulate stream interruption by closing the initial client!
	_ = c.Close()

	waitCondition(t, 8*time.Second, "reconnected -R listener", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return reconnectingSeen && len(listeningPorts) >= 2
	})
	mu.Lock()
	secondPort := listeningPorts[len(listeningPorts)-1]
	mu.Unlock()

	if body := mustHTTPGetAddr(t, "tcp", fmt.Sprintf("127.0.0.1:%d", secondPort), "/after"); body != "reconnect-ok:/after" {
		t.Fatalf("after reconnect got %q", body)
	}

	cancelRun()
	if err := <-done; err != nil {
		t.Fatalf("forward exit: %v", err)
	}
}

func TestCLIForwardAutoDetectAndBrowserOpenHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell session test")
	}
	c, daemonSock := startTerminalTestDaemon(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Start a real HTTP server on loopback and print its localhost URL inside the session terminal.
	srvLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		fmt.Fprintf(w, "auto-detected:%s", r.URL.Path)
	})}
	go srv.Serve(srvLn)
	t.Cleanup(func() { _ = srv.Close() })
	srvPort := srvLn.Addr().(*net.TCPAddr).Port

	info, err := c.Open(ctx, &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: t.TempDir(),
		Args:    []string{"-c", fmt.Sprintf("printf 'Dev server ready at http://localhost:%d\\n'; sleep 30", srvPort)},
		Cols:    80,
		Rows:    20,
	})
	if err != nil {
		t.Fatalf("Open session: %v", err)
	}
	sid := info.GetId()
	t.Cleanup(func() {
		kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer kcancel()
		_ = c.Kill(kctx, &protocol.CloseSession{SessionId: sid})
	})

	waitForCaptureContains(t, ctx, c, sid, fmt.Sprintf("http://localhost:%d", srvPort))

	var (
		openedMu  sync.Mutex
		openedURL string
		readyEv   forwardEvent
		hasReady  bool
	)

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var stdout, stderr syncBuf
	done := make(chan error, 1)
	go func() {
		done <- runForwardCmdWithDeps(runCtx, c, "", []string{
			"--auto", "--open", "--json", sid,
		}, forwardDeps{
			dialClient: func(dctx context.Context) (*client.Client, error) { return client.Dial(dctx, daemonSock) },
			openBrowser: func(u string) error {
				openedMu.Lock()
				openedURL = u
				openedMu.Unlock()
				return nil
			},
			onEvent: func(ev forwardEvent) {
				openedMu.Lock()
				if ev.Status == "listening" {
					readyEv = ev
					hasReady = true
				}
				openedMu.Unlock()
			},
		}, &stdout, &stderr)
	}()

	waitCondition(t, 8*time.Second, "auto forward ready and browser hook called", func() bool {
		openedMu.Lock()
		defer openedMu.Unlock()
		return hasReady && openedURL != ""
	})

	openedMu.Lock()
	gotURL := openedURL
	gotEv := readyEv
	openedMu.Unlock()

	wantURL := fmt.Sprintf("http://127.0.0.1:%d", gotEv.LocalPort)
	if gotURL != wantURL {
		t.Fatalf("openedURL = %q, want %q", gotURL, wantURL)
	}
	if gotEv.RemotePort != srvPort {
		t.Fatalf("detected RemotePort = %d, want %d", gotEv.RemotePort, srvPort)
	}
	if body := mustHTTPGetAddr(t, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(gotEv.LocalPort)), "/app"); body != "auto-detected:/app" {
		t.Fatalf("HTTP through auto-forwarded port got %q", body)
	}

	// Verify --json stdout parses cleanly as a forwardEvent JSON line.
	var parsedJSON forwardEvent
	firstLine, _, _ := strings.Cut(strings.TrimSpace(stdout.String()), "\n")
	if err := json.Unmarshal([]byte(firstLine), &parsedJSON); err != nil {
		t.Fatalf("unmarshal --json output %q: %v", firstLine, err)
	}
	if parsedJSON.URL != wantURL || parsedJSON.SessionID != sid {
		t.Fatalf("parsed JSON event = %+v", parsedJSON)
	}

	cancelRun()
	if err := <-done; err != nil {
		t.Fatalf("auto forward exit: %v", err)
	}
}

func TestCLIForwardSSHAgentLiveAttachReconnectAndRevert(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix SSH_AUTH_SOCK CLI test")
	}
	t.Setenv("SSH_AUTH_SOCK", "")
	_ = os.Unsetenv("SSH_AUTH_SOCK")

	c, daemonSock := startTerminalTestDaemon(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	// Start a live shell session BEFORE forwarding any SSH agent.
	sockOutFile := filepath.Join(t.TempDir(), "live-sock.txt")
	info, err := c.Open(ctx, &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: t.TempDir(),
		Args:    []string{"-c", fmt.Sprintf("printf '%%s' \"$SSH_AUTH_SOCK\" > %q; sleep 30", sockOutFile)},
		Cols:    80,
		Rows:    20,
	})
	if err != nil {
		t.Fatalf("Open session: %v", err)
	}
	sid := info.GetId()
	t.Cleanup(func() {
		kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer kcancel()
		_ = c.Kill(kctx, &protocol.CloseSession{SessionId: sid})
	})

	var remoteSessionSock string
	waitCondition(t, 5*time.Second, "session wrote SSH_AUTH_SOCK", func() bool {
		b, rerr := os.ReadFile(sockOutFile)
		if rerr != nil || len(b) == 0 {
			return false
		}
		remoteSessionSock = strings.TrimSpace(string(b))
		return remoteSessionSock != ""
	})

	// Create local in-memory keyring with an Ed25519 key.
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	kr := agent.NewKeyring()
	if err := kr.Add(agent.AddedKey{PrivateKey: priv, Comment: "cli-forwarded-ed25519"}); err != nil {
		t.Fatal(err)
	}

	sockDir := shortCLISockDir(t)
	localAgentSock := filepath.Join(sockDir, "local-agent.sock")
	agLn, err := net.Listen("unix", localAgentSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = agLn.Close()
		_ = os.Remove(localAgentSock)
	})
	go func() {
		for {
			conn, aerr := agLn.Accept()
			if aerr != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
				_ = agent.ServeAgent(kr, nc)
			}(conn)
		}
	}()

	var (
		evMu          sync.Mutex
		attachedCount int
	)
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var stdout, stderr syncBuf
	done := make(chan error, 1)
	go func() {
		done <- runForwardCmdWithDeps(runCtx, c, "", []string{
			"ssh-agent", "--json", sid,
		}, forwardDeps{
			dialClient:       func(dctx context.Context) (*client.Client, error) { return client.Dial(dctx, daemonSock) },
			sshAuthSock:      localAgentSock,
			reconnectBackoff: 20 * time.Millisecond,
			onEvent: func(ev forwardEvent) {
				evMu.Lock()
				if ev.Status == "attached" {
					attachedCount++
				}
				evMu.Unlock()
			},
		}, &stdout, &stderr)
	}()

	waitCondition(t, 5*time.Second, "mako forward ssh-agent attached", func() bool {
		evMu.Lock()
		defer evMu.Unlock()
		return attachedCount >= 1
	})

	// Connect to the session's live SSH_AUTH_SOCK and verify List + Sign!
	verifySessionAgentSign := func() {
		t.Helper()
		conn, derr := net.DialTimeout("unix", remoteSessionSock, 3*time.Second)
		if derr != nil {
			t.Fatalf("dial remoteSessionSock: %v", derr)
		}
		defer conn.Close()
		agClient := agent.NewClient(conn)
		keys, lerr := agClient.List()
		if lerr != nil || len(keys) != 1 || keys[0].Comment != "cli-forwarded-ed25519" {
			t.Fatalf("session List() = (%v, %v), want cli-forwarded-ed25519", keys, lerr)
		}
		msg := []byte("live-session-git-push-challenge")
		sig, serr := agClient.Sign(signer.PublicKey(), msg)
		if serr != nil {
			t.Fatalf("session Sign() error: %v", serr)
		}
		if verr := signer.PublicKey().Verify(msg, sig); verr != nil {
			t.Fatalf("signature verify error: %v", verr)
		}
	}
	verifySessionAgentSign()

	// Drop initial client connection to test automatic ssh-agent reconnect!
	_ = c.Close()
	waitCondition(t, 8*time.Second, "mako forward ssh-agent reattached", func() bool {
		evMu.Lock()
		defer evMu.Unlock()
		return attachedCount >= 2
	})
	verifySessionAgentSign()

	// Stop mako forward ssh-agent and verify clean revert to 0 keys!
	cancelRun()
	if err := <-done; err != nil {
		t.Fatalf("forward ssh-agent exit: %v", err)
	}

	waitCondition(t, 5*time.Second, "session SSH_AUTH_SOCK reverted to 0 keys", func() bool {
		conn, derr := net.DialTimeout("unix", remoteSessionSock, 2*time.Second)
		if derr != nil {
			return false
		}
		defer conn.Close()
		keys, lerr := agent.NewClient(conn).List()
		return lerr == nil && len(keys) == 0
	})
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func waitCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func mustHTTPGetAddr(t *testing.T, network, addr, path string) string {
	t.Helper()
	conn, err := net.DialTimeout(network, addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial %s %s: %v", network, addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: localhost\r\n\r\n", path); err != nil {
		t.Fatalf("write GET %s: %v", path, err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read HTTP response from %s %s: %v", network, addr, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(body)
}
