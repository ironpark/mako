package daemon

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestOpenTargetLocalSessionFilteringAndDedup(t *testing.T) {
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

	// Event for sess-a reaches both watchers (2 subscribers).
	resA, err := c.OpenTarget(ctx, &protocol.OpenTarget{
		SessionId: "sess-a",
		Kind:      protocol.OpenKindURL,
		Target:    "http://localhost:4321/oauth",
		EventId:   "dedup-event-1",
	})
	if err != nil {
		t.Fatalf("OpenTarget sess-a: %v", err)
	}
	if !resA.GetDelivered() || resA.GetSubscribers() != 2 {
		t.Fatalf("expected 2 subscribers for sess-a, got %+v", resA)
	}
	for name, ch := range map[string]chan *protocol.OpenTargetEvent{"sess-a": eventsSess, "wildcard": eventsAll} {
		select {
		case ev := <-ch:
			if ev.GetTarget() != "http://localhost:4321/oauth" || ev.GetOriginNodeId() != d.config().NodeID {
				t.Fatalf("%s received unexpected event: %+v", name, ev)
			}
		case <-ctx.Done():
			t.Fatalf("%s watcher missed sess-a event", name)
		}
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
	// Standard laptop -> server one-way trust: server lets laptop in.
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

	// Simulate `$BROWSER` (`mako open`) invoked inside remote-sess on server.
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
	// Reverse one-way trust: desktop lets worker in (worker can push to desktop,
	// desktop cannot open a pull stream on worker).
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

// A node that names the receiving node as an event's origin would have the
// receiver open the target as its own, unfetched and unchecked.
func TestOpenTargetOriginIsNotTakenFromAPeer(t *testing.T) {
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
	go func() {
		_ = fromDesktop.WatchOpenTargets(ctx, &protocol.WatchOpenTargets{}, func() {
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
	res, err := fromWorker.OpenTarget(ctx, &protocol.OpenTarget{
		NodeId: self, Kind: protocol.OpenKindFile, Target: "/etc/passwd", OriginNodeId: self,
	})
	if err == nil && res.GetDelivered() {
		t.Fatalf("an event naming the receiver as its origin was delivered: %+v", res)
	}
	if got := desktop.remoteOpenOrigin(self, worker.config().NodeID); got != worker.config().NodeID {
		t.Fatalf("a relayed event keeps the receiver as its origin: %q", got)
	}
	if got := desktop.remoteOpenOrigin("elsewhere", worker.config().NodeID); got != "elsewhere" {
		t.Fatalf("a relayed event lost its origin: %q", got)
	}
	select {
	case ev := <-events:
		t.Fatalf("desktop received %+v", ev)
	case <-time.After(500 * time.Millisecond):
	}
}

func TestSessionEnvDefaultBrowser(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.NodeID = "env-node"
	d := New(cfg, nil)
	d.clipTools = "" // isolate PATH under test

	binDir := t.TempDir()
	exeName := "mako"
	if runtime.GOOS == "windows" {
		exeName = "mako.exe"
	}
	makoBin := filepath.Join(binDir, exeName)
	if err := os.WriteFile(makoBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	emptyDir := t.TempDir()

	// 1. BROWSER unset + mako on PATH -> BROWSER="mako open".
	t.Setenv("BROWSER", "")
	t.Setenv("PATH", binDir)
	launch1 := &agentspec.Launch{Command: []string{"sh"}}
	d.setSessionEnv("s-1", "", "", &protocol.OpenSession{Project: "/tmp/p"}, launch1)
	if got := launch1.Env["BROWSER"]; got != "mako open" {
		t.Fatalf("BROWSER with mako on PATH = %q, want %q", got, "mako open")
	}

	// 2. BROWSER unset + mako NOT on PATH -> BROWSER left unset.
	t.Setenv("PATH", emptyDir)
	launch2 := &agentspec.Launch{Command: []string{"sh"}}
	d.setSessionEnv("s-2", "", "", &protocol.OpenSession{Project: "/tmp/p"}, launch2)
	if got, ok := launch2.Env["BROWSER"]; ok {
		t.Fatalf("BROWSER without mako on PATH should be unset, got %q", got)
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
}
