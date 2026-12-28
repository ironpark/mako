//go:build !windows

package gui

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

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

// When a higher-priority signal lowers gap() while runPollLoopAdaptive is
// waiting in a longer no-op backoff, the pending timer shrinks immediately.
func TestRunPollLoopAdaptiveShrinksGapOnHigherPrioritySignal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	kick := make(chan struct{}, 1)
	soon := make(chan struct{}, 1)
	polled := make(chan time.Time, 16)
	const baseGap = 35 * time.Millisecond
	const longGap = 400 * time.Millisecond

	var curGap atomic.Int64
	curGap.Store(int64(longGap))

	done := make(chan struct{})
	go func() {
		defer close(done)
		runPollLoopAdaptive(ctx, kick, soon,
			func() time.Duration { return time.Hour },
			baseGap,
			func() time.Duration { return time.Duration(curGap.Load()) },
			func(bool) { polled <- time.Now() },
		)
	}()

	// Initial poll.
	<-polled

	// First soon schedules the long no-op backoff timer.
	soon <- struct{}{}
	time.Sleep(15 * time.Millisecond)

	// A non-session change resets the gap back to baseGap and re-signals soon.
	curGap.Store(int64(baseGap))
	shrunkAt := time.Now()
	soon <- struct{}{}

	select {
	case firedAt := <-polled:
		if wait := firedAt.Sub(shrunkAt); wait >= longGap/2 {
			t.Fatalf("shrunk gap waited %v, want << %v", wait, longGap)
		}
	case <-time.After(longGap):
		t.Fatal("poll did not fire after shrinking gap")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("adaptive poll loop did not exit on cancel")
	}
}

