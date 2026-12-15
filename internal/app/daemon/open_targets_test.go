package daemon

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/helper"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestOpenTargetSingleConsumerRoutingAndDedup(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d := meshDaemon(t, "local")
	c := dialDaemon(t, d)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Before any watcher connects, OpenTarget reports Delivered=false.
	res, err := c.OpenTarget(ctx, &protocol.OpenTarget{
		SessionId: "sess-a",
		Kind:      protocol.OpenKindURL,
		Target:    "https://example.com/nobody-listening",
	})
	if err != nil {
		t.Fatalf("OpenTarget without watchers: %v", err)
	}
	if res.GetDelivered() || res.GetSubscribers() != 0 {
		t.Fatalf("expected Delivered=false with 0 subscribers, got %+v", res)
	}

	readySess := make(chan struct{})
	eventsSess := make(chan *protocol.OpenTargetEvent, 8)
	watchCtx1, stopWatch1 := context.WithCancel(ctx)
	defer stopWatch1()
	go func() {
		_ = c.WatchOpenTargets(watchCtx1, &protocol.WatchOpenTargets{SessionId: "sess-a"}, func() {
			close(readySess)
		}, func(ev *protocol.OpenTargetEvent) {
			eventsSess <- ev
		})
	}()

	readyAll := make(chan struct{})
	eventsAll := make(chan *protocol.OpenTargetEvent, 8)
	watchCtx2, stopWatch2 := context.WithCancel(ctx)
	defer stopWatch2()
	go func() {
		_ = c.WatchOpenTargets(watchCtx2, &protocol.WatchOpenTargets{}, func() {
			close(readyAll)
		}, func(ev *protocol.OpenTargetEvent) {
			eventsAll <- ev
		})
	}()

	select {
	case <-readySess:
	case <-ctx.Done():
		t.Fatal("session watcher did not become ready")
	}
	select {
	case <-readyAll:
	case <-ctx.Done():
		t.Fatal("wildcard watcher did not become ready")
	}

	// Event for sess-b reaches wildcard watcher only (1 subscriber).
	resB, err := c.OpenTarget(ctx, &protocol.OpenTarget{
		SessionId: "sess-b",
		Kind:      protocol.OpenKindURL,
		Target:    "https://example.com/for-b",
	})
	if err != nil {
		t.Fatalf("OpenTarget sess-b: %v", err)
	}
	if !resB.GetDelivered() || resB.GetSubscribers() != 1 {
		t.Fatalf("expected 1 subscriber for sess-b, got %+v", resB)
	}
	select {
	case ev := <-eventsAll:
		if ev.GetTarget() != "https://example.com/for-b" || ev.GetSessionId() != "sess-b" {
			t.Fatalf("unexpected wildcard event: %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("wildcard watcher missed sess-b event")
	}
	select {
	case ev := <-eventsSess:
		t.Fatalf("sess-a watcher unexpectedly received sess-b event: %+v", ev)
	default:
	}

	// Event for sess-a routes to the session-specific watcher ONLY (single-consumer
	// routing prevents opening duplicate tabs or colliding on OAuth ports).
	resA, err := c.OpenTarget(ctx, &protocol.OpenTarget{
		SessionId: "sess-a",
		Kind:      protocol.OpenKindURL,
		Target:    "http://localhost:4321/oauth",
		EventId:   "dedup-event-1",
	})
	if err != nil {
		t.Fatalf("OpenTarget sess-a: %v", err)
	}
	if !resA.GetDelivered() || resA.GetSubscribers() != 1 {
		t.Fatalf("expected single-consumer delivery (1 subscriber) for sess-a, got %+v", resA)
	}
	select {
	case ev := <-eventsSess:
		if ev.GetTarget() != "http://localhost:4321/oauth" || ev.GetOriginNodeId() != d.config().NodeID {
			t.Fatalf("sess-a received unexpected event: %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("sess-a watcher missed sess-a event")
	}
	select {
	case ev := <-eventsAll:
		t.Fatalf("wildcard watcher must not receive duplicate event when session watcher matched: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}

	// Re-sending the same EventId is deduplicated.
	resDup, err := c.OpenTarget(ctx, &protocol.OpenTarget{
		SessionId: "sess-a",
		Kind:      protocol.OpenKindURL,
		Target:    "http://localhost:4321/oauth",
		EventId:   "dedup-event-1",
	})
	if err != nil {
		t.Fatalf("OpenTarget duplicate: %v", err)
	}
	if resDup.GetDelivered() {
		t.Fatalf("expected duplicate EventId to return Delivered=false, got %+v", resDup)
	}
}

func TestOpenTargetRelaysAcrossLinkedDaemons(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	server := meshDaemon(t, "server")
	laptop := meshDaemon(t, "laptop", p2pAddr(server))
	letIn(t, server, laptop)
	addSession(t, server, "remote-sess")

	fromLaptop := dialDaemon(t, laptop)
	fromServer := dialDaemon(t, server)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	waitFor(t, "server session visible on laptop", func() bool {
		return lists(ctx, fromLaptop, "remote-sess")
	})

	ready := make(chan struct{})
	events := make(chan *protocol.OpenTargetEvent, 4)
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	go func() {
		_ = fromLaptop.WatchOpenTargets(watchCtx, &protocol.WatchOpenTargets{SessionId: "remote-sess"}, func() {
			close(ready)
		}, func(ev *protocol.OpenTargetEvent) {
			events <- ev
		})
	}()

	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("laptop WatchOpenTargets did not become ready")
	}

	res, err := fromServer.OpenTarget(ctx, &protocol.OpenTarget{
		SessionId: "remote-sess",
		Kind:      protocol.OpenKindURL,
		Target:    "http://localhost:8912/oauth/callback?state=ok",
	})
	if err != nil {
		t.Fatalf("server OpenTarget: %v", err)
	}
	if !res.GetDelivered() {
		t.Fatalf("expected server OpenTarget Delivered=true via laptop pull watch, got %+v", res)
	}

	select {
	case ev := <-events:
		if ev.GetTarget() != "http://localhost:8912/oauth/callback?state=ok" {
			t.Fatalf("Target = %q", ev.GetTarget())
		}
		if ev.GetOriginNodeId() != server.config().NodeID {
			t.Fatalf("OriginNodeId = %q, want server %q", ev.GetOriginNodeId(), server.config().NodeID)
		}
		if ev.GetSessionId() != "remote-sess" {
			t.Fatalf("SessionId = %q, want remote-sess", ev.GetSessionId())
		}
	case <-ctx.Done():
		t.Fatal("laptop did not receive remote OpenTargetEvent")
	}
}

func TestOpenTargetPushFallbackReverseTrust(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	desktop := meshDaemon(t, "desktop")
	worker := meshDaemon(t, "worker", p2pAddr(desktop))
	letIn(t, desktop, worker)
	addSession(t, desktop, "on-desktop")

	fromDesktop := dialDaemon(t, desktop)
	fromWorker := dialDaemon(t, worker)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	waitFor(t, "worker routing to desktop", func() bool {
		return lists(ctx, fromWorker, "on-desktop")
	})

	ready := make(chan struct{})
	events := make(chan *protocol.OpenTargetEvent, 4)
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	go func() {
		_ = fromDesktop.WatchOpenTargets(watchCtx, &protocol.WatchOpenTargets{}, func() {
			close(ready)
		}, func(ev *protocol.OpenTargetEvent) {
			events <- ev
		})
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("desktop WatchOpenTargets did not become ready")
	}

	res, err := fromWorker.OpenTarget(ctx, &protocol.OpenTarget{
		SessionId: "worker-sess",
		Kind:      protocol.OpenKindFile,
		Target:    "/tmp/artifact.pdf",
	})
	if err != nil {
		t.Fatalf("worker OpenTarget: %v", err)
	}
	if !res.GetDelivered() {
		t.Fatalf("expected push fallback Delivered=true, got %+v", res)
	}
	select {
	case ev := <-events:
		if ev.GetKind() != protocol.OpenKindFile || ev.GetTarget() != "/tmp/artifact.pdf" || ev.GetOriginNodeId() != worker.config().NodeID {
			t.Fatalf("unexpected pushed event: %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("desktop did not receive pushed OpenTargetEvent")
	}
}

// A peer cannot spoof the receiving node, an SSH host, an empty origin, or
// another known peer as an open event's origin.
func TestOpenTargetOriginIsNotTakenFromAPeer(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	desktop := meshDaemon(t, "desktop")
	vault := meshDaemon(t, "vault", p2pAddr(desktop))
	worker := meshDaemon(t, "worker", p2pAddr(desktop))
	letIn(t, desktop, worker)
	letIn(t, vault, desktop) // desktop reaches vault directly
	addSession(t, desktop, "on-desktop")
	addSession(t, vault, "on-vault")

	fromDesktop := dialDaemon(t, desktop)
	fromWorker := dialDaemon(t, worker)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	waitFor(t, "worker routing to desktop", func() bool {
		return lists(ctx, fromWorker, "on-desktop")
	})
	waitFor(t, "desktop routing to vault", func() bool {
		return lists(ctx, fromDesktop, "on-vault")
	})

	ready := make(chan struct{})
	events := make(chan *protocol.OpenTargetEvent, 4)
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	go func() {
		_ = fromDesktop.WatchOpenTargets(watchCtx, &protocol.WatchOpenTargets{}, func() {
			close(ready)
		}, func(ev *protocol.OpenTargetEvent) {
			events <- ev
		})
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("desktop WatchOpenTargets did not become ready")
	}

	self := desktop.config().NodeID
	for _, spoof := range []string{self, "ssh:prod", vault.config().NodeID} {
		res, err := fromWorker.OpenTarget(ctx, &protocol.OpenTarget{
			NodeId:       self,
			Kind:         protocol.OpenKindFile,
			Target:       "/etc/passwd",
			OriginNodeId: spoof,
		})
		if err == nil && res.GetDelivered() {
			t.Fatalf("spoofed origin %q was delivered: %+v", spoof, res)
		}
	}

	if got := desktop.remoteOpenOrigin(self, worker.config().NodeID); got != worker.config().NodeID {
		t.Fatalf("a relayed event keeps the receiver as its origin: %q", got)
	}
	if got := desktop.remoteOpenOrigin("ssh:prod", worker.config().NodeID); got != worker.config().NodeID {
		t.Fatalf("a relayed event keeps an SSH host as its origin: %q", got)
	}
	if got := desktop.remoteOpenOrigin("elsewhere", worker.config().NodeID); got != "elsewhere" {
		t.Fatalf("a relayed event lost its origin: %q", got)
	}
	select {
	case ev := <-events:
		t.Fatalf("desktop received spoofed event %+v", ev)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestOpenTargetAHPLocalOnlyAndRevisionGate(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d := meshDaemon(t, "ahp-host")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	ahpClient, err := client.DialFunc(ctx, func(dctx context.Context) (net.Conn, error) {
		return d.DialAHPConn(dctx, true)
	})
	if err != nil {
		t.Fatalf("client.DialFunc(AHP): %v", err)
	}
	defer ahpClient.Close()

	// Local-only AHP must refuse remote NodeId and remote OriginNodeId on OpenTarget / WatchOpenTargets.
	if _, err := ahpClient.OpenTarget(ctx, &protocol.OpenTarget{
		NodeId: "remote-node",
		Kind:   protocol.OpenKindURL,
		Target: "https://example.com",
	}); err == nil {
		t.Fatal("expected localOnly AHP OpenTarget with remote NodeId to fail")
	}
	if _, err := ahpClient.OpenTarget(ctx, &protocol.OpenTarget{
		OriginNodeId: "remote-node",
		Kind:         protocol.OpenKindURL,
		Target:       "https://example.com",
	}); err == nil {
		t.Fatal("expected localOnly AHP OpenTarget with remote OriginNodeId to fail")
	}
	err = ahpClient.WatchOpenTargets(ctx, &protocol.WatchOpenTargets{NodeId: "remote-node"}, nil, func(*protocol.OpenTargetEvent) {})
	if err == nil {
		t.Fatal("expected localOnly AHP WatchOpenTargets with remote NodeId to fail")
	}

	// Revision 85 gate in streamFor rejects OpenTarget, WatchOpenTargets, and FileOp{Replace: true} against Rev 84 peers.
	d.peers.upsert(&protocol.Node{
		Id:       "old-rev84-peer",
		Name:     "old-box",
		Revision: protocol.RevisionSessionProcesses, // 84
	})
	for _, msg := range []routed{
		&protocol.OpenTarget{NodeId: "old-rev84-peer", Kind: protocol.OpenKindURL, Target: "https://example.com"},
		&protocol.WatchOpenTargets{NodeId: "old-rev84-peer"},
		&protocol.FileOp{NodeId: "old-rev84-peer", Op: protocol.FileRename, Path: "/tmp/a", To: "/tmp/b", Replace: true},
	} {
		if _, err := d.streamFor(ctx, msg); !protocol.HasCode(err, protocol.CodeUnsupported) {
			t.Fatalf("streamFor(%T) against Rev 84 peer = %v, want CodeUnsupported", msg, err)
		}
	}
}

func TestSessionEnvDefaultBrowserAndSingleWordMakoOpenShim(t *testing.T) {
	origPath := os.Getenv("PATH")
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.NodeID = "env-node"
	d := New(cfg, nil)
	d.clipTools = "" // isolate PATH under test

	binDir := t.TempDir()
	exeName := "mako-open"
	if runtime.GOOS == "windows" {
		exeName = "mako-open.cmd"
	}
	makoOpenBin := filepath.Join(binDir, exeName)
	if err := os.WriteFile(makoOpenBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	emptyDir := t.TempDir()

	// 1. BROWSER unset + mako-open on PATH -> single-word BROWSER=mako-open.
	t.Setenv("BROWSER", "")
	t.Setenv("PATH", binDir)
	launch1 := &agentspec.Launch{Command: []string{"sh"}}
	d.setSessionEnv("s-1", "", "", &protocol.OpenSession{Project: "/tmp/p"}, launch1)
	if got := launch1.Env["BROWSER"]; got != "mako-open" {
		t.Fatalf("BROWSER with mako-open on PATH = %q, want %q", got, "mako-open")
	}

	// 2. BROWSER unset + mako-open NOT on PATH -> BROWSER left unset.
	t.Setenv("PATH", emptyDir)
	launch2 := &agentspec.Launch{Command: []string{"sh"}}
	d.setSessionEnv("s-2", "", "", &protocol.OpenSession{Project: "/tmp/p"}, launch2)
	if got, ok := launch2.Env["BROWSER"]; ok {
		t.Fatalf("BROWSER without mako-open on PATH should be unset, got %q", got)
	}

	// 3. Ambient BROWSER set -> preserved (not overwritten).
	t.Setenv("PATH", binDir)
	t.Setenv("BROWSER", "firefox")
	launch3 := &agentspec.Launch{Command: []string{"sh"}}
	d.setSessionEnv("s-3", "", "", &protocol.OpenSession{Project: "/tmp/p"}, launch3)
	if got, ok := launch3.Env["BROWSER"]; ok {
		t.Fatalf("ambient BROWSER should not be overridden in launch.Env, got %q", got)
	}

	// 4. Explicit launch.Env BROWSER set -> preserved.
	t.Setenv("BROWSER", "")
	launch4 := &agentspec.Launch{
		Command: []string{"sh"},
		Env:     map[string]string{"BROWSER": "custom-browser"},
	}
	d.setSessionEnv("s-4", "", "", &protocol.OpenSession{Project: "/tmp/p"}, launch4)
	if got := launch4.Env["BROWSER"]; got != "custom-browser" {
		t.Fatalf("explicit launch.Env BROWSER = %q, want custom-browser", got)
	}

	// 5. End-to-end helper.RunAgentOpen over hooks.sock (what d.clipTools/mako-open executes).
	if runtime.GOOS == "windows" {
		return
	}
	t.Setenv("PATH", origPath)
	live := meshDaemon(t, "shim-host")
	c := dialDaemon(t, live)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	runDir, err := os.MkdirTemp("/tmp", "mako-open-shim")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	live.hookBinary = "/bin/makod"
	live.listenHooks(ctx, runDir)
	if _, err := os.Stat(filepath.Join(live.clipTools, "mako-open")); err != nil {
		t.Fatalf("expected single-word mako-open shim in clipTools: %v", err)
	}

	addSessionOf(t, live, "shim-sess", "claude")
	if err := live.giveHookToken("shim-sess"); err != nil {
		t.Fatal(err)
	}

	ready := make(chan struct{})
	events := make(chan *protocol.OpenTargetEvent, 4)
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	go func() {
		_ = c.WatchOpenTargets(watchCtx, &protocol.WatchOpenTargets{SessionId: "shim-sess"}, func() {
			close(ready)
		}, func(ev *protocol.OpenTargetEvent) {
			events <- ev
		})
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("shim watcher did not become ready")
	}

	t.Setenv("MAKO_SESSION", "shim-sess")
	var outBuf, errBuf bytes.Buffer
	code := helper.RunAgentOpen([]string{
		filepath.Join(runDir, "hooks.sock"),
		"https://accounts.google.com/o/oauth2/auth?redirect_uri=http%3A%2F%2Flocalhost%3A8085%2Fcb",
	}, strings.NewReader(""), &outBuf, &errBuf)
	if code != 0 {
		t.Fatalf("RunAgentOpen exit = %d, stderr = %s", code, errBuf.String())
	}
	select {
	case ev := <-events:
		if ev.GetSessionId() != "shim-sess" || !strings.HasPrefix(ev.GetTarget(), "https://accounts.google.com/") {
			t.Fatalf("unexpected event from mako-open shim: %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("watcher did not receive event from mako-open shim")
	}
}
