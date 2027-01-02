package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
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
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

var cliTestValidSSHSIGPayload = []byte("SSHSIG\x00\x00\x00\x03git\x00\x00\x00\x00\x00\x00\x00\x06sha512\x00\x00\x00\x04hash")

func shortCLISockDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		if dir, err := os.MkdirTemp("/tmp", "mf-*"); err == nil {
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			return dir
		}
	}
	return t.TempDir()
}

func TestPortalForwardScope(t *testing.T) {
	args := []string{"-L", "0:3000", "--portal", "alice", "buildbox"}
	if _, err := parseForwardMainArgs(args, "", io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{
		{"-L", "0:/tmp/app.sock"}, {"-L", "0:example.org:80"},
		{"-L", "0.0.0.0:8080:127.0.0.1:3000"}, {"--auto"},
		{"-L", "0:80", "-L", "0:81"}, {"-L", "0:80", "-R", "0:81"},
		{"-L", "0:80", "--json"}, {"-L", "0:80", "--portal", "bob"},
	} {
		if _, err := parseForwardMainArgs(append([]string{"--portal", "alice"}, bad...), "", io.Discard); err == nil {
			t.Errorf("unexpectedly accepted %v", bad)
		}
	}
}

func TestParseForwardSpecAllCombinations(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		raw         string
		localListen bool
		wantListen  forwardEndpoint
		wantDial    forwardEndpoint
		wantErr     bool
	}{
		{
			name:        "tcp_single_port",
			raw:         "8080",
			localListen: true,
			wantListen:  forwardEndpoint{host: "127.0.0.1", port: 8080},
			wantDial:    forwardEndpoint{host: "", port: 8080},
		},
		{
			name:        "tcp_short",
			raw:         "8080:8080",
			localListen: true,
			wantListen:  forwardEndpoint{host: "127.0.0.1", port: 8080},
			wantDial:    forwardEndpoint{host: "", port: 8080},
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
			name:        "remote_home_unix",
			raw:         "2375:~/docker.sock",
			localListen: true,
			wantListen:  forwardEndpoint{host: "127.0.0.1", port: 2375},
			wantDial:    forwardEndpoint{unixPath: "~/docker.sock"},
		},
		{
			name:        "invalid_non_loopback_remote_target",
			raw:         "8080:10.0.0.5:80",
			localListen: true,
			wantErr:     true,
		},
		{
			name:        "invalid_non_loopback_remote_bind",
			raw:         "10.0.0.5:8080:127.0.0.1:80",
			localListen: false,
			wantErr:     true,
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

	if body := mustHTTPGetAddr(t, "tcp", fmt.Sprintf("127.0.0.1:%d", lTCPPort), "/l-tcp"); body != "remote-tcp:/l-tcp" {
		t.Fatalf("-L TCP->TCP got %q", body)
	}
	if body := mustHTTPGetAddr(t, "tcp", fmt.Sprintf("127.0.0.1:%d", lTCPToUnixPort), "/l-tcp-unix"); body != "remote-unix:/l-tcp-unix" {
		t.Fatalf("-L TCP->Unix got %q", body)
	}
	if body := mustHTTPGetAddr(t, "unix", localUnixBind, "/l-unix-tcp"); body != "remote-tcp:/l-unix-tcp" {
		t.Fatalf("-L Unix->TCP got %q", body)
	}
	if body := mustHTTPGetAddr(t, "tcp", fmt.Sprintf("127.0.0.1:%d", rTCPPort), "/r-tcp"); body != "local-svc:/r-tcp" {
		t.Fatalf("-R TCP->TCP got %q", body)
	}
	if body := mustHTTPGetAddr(t, "unix", remoteUnixBind, "/r-unix-tcp"); body != "local-svc:/r-unix-tcp" {
		t.Fatalf("-R Unix->TCP got %q", body)
	}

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

func TestCLIForwardMultiRemoteNoReconnectPingPongAndHealthyLocalPreserved(t *testing.T) {
	c, daemonSock := startTerminalTestDaemon(t)

	// Start an interactive echo server for -L so we can hold a long-lived TCP stream open across -R disruptions!
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			conn, aerr := echoLn.Accept()
			if aerr != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
				_, _ = io.Copy(nc, nc)
			}(conn)
		}
	}()
	echoPort := echoLn.Addr().(*net.TCPAddr).Port

	localHTTP, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		fmt.Fprintf(w, "multi-r:%s", r.URL.Path)
	})}
	go httpSrv.Serve(localHTTP)
	t.Cleanup(func() { _ = httpSrv.Close() })
	localHTTPPort := localHTTP.Addr().(*net.TCPAddr).Port

	var (
		dialCalls atomic.Int32
		evMu      sync.Mutex
		lPort     int
		rPorts    []int
	)

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()

	var stdout, stderr syncBuf
	done := make(chan error, 1)
	go func() {
		done <- runForwardCmdWithDeps(runCtx, c, "", []string{
			"-L", fmt.Sprintf("0:%d", echoPort),
			"-R", fmt.Sprintf("0:%d", localHTTPPort),
			"-R", fmt.Sprintf("0:%d", localHTTPPort),
		}, forwardDeps{
			dialClient: func(dctx context.Context) (*client.Client, error) {
				dialCalls.Add(1)
				return client.Dial(dctx, daemonSock)
			},
			reconnectBackoff: 25 * time.Millisecond,
			onEvent: func(ev forwardEvent) {
				evMu.Lock()
				defer evMu.Unlock()
				if ev.Status == "listening" {
					if ev.Direction == "local" && ev.LocalPort > 0 {
						lPort = ev.LocalPort
					} else if ev.Direction == "remote" && ev.RemotePort > 0 {
						rPorts = append(rPorts, ev.RemotePort)
					}
				}
			},
		}, &stdout, &stderr)
	}()

	waitCondition(t, 6*time.Second, "1 -L and 2 -R listeners ready", func() bool {
		evMu.Lock()
		defer evMu.Unlock()
		return lPort > 0 && len(rPorts) == 2
	})

	// Open a long-lived -L TCP stream and verify it works before and after!
	evMu.Lock()
	activeLPort := lPort
	evMu.Unlock()
	liveConn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(activeLPort)), 3*time.Second)
	if err != nil {
		t.Fatalf("dial -L port: %v", err)
	}
	defer liveConn.Close()

	assertLiveEcho := func(payload string) {
		t.Helper()
		_ = liveConn.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := liveConn.Write([]byte(payload)); err != nil {
			t.Fatalf("live -L write(%q): %v", payload, err)
		}
		buf := make([]byte, len(payload))
		if _, err := io.ReadFull(liveConn, buf); err != nil || string(buf) != payload {
			t.Fatalf("live -L read = %q (%v), want %q", buf, err, payload)
		}
	}
	assertLiveEcho("stream- stays-open-1")

	// Close the shared initial client once: both -R supervisors see EOF simultaneously,
	// and MUST coalesce into AT MOST ONE reconnect call (no ping-pong!).
	_ = liveConn.Close()
	_ = c.Close()

	waitCondition(t, 8*time.Second, "both -R listeners reconnected", func() bool {
		evMu.Lock()
		defer evMu.Unlock()
		return len(rPorts) >= 4
	})

	// Sleep briefly to ensure no background ping-pong loop continues dialing!
	time.Sleep(150 * time.Millisecond)
	if got := dialCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 reconnect dial for 2 -R streams, got %d (ping-pong detected!)", got)
	}

	// Both reconnected -R ports AND the -L listener must work on the single new client!
	evMu.Lock()
	rA := rPorts[len(rPorts)-2]
	rB := rPorts[len(rPorts)-1]
	evMu.Unlock()
	if body := mustHTTPGetAddr(t, "tcp", fmt.Sprintf("127.0.0.1:%d", rA), "/a"); body != "multi-r:/a" {
		t.Fatalf("reconnected -R A got %q", body)
	}
	if body := mustHTTPGetAddr(t, "tcp", fmt.Sprintf("127.0.0.1:%d", rB), "/b"); body != "multi-r:/b" {
		t.Fatalf("reconnected -R B got %q", body)
	}

	liveConn2, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(activeLPort)), 3*time.Second)
	if err != nil {
		t.Fatalf("dial -L after reconnect: %v", err)
	}
	defer liveConn2.Close()
	_ = liveConn2.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = liveConn2.Write([]byte("after-single-reconnect"))
	buf2 := make([]byte, len("after-single-reconnect"))
	if _, err := io.ReadFull(liveConn2, buf2); err != nil || string(buf2) != "after-single-reconnect" {
		t.Fatalf("-L after reconnect = %q (%v)", buf2, err)
	}

	cancelRun()
	if err := <-done; err != nil {
		t.Fatalf("forward exit: %v", err)
	}
}

