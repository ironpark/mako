package main

import (
	"context"
	"encoding/json"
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
	"github.com/ironpark/mako/internal/wire/config"
)

const daemonCmdUsage = `Usage:
  mako daemon [status] [--json]      show local daemon status, PID, socket, and log path
  mako daemon start                  start the local daemon in the background
  mako daemon stop [--if-idle] [--kill-sessions] [-force] [--json]
                                     stop the daemon and keep local sessions alive by default
                                     use --if-idle to stop only when no sessions or clients are active
                                     use --kill-sessions to close running local sessions
  mako daemon restart [-force]       restart the local daemon
  mako daemon logs [-n 100] [-f]     show or follow the local daemon log (makod.log)
  mako daemon install [--ssh <host>] [--binary <path>] [--max-sessions <n>] [--max-detached-log-bytes <bytes>] [--windows-mode auto|service|task] [--dry-run] [--json]
                                     install and enable makod as a user/OS service locally or over SSH
  mako daemon uninstall [--ssh <host>] [--windows-mode auto|service|task] [--dry-run] [--json]
                                     disable and remove the makod OS service locally or over SSH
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

// daemonServiceOptionsHook is set by tests to inject hermetic service runners and temp paths.
var daemonServiceOptionsHook func(opts daemonctl.ServiceOptions) daemonctl.ServiceOptions

func localDaemonStartOptions(addr string) daemonctl.StartOptions {
	if daemonStartOptionsHook != nil {
		return daemonStartOptionsHook(addr)
	}
	return daemonctl.StartOptions{Addr: addr}
}

func applyDaemonServiceOptionsHook(opts daemonctl.ServiceOptions) daemonctl.ServiceOptions {
	if daemonServiceOptionsHook != nil {
		return daemonServiceOptionsHook(opts)
	}
	return opts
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
		return daemonStopCmd(rest, daemonAddr, stdout, stderr)

	case "restart":
		return daemonRestartCmd(rest, daemonAddr, stdout, stderr)

	case "logs":
		return daemonLogsCmd(rest, stdout, stderr)

	case "install":
		return daemonInstallCmd(rest, daemonAddr, stdout, stderr)

	case "uninstall":
		return daemonUninstallCmd(rest, daemonAddr, stdout, stderr)

	default:
		return fmt.Errorf("unknown daemon subcommand %q (expected status, start, stop, restart, logs, install, or uninstall)", sub)
	}
}

func daemonStopCmd(args []string, daemonAddr string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("daemon stop", flag.ContinueOnError)
	configureSubcommandFlagSet(fs, args, stderr)
	force := fs.Bool("force", false, "force-kill if graceful shutdown does not finish")
	killSessions := fs.Bool("kill-sessions", false, "close all running local sessions instead of keeping them alive")
	ifIdle := fs.Bool("if-idle", false, "stop only when no sessions or clients are active")
	jsonOut := fs.Bool("json", false, "print JSON output")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, daemonCmdUsage)
			return werr
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("daemon stop takes no positional arguments")
	}
	if *ifIdle && *killSessions {
		return errors.New("cannot combine --if-idle with --kill-sessions")
	}
	if *ifIdle && *force {
		return errors.New("cannot combine --if-idle with -force")
	}
	if err := requireLocalSocket(daemonAddr, "stop"); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	res, err := daemonctl.StopWithResult(ctx, daemonctl.StopOptions{
		Addr:         daemonAddr,
		Force:        *force,
		KillSessions: *killSessions,
		IfIdle:       *ifIdle,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(res); err != nil {
			return err
		}
		if res.Busy {
			return &exitCodeError{
				code:     1,
				quietErr: fmt.Sprintf("daemon is busy (active sessions: %d, active clients: %d); not stopping", res.ActiveSessions, res.ActiveClients),
			}
		}
		return nil
	}
	if res.Busy {
		msg := fmt.Sprintf("daemon is busy (active sessions: %d, active clients: %d); not stopping", res.ActiveSessions, res.ActiveClients)
		fmt.Fprintln(stdout, msg)
		return &exitCodeError{code: 1, quietErr: msg}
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
}

func daemonRestartCmd(args []string, daemonAddr string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("daemon restart", flag.ContinueOnError)
	configureSubcommandFlagSet(fs, args, stderr)
	force := fs.Bool("force", false, "force-kill if graceful shutdown does not finish")
	if err := fs.Parse(args); err != nil {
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
}

func daemonLogsCmd(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("daemon logs", flag.ContinueOnError)
	configureSubcommandFlagSet(fs, args, stderr)
	lines := fs.Int("n", 100, "number of trailing lines to show")
	follow := fs.Bool("f", false, "follow new log lines until interrupted")
	if err := fs.Parse(args); err != nil {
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
}

func daemonInstallCmd(args []string, daemonAddr string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("daemon install", flag.ContinueOnError)
	configureSubcommandFlagSet(fs, args, stderr)
	sshTarget := fs.String("ssh", "", "install on a configured SSH host ID/name or [user@]host")
	binary := fs.String("binary", "", "path to makod executable")
	maxSessions := fs.Int("max-sessions", 0, "maximum concurrent active sessions (0 omits flag)")
	maxDetachedLogBytes := fs.Int64("max-detached-log-bytes", 0, "maximum detached session output buffer bytes (0 omits flag)")
	windowsMode := fs.String("windows-mode", "", "Windows startup mechanism: auto (default per-user task), service, or task")
	dryRun := fs.Bool("dry-run", false, "render service definition and commands without applying")
	jsonOut := fs.Bool("json", false, "print JSON output")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, daemonCmdUsage)
			return werr
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("daemon install takes no positional arguments")
	}

	var hostPtr *config.SSHHost
	if target := strings.TrimSpace(*sshTarget); target != "" {
		h, err := resolveServiceSSHHost(target)
		if err != nil {
			return err
		}
		hostPtr = &h
	} else if err := requireLocalSocket(daemonAddr, "install"); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	plan, err := daemonctl.InstallService(ctx, applyDaemonServiceOptionsHook(daemonctl.ServiceOptions{
		SSH:                 hostPtr,
		Binary:              strings.TrimSpace(*binary),
		MaxSessions:         *maxSessions,
		MaxDetachedLogBytes: *maxDetachedLogBytes,
		WindowsMode:         strings.TrimSpace(*windowsMode),
		DryRun:              *dryRun,
		UID:                 -1,
	}))
	if err != nil {
		return err
	}
	return writeServicePlanOutput(stdout, plan, *jsonOut)
}

func daemonUninstallCmd(args []string, daemonAddr string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("daemon uninstall", flag.ContinueOnError)
	configureSubcommandFlagSet(fs, args, stderr)
	sshTarget := fs.String("ssh", "", "uninstall from a configured SSH host ID/name or [user@]host")
	windowsMode := fs.String("windows-mode", "", "Windows startup mechanism: auto, service, or task")
	dryRun := fs.Bool("dry-run", false, "preview uninstall commands without executing")
	jsonOut := fs.Bool("json", false, "print JSON output")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, daemonCmdUsage)
			return werr
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("daemon uninstall takes no positional arguments")
	}

	var hostPtr *config.SSHHost
	if target := strings.TrimSpace(*sshTarget); target != "" {
		h, err := resolveServiceSSHHost(target)
		if err != nil {
			return err
		}
		hostPtr = &h
	} else if err := requireLocalSocket(daemonAddr, "uninstall"); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	plan, err := daemonctl.UninstallService(ctx, applyDaemonServiceOptionsHook(daemonctl.ServiceOptions{
		SSH:         hostPtr,
		WindowsMode: strings.TrimSpace(*windowsMode),
		DryRun:      *dryRun,
		UID:         -1,
	}))
	if err != nil {
		return err
	}
	return writeServicePlanOutput(stdout, plan, *jsonOut)
}

func resolveServiceSSHHost(target string) (config.SSHHost, error) {
	target = strings.TrimSpace(target)
	if cfg, err := config.Load(); err == nil {
		if idx, merr := matchSSHHost(cfg.SSHHosts, target); merr == nil {
			return cfg.SSHHosts[idx], nil
		}
	}
	h := config.SSHHost{Host: target}
	if err := h.Validate(); err != nil {
		return config.SSHHost{}, err
	}
	return h, nil
}

func writeServicePlanOutput(stdout io.Writer, plan daemonctl.ServicePlan, jsonOut bool) error {
	if jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(plan)
	}
	where := "local"
	if plan.Host != "" {
		where = plan.Host
	}
	if plan.DryRun {
		fmt.Fprintf(stdout, "[dry-run] %s %s service %s (%s on %s)\n", plan.Action, plan.Manager, plan.ServiceName, plan.OS, where)
		if plan.UnitPath != "" {
			fmt.Fprintf(stdout, "unit:\t%s\n", plan.UnitPath)
		}
		if plan.Binary != "" {
			fmt.Fprintf(stdout, "binary:\t%s\n", plan.Binary)
		}
		if plan.Content != "" {
			fmt.Fprintf(stdout, "--- content ---\n%s", plan.Content)
			if !strings.HasSuffix(plan.Content, "\n") {
				fmt.Fprintln(stdout)
			}
		}
		if len(plan.Commands) > 0 {
			fmt.Fprintln(stdout, "--- commands ---")
			for _, cmd := range plan.Commands {
				fmt.Fprintf(stdout, "  %s\n", strings.Join(cmd.Argv, " "))
			}
		}
		return nil
	}
	verb := "installed"
	if plan.Action == "uninstall" {
		verb = "uninstalled"
	}
	if plan.UnitPath != "" {
		fmt.Fprintf(stdout, "daemon service %s (%s: %s, %s)\n", verb, plan.Manager, plan.UnitPath, where)
	} else {
		fmt.Fprintf(stdout, "daemon service %s (%s: %s, %s)\n", verb, plan.Manager, plan.ServiceName, where)
	}
	for _, warn := range plan.Warnings {
		fmt.Fprintf(stdout, "warning: %s\n", warn)
	}
	return nil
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
