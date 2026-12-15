package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/sys/crashdump"
	"github.com/ironpark/mako/internal/sys/redact"
	"github.com/ironpark/mako/internal/wire/config"
)

// crashLogMax is how large the crash log grows before a run starts it
// afresh.
const crashLogMax = 4 << 20

// keepCrashes writes why the app died to crash.log and installs a rotated
// structured crash dump in $MAKO_HOME/crashes/: opened from the Finder, its
// standard error goes nowhere, and a Go panic, or a fault in a system library
// called through purego, said why only there. Each run starts with a line
// naming it, so a trace reads against the run it ended. Unless GOTRACEBACK
// says otherwise, a crash then aborts, for macOS to write a report with every
// thread's native stack, which a fault inside Metal or AppKit needs. On clean
// exit, closing the returned Guard removes the empty session stub file from
// $MAKO_HOME/crashes/.
func keepCrashes() *crashdump.Guard {
	dir, err := config.Dir()
	if err != nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil
	}
	rev := revision()
	path := filepath.Join(dir, "crash.log")
	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if info, err := os.Stat(path); err == nil && info.Size() > crashLogMax {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err == nil {
		fmt.Fprintf(f, "=== mako-gui %s, pid %d, started %s\n", rev, os.Getpid(), time.Now().Format(time.RFC3339))
	}

	guard, gerr := crashdump.Install(crashdump.Options{
		MakoDir:      dir,
		Component:    "mako-gui",
		Version:      rev,
		SetTraceback: true,
	})
	if gerr == nil {
		if f != nil {
			_ = f.Close()
		}
		return guard
	}

	if f == nil {
		return nil
	}
	if err := debug.SetCrashOutput(f, debug.CrashOptions{}); err != nil {
		f.Close()
		return nil
	}
	// SetCrashOutput keeps its own copy of the file.
	f.Close()
	if os.Getenv("GOTRACEBACK") == "" {
		debug.SetTraceback("crash")
	}
	return nil
}

// recordGUIPanic writes a secret-redacted panic dump to both $MAKO_HOME/crashes/
// and crash.log before main re-panics, so Go's GOTRACEBACK=crash abort path and
// macOS CrashReporter still receive the native crash.
func recordGUIPanic(guard *crashdump.Guard, rec any, stack []byte) {
	if guard != nil {
		_ = guard.RecordPanic(rec, stack)
	}
	if dir, derr := config.Dir(); derr == nil {
		if f, ferr := os.OpenFile(filepath.Join(dir, "crash.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); ferr == nil {
			red := redact.New()
			fmt.Fprintf(f, "panic, pid %d, at %s: %s\n%s\n",
				os.Getpid(),
				time.Now().Format(time.RFC3339),
				red.RedactString(fmt.Sprint(rec)),
				red.RedactString(string(stack)),
			)
			_ = f.Close()
		}
	}
}

// exitWith reports err, why the app is stopping, on standard error, in
// crash.log, and in the active crashdump Guard: opened from the Finder, the
// app's standard error goes nowhere, and an error the window's run ends
// with, effects that would not settle, say, was lost there. It then exits.
func exitWith(guard *crashdump.Guard, err error) {
	fmt.Fprintln(os.Stderr, "mako-gui:", err)
	if guard != nil {
		_ = guard.RecordFatal(err)
		_ = guard.Close()
	}
	if dir, derr := config.Dir(); derr == nil {
		if f, ferr := os.OpenFile(filepath.Join(dir, "crash.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); ferr == nil {
			red := redact.New()
			fmt.Fprintf(f, "exit, pid %d, at %s: %s\n", os.Getpid(), time.Now().Format(time.RFC3339), red.RedactString(err.Error()))
			f.Close()
		}
	}
	os.Exit(1)
}

// revision returns the VCS commit hash from build info, or config.Version
// when VCS metadata is absent.
func revision() string {
	info, ok := debug.ReadBuildInfo()
	return revisionFrom(info, ok, config.Version)
}

func revisionFrom(info *debug.BuildInfo, ok bool, version string) string {
	if ok && info != nil {
		var rev string
		var dirty bool
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value[:min(len(s.Value), 7)]
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
		if rev != "" {
			if dirty {
				rev += "-dirty"
			}
			return rev
		}
	}
	if v := strings.TrimSpace(version); v != "" {
		return v
	}
	return "unknown"
}
