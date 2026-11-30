// Command mako-gui is the desktop front-end for the mako daemon mesh.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"syscall"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/ahp"
	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/daemon"
	"github.com/ironpark/mako/internal/gui"
	"github.com/ironpark/mako/internal/shellenv"
)

// memoryLimit is the soft limit of the Go runtime's memory: the heap, the
// stacks and the runtime's own, not the window's textures or a C library's.
const memoryLimit = 192 << 20

func main() {
	// The app's own daemon runs this program as its agents' hook.
	if daemon.HookMain() {
		return
	}
	// Auto mode spawns `<mako-gui> daemon` in a detached OS session so local
	// and SSH sessions keep running uninterrupted when the desktop app quits.
	if len(os.Args) > 1 && os.Args[1] == gui.DaemonSubcommand {
		runDaemon()
		return
	}
	// Opened from the Finder or a desktop's menu, the app and the daemon
	// in it take the login shell's PATH, to find the agents it runs.
	shellenv.Load()
	keepCrashes()

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	stop := func() {
		cancel()
		wg.Wait()
	}

	// A window of busy terminals makes garbage fast, and the collector
	// lets the heap grow to twice what is live between collections: some
	// 200 MB for 95 live. A soft limit collects sooner as the heap nears
	// it, kept clear of the live heap (see limit.go), unless GOMEMLIMIT
	// asks for another.
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(memoryLimit)
		wg.Go(func() { fitLimit(ctx) })
	}
	wg.Go(func() { relieve(ctx) })
	wg.Go(func() { diagnose(ctx) })
	daemonAddr := flag.String("daemon", "", "the daemon's socket (default: the configuration directory's)")
	renderDir := flag.String("render-dir", "", "render the window to PNGs in this directory, then exit (development)")
	pprofAddr := flag.String("pprof", os.Getenv("MAKO_PPROF"), "serve Go's profiles on this address, as 127.0.0.1:6060 (development)")
	flag.Parse()
	if *pprofAddr != "" {
		go func() { fmt.Fprintln(os.Stderr, "mako-gui: pprof:", http.ListenAndServe(*pprofAddr, nil)) }()
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "mako-gui:", err)
		stop()
		os.Exit(1)
	}
	if *renderDir != "" {
		// MAKO_PREVIEW_SIZE is the rendered window's size, "1280x800" by default.
		w, h := 1280, 800
		if _, err := fmt.Sscanf(os.Getenv("MAKO_PREVIEW_SIZE"), "%dx%d", &w, &h); err != nil || w < 320 || h < 240 || w > 4096 || h > 4096 {
			w, h = 1280, 800
		}
		if err := gui.Preview(cfg, *daemonAddr, *renderDir, w, h); err != nil {
			fmt.Fprintln(os.Stderr, "mako-gui:", err)
			stop()
			os.Exit(1)
		}
		stop()
		return
	}
	if exe, err := os.Executable(); err == nil {
		gui.SetDetachedDaemonSpawner(func(ctx context.Context, addr string) error {
			return gui.SpawnDetachedDaemon(ctx, exe, addr)
		})
	}
	if err := gui.Run(cfg, *daemonAddr); err != nil {
		stop()
		exitWith(err)
	}
	stop()
}

func runDaemon() {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	dirLock, err := daemon.LockDir("")
	if err != nil {
		log.Error("daemon stopped", "err", err)
		os.Exit(1)
	}
	defer dirLock.Release()

	shellenv.Load()
	agent.SanitizeProcessEnv()

	cfg, err := config.Load()
	if err != nil {
		log.Error("load config", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	d := daemon.New(cfg, log)
	d.HoldLock(dirLock)
	d.SetAHP(func(ctx context.Context, c daemon.AHPRunConfig) {
		ahp.ServeDaemon(ctx, ahp.DaemonOptions{
			Dir: c.Dir, Run: c.Run, Config: c.Config, NodeID: c.NodeID, Log: c.Log, DialConn: c.DialConn, OnListen: c.OnListen,
		})
	})
	if path, err := config.Path(); err == nil {
		d.FollowAgents(path)
	}
	if err := d.Run(ctx); err != nil && ctx.Err() == nil {
		log.Error("daemon stopped", "err", err)
		os.Exit(1)
	}
}