func TestCLIForwardIPv6OnlyUpstreamAndLocalSelfLoopPrevention(t *testing.T) {
	c, daemonSock := startTerminalTestDaemon(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	// 1. Explicit identical local self-loop specs (-L and -R) must be refused immediately!
	for _, badArgs := range [][]string{
		{"-L", "18451:18451"},
		{"-L", "18451:127.0.0.1:18451"},
		{"-L", "[::1]:18451:[::1]:18451"},
		{"-R", "18451:18451"},
	} {
		var out, errBuf syncBuf
		err := runForwardCmdWithDeps(ctx, c, "", badArgs, forwardDeps{}, &out, &errBuf)
		if err == nil || !strings.Contains(err.Error(), "self-loop") {
			t.Fatalf("expected self-loop refusal for %v, got %v", badArgs, err)
		}
	}

	// 2. Targeting an unused port with -port on local node binds a distinct ephemeral port (never self-loops!).
	probeUnused, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unusedPort := probeUnused.Addr().(*net.TCPAddr).Port
	_ = probeUnused.Close()

	unusedCtx, cancelUnused := context.WithCancel(ctx)
	var unusedEvMu sync.Mutex
	var unusedLocalPort int
	var dialErrSeen bool
	unusedDone := make(chan error, 1)
	go func() {
		var out, errBuf syncBuf
		unusedDone <- runForwardCmdWithDeps(unusedCtx, c, "", []string{
			"--no-reconnect", "-port", strconv.Itoa(unusedPort),
		}, forwardDeps{
			dialClient: func(dctx context.Context) (*client.Client, error) { return client.Dial(dctx, daemonSock) },
			onEvent: func(ev forwardEvent) {
				unusedEvMu.Lock()
				if ev.Status == "listening" {
					unusedLocalPort = ev.LocalPort
				}
				if ev.Status == "dial_error" {
					dialErrSeen = true
				}
				unusedEvMu.Unlock()
			},
		}, &out, &errBuf)
	}()

	waitCondition(t, 5*time.Second, "unused -port forward listening on distinct ephemeral port", func() bool {
		unusedEvMu.Lock()
		defer unusedEvMu.Unlock()
		return unusedLocalPort > 0
	})
	unusedEvMu.Lock()
	gotUnusedLocal := unusedLocalPort
	unusedEvMu.Unlock()
	if gotUnusedLocal == unusedPort {
		cancelUnused()
		<-unusedDone
		t.Fatalf("local -port %d bound identical port %d (self-loop hazard!)", unusedPort, gotUnusedLocal)
	}

	// Dialing gotUnusedLocal must fail cleanly (and emit dial_error) without self-looping!
	testConn, derr := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(gotUnusedLocal)), 2*time.Second)
	if derr == nil {
		_ = testConn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, _ = io.ReadAll(testConn)
		_ = testConn.Close()
	}
	waitCondition(t, 5*time.Second, "dial_error emitted for unused upstream port", func() bool {
		unusedEvMu.Lock()
		defer unusedEvMu.Unlock()
		return dialErrSeen
	})
	cancelUnused()
	<-unusedDone

	// 3. Start an IPv6-ONLY [::1]:0 HTTP server (simulating Vite/Node on macOS where 127.0.0.1:<port> is closed!).
	v6Ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable on this runner: %v", err)
	}
	v6Srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		fmt.Fprintf(w, "ipv6-only:%s", r.URL.Path)
	})}
	go v6Srv.Serve(v6Ln)
	t.Cleanup(func() { _ = v6Srv.Close() })
	v6Port := v6Ln.Addr().(*net.TCPAddr).Port

	// Verify -port <v6Port> AND -L 0:<v6Port> both reach [::1]:<v6Port> via dialLoopback fallback!
	v6Ctx, cancelV6 := context.WithCancel(ctx)
	defer cancelV6()
	var v6Mu sync.Mutex
	var autoLocalPort, explicitLocalPort int
	v6Done := make(chan error, 1)
	go func() {
		var out, errBuf syncBuf
		v6Done <- runForwardCmdWithDeps(v6Ctx, c, "", []string{
			"-L", fmt.Sprintf("0:%d", v6Port),
		}, forwardDeps{
			dialClient: func(dctx context.Context) (*client.Client, error) { return client.Dial(dctx, daemonSock) },
			onEvent: func(ev forwardEvent) {
				v6Mu.Lock()
				if ev.Status == "listening" && ev.Direction == "local" {
					explicitLocalPort = ev.LocalPort
				}
				v6Mu.Unlock()
			},
		}, &out, &errBuf)
	}()
	waitCondition(t, 5*time.Second, "-L 0:<v6Port> listening", func() bool {
		v6Mu.Lock()
		defer v6Mu.Unlock()
		return explicitLocalPort > 0
	})
	v6Mu.Lock()
	lV6 := explicitLocalPort
	v6Mu.Unlock()
	if body := mustHTTPGetAddr(t, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(lV6)), "/vite"); body != "ipv6-only:/vite" {
		t.Fatalf("-L 0:<v6Port> against [::1]-only server got %q, want ipv6-only:/vite", body)
	}
	cancelV6()
	if err := <-v6Done; err != nil {
		t.Fatalf("-L v6 forward exit: %v", err)
	}

	// Also verify -port <v6Port> (and --auto with [::1] URL on screen on POSIX)!
	portCtx, cancelPort := context.WithCancel(ctx)
	defer cancelPort()
	portDone := make(chan error, 1)
	go func() {
		var out, errBuf syncBuf
		portDone <- runForwardCmdWithDeps(portCtx, c, "", []string{
			"-port", strconv.Itoa(v6Port),
		}, forwardDeps{
			dialClient: func(dctx context.Context) (*client.Client, error) { return client.Dial(dctx, daemonSock) },
			onEvent: func(ev forwardEvent) {
				v6Mu.Lock()
				if ev.Status == "listening" && ev.Direction == "auto" {
					autoLocalPort = ev.LocalPort
				}
				v6Mu.Unlock()
			},
		}, &out, &errBuf)
	}()
	waitCondition(t, 5*time.Second, "-port <v6Port> listening", func() bool {
		v6Mu.Lock()
		defer v6Mu.Unlock()
		return autoLocalPort > 0
	})
	v6Mu.Lock()
	aV6 := autoLocalPort
	v6Mu.Unlock()
	if aV6 == v6Port {
		t.Fatalf("local -port %d bound identical port %d, would self-loop against [::1]:%d!", v6Port, aV6, v6Port)
	}
	if body := mustHTTPGetAddr(t, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(aV6)), "/auto-v6"); body != "ipv6-only:/auto-v6" {
		t.Fatalf("-port <v6Port> against [::1]-only server got %q, want ipv6-only:/auto-v6", body)
	}
	cancelPort()
	if err := <-portDone; err != nil {
		t.Fatalf("-port v6 forward exit: %v", err)
	}

	if runtime.GOOS != "windows" {
		info, err := c.Open(ctx, &protocol.OpenSession{
			Agent:   agentspec.ShellName,
			Project: t.TempDir(),
			Args:    []string{"-c", fmt.Sprintf("printf 'Vite ready at http://[::1]:%d/\\n'; sleep 30", v6Port)},
			Cols:    80,
			Rows:    20,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer kcancel()
			_ = c.Kill(kctx, &protocol.CloseSession{SessionId: info.GetId()})
		})
		waitForCaptureContains(t, ctx, c, info.GetId(), fmt.Sprintf("http://[::1]:%d/", v6Port))

		autoV6Ctx, cancelAutoV6 := context.WithCancel(ctx)
		defer cancelAutoV6()
		var detectedLocalPort int
		autoV6Done := make(chan error, 1)
		go func() {
			var out, errBuf syncBuf
			autoV6Done <- runForwardCmdWithDeps(autoV6Ctx, c, "", []string{
				"--auto", info.GetId(),
			}, forwardDeps{
				dialClient: func(dctx context.Context) (*client.Client, error) { return client.Dial(dctx, daemonSock) },
				onEvent: func(ev forwardEvent) {
					v6Mu.Lock()
					if ev.Status == "listening" {
						detectedLocalPort = ev.LocalPort
					}
					v6Mu.Unlock()
				},
			}, &out, &errBuf)
		}()
		waitCondition(t, 5*time.Second, "--auto [::1] session listening", func() bool {
			v6Mu.Lock()
			defer v6Mu.Unlock()
			return detectedLocalPort > 0
		})
		v6Mu.Lock()
		dPort := detectedLocalPort
		v6Mu.Unlock()
		if body := mustHTTPGetAddr(t, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(dPort)), "/screen-v6"); body != "ipv6-only:/screen-v6" {
			t.Fatalf("--auto [::1] got %q", body)
		}
		cancelAutoV6()
		if err := <-autoV6Done; err != nil {
			t.Fatalf("--auto [::1] exit: %v", err)
		}
	}
}

