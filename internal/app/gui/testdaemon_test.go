package gui

import (
	"context"
	"log/slog"
	"maps"
	"sync"
	"testing"

	"github.com/ironpark/mako/internal/app/ahp"
	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/mesh/daemonctl"
	"github.com/ironpark/mako/internal/wire/config"
)

// testDaemon runs an in-process daemon.Daemon exclusively inside `go test` so
// GUI integration tests exercise real client<->daemon RPC without linking
// internal/daemon into the production mako-gui binary.
type testDaemon struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

func newTestDaemon() *testDaemon { return &testDaemon{} }

func (e *testDaemon) start(cfg config.Config, ready func(addr string), exited func(err error)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cancel != nil {
		return
	}
	cfg.Agents = maps.Clone(cfg.Agents)
	log := slog.New(slog.DiscardHandler)
	d := daemon.New(&cfg, log)
	d.SetAHP(func(ctx context.Context, c daemon.AHPRunConfig) {
		ahp.ServeDaemon(ctx, ahp.DaemonOptions{
			Dir: c.Dir, Run: c.Run, Config: c.Config, NodeID: c.NodeID, Log: c.Log, DialConn: c.DialConn, OnListen: c.OnListen, OnClientDelta: c.OnClientDelta,
		})
	})
	if path, err := config.Path(); err == nil {
		d.FollowAgents(path)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	e.cancel, e.done = cancel, done
	go func() {
		err := d.Run(ctx)
		e.mu.Lock()
		if e.done == done {
			e.cancel, e.done = nil, nil
		}
		e.mu.Unlock()
		close(done)
		exited(err)
	}()
	go func() {
		select {
		case <-d.Ready():
			ready(d.Socket())
		case <-done:
		}
	}()
}

func (e *testDaemon) stop() {
	e.mu.Lock()
	cancel, done := e.cancel, e.done
	e.cancel, e.done = nil, nil
	e.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

// useTestDaemon wires SetDetachedDaemonSpawner and SetDetachedDaemonStopper to
// a real in-process testDaemon for the duration of t, cleaning it up on exit.
func useTestDaemon(t *testing.T, cfg *config.Config) *testDaemon {
	t.Helper()
	bg := newTestDaemon()
	t.Cleanup(bg.stop)
	prevSpawn := SetDetachedDaemonSpawner(func(ctx context.Context, _ string) error {
		ready := make(chan string, 1)
		bg.start(*cfg, func(addr string) { ready <- addr }, func(error) {})
		select {
		case <-ready:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	t.Cleanup(func() { SetDetachedDaemonSpawner(prevSpawn) })
	prevStop := SetDetachedDaemonStopper(func(context.Context, daemonctl.StopOptions) error {
		bg.stop()
		return nil
	})
	t.Cleanup(func() { SetDetachedDaemonStopper(prevStop) })
	return bg
}
