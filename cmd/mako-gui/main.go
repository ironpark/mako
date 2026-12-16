// Command mako-gui is the desktop front-end for the mako daemon mesh.
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	_ "net/http/pprof"
	"os"
	"runtime/debug"
	"sync"

	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/mako/internal/agent/kitty"
	"github.com/ironpark/mako/internal/app/gui"
	"github.com/ironpark/mako/internal/sys/memlimit"
	"github.com/ironpark/mako/internal/wire/config"
)

// memoryLimit is the soft limit of the Go runtime's memory: the heap, the
// stacks and the runtime's own, not the window's textures or a C library's.
const memoryLimit = 192 << 20

func main() {
	// Agents an older, app-embedded daemon started run this program as
	// their hook or MCP server: hand those calls to makod.
	if helperMain(os.Args[1:]) {
		return
	}
	if err := kitty.LoadError(); err != nil {
		fmt.Fprintln(os.Stderr, "mako-gui: loading gostty:", err)
		os.Exit(1)
	}
	// Opened from the Finder or a desktop's menu, the app takes the login
	// shell's PATH so it can locate makod and user tools.
	_ = platform.LoadShellEnv()
	crashGuard := keepCrashes()
	defer func() {
		if r := recover(); r != nil {
			recordGUIPanic(crashGuard, r, debug.Stack())
			panic(r)
		}
		_ = crashGuard.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	stop := func() {
		cancel()
		wg.Wait()
	}

	// A window of busy terminals makes garbage fast, and the collector
	// lets the heap grow to twice what is live between collections: some
	// 200 MB for 95 live. A soft limit collects sooner as the heap nears
	// it, kept clear of the live heap (see memlimit), unless GOMEMLIMIT
	// asks for another. Nothing forces a collection or a scavenge on a
	// timer, which stalled frames every 30 seconds.
	wg.Go(func() { memlimit.Fit(ctx, memoryLimit) })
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
		_ = crashGuard.Close()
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
			_ = crashGuard.Close()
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
		exitWith(crashGuard, err)
	}
	stop()
}