func TestCLIForwardAutoDetectAndBrowserOpenHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell session test")
	}
	c, daemonSock := startTerminalTestDaemon(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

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
	sockDir := shortCLISockDir(t)
	hostEmptySock := filepath.Join(sockDir, "host-empty.sock")
	hostEmptyLn, err := net.Listen("unix", hostEmptySock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = hostEmptyLn.Close()
		_ = os.Remove(hostEmptySock)
	})
	emptyHostKr := agent.NewKeyring()
	go func() {
		for {
			nc, aerr := hostEmptyLn.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = agent.ServeAgent(emptyHostKr, c)
			}(nc)
		}
	}()
	t.Setenv("SSH_AUTH_SOCK", hostEmptySock)

	c, daemonSock := startTerminalTestDaemon(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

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

	// Track upstream Unix socket accept count so we also verify multi-request
	// connection continuity (e.g. session-bind@openssh.com -> List -> Sign on 1 upstream conn) in CLI!
	var upstreamAccepts, upstreamActive atomic.Int32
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
			upstreamAccepts.Add(1)
			upstreamActive.Add(1)
			go func(nc net.Conn) {
				defer func() {
					_ = nc.Close()
					upstreamActive.Add(-1)
				}()
				sessionBound := false
				for {
					frame, rerr := protocol.ReadSSHAgentFrame(nc, protocol.MaxSSHAgentFrameSize)
					if rerr != nil {
						return
					}
					if frame[0] == protocol.SSHAgentMsgExtension && len(frame) >= 29 &&
						binary.BigEndian.Uint32(frame[1:5]) == 24 && string(frame[5:29]) == "session-bind@openssh.com" {
						sessionBound = true
						_ = protocol.WriteSSHAgentFrame(nc, []byte{protocol.SSHAgentMsgSuccess}, protocol.MaxSSHAgentFrameSize)
						continue
					}
					_ = sessionBound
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
					_ = protocol.WriteSSHAgentFrame(nc, rep, protocol.MaxSSHAgentFrameSize)
				}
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

	verifySessionAgentSign := func() {
		t.Helper()
		beforeAccepts := upstreamAccepts.Load()
		conn, derr := net.DialTimeout("unix", remoteSessionSock, 3*time.Second)
		if derr != nil {
			t.Fatalf("dial remoteSessionSock: %v", derr)
		}
		agClient := agent.NewClient(conn)
		if _, err := agClient.Extension("session-bind@openssh.com", []byte("bind-payload")); err != nil {
			_ = conn.Close()
			t.Fatalf("session-bind extension error: %v", err)
		}
		keys, lerr := agClient.List()
		if lerr != nil || len(keys) != 1 || keys[0].Comment != "cli-forwarded-ed25519" {
			_ = conn.Close()
			t.Fatalf("session List() = (%v, %v), want cli-forwarded-ed25519", keys, lerr)
		}
		sig, serr := agClient.Sign(signer.PublicKey(), cliTestValidSSHSIGPayload)
		if serr != nil {
			_ = conn.Close()
			t.Fatalf("session Sign() error: %v", serr)
		}
		if verr := signer.PublicKey().Verify(cliTestValidSSHSIGPayload, sig); verr != nil {
			_ = conn.Close()
			t.Fatalf("signature verify error: %v", verr)
		}
		if gotDelta := upstreamAccepts.Load() - beforeAccepts; gotDelta != 1 {
			_ = conn.Close()
			t.Fatalf("expected 1 persistent upstream connection for 3 requests, got %d", gotDelta)
		}
		_ = conn.Close()
		waitCondition(t, 3*time.Second, "upstream Unix connection closed when client disconnected", func() bool {
			return upstreamActive.Load() == 0
		})
	}
	verifySessionAgentSign()

	// Concurrent second `mako forward ssh-agent` attach to the SAME session MUST fail fast with CodeConflict!
	cDup, err := client.Dial(ctx, daemonSock)
	if err != nil {
		t.Fatal(err)
	}
	defer cDup.Close()
	var dupOut, dupErr syncBuf
	errDup := runForwardCmdWithDeps(ctx, cDup, "", []string{
		"ssh-agent", sid,
	}, forwardDeps{
		sshAuthSock: localAgentSock,
	}, &dupOut, &dupErr)
	if !protocol.HasCode(errDup, protocol.CodeConflict) {
		t.Fatalf("expected duplicate concurrent forward ssh-agent to fail with CodeConflict, got %v", errDup)
	}

	// Drop initial client connection to test automatic ssh-agent reconnect!
	_ = c.Close()
	waitCondition(t, 8*time.Second, "mako forward ssh-agent reattached", func() bool {
		evMu.Lock()
		defer evMu.Unlock()
		return attachedCount >= 2
	})
	verifySessionAgentSign()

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

	// Also verify that when host SSH_AUTH_SOCK is empty, a newly launched shell keeps
	// SSH_AUTH_SOCK unset while `mako forward ssh-agent` still attaches on demand!
	t.Setenv("SSH_AUTH_SOCK", "")
	_ = os.Unsetenv("SSH_AUTH_SOCK")
	c2, err := client.Dial(ctx, daemonSock)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()

	unsetOutFile := filepath.Join(t.TempDir(), "unset-sock.txt")
	info2, err := c2.Open(ctx, &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: t.TempDir(),
		Args:    []string{"-c", fmt.Sprintf("printf '%%s' \"${SSH_AUTH_SOCK-__UNSET__}\" > %q; sleep 30", unsetOutFile)},
		Cols:    80,
		Rows:    20,
	})
	if err != nil {
		t.Fatalf("Open unset-SSH_AUTH_SOCK session: %v", err)
	}
	t.Cleanup(func() {
		kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer kcancel()
		_ = c2.Kill(kctx, &protocol.CloseSession{SessionId: info2.GetId()})
	})
	waitCondition(t, 5*time.Second, "unset session recorded __UNSET__", func() bool {
		b, rerr := os.ReadFile(unsetOutFile)
		return rerr == nil && strings.TrimSpace(string(b)) == "__UNSET__"
	})

	onDemandCtx, cancelOnDemand := context.WithCancel(ctx)
	defer cancelOnDemand()
	var onDemandMu sync.Mutex
	var onDemandRemoteUnix string
	onDemandDone := make(chan error, 1)
	var onDemandOut, onDemandErr syncBuf
	go func() {
		onDemandDone <- runForwardCmdWithDeps(onDemandCtx, c2, "", []string{
			"ssh-agent", "--json", info2.GetId(),
		}, forwardDeps{
			dialClient:  func(dctx context.Context) (*client.Client, error) { return client.Dial(dctx, daemonSock) },
			sshAuthSock: localAgentSock,
			onEvent: func(ev forwardEvent) {
				onDemandMu.Lock()
				if ev.Status == "attached" {
					onDemandRemoteUnix = ev.RemoteUnix
				}
				onDemandMu.Unlock()
			},
		}, &onDemandOut, &onDemandErr)
	}()
	waitCondition(t, 5*time.Second, "on-demand mako forward ssh-agent attached", func() bool {
		onDemandMu.Lock()
		defer onDemandMu.Unlock()
		return onDemandRemoteUnix != ""
	})
	onDemandMu.Lock()
	sockPath2 := onDemandRemoteUnix
	onDemandMu.Unlock()

	conn2, derr := net.DialTimeout("unix", sockPath2, 3*time.Second)
	if derr != nil {
		t.Fatalf("dial on-demand remoteUnix %q: %v", sockPath2, derr)
	}
	ks2, lerr := agent.NewClient(conn2).List()
	_ = conn2.Close()
	if lerr != nil || len(ks2) != 1 || ks2[0].Comment != "cli-forwarded-ed25519" {
		t.Fatalf("on-demand List() = (%v, %v)", ks2, lerr)
	}
	cancelOnDemand()
	if err := <-onDemandDone; err != nil {
		t.Fatalf("on-demand forward ssh-agent exit: %v", err)
	}
}

