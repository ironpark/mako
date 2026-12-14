// Command makod is the mako daemon: it runs terminal agents on this machine
// and joins the mesh of daemons on the user's other computers.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/app/ahp"
	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/sys/crashdump"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/memlimit"
	"github.com/ironpark/mako/internal/sys/shellenv"
	"github.com/ironpark/mako/internal/wire/config"
)

// memoryLimit is the least soft limit of the Go runtime's memory: the
// heap, the stacks and the runtime's own.
const memoryLimit = 192 << 20

func main() {
	if code := runMain(); code != 0 {
		os.Exit(code)
	}
}

func runMain() int {
	if daemon.HookMain() {
		return 0
	}
	var (
		listen     = flag.String("listen", "", "IVNP listen address, host:port (default from config)")
		name       = flag.String("name", "", "node name (default from config)")
		verbose    = flag.Bool("v", false, "verbose logging")
		version    = flag.Bool("version", false, "print version and exit")
		printPaths = flag.Bool("print-paths", false, "print resolved HOME, SOCK, and LEGACY_SOCK paths and exit")
		pprofAddr  = flag.String("pprof", os.Getenv("MAKOD_PPROF"), "serve Go's pprof profiles on this loopback address, as 127.0.0.1:6061 (development)")
	)
	flag.Parse()

	if *version {
		fmt.Println("makod", config.Version)
		return 0
	}
	if *printPaths {
		dir, err := makoenv.Dir()
		if err != nil {
			fmt.Fprintf(os.Stderr, "resolve home dir: %v\n", err)
			return 1
		}
		sock, err := makoenv.SocketPath(dir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "resolve socket path: %v\n", err)
			return 1
		}
		fmt.Printf("HOME=%s\nSOCK=%s\n", dir, sock)
		if legacyRun := makoenv.LegacyRunDir(dir); legacyRun != "" {
			fmt.Printf("LEGACY_SOCK=%s\n", filepath.Join(legacyRun, "daemon.sock"))
		}
		return 0
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	// Acquire the per-MAKO_HOME lock before running shellenv.Load() so duplicate
	// invocations exit immediately rather than stalling in an interactive shell.
	dirLock, err := daemon.LockDir("")
	if err != nil {
		log.Error("daemon stopped", "err", err)
		return 1
	}
	defer dirLock.Release()

	crashGuard, _ := crashdump.Install(crashdump.Options{
		Component: "makod",
		Version:   config.Version,
	})
	crashGuard.OnCrash(dirLock.Release)
	defer crashGuard.Close()
	defer crashGuard.Recover()

	// Started by launchd or systemd rather than a terminal, it takes the
	// login shell's PATH, to find the agents it runs.
	shellenv.Load()
	// Strip session-scoped variables inherited from a parent agent terminal so
	// they cannot leak into unrelated sessions launched by this daemon.
	agent.SanitizeProcessEnv()

	cfg, err := config.Load()
	if err != nil {
		log.Error("load config", "err", err)
		return 1
	}
	if *listen != "" {
		cfg.P2P.Listen = *listen
	}
	if *name != "" {
		cfg.Name = *name
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The collector lets the heap grow to twice what is live between
	// collections, and the overlay's routers keep a live heap of 150 MB
	// and more: a soft limit fitted to it collects sooner, and the runtime
	// gives back what the heap freed as the limit nears.
	go memlimit.Fit(ctx, memoryLimit)

	d := daemon.New(cfg, log)
	if *pprofAddr != "" {
		d.SetPprofOverride(*pprofAddr)
	}
	d.HoldLock(dirLock)
	// makod is installed with its mako-core, beside it or apart on PATH.
	d.SetCoreSearch(core.SearchInstalled)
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
		return 1
	}
	return 0
}
