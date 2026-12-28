//go:build !windows

package sshremote

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// muxPeer is the client's end of a stdio mux as raw frames, so that a test
// can send what the client never would, and at a time of its choosing.
type muxPeer struct {
	t   *testing.T
	w   io.WriteCloser
	got chan muxFrame // closed once the server ends
}

type muxFrame struct {
	op      uint8
	id      uint32
	payload []byte
}

func (p *muxPeer) send(op uint8, id uint32, payload []byte) {
	p.t.Helper()
	if err := writeMuxFrame(p.w, op, id, uint32(len(payload)), payload); err != nil {
		p.t.Fatal(err)
	}
}

// until waits for a frame of op for the stream id, passing over those for
// other streams.
func (p *muxPeer) until(op uint8, id uint32) {
	p.t.Helper()
	timeout := time.After(time.Minute)
	for {
		select {
		case f, ok := <-p.got:
			switch {
			case !ok:
				p.t.Fatalf("the server ended before op %d of stream %d", op, id)
			case f.id != id:
			case f.op == op:
				return
			default:
				p.t.Fatalf("stream %d got op %d (%q), want %d", id, f.op, f.payload, op)
			}
		case <-timeout:
			p.t.Fatalf("no op %d of stream %d", op, id)
		}
	}
}

// eachMuxServer runs test against both ends a remote host may run: makod's,
// and the Python one for a makod that has none.
func eachMuxServer(t *testing.T, test func(t *testing.T, p *muxPeer, ln net.Listener)) {
	listen := func(t *testing.T) (net.Listener, string) {
		dir, err := os.MkdirTemp("/tmp", "mako-mux-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		sock := filepath.Join(dir, "d.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		_ = ln.(*net.UnixListener).SetDeadline(time.Now().Add(time.Minute))
		return ln, sock
	}
	start := func(t *testing.T, r io.Reader, w io.WriteCloser) *muxPeer {
		br := bufio.NewReader(r)
		if err := readMuxBanner(t.Context(), br); err != nil {
			t.Fatal(err)
		}
		// Credit is left out: it comes as the daemon's socket takes data.
		p := &muxPeer{t: t, w: w, got: make(chan muxFrame, 1024)}
		go func() {
			defer close(p.got)
			for {
				op, id, _, payload, err := readMuxFrame(br)
				if err != nil {
					return
				}
				if op != muxOpWindow {
					p.got <- muxFrame{op, id, payload}
				}
			}
		}()
		return p
	}
	t.Run("go", func(t *testing.T) {
		ln, sock := listen(t)
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		done := make(chan error, 1)
		go func() {
			err := ServeSocketMux(inR, outW, sock)
			_ = outW.Close()
			done <- err
		}()
		p := start(t, outR, inW)
		test(t, p, ln)
		_ = inW.Close()
		if err := <-done; err != nil {
			t.Errorf("the server ended with %v", err)
		}
	})
	t.Run("python", func(t *testing.T) {
		py, err := exec.LookPath("python3")
		if err != nil {
			t.Skip("no python3")
		}
		ln, sock := listen(t)
		cmd := exec.CommandContext(t.Context(), py, "-u", "-c", pythonStdioMuxScript, sock)
		cmd.Stderr = os.Stderr
		w, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		r, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		p := start(t, r, w)
		test(t, p, ln)
		_ = w.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("the server ended with %v", err)
		}
	})
}

// TestMuxServerHoldsAWindow fills a stream's window in small frames, and
// ends it, while the daemon reads nothing: the daemon then gets all of it.
func TestMuxServerHoldsAWindow(t *testing.T) {
	t.Parallel()
	eachMuxServer(t, func(t *testing.T, p *muxPeer, ln net.Listener) {
		p.send(muxOpOpen, 1, nil)
		conn, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		p.until(muxOpOpenOK, 1)
		want := bytes.Repeat([]byte("0123456789abcdef"), muxInitWindow/16)
		for rest := want; len(rest) > 0; {
			n := min(len(rest), 500)
			p.send(muxOpData, 1, rest[:n])
			rest = rest[n:]
		}
		p.send(muxOpEOF, 1, nil)
		// A second stream answers once the server has read all of that.
		p.send(muxOpOpen, 2, nil)
		other, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		p.until(muxOpOpenOK, 2)

		got, err := io.ReadAll(conn)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("the daemon got %d bytes, %v; want the %d sent", len(got), err, len(want))
		}
	})
}

// TestMuxServerClosesPastItsWindow sends more than the window lets it: that
// stream is closed, and no other.
func TestMuxServerClosesPastItsWindow(t *testing.T) {
	t.Parallel()
	eachMuxServer(t, func(t *testing.T, p *muxPeer, ln net.Listener) {
		p.send(muxOpOpen, 1, nil)
		conn, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		p.until(muxOpOpenOK, 1)
		// The daemon reads nothing, so what its socket takes, and is
		// credited for, comes to far less than this.
		piece := make([]byte, muxMaxPayload)
		for range 32 * muxInitWindow / muxMaxPayload {
			p.send(muxOpData, 1, piece)
		}
		p.until(muxOpClose, 1)

		p.send(muxOpOpen, 2, nil)
		other, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		p.until(muxOpOpenOK, 2)
		p.send(muxOpData, 2, []byte("hello"))
		p.send(muxOpEOF, 2, nil)
		if got, err := io.ReadAll(other); err != nil || string(got) != "hello" {
			t.Errorf("the other stream carried %q, %v", got, err)
		}
	})
}

// TestMuxServerCloseWhileOpening closes streams as soon as they are opened,
// as a dial given up does: the daemon is left with no connection of theirs.
func TestMuxServerCloseWhileOpening(t *testing.T) {
	t.Parallel()
	eachMuxServer(t, func(t *testing.T, p *muxPeer, ln net.Listener) {
		const n = 20
		for id := range uint32(n) {
			p.send(muxOpOpen, id, nil)
			p.send(muxOpClose, id, nil)
		}
		// One left open tells when every one before it was handled.
		p.send(muxOpOpen, n, nil)
		p.send(muxOpData, n, []byte("last"))
		p.send(muxOpEOF, n, nil)
		for {
			conn, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
			got, err := io.ReadAll(conn)
			conn.Close()
			if string(got) == "last" {
				return
			}
			if err != nil || len(got) > 0 {
				t.Fatalf("a closed stream's connection: %q, %v; want its end", got, err)
			}
		}
	})
}