// Watch-triggered polls fetch only the domains reported in protocol.Changed,
// reuse unchanged SessionInfo pointers across polls, and back off consecutive
// no-op session polls (e.g. LastMessage-only churn) while resetting immediately
// on real changes or non-session updates.
func TestWatchPollFetchesOnlyChangedDomainsAndCanonicalizesSessions(t *testing.T) {
	dir, err := os.MkdirTemp("", "mk")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "d.sock")
	ln, err := transport.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var (
		mu          sync.Mutex
		sessionsVal = []*protocol.SessionInfo{
			{Id: "s1", NodeId: "local", Agent: "claude", Project: "/w/a", State: protocol.StateRunning, Title: "⠋ Working", LastMessage: protocol.Time(time.Date(2026, 12, 28, 12, 0, 5, 0, time.UTC))},
			{Id: "s2", NodeId: "local", Agent: "codex", Project: "/w/b", State: protocol.StateRunning, Title: "Idle"},
		}
		nodesCalls    atomic.Int32
		sessionsCalls atomic.Int32
		wsCalls       atomic.Int32
	)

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
				_ = s.Send(protocol.TypeWelcome, "", &protocol.Welcome{
					Node: &protocol.Node{Id: "local", Name: "local", Source: "self", Revision: protocol.Revision},
				})
				env, err := protocol.ReadFrame(s)
				if err != nil {
					return
				}
				switch env.Type() {
				case protocol.TypeListNodes:
					nodesCalls.Add(1)
					_ = s.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{
						Nodes: []*protocol.Node{{Id: "local", Name: "local", Source: "self", Revision: protocol.Revision, LastSeen: protocol.Time(time.Now())}},
					})
				case protocol.TypeListSess:
					sessionsCalls.Add(1)
					mu.Lock()
					list := make([]*protocol.SessionInfo, len(sessionsVal))
					for i, item := range sessionsVal {
						list[i] = proto.CloneOf(item)
					}
					mu.Unlock()
					_ = s.Send(protocol.TypeSessions, env.GetId(), &protocol.Sessions{Sessions: list})
				case protocol.TypeGetWorkspace:
					wsCalls.Add(1)
					_ = s.Send(protocol.TypeWorkspace, env.GetId(), &protocol.Workspace{State: &protocol.WorkspaceState{}})
				default:
					_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Code: protocol.CodeUnsupported, Message: "unsupported"})
				}
			}(conn)
		}
	}()

	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), sock)
	m.post = func(fn func()) { fn() }
	m.link.setLinked(true)
	m.link.watching.Store(true)

	// 1. Initial poll fetches nodes, sessions, and workspace (all stale on init).
	m.pollWith(context.Background(), false)
	if nodesCalls.Load() != 1 || sessionsCalls.Load() != 1 || wsCalls.Load() != 1 {
		t.Fatalf("initial poll calls: nodes=%d sessions=%d ws=%d, want 1,1,1", nodesCalls.Load(), sessionsCalls.Load(), wsCalls.Load())
	}
	firstList := m.sessions.peekList()
	if len(firstList) != 2 {
		t.Fatalf("initial sessions = %d, want 2", len(firstList))
	}

	// 2. Workspace-only change fetches ONLY workspace (no Nodes or ListSessions).
	m.link.wsStale.Store(true)
	m.pollWith(context.Background(), false)
	if nodesCalls.Load() != 1 || sessionsCalls.Load() != 1 || wsCalls.Load() != 2 {
		t.Fatalf("workspace-only poll calls: nodes=%d sessions=%d ws=%d, want 1,1,2", nodesCalls.Load(), sessionsCalls.Load(), wsCalls.Load())
	}

	// 3. Session-only change with only LastMessage (same minute) and spinner
	// title moving: skips Nodes, reuses exact SessionInfo pointers, and
	// increments no-op backoff gap.
	mu.Lock()
	sessionsVal[0].Title = "⠙ Working"
	sessionsVal[0].LastMessage = protocol.Time(time.Date(2026, 12, 28, 12, 0, 42, 0, time.UTC))
	mu.Unlock()
	m.link.sessionsStale.Store(true)
	m.pollWith(context.Background(), false)
	if nodesCalls.Load() != 1 || sessionsCalls.Load() != 2 {
		t.Fatalf("session-only poll calls: nodes=%d sessions=%d, want 1,2", nodesCalls.Load(), sessionsCalls.Load())
	}
	secondList := m.sessions.peekList()
	if secondList[0] != firstList[0] || secondList[1] != firstList[1] {
		t.Fatal("unchanged normalized sessions did not reuse previous pointers")
	}
	if got := m.link.watchGap(); got <= pollWatchGap {
		t.Fatalf("watchGap after no-op session poll = %v, want > %v", got, pollWatchGap)
	}

	// 4. Non-session stale flag immediately resets watchGap back to pollWatchGap.
	m.link.wsStale.Store(true)
	if got := m.link.watchGap(); got != pollWatchGap {
		t.Fatalf("watchGap with wsStale = %v, want %v", got, pollWatchGap)
	}
	m.link.wsStale.Store(false)

	// 5. Real change in 1 of 2 sessions replaces only that pointer and resets backoff.
	mu.Lock()
	sessionsVal[1].Status = protocol.AgentWorking
	mu.Unlock()
	m.link.sessionsStale.Store(true)
	m.pollWith(context.Background(), false)
	thirdList := m.sessions.peekList()
	if thirdList[0] != firstList[0] {
		t.Fatal("unchanged session s1 lost pointer reuse when s2 changed")
	}
	if thirdList[1] == firstList[1] || thirdList[1].GetStatus() != protocol.AgentWorking {
		t.Fatalf("changed session s2 was not updated: status=%q", thirdList[1].GetStatus())
	}
	if got := m.link.watchGap(); got != pollWatchGap {
		t.Fatalf("watchGap after real session change = %v, want %v", got, pollWatchGap)
	}

	// 5b. Flipping Unlogged updates Logged and resets backoff without churning
	// the canonicalized SessionInfo pointer.
	if got := signal.Peek(m.sessions.Logged); !got["s1"] || got["s2"] {
		t.Fatalf("Logged before Unlogged flip = %v, want s1=true s2=false", got)
	}
	m.link.noopStreak.Store(2)
	mu.Lock()
	sessionsVal[0].Unlogged = true
	mu.Unlock()
	m.link.sessionsStale.Store(true)
	m.pollWith(context.Background(), false)
	if got := signal.Peek(m.sessions.Logged); got["s1"] || got["s2"] {
		t.Fatalf("Logged after Unlogged=true = %v, want empty", got)
	}
	if fourthList := m.sessions.peekList(); fourthList[0] != firstList[0] {
		t.Fatal("Unlogged-only flip churned SessionInfo pointer")
	}
	if got := m.link.watchGap(); got != pollWatchGap {
		t.Fatalf("watchGap after Logged change = %v, want %v", got, pollWatchGap)
	}

	// 6. Node-only change fetches ONLY Nodes (no ListSessions).
	m.link.nodesStale.Store(true)
	m.pollWith(context.Background(), false)
	if nodesCalls.Load() != 2 || sessionsCalls.Load() != 4 {
		t.Fatalf("node-only poll calls: nodes=%d sessions=%d, want 2,4", nodesCalls.Load(), sessionsCalls.Load())
	}

	// 7. pollNow() forces both Nodes and ListSessions on the next poll.
	m.link.pollNow()
	m.pollWith(context.Background(), false)
	if nodesCalls.Load() != 3 || sessionsCalls.Load() != 5 {
		t.Fatalf("pollNow poll calls: nodes=%d sessions=%d, want 3,5", nodesCalls.Load(), sessionsCalls.Load())
	}
}

