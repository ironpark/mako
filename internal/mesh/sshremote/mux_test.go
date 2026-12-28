package sshremote

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestValidateRemoteSockPathAndLocalForwardSafety(t *testing.T) {
	t.Parallel()
	if err := validateRemoteSockPath(""); err == nil {
		t.Fatal("empty path should fail")
	}
	if err := validateRemoteSockPath("relative/daemon.sock"); err == nil {
		t.Fatal("relative path should fail")
	}
	if err := validateRemoteSockPath("/tmp/bad\npath.sock"); err == nil {
		t.Fatal("newline path should fail")
	}
	if err := validateRemoteSockPath("/tmp/bad\x00path.sock"); err == nil {
		t.Fatal("NUL path should fail")
	}
	if !safeForSSHLocalForward("/Users/dev/Library/Application Support/mako/run/daemon.sock") {
		t.Fatal("macOS Application Support path with spaces should be safe for -L")
	}
	for _, unsafe := range []string{
		"/tmp/%USERPROFILE%/daemon.sock",
		"/tmp/$HOME/daemon.sock",
		"/tmp/a:b/daemon.sock",
		`/tmp/a\b/daemon.sock`,
	} {
		if err := validateRemoteSockPath(unsafe); err != nil {
			t.Fatalf("validateRemoteSockPath(%q) unexpected error: %v", unsafe, err)
		}
		if safeForSSHLocalForward(unsafe) {
			t.Fatalf("safeForSSHLocalForward(%q) = true, want false", unsafe)
		}
	}
}

func startEchoUnixServer(t *testing.T) (string, *sync.WaitGroup) {
	t.Helper()
	base, err := os.MkdirTemp("/tmp", "mako-mux-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	sock := filepath.Join(base, "echo.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var active sync.WaitGroup
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			active.Add(1)
			go func(conn net.Conn) {
				defer active.Done()
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	return sock, &active
}

func exerciseMuxClient(t *testing.T, m *muxClient) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Exercise multiple concurrent streams and >512 KiB transfers (exceeding
	// the 256 KiB per-stream initial window so WINDOW credit updates run).
	const streams = 4
	payload := bytes.Repeat([]byte("mako-stdio-mux-payload-0123456789\n"), 20000) // ~680 KiB
	var wg sync.WaitGroup
	errs := make(chan error, streams)
	for i := range streams {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c, err := m.Dial(ctx)
			if err != nil {
				errs <- err
				return
			}
			defer c.Close()
			want := payload
			if idx%2 == 1 {
				want = payload[:12345]
			}
			writeDone := make(chan error, 1)
			go func() {
				_, werr := c.Write(want)
				if cw, ok := c.(interface{ CloseWrite() error }); ok {
					_ = cw.CloseWrite()
				}
				writeDone <- werr
			}()
			got, rerr := io.ReadAll(c)
			werr := <-writeDone
			if werr != nil {
				errs <- werr
				return
			}
			if rerr != nil {
				errs <- rerr
				return
			}
			if !bytes.Equal(got, want) {
				errs <- io.ErrUnexpectedEOF
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("mux stream error: %v", err)
	}
}

func TestServeSocketMuxGo(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("AF_UNIX echo server test runs on Unix")
	}
	sock, _ := startEchoUnixServer(t)

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	srvDone := make(chan error, 1)
	go func() {
		defer s2cW.Close()
		srvDone <- ServeSocketMux(c2sR, s2cW, sock)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m, err := newMuxClient(ctx, s2cR, c2sW, "test-go-mux")
	if err != nil {
		t.Fatalf("newMuxClient: %v", err)
	}
	exerciseMuxClient(t, m)

	// Closing client sends EOF to ServeSocketMux, which must exit cleanly.
	_ = m.Close()
	select {
	case err := <-srvDone:
		if err != nil {
			t.Fatalf("ServeSocketMux returned error on EOF: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ServeSocketMux did not exit after client stdin EOF")
	}
}

func TestServeSocketMuxPythonFallback(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("AF_UNIX echo server test runs on Unix")
	}
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	sock, _ := startEchoUnixServer(t)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, py, "-u", "-c", pythonStdioMuxScript, sock)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	m, err := newMuxClient(ctx, stdout, stdin, "test-py-mux")
	if err != nil {
		t.Fatalf("newMuxClient(python3): %v (stderr=%s)", err, stderr.String())
	}
	exerciseMuxClient(t, m)

	_ = m.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("python3 mux did not exit cleanly on stdin EOF: %v (stderr=%s)", err, stderr.String())
	}
}
