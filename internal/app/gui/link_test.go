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

	"github.com/ironpark/mako/internal/app/gui/signal"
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
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", State: state}})
		m.sessions.dialing["s"] = true // showTab's own attach
		m.showTab("s")
		delete(m.sessions.dialing, "s")
		m.sessions.conns["s"] = conn
		m.attachVisible()
		if redialed := m.sessions.dialing["s"] && m.sessions.conns["s"] == nil; redialed != (state == protocol.StateRunning) {
			t.Fatalf("%s: redialed=%v", state, redialed)
		}
		conn.Close()
		delete(m.sessions.conns, "s")
		delete(m.sessions.dialing, "s")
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
	m := &model{sessions: &sessionViewState{redials: map[string]redial{}}}
	if !m.redialDue("s") {
		t.Fatal("a first dial waited")
	}
	if m.redialDue("s") {
		t.Fatal("a dial again did not wait")
	}
	var waits []time.Duration
	for range 8 {
		r := m.sessions.redials["s"]
		r.next = time.Now().Add(-time.Millisecond)
		m.sessions.redials["s"] = r
		m.redialDue("s")
		waits = append(waits, m.sessions.redials["s"].delay)
	}
	if waits[0] != 2*redialMin || waits[len(waits)-1] != redialMax {
		t.Fatalf("waits %v", waits)
	}
	r := m.sessions.redials["s"]
	r.next = time.Now().Add(-redialMax)
	m.sessions.redials["s"] = r
	m.heldUp("s")
	if _, ok := m.sessions.redials["s"]; ok {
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

// flakyDaemon listens at a socket of its own and greets each connection:
// it answers a Tunnel and then echoes the tunnel's bytes, and cuts off any
// other request, as a daemon too busy to answer the poll or the watch.
// stop takes the daemon away, as when it exits, leaving the connections it
// holds open.
func flakyDaemon(t *testing.T) (sock string, stop func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "mk") // short: a socket's path is
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock = filepath.Join(dir, "d.sock")
	ln, err := transport.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				s := transport.NewStream(conn)
				if _, err := protocol.ReadFrame(s); err != nil {
					return
				}
				_ = s.Send(protocol.TypeWelcome, "", &protocol.Welcome{Node: &protocol.Node{Id: "d"}})
				env, err := protocol.ReadFrame(s)
				if err != nil || env.Type() != protocol.TypeTunnel {
					return
				}
				_ = s.Send(protocol.TypeTunneled, env.GetId(), &protocol.Tunneled{})
				_, _ = io.Copy(conn, conn)
			}(conn)
		}
	}()
	return sock, func() { ln.Close() }
}

// echoes reports whether rw sends back what is written to it, in time.
func echoes(rw io.ReadWriter) bool {
	done := make(chan bool, 1)
	go func() {
		buf := make([]byte, 4)
		_, err := rw.Write([]byte("ping"))
		if err == nil {
			_, err = io.ReadFull(rw, buf)
		}
		done <- err == nil && string(buf) == "ping"
	}()
	select {
	case ok := <-done:
		return ok
	case <-time.After(2 * time.Second):
		return false
	}
}