// Steady-state canonicalizeProtoSlice across 54 realistic SessionInfo structs
// reuses prior pointers and scratch/wire buffers with zero heap allocations.
func TestCanonicalizeProtoSliceSteadyStateZeroAllocs(t *testing.T) {
	makeBatch := func() []*protocol.SessionInfo {
		out := make([]*protocol.SessionInfo, 54)
		for i := range out {
			out[i] = &protocol.SessionInfo{
				Id:        "s-" + string(rune('a'+i%26)) + "-" + string(rune('0'+i/26)),
				NodeId:    "local",
				Agent:     "claude",
				Project:   "/w/repo",
				Repo:      "/w/repo",
				Owner:     "github.com/acme",
				Remote:    "github.com/acme/repo",
				State:     protocol.StateRunning,
				Status:    protocol.AgentWorking,
				Title:     "Working on task",
				Busy:      i%2 == 0,
				Turns:     uint64(i + 1),
				StartedAt: protocol.Time(time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)),
			}
		}
		return out
	}

	var cache map[string]cachedProto[*protocol.SessionInfo]
	var scratch []byte
	var seq uint64
	first := makeBatch()
	seq++
	canonicalizeProtoSlice(first, (*protocol.SessionInfo).GetId, &cache, &scratch, seq)

	// Re-run with fresh SessionInfo structs that have identical content.
	fresh := makeBatch()
	probe := make([]*protocol.SessionInfo, len(fresh))
	allocs := testing.AllocsPerRun(50, func() {
		copy(probe, fresh)
		seq++
		canonicalizeProtoSlice(probe, (*protocol.SessionInfo).GetId, &cache, &scratch, seq)
	})
	if allocs != 0 {
		t.Fatalf("canonicalizeProtoSlice allocated %v allocs/run in steady state, want 0", allocs)
	}
	for i := range first {
		if probe[i] != first[i] {
			t.Fatalf("session %d pointer was not reused", i)
		}
	}
}

// Conn.Self updates immediately on the same *client.Client when the daemon's
// Welcome Node changes (e.g. Name or Agents metadata), while reusing the prior
// pointer when Welcome metadata is unchanged.
func TestPollUpdatesConnSelfWhenWelcomeNodeChangesOnSameClient(t *testing.T) {
	dir, err := os.MkdirTemp("", "mk")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "d.sock")
	ln, err := transport.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var mu sync.Mutex
	welcomeNode := &protocol.Node{
		Id:       "local",
		Name:     "before-rename",
		Source:   "self",
		Revision: protocol.Revision,
		Agents:   []*protocol.AgentInfo{{Name: "claude", Model: "sonnet"}},
	}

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
				mu.Lock()
				n := proto.CloneOf(welcomeNode)
				mu.Unlock()
				n.LastSeen = protocol.Time(time.Now())
				_ = s.Send(protocol.TypeWelcome, "", &protocol.Welcome{Node: n})
				env, err := protocol.ReadFrame(s)
				if err != nil {
					return
				}
				switch env.Type() {
				case protocol.TypeListNodes:
					_ = s.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{Nodes: []*protocol.Node{n}})
				case protocol.TypeListSess:
					_ = s.Send(protocol.TypeSessions, env.GetId(), &protocol.Sessions{})
				default:
					_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Code: protocol.CodeUnsupported, Message: "unsupported"})
				}
			}(conn)
		}
	}()

	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), sock)
	m.post = func(fn func()) { fn() }
	m.link.setLinked(true)
	m.link.watching.Store(true)

	// Initial poll establishes client and Self.
	m.pollWith(context.Background(), false)
	cli := m.link.cli
	firstSelf := m.sessions.peekConn().Self
	if firstSelf.GetName() != "before-rename" || len(firstSelf.GetAgents()) != 1 || firstSelf.GetAgents()[0].GetModel() != "sonnet" {
		t.Fatalf("initial Self = %+v", firstSelf)
	}

	// Unchanged Welcome (only LastSeen moved) reuses exact prior Self pointer.
	m.link.nodesStale.Store(true)
	m.pollWith(context.Background(), false)
	if m.link.cli != cli {
		t.Fatal("client changed unexpectedly")
	}
	if m.sessions.peekConn().Self != firstSelf {
		t.Fatal("unchanged Welcome Self did not reuse prior pointer")
	}

	// Daemon updates Name and agent model in Welcome on the same client.
	mu.Lock()
	welcomeNode.Name = "after-rename"
	welcomeNode.Agents = []*protocol.AgentInfo{{Name: "claude", Model: "opus"}}
	mu.Unlock()
	m.link.nodesStale.Store(true)
	m.pollWith(context.Background(), false)
	if m.link.cli != cli {
		t.Fatal("client changed unexpectedly")
	}
	updated := m.sessions.peekConn().Self
	if updated == firstSelf || updated.GetName() != "after-rename" || updated.GetAgents()[0].GetModel() != "opus" {
		t.Fatalf("Self was not refreshed on same client: %+v", updated)
	}
}

