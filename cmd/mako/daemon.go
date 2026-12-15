package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/ironpark/mako/internal/mesh/daemonctl"
)

const daemonCmdUsage = `Usage:
  mako daemon [status] [--json]      show local daemon status, PID, socket, and log path
  mako daemon start                  start the local daemon in the background
  mako daemon stop [--kill-sessions] [-force]
                                     stop the daemon and keep local sessions alive by default
                                     use --kill-sessions to close running local sessions
  mako daemon restart [-force]       restart the local daemon
  mako daemon logs [-n 100] [-f]     show or follow the local daemon log (makod.log)
`

type daemonStatusJSON struct {
	Status    string `json:"status"`
	Reachable bool   `json:"reachable"`
	LockHeld  bool   `json:"lock_held"`
	PID       int    `json:"pid,omitempty"`
	NodeID    string `json:"node_id,omitempty"`
	NodeName  string `json:"node_name,omitempty"`
	Socket    string `json:"socket"`
	Log       string `json:"log"`
}

// daemonStartOptionsHook is set by tests to inject a test daemon binary.
var daemonStartOptionsHook func(addr string) daemonctl.StartOptions

func localDaemonStartOptions(addr string) daemonctl.StartOptions {
	if daemonStartOptionsHook != nil {
		return daemonStartOptionsHook(addr)
	}
	return daemonctl.StartOptions{Addr: addr}
}

func daemonCmd(args []string, daemonAddr string, stdout, stderr io.Writer) error {
	sub := "status"
	var rest []string
	if len(args) > 0 {
		if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
			_, _ = io.WriteString(stdout, daemonCmdUsage)
			return nil
		}
		if strings.HasPrefix(args[0], "-") {
			sub, rest = "status", args
		} else {
			sub, rest = args[0], args[1:]
		}
	}

	switch sub {
	case "status":
		return daemonStatusCmd(rest, daemonAddr, stdout)

	case "start":
		if len(rest) > 0 {
			return fmt.Errorf("daemon start takes no arguments")
		}
		if err := requireLocalSocket(daemonAddr, "start"); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		res, err := daemonctl.Start(ctx, localDaemonStartOptions(daemonAddr))
		if err != nil {
			return err
		}
		if res.AlreadyRunning {
			fmt.Fprintf(stdout, "daemon already running (%s)\n", res.Addr)
			return nil
		}
		fmt.Fprintf(stdout, "daemon started (pid %d, socket %s)\n", res.PID, res.Addr)
		return nil

	case "stop":
		fs := flag.NewFlagSet("daemon stop", flag.ContinueOnError)
		configureSubcommandFlagSet(fs, rest, stderr)
		force := fs.Bool("force", false, "force-kill if graceful shutdown does not finish")
		killSessions := fs.Bool("kill-sessions", false, "close all running local sessions instead of keeping them alive")
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				_, werr := io.WriteString(stdout, daemonCmdUsage)
				return werr
			}
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("daemon stop takes no positional arguments")
		}
		if err := requireLocalSocket(daemonAddr, "stop"); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		res, err := daemonctl.StopWithResult(ctx, daemonctl.StopOptions{Addr: daemonAddr, Force: *force, KillSessions: *killSessions})
		if err != nil {
			return err
		}
		state := "daemon stopped"
		if !res.Stopped {
			state = "daemon is not running"
		}
		if *killSessions {
			fmt.Fprintf(stdout, "%s (local sessions closed: %d)\n", state, res.ClosedSessions)
		} else {
			fmt.Fprintf(stdout, "%s (local sessions kept alive)\n", state)
		}
		return nil

	case "restart":
		fs := flag.NewFlagSet("daemon restart", flag.ContinueOnError)
		configureSubcommandFlagSet(fs, rest, stderr)
		force := fs.Bool("force", false, "force-kill if graceful shutdown does not finish")
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				_, werr := io.WriteString(stdout, daemonCmdUsage)
				return werr
			}
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("daemon restart takes no positional arguments")
		}
		if err := requireLocalSocket(daemonAddr, "restart"); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		res, err := daemonctl.Restart(ctx, daemonctl.StopOptions{Addr: daemonAddr, Force: *force}, localDaemonStartOptions(daemonAddr))
		if err != nil {
			return err
		}
		if res.AlreadyRunning {
			fmt.Fprintf(stdout, "daemon running (%s)\n", res.Addr)
			return nil
		}
		fmt.Fprintf(stdout, "daemon restarted (pid %d, socket %s)\n", res.PID, res.Addr)
		return nil

	case "logs":
		fs := flag.NewFlagSet("daemon logs", flag.ContinueOnError)
		configureSubcommandFlagSet(fs, rest, stderr)
		lines := fs.Int("n", 100, "number of trailing lines to show")
		follow := fs.Bool("f", false, "follow new log lines until interrupted")
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				_, werr := io.WriteString(stdout, daemonCmdUsage)
				return werr
			}
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("daemon logs takes no positional arguments")
		}
		if *lines < 0 {
			return errors.New("-n must be >= 0")
		}
		logPath, err := daemonctl.LogPath("")
		if err != nil {
			return err
		}
		if !*follow {
			out, err := daemonctl.TailLog(logPath, *lines)
			if err != nil {
				return err
			}
			for _, line := range out {
				fmt.Fprintln(stdout, line)
			}
			return nil
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return daemonctl.FollowLog(ctx, logPath, *lines, stdout)

	default:
		return fmt.Errorf("unknown daemon subcommand %q (expected status, start, stop, restart, or logs)", sub)
	}
}

func daemonStatusCmd(args []string, daemonAddr string, stdout io.Writer) error {
	fs := newSilentFlagSet("daemon status")
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := parseCLIFlags(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, daemonCmdUsage)
			return werr
		}
		return err
	}
	if len(pos) > 0 {
		return usageErrorf("daemon status takes no arguments")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := daemonctl.Inspect(ctx, "", daemonAddr)
	if err != nil {
		return err
	}
	state := "stopped"
	switch {
	case st.Reachable:
		state = "running"
	case st.LockHeld:
		state = "starting"
	}
	if *asJSON {
		return writeIndentedJSON(stdout, daemonStatusJSON{
			Status:    state,
			Reachable: st.Reachable,
			LockHeld:  st.LockHeld,
			PID:       st.PID,
			NodeID:    st.NodeID,
			NodeName:  st.NodeName,
			Socket:    st.Addr,
			Log:       st.LogPath,
		})
	}
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "status:\t%s\n", state)
	if st.PID > 0 {
		fmt.Fprintf(w, "pid:\t%d\n", st.PID)
	}
	if st.NodeID != "" {
		if st.NodeName != "" {
			fmt.Fprintf(w, "node:\t%s (%s)\n", st.NodeName, st.NodeID)
		} else {
			fmt.Fprintf(w, "node:\t%s\n", st.NodeID)
		}
	}
	fmt.Fprintf(w, "socket:\t%s\n", st.Addr)
	fmt.Fprintf(w, "log:\t%s\n", st.LogPath)
	return w.Flush()
}

func requireLocalSocket(daemonAddr, op string) error {
	if !daemonctl.IsDefaultSocket(daemonAddr) {
		return fmt.Errorf("daemon %s only manages the local daemon socket, not custom -daemon %q", op, daemonAddr)
	}
	return nil
}