func TestCLIRound2WildcardSelfLoopBoundsAndDirectSSHHostForward(t *testing.T) {
	t.Parallel()
	// 1. wouldSelfLoopOnLocalNode treats 0.0.0.0 and :: wildcard bind addresses as overlapping loopback.
	for _, raw := range []string{
		"0.0.0.0:8080:localhost:8080",
		"0.0.0.0:8080:127.0.0.1:8080",
		"0.0.0.0:8080:[::1]:8080",
		"[::]:8080:localhost:8080",
		"[::]:8080:[::1]:8080",
		"[::]:8080:127.0.0.1:8080",
	} {
		spec, err := parseForwardSpec(raw, true)
		if err != nil {
			t.Fatalf("parseForwardSpec(%q): %v", raw, err)
		}
		if !wouldSelfLoopOnLocalNode(spec) {
			t.Fatalf("wouldSelfLoopOnLocalNode(%q) = false, want true", raw)
		}
	}
	for _, bindHost := range []string{"0.0.0.0", "::"} {
		if !wouldSelfLoopOnLocalNode(forwardSpec{
			listen: forwardEndpoint{host: bindHost, port: 8080},
			dial:   forwardEndpoint{host: "", port: 8080},
		}) {
			t.Fatalf("wouldSelfLoopOnLocalNode(bind=%q, dial=\"\":8080) = false, want true", bindHost)
		}
	}
	for _, raw := range []string{
		"0.0.0.0:8080:127.0.0.1:3000",
		"[::]:8080:[::1]:3000",
		"127.0.0.1:8080:[::1]:8080",
	} {
		spec, err := parseForwardSpec(raw, true)
		if err != nil {
			t.Fatalf("parseForwardSpec(%q): %v", raw, err)
		}
		if wouldSelfLoopOnLocalNode(spec) {
			t.Fatalf("wouldSelfLoopOnLocalNode(%q) = true, want false", raw)
		}
	}

	// 2. CLI -L 0:[::1]:3000 and -L 0:127.0.0.1:3000 preserve Host in ForwardDial against ssh:<id> nodes.
	var dialHostsMu sync.Mutex
	var dialedTargets []string
	sshPeer := &protocol.Node{Id: "ssh:devbox", Name: "devbox", Revision: protocol.Revision}
	cSSH, err := client.DialFunc(context.Background(), func(context.Context) (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			s := transport.NewStream(b)
			defer s.Close()
			for {
				env, rerr := s.Recv()
				if rerr != nil {
					return
				}
				switch env.Type() {
				case protocol.TypeHello:
					_ = s.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{
						Node: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision},
					})
				case protocol.TypeListNodes:
					_ = s.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{Nodes: []*protocol.Node{sshPeer}})
				case protocol.TypeForwardDial:
					req, berr := protocol.Body[*protocol.ForwardDial](env)
					if berr != nil {
						return
					}
					target := net.JoinHostPort(req.GetHost(), strconv.Itoa(int(req.GetPort())))
					dialHostsMu.Lock()
					dialedTargets = append(dialedTargets, target)
					dialHostsMu.Unlock()
					_ = s.Send(protocol.TypeForwardConnected, env.GetId(), &protocol.ForwardConnected{Addr: target})
					_, _ = http.ReadRequest(bufio.NewReader(s))
					_, _ = fmt.Fprintf(s, "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", len(target), target)
					return
				}
			}
		}()
		return a, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cSSH.Close()

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	var evMu sync.Mutex
	portByTarget := map[string]int{}
	var out, errBuf syncBuf
	done := make(chan error, 1)
	go func() {
		done <- runForwardCmdWithDeps(runCtx, cSSH, "ssh:devbox", []string{
			"-L", "0:[::1]:3000",
			"-L", "0:127.0.0.1:3000",
		}, forwardDeps{
			onEvent: func(ev forwardEvent) {
				if ev.Status == "listening" {
					evMu.Lock()
					portByTarget[ev.RemoteAddr] = ev.LocalPort
					evMu.Unlock()
				}
			},
		}, &out, &errBuf)
	}()
	waitCondition(t, 5*time.Second, "both direct-SSH -L listeners ready", func() bool {
		evMu.Lock()
		defer evMu.Unlock()
		return portByTarget["[::1]:3000"] > 0 && portByTarget["127.0.0.1:3000"] > 0
	})
	evMu.Lock()
	v6LocalPort := portByTarget["[::1]:3000"]
	v4LocalPort := portByTarget["127.0.0.1:3000"]
	evMu.Unlock()

	if got := mustHTTPGetAddr(t, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(v6LocalPort)), "/"); got != "[::1]:3000" {
		t.Fatalf("forward -L 0:[::1]:3000 dialed %q, want [::1]:3000", got)
	}
	if got := mustHTTPGetAddr(t, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(v4LocalPort)), "/"); got != "127.0.0.1:3000" {
		t.Fatalf("forward -L 0:127.0.0.1:3000 dialed %q, want 127.0.0.1:3000", got)
	}
	cancelRun()
	if err := <-done; err != nil {
		t.Fatalf("direct-SSH forward exit: %v", err)
	}

	if runtime.GOOS == "windows" {
		return
	}

	// 3. Truncated 6..28-byte {27, 0, 0, 0, 24, ...} payloads through CLI localSSHAgentSession.query never panic.
	sockDir := shortCLISockDir(t)
	kr := agent.NewKeyring()
	agSock := filepath.Join(sockDir, "bounds-cli.sock")
	agLn, err := net.Listen("unix", agSock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = agLn.Close()
		_ = os.Remove(agSock)
	}()
	go func() {
		for {
			nc, aerr := agLn.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = agent.ServeAgent(kr, c)
			}(nc)
		}
	}()

	sess := &localSSHAgentSession{localSock: agSock}
	defer sess.closeConn()
	full := append([]byte{protocol.SSHAgentMsgExtension, 0, 0, 0, 24}, []byte("session-bind@openssh.com")...)
	for n := 6; n <= 28; n++ {
		rep := sess.query(context.Background(), full[:n])
		if !bytes.Equal(rep, []byte{protocol.SSHAgentMsgFailure}) {
			t.Fatalf("len=%d query() = %x, want SSHAgentMsgFailure", n, rep)
		}
	}
}

