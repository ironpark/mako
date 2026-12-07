package device

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/mesh/device/adbfake"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type testADBLink struct {
	adbAddr     string
	listenCalls atomic.Int32
}

func (l *testADBLink) Dial(ctx context.Context) (io.ReadWriteCloser, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", l.adbAddr)
}

func (l *testADBLink) Listen(ctx context.Context) (Listener, error) {
	l.listenCalls.Add(1)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	return &tcpTestListener{ln: ln}, nil
}

type tcpTestListener struct {
	ln net.Listener
}

func (l *tcpTestListener) Addr() string { return l.ln.Addr().String() }

func (l *tcpTestListener) Accept(ctx context.Context) (io.ReadWriteCloser, error) {
	stop := context.AfterFunc(ctx, func() { _ = l.ln.Close() })
	defer stop()
	return l.ln.Accept()
}

func (l *tcpTestListener) Close() error { return l.ln.Close() }

// pipeListener delivers caller-injected connections to serveReverse for
// deterministic testing of dynamic DenyLoopbackPort enforcement.
type pipeListener struct {
	ch   chan io.ReadWriteCloser
	once sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{ch: make(chan io.ReadWriteCloser, 4)}
}

func (l *pipeListener) Addr() string { return "127.0.0.1:1" }

func (l *pipeListener) Accept(ctx context.Context) (io.ReadWriteCloser, error) {
	select {
	case c, ok := <-l.ch:
		if !ok {
			return nil, net.ErrClosed
		}
		return c, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.ch) })
	return nil
}

func startTestADBProxyAndLent(t *testing.T, srv *adbfake.Server, serial string, deny func(int) bool) (lentAddr string, link *testADBLink) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	lender := &ADB{Server: srv.Addr}
	lenderLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lenderLn.Close() })
	go func() {
		for {
			c, err := lenderLn.Accept()
			if err != nil {
				return
			}
			go lender.Serve(ctx, serial, c)
		}
	}()

	link = &testADBLink{adbAddr: lenderLn.Addr().String()}
	borrower := &ADB{DenyLoopbackPort: deny}
	lent := borrower.Lend(ctx, &protocol.Device{Kind: protocol.DeviceADB, Serial: serial}, link)
	t.Cleanup(lent.Close)

	lentLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lentLn.Close() })
	go func() {
		for {
			c, err := lentLn.Accept()
			if err != nil {
				return
			}
			go lent.Serve(ctx, c)
		}
	}()
	return lentLn.Addr().String(), link
}

func startEchoLineServer(t *testing.T) (port int, hits *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	hits = &atomic.Int32{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			hits.Add(1)
			go func() {
				defer c.Close()
				line, _ := bufio.NewReader(c).ReadString('\n')
				fmt.Fprint(c, "pong:"+line)
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, hits
}

func TestADBLentReverseForwardRejectsInvalidAndDeniedTargets(t *testing.T) {
	srv := adbfake.Start(t, "S1")
	allowedPort, _ := startEchoLineServer(t)
	deniedPort, deniedHits := startEchoLineServer(t)

	addr, link := startTestADBProxyAndLent(t, srv, "S1", func(p int) bool {
		return p == deniedPort
	})

	rejected := []struct {
		name string
		reqs []string
		want string
	}{
		{"localfilesystem", []string{"host:transport:S1", "reverse:forward:tcp:9998;localfilesystem:/path/to/daemon.sock"}, "OKAYFAIL"},
		{"norebind localfilesystem", []string{"host:transport:S1", "reverse:forward:norebind:tcp:9998;localfilesystem:/path/to/daemon.sock"}, "OKAYFAIL"},
		{"localabstract", []string{"host:transport:S1", "reverse:forward:tcp:9998;localabstract:foo"}, "OKAYFAIL"},
		{"dev endpoint", []string{"host:transport:S1", "reverse:forward:tcp:9998;dev:/dev/null"}, "OKAYFAIL"},
		{"tcp zero", []string{"host:transport:S1", "reverse:forward:tcp:9998;tcp:0"}, "OKAYFAIL"},
		{"tcp negative", []string{"host:transport:S1", "reverse:forward:tcp:9998;tcp:-1"}, "OKAYFAIL"},
		{"tcp overflow", []string{"host:transport:S1", "reverse:forward:tcp:9998;tcp:99999"}, "OKAYFAIL"},
		{"tcp leading plus", []string{"host:transport:S1", "reverse:forward:tcp:9998;tcp:+8080"}, "OKAYFAIL"},
		{"tcp leading zero", []string{"host:transport:S1", "reverse:forward:tcp:9998;tcp:08080"}, "OKAYFAIL"},
		{"malformed no semicolon", []string{"host:transport:S1", "reverse:forward:tcp:9998"}, "OKAYFAIL"},
		{"invalid device endpoint", []string{"host:transport:S1", fmt.Sprintf("reverse:forward:localfilesystem:/tmp/x;tcp:%d", allowedPort)}, "OKAYFAIL"},
		{"denied loopback port", []string{"host:transport:S1", fmt.Sprintf("reverse:forward:tcp:9998;tcp:%d", deniedPort)}, "OKAYFAIL"},
		{"direct reverse localfilesystem without transport", []string{"reverse:forward:tcp:9998;localfilesystem:/path/to/daemon.sock"}, "FAIL"},
		{"direct reverse denied port without transport", []string{fmt.Sprintf("reverse:forward:tcp:9998;tcp:%d", deniedPort)}, "FAIL"},
		{"unknown reverse subcommand", []string{"host:transport:S1", "reverse:evil:foo"}, "OKAYFAIL"},
		{"reverse killforward localfilesystem", []string{"host:transport:S1", "reverse:killforward:localfilesystem:/tmp/x"}, "OKAYFAIL"},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := adbfake.Request(addr, tc.reqs...)
			if !strings.HasPrefix(got, tc.want) {
				t.Errorf("%v: got %q, want prefix %q", tc.reqs, got, tc.want)
			}
		})
	}

	if n := link.listenCalls.Load(); n != 0 {
		t.Errorf("link.Listen was called %d times for rejected reverse requests", n)
	}
	if n := deniedHits.Load(); n != 0 {
		t.Errorf("denied loopback port received %d connections", n)
	}
	for _, r := range srv.Requests() {
		if strings.HasPrefix(r, "reverse:") {
			t.Errorf("rejected reverse request reached lender adb server: %q", r)
		}
	}

	// Valid reverse forwards to an allowed TCP port must still work (including norebind).
	for _, tc := range []struct {
		name string
		spec string
		want string
	}{
		{"plain", fmt.Sprintf("reverse:forward:tcp:9998;tcp:%d", allowedPort), "OKAYOKAYOKAY00049998"},
		{"norebind", fmt.Sprintf("reverse:forward:norebind:tcp:9997;tcp:%d", allowedPort), "OKAYOKAYOKAY00049997"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := adbfake.Request(addr, "host:transport:S1", tc.spec)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			select {
			case line := <-srv.Reversed():
				if line != "pong:ping\n" {
					t.Fatalf("reverse reply = %q, want %q", line, "pong:ping\n")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for reverse connection")
			}
		})
	}
}

