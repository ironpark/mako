package webproxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/mako/internal/wire/transport"
)

// openTunnel opens a tunnel, with CONNECT or as a WebSocket, through a proxy
// whose stream to the node is near, and far that stream's other end. It
// returns the browser's end.
func openTunnel(t *testing.T, upgrade bool, near io.ReadWriteCloser, far net.Conn) (*net.TCPConn, *bufio.Reader) {
	t.Helper()
	p, err := New(Config{NodeID: "n", Policy: PolicyDevBrowser,
		DialNode: func(context.Context, string, int) (io.ReadWriteCloser, error) { return near, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	conn, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	host := SyntheticHost("n") + ":3000"
	auth := proxyAuthHeader(p.Credentials())
	br := bufio.NewReader(conn)
	if !upgrade {
		fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n", host, host, auth)
		if resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect}); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("CONNECT: %v, %v", resp, err)
		}
		return conn.(*net.TCPConn), br
	}
	fmt.Fprintf(conn, "GET http://%s/hmr HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nProxy-Authorization: %s\r\n\r\n", host, host, auth)
	if _, err := http.ReadRequest(bufio.NewReader(far)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(far, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	if resp, err := http.ReadResponse(br, nil); err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v, %v", resp, err)
	}
	return conn.(*net.TCPConn), br
}

// TestTunnelEndsWithTheBrowser closes the browser's end of a quiet tunnel, as
// a reload does with a dev server's HMR socket: the node's end closes too.
func TestTunnelEndsWithTheBrowser(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		t.Run(fmt.Sprintf("upgrade=%v", upgrade), func(t *testing.T) {
			near, far := net.Pipe()
			defer far.Close()
			_ = far.SetDeadline(time.Now().Add(20 * time.Second))
			conn, _ := openTunnel(t, upgrade, struct{ io.ReadWriteCloser }{near}, far)
			conn.Close()
			if _, err := far.Read(make([]byte, 1)); err != io.EOF {
				t.Errorf("the node's end reads %v once the browser left, want EOF", err)
			}
		})
	}
}

// TestTunnelHalfClose ends what the client sends over a daemon's stream: the
// server hears so, and its answer still comes back.
func TestTunnelHalfClose(t *testing.T) {
	dir, err := os.MkdirTemp("", "mako-wp-") // short enough for a socket's path
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	dialed, err := net.Dial("unix", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	far, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer far.Close()
	deadline := time.Now().Add(20 * time.Second)
	_ = far.SetDeadline(deadline)
	conn, br := openTunnel(t, false, transport.NewStream(dialed), far)
	_ = conn.SetDeadline(deadline)
	if _, err := io.WriteString(conn, "a request"); err != nil {
		t.Fatal(err)
	}
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(far); err != nil || string(got) != "a request" {
		t.Fatalf("the server read %q, %v", got, err)
	}
	if _, err := io.WriteString(far, "its answer"); err != nil {
		t.Fatal(err)
	}
	far.Close()
	if got, err := io.ReadAll(br); err != nil || string(got) != "its answer" {
		t.Errorf("the client read %q, %v", got, err)
	}
}

// halfCloser is a connection whose write half closes, to an end that takes
// no notice.
type halfCloser struct{ net.Conn }

func (halfCloser) CloseWrite() error { return nil }

// TestTunnelHalfClosedIdle leaves a server that does not answer the end of
// what the browser sent: the tunnel goes once nothing has come for a while.
func TestTunnelHalfClosedIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		browser, client := net.Pipe()
		up, server := net.Pipe()
		start := time.Now()
		done := make(chan struct{})
		go func() {
			defer close(done)
			spliceConns(t.Context(), halfCloser{up}, halfCloser{client}, io.MultiReader()) // has ended
		}()
		go func() { _, _ = io.Copy(io.Discard, browser) }()
		time.Sleep(halfClosedIdle - time.Second)
		if _, err := io.WriteString(server, "late"); err != nil {
			t.Fatal(err)
		}
		<-done
		if got, want := time.Since(start), 2*halfClosedIdle-time.Second; got != want {
			t.Errorf("the tunnel ended after %v, want %v", got, want)
		}
		if _, err := server.Read(make([]byte, 1)); err != io.EOF {
			t.Errorf("the server's end reads %v, want EOF", err)
		}
	})
}