func TestCLIForwardContextCancelAbortsHungSSHAgentAndRevisionGate(t *testing.T) {
	// 1. Revision gate rejects pre-r85 remote nodes cleanly before opening streams.
	oldPeer := &protocol.Node{Id: "old-node", Name: "old-box", Revision: protocol.RevisionForward - 1}
	cOld, err := client.DialFunc(context.Background(), func(context.Context) (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			s := transport.NewStream(b)
			defer s.Close()
			for {
				env, rerr := s.Recv()
				if rerr != nil {
					return
				}
				switch env.Type() {
				case protocol.TypeHello:
					_ = s.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{
						Node: &protocol.Node{Id: "local", Name: "local", Revision: protocol.Revision},
					})
				case protocol.TypeListNodes:
					_ = s.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{Nodes: []*protocol.Node{oldPeer}})
				case protocol.TypeListSess:
					_ = s.Send(protocol.TypeSessions, env.GetId(), &protocol.Sessions{
						Sessions: []*protocol.SessionInfo{{Id: "sess-old", NodeId: "old-node"}},
					})
				default:
					_ = protocol.WriteError(s, env.GetId(), errors.New("unexpected RPC to pre-r85 node"))
				}
			}
		}()
		return a, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cOld.Close()

	var out, errBuf syncBuf
	if err := runForwardCmdWithDeps(context.Background(), cOld, "old-node", []string{"-L", "0:3000"}, forwardDeps{}, &out, &errBuf); err == nil || !strings.Contains(err.Error(), "protocol revision") {
		t.Fatalf("expected revision gate error for forward -L on pre-r85 node, got %v", err)
	}

	if runtime.GOOS == "windows" {
		return
	}

	// 2. queryLocalSSHAgent aborts immediately on ctx cancel when upstream Unix socket hangs (instead of 30s/60s!).
	sockDir := shortCLISockDir(t)
	hungSock := filepath.Join(sockDir, "hung-agent.sock")
	hungLn, err := net.Listen("unix", hungSock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = hungLn.Close()
		_ = os.Remove(hungSock)
	}()
	go func() {
		for {
			conn, aerr := hungLn.Accept()
			if aerr != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
				_, _ = io.Copy(io.Discard, nc)
			}(conn)
		}
	}()

	if err := runForwardCmdWithDeps(context.Background(), cOld, "", []string{"ssh-agent", "sess-old"}, forwardDeps{sshAuthSock: hungSock}, &out, &errBuf); err == nil || !strings.Contains(err.Error(), "protocol revision") {
		t.Fatalf("expected revision gate error for forward ssh-agent on pre-r85 node, got %v", err)
	}

	qCtx, qCancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer qCancel()
	start := time.Now()
	rep := queryLocalSSHAgent(qCtx, hungSock, []byte{protocol.SSHAgentMsgRequestIdentities})
	elapsed := time.Since(start)
	if !bytes.Equal(rep, []byte{protocol.SSHAgentMsgFailure}) {
		t.Fatalf("expected SSHAgentMsgFailure on canceled query, got %x", rep)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("queryLocalSSHAgent ignored ctx cancel and blocked for %s!", elapsed)
	}

	// 3. serveSSHAgentForwardStream aborts cleanly when WriteSSHAgentMuxFrame fails.
	aPipe, bPipe := net.Pipe()
	go func() {
		_ = protocol.WriteSSHAgentMuxFrame(aPipe, 1, []byte{protocol.SSHAgentMsgRequestIdentities}, 0)
		// Immediately close read side so CLI's WriteSSHAgentMuxFrame fails!
		_ = aPipe.Close()
	}()
	// Use a quick valid agent socket so query returns immediately and triggers WriteSSHAgentMuxFrame on closed pipe.
	kr := agent.NewKeyring()
	fastSock := filepath.Join(sockDir, "fast-agent.sock")
	fastLn, err := net.Listen("unix", fastSock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = fastLn.Close()
		_ = os.Remove(fastSock)
	}()
	go func() {
		for {
			nc, aerr := fastLn.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = agent.ServeAgent(kr, c)
			}(nc)
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		errCh <- serveSSHAgentForwardStream(context.Background(), bPipe, fastSock)
	}()
	select {
	case serr := <-errCh:
		if serr == nil {
			t.Fatal("expected non-nil error when mux stream closes on write")
		}
	case <-time.After(3 * time.Second):
		_ = bPipe.Close()
		t.Fatal("serveSSHAgentForwardStream hung after WriteSSHAgentMuxFrame error")
	}
}