func TestADBLentServeReverseHonorsDynamicDenyLoopbackPort(t *testing.T) {
	port, hits := startEchoLineServer(t)
	var denied atomic.Bool

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	lent := &adbLent{
		ctx:    ctx,
		cancel: cancel,
		serial: "S1",
		denyLoopbackPort: func(p int) bool {
			return p == port && denied.Load()
		},
		forwards: map[string]*adbForward{},
		reverses: map[string]*adbReverse{},
	}
	ln := newPipeListener()
	defer ln.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		lent.serveReverse(&adbReverse{host: fmt.Sprintf("tcp:%d", port), ln: ln})
	}()

	// Connection 1 while port is allowed: reaches loopback server.
	dev1, peer1 := net.Pipe()
	ln.ch <- dev1
	_ = peer1.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(peer1, "ping\n"); err != nil {
		t.Fatalf("write conn 1: %v", err)
	}
	line, err := bufio.NewReader(peer1).ReadString('\n')
	if err != nil || line != "pong:ping\n" {
		t.Fatalf("conn 1 got %q, %v; want pong:ping\\n", line, err)
	}
	peer1.Close()
	if got := hits.Load(); got != 1 {
		t.Fatalf("server hits = %d, want 1", got)
	}

	// Dynamically deny the port (e.g. new lease or AHP port took over).
	denied.Store(true)

	// Connection 2 while port is denied: refused immediately without dialing.
	dev2, peer2 := net.Pipe()
	ln.ch <- dev2
	_ = peer2.SetDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 16)
	n, err := peer2.Read(buf)
	peer2.Close()
	if err == nil || n != 0 {
		t.Fatalf("denied conn 2 read (%d, %v); want closed without data", n, err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("denied loopback port was dialed: hits = %d, want 1", got)
	}

	cancel()
	ln.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("serveReverse did not exit after cancel")
	}
}

func TestADBLentForwardAndPostTransportValidation(t *testing.T) {
	srv := adbfake.Start(t, "S1")
	addr, _ := startTestADBProxyAndLent(t, srv, "S1", nil)

	for _, tc := range []struct {
		name string
		reqs []string
		want string
	}{
		{"forward remote localfilesystem", []string{"host:forward:tcp:0;localfilesystem:/tmp/x"}, "FAIL"},
		{"forward remote host:kill", []string{"host:forward:tcp:0;host:kill"}, "FAIL"},
		{"forward local localfilesystem", []string{"host-serial:S1:forward:localfilesystem:/tmp/x;tcp:8080"}, "FAIL"},
		{"killforward localfilesystem", []string{"host-serial:S1:killforward:localfilesystem:/tmp/x"}, "FAIL"},
		{"post-transport host:kill", []string{"host:transport:S1", "host:kill"}, "OKAYFAIL"},
		{"post-transport host-serial kill", []string{"host:transport:S1", "host-serial:S1:kill"}, "OKAYFAIL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := adbfake.Request(addr, tc.reqs...)
			if !strings.HasPrefix(got, tc.want) {
				t.Errorf("%v: got %q, want prefix %q", tc.reqs, got, tc.want)
			}
		})
	}
	if srv.Killed() {
		t.Error("adb server was killed")
	}
}

func reserveFreeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestADBLentForwardDeniesProtectedLoopbackPorts(t *testing.T) {
	srv := adbfake.Start(t, "S1")
	deniedFreePort := reserveFreeLoopbackPort(t)
	allowedFreePort := reserveFreeLoopbackPort(t)
	for allowedFreePort == deniedFreePort || allowedFreePort == 5037 || allowedFreePort == 25039 {
		allowedFreePort = reserveFreeLoopbackPort(t)
	}

	deniedSet := map[int]bool{
		5037:           true,
		25039:          true,
		deniedFreePort: true,
	}
	addr, _ := startTestADBProxyAndLent(t, srv, "S1", func(p int) bool {
		return deniedSet[p]
	})

	// Explicit denied ports (including ADB 5037, Mako/AHP 25039, and a free denied port)
	// must fail immediately with FAIL and leave the port unbound.
	for _, tc := range []struct {
		name string
		req  string
	}{
		{"adb default port 5037", "host:forward:tcp:5037;tcp:9999"},
		{"protected port 25039", "host:forward:tcp:25039;tcp:9999"},
		{"norebind protected port 25039", "host:forward:norebind:tcp:25039;tcp:9999"},
		{"free denied port", fmt.Sprintf("host:forward:tcp:%d;tcp:9999", deniedFreePort)},
		{"post-transport denied port", "host:forward:tcp:5037;tcp:9999"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reqs []string
			wantPrefix := "FAIL"
			if tc.name == "post-transport denied port" {
				reqs = []string{"host:transport:S1", tc.req}
				wantPrefix = "OKAYFAIL"
			} else {
				reqs = []string{tc.req}
			}
			got, _ := adbfake.Request(addr, reqs...)
			if !strings.HasPrefix(got, wantPrefix) {
				t.Fatalf("%v: got %q, want prefix %q", reqs, got, wantPrefix)
			}
		})
	}

	// Verify the denied free port was never bound (we can still listen on it).
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", deniedFreePort))
	if err != nil {
		t.Fatalf("denied port %d was unexpectedly bound: %v", deniedFreePort, err)
	}
	_ = ln.Close()

	// Verify no forwards were recorded.
	if list, _ := adbfake.Request(addr, "host:list-forward"); list != "OKAY0000" {
		t.Fatalf("host:list-forward after denied forwards = %q, want OKAY0000", list)
	}

	// Verify an allowed port succeeds (both explicit and ephemeral tcp:0).
	gotAllowed, _ := adbfake.Request(addr, fmt.Sprintf("host:forward:tcp:%d;tcp:9999", allowedFreePort))
	wantPortStr := fmt.Sprintf("%d", allowedFreePort)
	wantResp := fmt.Sprintf("OKAYOKAY%04x%s", len(wantPortStr), wantPortStr)
	if gotAllowed != wantResp {
		t.Fatalf("allowed explicit forward got %q, want %q", gotAllowed, wantResp)
	}
	gotEphemeral, _ := adbfake.Request(addr, "host:forward:tcp:0;tcp:9999")
	if !strings.HasPrefix(gotEphemeral, "OKAYOKAY") {
		t.Fatalf("allowed ephemeral forward got %q, want OKAYOKAY...", gotEphemeral)
	}

	// Post-listen ephemeral port check: when tcp:0 binds a port that denyLoopbackPort rejects,
	// adbLent.forward must immediately close the listener and return FAIL.
	t.Run("ephemeral tcp:0 denied post-listen closes socket", func(t *testing.T) {
		var deniedEphemeral atomic.Int32
		denyAllAddr, _ := startTestADBProxyAndLent(t, srv, "S1", func(p int) bool {
			deniedEphemeral.Store(int32(p))
			return true
		})
		got, _ := adbfake.Request(denyAllAddr, "host:forward:tcp:0;tcp:9999")
		if !strings.HasPrefix(got, "FAIL") {
			t.Fatalf("ephemeral forward with deny-all got %q, want FAIL...", got)
		}
		boundPort := int(deniedEphemeral.Load())
		if boundPort <= 0 {
			t.Fatalf("denyLoopbackPort was not invoked with ephemeral bound port (got %d)", boundPort)
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", boundPort))
		if err != nil {
			t.Fatalf("denied ephemeral port %d was left bound: %v", boundPort, err)
		}
		_ = ln.Close()
		if list, _ := adbfake.Request(denyAllAddr, "host:list-forward"); list != "OKAY0000" {
			t.Fatalf("host:list-forward after denied ephemeral = %q, want OKAY0000", list)
		}
	})
}
