// Command mako-core is the ultra-lightweight session shim host (--mode
// pty|exec|stdio) and agent helper runtime. It intentionally avoids heavy
// daemon dependencies (gostty, acp-go, wasmtime, sqlite, p2p).
package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"

	"github.com/ironpark/mako/internal/agent/helper"
	"github.com/ironpark/mako/internal/agent/shim"
	"github.com/ironpark/mako/internal/wire/config"
)

func main() {
	if helper.Dispatch(os.Args[1:]) {
		return
	}
	var (
		version = flag.Bool("version", false, "print version and exit")
		mode    = flag.String("mode", "", "shim host mode (pty|exec|stdio)")
		meta    = flag.String("meta", "", "shim metadata JSON path")
	)
	flag.Parse()
	if *version {
		fmt.Println("mako-core", config.Version)
		return
	}
	if *mode != "" {
		if *meta == "" {
			fmt.Fprintln(os.Stderr, "mako-core: --meta is required with --mode")
			os.Exit(2)
		}
		// Keep idle per-session shim memory small on high-core hosts unless
		// explicitly overridden by the user.
		if os.Getenv("GOMAXPROCS") == "" {
			runtime.GOMAXPROCS(2)
		}
		if err := shim.RunHost(*mode, *meta); err != nil {
			fmt.Fprintln(os.Stderr, "mako-core:", err)
			os.Exit(1)
		}
		return
	}
	fmt.Fprintln(os.Stderr, "usage: mako-core [-version | --mode <pty|exec|stdio> --meta <path> | <helper> ...]")
	os.Exit(2)
}