func FuzzParseForwardSpec(f *testing.F) {
	for _, seed := range []string{
		"8080",
		"8080:3000",
		"127.0.0.1:8080:127.0.0.1:3000",
		"[::1]:0:[::1]:5173",
		"/tmp/a.sock:/var/run/docker.sock",
		"2375:~/docker.sock",
		"~/local.sock:127.0.0.1:5432",
		"8080:10.0.0.5:80",
		"[::1:8080",
		"::::",
	} {
		f.Add(seed, true)
		f.Add(seed, false)
	}
	f.Fuzz(func(t *testing.T, raw string, localListen bool) {
		spec, err := parseForwardSpec(raw, localListen)
		if err != nil {
			return
		}
		if !spec.listen.isUnix() && (spec.listen.port < 0 || spec.listen.port > 65535) {
			t.Fatalf("out-of-range listen port %d for %q", spec.listen.port, raw)
		}
		if !spec.dial.isUnix() && (spec.dial.port <= 0 || spec.dial.port > 65535) {
			t.Fatalf("out-of-range dial port %d for %q", spec.dial.port, raw)
		}
		if localListen && !spec.dial.isUnix() && !isCLILoopbackHost(spec.dial.host) {
			t.Fatalf("accepted non-loopback remote target host %q for -L %q", spec.dial.host, raw)
		}
		if !localListen && !spec.listen.isUnix() && !isCLILoopbackHost(spec.listen.host) {
			t.Fatalf("accepted non-loopback remote bind host %q for -R %q", spec.listen.host, raw)
		}
		_ = wouldSelfLoopOnLocalNode(spec)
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
