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
	"github.com/ironpark/mako/internal/agent/kitty"
	"github.com/ironpark/mako/internal/app/ahp"
	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/sys/crashdump"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/memlimit"
	"github.com/ironpark/mako/internal/sys/shellenv"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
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
	if err := kitty.LoadError(); err != nil {
		fmt.Fprintln(os.Stderr, "makod: loading gostty:", err)
		return 1
	}
	var (
		listen              = flag.String("listen", "", "IVNP listen address, host:port (default from config)")
		name                = flag.String("name", "", "node name (default from config)")
		makoHome            = flag.String("mako-home", "", "configuration directory (overrides MAKO_HOME)")
		maxSessions         = flag.Int("max-sessions", 0, "maximum concurrent active local sessions (0 uses config default)")
		maxDetachedLogBytes = flag.Int64("max-detached-log-bytes", 0, "maximum detached session output buffer bytes (0 uses config default)")
		windowsSvc          = flag.Bool("windows-service", false, "run under the Windows Service Control Manager (Windows only)")
		verbose             = flag.Bool("v", false, "verbose logging")
		version             = flag.Bool("version", false, "print version and exit")
		printPaths          = flag.Bool("print-paths", false, "print resolved HOME, SOCK, and LEGACY_SOCK paths and exit")
		pprofAddr           = flag.String("pprof", os.Getenv("MAKOD_PPROF"), "serve Go's pprof profiles on this loopback address, as 127.0.0.1:6061 (development)")
	)
	flag.Parse()

	if *makoHome != "" {
		if err := os.Setenv("MAKO_HOME", *makoHome); err != nil {
			fmt.Fprintf(os.Stderr, "set MAKO_HOME: %v\n", err)
			return 1
		}
	}
	if *maxSessions < 0 {
		fmt.Fprintf(os.Stderr, "makod: -max-sessions must be >= 0 (got %d)\n", *maxSessions)
		return 2
	}
	if *maxDetachedLogBytes < 0 {
		fmt.Fprintf(os.Stderr, "makod: -max-detached-log-bytes must be >= 0 (got %d)\n", *maxDetachedLogBytes)
		return 2
	}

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

	inWinSvc, svcCheckErr := shouldRunAsWindowsService(*windowsSvc)
	if svcCheckErr != nil {
		fmt.Fprintf(os.Stderr, "makod: %v\n", svcCheckErr)
		return 1
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	logOut := os.Stderr
	if inWinSvc {
		if dir, derr := makoenv.Dir(); derr == nil {
			_ = os.MkdirAll(dir, 0o700)
			if lf, lerr := os.OpenFile(filepath.Join(dir, "makod.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); lerr == nil {
				logOut = lf
				defer lf.Close()
			}
		}
	}
	log := slog.New(slog.NewTextHandler(logOut, &slog.HandlerOptions{Level: level}))

	bootAndRun := func(baseCtx context.Context, onReady func()) error {
		// Acquire the per-MAKO_HOME lock before running shellenv.Load() so duplicate
		// invocations exit immediately rather than stalling in an interactive shell.
		dirLock, err := daemon.LockDir("")
		if err != nil {
			log.Error("daemon stopped", "err", err)
			return err
		}
		defer dirLock.Release()

		crashGuard, err := crashdump.Install(crashdump.Options{
			Component: "makod",
			Version:   config.Version,
		})
		if err != nil {
			log.Warn("a crash would leave no dump", "err", err)
		}
		crashGuard.OnCrash(dirLock.Release)
		defer crashGuard.Close()
		defer crashGuard.Recover()

		// Started by launchd or systemd rather than a terminal, it takes the
		// login shell's PATH, to find the agents it runs.
		shellenv.Load()
		// If makod was started or restarted from inside a Mako session terminal,
		// resolve any inherited sa-<id>.sock back to the recorded real host
		// SSH_AUTH_SOCK (or unset it) before sanitizing the process environment.
		if inheritedSock := os.Getenv("SSH_AUTH_SOCK"); makoenv.IsMakoSSHAgentSocket(inheritedSock, dirLock.Dir()) {
			if resolved := corewire.ResolveHostSSHAuthSock(inheritedSock, dirLock.Dir()); resolved != "" {
				_ = os.Setenv("SSH_AUTH_SOCK", resolved)
			} else {
				_ = os.Unsetenv("SSH_AUTH_SOCK")
			}
		}
		// Strip session-scoped variables inherited from a parent agent terminal so
		// they cannot leak into unrelated sessions launched by this daemon.
		agent.SanitizeProcessEnv()

		cfg, err := config.Load()
		if err != nil {
			log.Error("load config", "err", err)
			return err
		}
		if *listen != "" {
			cfg.P2P.Listen = *listen
		}
		if *name != "" {
			cfg.Name = *name
		}
		var limitsOverride config.Limits
		if *maxSessions > 0 {
			cfg.Limits.MaxSessions = *maxSessions
			limitsOverride.MaxSessions = *maxSessions
		}
		if *maxDetachedLogBytes > 0 {
			cfg.Limits.MaxDetachedLogBytes = *maxDetachedLogBytes
			limitsOverride.MaxDetachedLogBytes = *maxDetachedLogBytes
		}

		d := daemon.New(cfg, log)
		if limitsOverride.MaxSessions > 0 || limitsOverride.MaxDetachedLogBytes > 0 {
			d.SetLimitsOverride(limitsOverride)
		}
		if *pprofAddr != "" {
			d.SetPprofOverride(*pprofAddr)
		}
		d.HoldLock(dirLock)
		// makod is installed with its mako-core, beside it or apart on PATH.
		d.SetCoreSearch(core.SearchInstalled)
		d.SetAHP(func(ctx context.Context, c daemon.AHPRunConfig) {
			ahp.ServeDaemon(ctx, ahp.DaemonOptions{
				Dir: c.Dir, Run: c.Run, Config: c.Config, NodeID: c.NodeID, Log: c.Log, DialConn: c.DialConn, OnListen: c.OnListen, OnClientDelta: c.OnClientDelta,
			})
		})
		if path, err := config.Path(); err == nil {
			d.FollowAgents(path)
		}

		ctx, stop := signal.NotifyContext(baseCtx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		if onReady != nil {
			go func() {
				select {
				case <-d.Ready():
					onReady()
				case <-ctx.Done():
				}
			}()
		}
		// The collector lets the heap grow to twice what is live between
		// collections, and the overlay's routers keep a live heap of 150 MB
		// and more: a soft limit fitted to it collects sooner, and the runtime
		// gives back what the heap freed as the limit nears.
		go memlimit.Fit(ctx, memoryLimit)
		if err := d.Run(ctx); err != nil && ctx.Err() == nil {
			log.Error("daemon stopped", "err", err)
			return err
		}
		return nil
	}
	// Enter the Windows Service Control Manager dispatcher immediately before
	// LockDir, shellenv.Load, or config.Load so SCM never times out with Error 1053.
	if inWinSvc {
		if err := runWindowsService("makod", bootAndRun); err != nil {
			log.Error("daemon service stopped", "err", err)
			return 1
		}
		return 0
	}
	if err := bootAndRun(context.Background(), nil); err != nil {
		return 1
	}
	return 0
}