// linkedModel is a window linked to the daemon at sock, holding a tunnel
// through the link's client, as a terminal or a forwarded port does.
func linkedModel(t *testing.T, sock string) (*model, io.ReadWriteCloser) {
	t.Helper()
	m := newModel(config.Default(), sock)
	m.post = func(func()) {}
	m.link.setLinked(true)
	c, err := m.link.client(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tun, err := c.Tunnel(context.Background(), &protocol.Tunnel{Port: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tun.Close() })
	if !echoes(tun) {
		t.Fatal("the tunnel does not carry bytes")
	}
	return m, tun
}

// A poll the daemon fails to answer keeps the link's client, and the
// streams open through it; a poll that finds the daemon gone drops the
// client, and those streams with it.
func TestAFailedPollLeavesTheLinksStreamsOpen(t *testing.T) {
	sock, stop := flakyDaemon(t)
	m, tun := linkedModel(t, sock)
	c := m.link.cli

	for range 3 {
		m.poll(context.Background())
	}
	if m.link.cli != c {
		t.Fatal("a poll the daemon cut off dropped the link's client")
	}
	if !echoes(tun) {
		t.Fatal("a poll the daemon cut off cut the tunnel")
	}

	stop()
	m.poll(context.Background())
	if m.link.cli != nil {
		t.Fatal("a poll that found the daemon gone kept the link's client")
	}
	if echoes(tun) {
		t.Fatal("the tunnel outlived the daemon's going")
	}
}

// A watch stream the daemon cuts off is watched again, keeping the link's
// client and the streams open through it.
func TestABrokenWatchLeavesTheLinksStreamsOpen(t *testing.T) {
	sock, _ := flakyDaemon(t)
	m, tun := linkedModel(t, sock)
	c := m.link.cli

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	m.watch(ctx) // cut off at once, then again a second later
	if m.link.cli != c {
		t.Fatal("a watch the daemon cut off dropped the link's client")
	}
	if !echoes(tun) {
		t.Fatal("a watch the daemon cut off cut the tunnel")
	}
}

// Pointing the link elsewhere hangs up the streams open through it.
func TestRetargetingTheLinkClosesItsStreams(t *testing.T) {
	sock, _ := flakyDaemon(t)
	m, tun := linkedModel(t, sock)
	m.link.hangUp()
	if echoes(tun) {
		t.Fatal("the tunnel outlived the link's hang-up")
	}
}

// Watch-triggered soon signals run immediately when quiet, coalesce bursts
// within minGap into one trailing poll, and still allow urgent kicks through.
func TestRunPollLoopCoalescesWatchSignalsAndPreservesUrgentKick(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	kick := make(chan struct{}, 1)
	soon := make(chan struct{}, 1)
	polled := make(chan time.Time, 16)
	const minGap = 80 * time.Millisecond

	done := make(chan struct{})
	go func() {
		defer close(done)
		runPollLoop(ctx, kick, soon, func() time.Duration { return time.Hour }, minGap, func() {
			polled <- time.Now()
		})
	}()

	waitPoll := func(within time.Duration) time.Time {
		t.Helper()
		select {
		case at := <-polled:
			return at
		case <-time.After(within):
			t.Fatalf("expected poll within %v", within)
			return time.Time{}
		}
	}

	// 1. Initial poll runs immediately.
	t0 := waitPoll(time.Second)

	// 2. Burst of watch notifications within minGap coalesces into ONE trailing poll.
	for range 10 {
		select {
		case soon <- struct{}{}:
		default:
		}
		time.Sleep(3 * time.Millisecond)
	}
	t1 := waitPoll(time.Second)
	if gap := t1.Sub(t0); gap < minGap-15*time.Millisecond {
		t.Fatalf("burst was not coalesced: gap=%v, want >= %v", gap, minGap)
	}
	// No second trailing poll should follow after the coalesced one.
	select {
	case extra := <-polled:
		t.Fatalf("unexpected extra poll after coalesced burst (+%v)", extra.Sub(t1))
	case <-time.After(minGap + 30*time.Millisecond):
	}

	// 3. After quiet (>= minGap), a watch signal runs immediately.
	start := time.Now()
	soon <- struct{}{}
	t2 := waitPoll(time.Second)
	if latency := t2.Sub(start); latency >= minGap {
		t.Fatalf("quiet watch signal was delayed by %v, want immediate", latency)
	}

	// 4. Urgent kick bypasses minGap even when a soon cooldown is pending.
	soon <- struct{}{}
	time.Sleep(5 * time.Millisecond)
	urgentAt := time.Now()
	kick <- struct{}{}
	t3 := waitPoll(time.Second)
	if latency := t3.Sub(urgentAt); latency >= minGap/2 {
		t.Fatalf("urgent kick waited %v during watch cooldown", latency)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("poll loop did not exit on cancel")
	}
}