// Partial RPC failures (including periodic failures and unreachable errors
// after Workspace already succeeded) restore pending stale flags, and lost()
// marks domains stale so reconnect polls recover cleanly and clear Conn.Err.
func TestPollRestoresStaleFlagsOnPartialFailureAndLostClient(t *testing.T) {
	dir, err := os.MkdirTemp("", "mk")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "d.sock")
	ln, err := transport.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var (
		failSessions atomic.Bool
		closeOnWS    atomic.Bool
		wsCalls      atomic.Int32
	)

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
				_ = s.Send(protocol.TypeWelcome, "", &protocol.Welcome{
					Node: &protocol.Node{Id: "local", Name: "local", Source: "self", Revision: protocol.Revision},
				})
				env, err := protocol.ReadFrame(s)
				if err != nil {
					return
				}
				switch env.Type() {
				case protocol.TypeListNodes:
					_ = s.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{
						Nodes: []*protocol.Node{{Id: "local", Name: "local", Source: "self", Revision: protocol.Revision, LastSeen: protocol.Time(time.Now())}},
					})
				case protocol.TypeListSess:
					if failSessions.Load() {
						return // cut off mid-request (transient error)
					}
					_ = s.Send(protocol.TypeSessions, env.GetId(), &protocol.Sessions{})
				case protocol.TypeGetWorkspace:
					wsCalls.Add(1)
					if closeOnWS.Swap(false) {
						// Close listener before replying so the immediately
						// following Access RPC deterministically hits Unreachable.
						_ = ln.Close()
					}
					_ = s.Send(protocol.TypeWorkspace, env.GetId(), &protocol.Workspace{State: &protocol.WorkspaceState{}})
				default:
					_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Code: protocol.CodeUnsupported, Message: "unsupported"})
				}
			}(conn)
		}
	}()

	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), sock)
	m.post = func(fn func()) { fn() }
	m.link.setLinked(true)
	m.link.watching.Store(true)

	// 1. Initial poll succeeds and clears stale flags.
	m.pollWith(context.Background(), false)
	if !m.sessions.peekConn().OK || m.sessions.peekConn().Err != "" {
		t.Fatalf("initial conn = %+v, want OK without Err", m.sessions.peekConn())
	}

	// 2. A periodic poll whose ListSessions fails transiently must set Conn.Err
	// AND re-arm nodesStale and sessionsStale so the very next poll retries
	// immediately and clears Conn.Err.
	failSessions.Store(true)
	m.pollWith(context.Background(), true)
	if m.sessions.peekConn().Err == "" {
		t.Fatal("expected Conn.Err after failed periodic ListSessions")
	}
	if !m.link.nodesStale.Load() || !m.link.sessionsStale.Load() {
		t.Fatalf("failed periodic poll dropped stale flags: nodesStale=%v sessionsStale=%v", m.link.nodesStale.Load(), m.link.sessionsStale.Load())
	}
	failSessions.Store(false)
	m.pollWith(context.Background(), false)
	if !m.sessions.peekConn().OK || m.sessions.peekConn().Err != "" {
		t.Fatalf("conn did not recover on next non-periodic poll: %+v", m.sessions.peekConn())
	}

	// 3. Workspace succeeds, then Access hits Unreachable: lost() must mark all
	// domains stale (including wsStale so the unpublished workspace is not dropped).
	closeOnWS.Store(true)
	m.link.wsStale.Store(true)
	m.link.accessStale.Store(true)
	m.pollWith(context.Background(), false)
	if m.link.cli != nil {
		t.Fatal("expected unreachable Access to drop link client")
	}
	if !m.link.wsStale.Load() || !m.link.accessStale.Load() || !m.link.nodesStale.Load() || !m.link.sessionsStale.Load() {
		t.Fatalf("stale flags not restored after unreachable partial poll: ws=%v access=%v nodes=%v sessions=%v",
			m.link.wsStale.Load(), m.link.accessStale.Load(), m.link.nodesStale.Load(), m.link.sessionsStale.Load())
	}
}
