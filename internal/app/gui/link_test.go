//go:build !windows

package gui

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// Pointing the link elsewhere, as the UI goroutine does, does not wait out
// a worker's dial to a daemon that takes the connection and never answers.
func TestRetargetingDoesNotWaitOutADial(t *testing.T) {
	dir, err := os.MkdirTemp("", "mk") // short: a socket's path is
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close() // held, and never answered
		}
	}()

	l := newDaemonLink(sock, "")
	l.setLinked(true)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := l.client(ctx)
		done <- err
	}()
	time.Sleep(100 * time.Millisecond) // the dial is under way
	start := time.Now()
	l.setDaemon(filepath.Join(dir, "elsewhere"))
	if took := time.Since(start); took > 200*time.Millisecond {
		t.Fatalf("retargeting waited %v for the dial", took)
	}
	if err := <-done; err == nil {
		t.Fatal("a client was kept from a daemon that never answered")
	}
}

// A visible tab whose stream broke off, as every stream does when a poll
// loses the daemon, is dialed again by the next attachVisible; one whose
// session exited is left as it is.
func TestAttachVisibleRedialsAFailedTerminal(t *testing.T) {
	m := newModel(config.Default(), "")
	m.post = func(func()) {}
	m.link.setDaemon(filepath.Join(t.TempDir(), "none"))
	for _, state := range []protocol.SessionState{protocol.StateRunning, protocol.StateExited} {
		link := newFakeLink()
		conn, err := newTermConn("s", link, 80, 24, func() {})
		if err != nil {
			t.Fatal(err)
		}
		close(link.in)
		for !conn.Failed() {
			time.Sleep(time.Millisecond)
		}
		m.Sessions.Set([]*protocol.SessionInfo{{Id: "s", State: state}})
		m.dialing["s"] = true // showTab's own attach
		m.showTab("s")
		delete(m.dialing, "s")
		m.conns["s"] = conn
		m.attachVisible()
		if redialed := m.dialing["s"] && m.conns["s"] == nil; redialed != (state == protocol.StateRunning) {
			t.Fatalf("%s: redialed=%v", state, redialed)
		}
		conn.Close()
		delete(m.conns, "s")
		delete(m.dialing, "s")
	}
}

// The daemon's refusals are told apart from requests failing on the way,
// which the poll asks again.
func TestAskAgainTellsAnswersFromFailures(t *testing.T) {
	var stale atomic.Bool
	for _, e := range []*protocol.Error{{Message: "the mesh is off on this node"}, {Code: protocol.CodeUnsupported, Message: "unsupported"}} {
		_, err := transport.Reply[*protocol.AccessInfo](&protocol.Envelope{Body: &protocol.Envelope_Error{Error: e}})
		if err == nil || askAgain(&stale, true, err) || stale.Load() {
			t.Fatalf("%v is not taken for the daemon's answer", err)
		}
	}
	for _, err := range []error{context.DeadlineExceeded, io.EOF, net.ErrClosed} {
		stale.Store(false)
		if !askAgain(&stale, true, err) || !stale.Load() {
			t.Fatalf("%v is taken for the daemon's answer", err)
		}
	}
}

// A terminal dialed of itself again and again waits longer each time, up
// to redialMax, and starts over once one has held that long.
func TestRedialsBackOff(t *testing.T) {
	m := &model{redials: map[string]redial{}}
	if !m.redialDue("s") {
		t.Fatal("a first dial waited")
	}
	if m.redialDue("s") {
		t.Fatal("a dial again did not wait")
	}
	var waits []time.Duration
	for range 8 {
		r := m.redials["s"]
		r.next = time.Now().Add(-time.Millisecond)
		m.redials["s"] = r
		m.redialDue("s")
		waits = append(waits, m.redials["s"].delay)
	}
	if waits[0] != 2*redialMin || waits[len(waits)-1] != redialMax {
		t.Fatalf("waits %v", waits)
	}
	r := m.redials["s"]
	r.next = time.Now().Add(-redialMax)
	m.redials["s"] = r
	m.heldUp("s")
	if _, ok := m.redials["s"]; ok {
		t.Fatal("a terminal that held kept its wait")
	}
}

// client waits while link is pending rather than dialing a non-existent socket,
// then dials once linked is set.
func TestClientWaitsForLinkedBeforeDialing(t *testing.T) {
	dir, err := os.MkdirTemp("", "mk")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "d.sock")

	l := newDaemonLink(sock, "")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := l.client(ctx)
		done <- err
	}()

	// The client dial should be waiting on linkPending, not failing immediately.
	select {
	case err := <-done:
		t.Fatalf("client did not wait for linked: got %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	// Now bring up listener and set linked.
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				s := transport.NewStream(c)
				_, _ = s.Recv()
				_ = s.Send(protocol.TypeWelcome, "", &protocol.Welcome{Node: &protocol.Node{Id: "test"}})
			}(c)
		}
	}()

	l.setLinked(true)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("client failed after setLinked: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("client timed out waiting for dial")
	}
}
