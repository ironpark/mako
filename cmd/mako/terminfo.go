package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/ironpark/mako/internal/sys/terminfo"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const terminfoCmdUsage = `Usage:
  mako terminfo [status] [--ssh-config <path>] [--terminfo-dir <dir>] [--json]
                                     report local xterm-ghostty terminfo availability, SSH fallback guard status, and registered hosts
  mako terminfo setup [--ssh-config <path>] [--terminfo-dir <dir>] [--dry-run] [--json]
                                     compile xterm-ghostty locally and configure the OpenSSH TERM=xterm-256color fallback guard
  mako terminfo remove [--ssh-config <path>] [--json]
                                     cleanly remove the managed OpenSSH fallback guard without altering user SSH configuration
  mako terminfo host install [--ssh-config <path>] [--port <p>] [--identity <key>] [--json] <host> [host...]
                                     compile xterm-ghostty on remote host(s) over SSH and register them in the local guard
  mako terminfo host list [--ssh-config <path>] [--json]
                                     list remote host patterns registered in the local SSH fallback guard
  mako terminfo host remove [--ssh-config <path>] [--json] <host> [host...]
                                     unregister host pattern(s) from the local SSH fallback guard
`

// terminfoToolsHook overrides external binaries (tic, infocmp, ssh) in tests.
var terminfoToolsHook func() terminfo.ToolNames

func terminfoTools() terminfo.ToolNames {
	if terminfoToolsHook != nil {
		return terminfoToolsHook()
	}
	return terminfo.ToolNames{}
}

func isHelpArg(s string) bool {
	return s == "-h" || s == "--help" || s == "help"
}

func hasHelpFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "-h" || a == "--help" {
			return true
		}
	}
	return false
}

func terminfoCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return terminfoStatusCmd(ctx, nil, stdout, stderr)
	}
	if isHelpArg(args[0]) {
		_, err := io.WriteString(stdout, terminfoCmdUsage)
		return err
	}
	if strings.HasPrefix(args[0], "-") {
		return terminfoStatusCmd(ctx, args, stdout, stderr)
	}

	switch args[0] {
	case "status":
		return terminfoStatusCmd(ctx, args[1:], stdout, stderr)
	case "setup":
		return terminfoSetupCmd(ctx, args[1:], stdout, stderr)
	case "remove", "rm":
		return terminfoRemoveCmd(args[1:], stdout, stderr)
	case "host":
		return terminfoHostCmd(ctx, args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unknown terminfo subcommand %q (want status, setup, remove, or host)", args[0])
	}
}

func terminfoStatusCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if hasHelpFlag(args) {
		_, err := io.WriteString(stdout, terminfoCmdUsage)
		return err
	}
	fs := flag.NewFlagSet("terminfo status", flag.ContinueOnError)
	configureSubcommandFlagSet(fs, args, stderr)
	sshConfig := fs.String("ssh-config", "", "OpenSSH client config path (default: ~/.ssh/config)")
	terminfoDir := fs.String("terminfo-dir", "", "local terminfo directory (default: ~/.terminfo)")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("terminfo status takes no positional arguments (got %q)", pos[0])
	}

	explicitDir := strings.TrimSpace(*terminfoDir) != ""
	st, err := terminfo.InspectStatus(ctx, *sshConfig, *terminfoDir, explicitDir, terminfoTools())
	if err != nil {
		return err
	}
	if *asJSON {
		return writeIndentedJSON(stdout, st)
	}

	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	localLabel := "missing"
	if st.Local.Available {
		if st.Local.CompiledPath != "" {
			localLabel = fmt.Sprintf("installed (%s)", st.Local.CompiledPath)
		} else {
			localLabel = fmt.Sprintf("available (%s)", st.Local.Source)
		}
	}
	fmt.Fprintf(tw, "terminfo:\t%s (%s)\n", protocol.PrintableLine(st.Local.Term), protocol.PrintableLine(localLabel))
	fmt.Fprintf(tw, "terminfo_dir:\t%s\n", protocol.PrintableLine(st.Local.TerminfoDir))

	guardLabel := st.Guard.State
	if st.Guard.Active {
		guardLabel = fmt.Sprintf("active (fallback %s)", st.Guard.FallbackTerm)
	}
	fmt.Fprintf(tw, "ssh_guard:\t%s\n", protocol.PrintableLine(guardLabel))
	fmt.Fprintf(tw, "ssh_config:\t%s\n", protocol.PrintableLine(st.Guard.SSHConfigPath))
	fmt.Fprintf(tw, "guard_file:\t%s\n", protocol.PrintableLine(st.Guard.GuardPath))
	if len(st.Guard.Hosts) == 0 {
		fmt.Fprintf(tw, "hosts:\tnone\n")
	} else {
		fmt.Fprintf(tw, "hosts:\t%s\n", protocol.PrintableLine(strings.Join(st.Guard.Hosts, ", ")))
	}
	if st.Guard.Detail != "" {
		fmt.Fprintf(tw, "note:\t%s\n", protocol.PrintableLine(st.Guard.Detail))
	}
	for _, w := range st.Guard.Warnings {
		fmt.Fprintf(tw, "warning:\t%s\n", protocol.PrintableLine(w))
	}
	return tw.Flush()
}

func terminfoSetupCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if hasHelpFlag(args) {
		_, err := io.WriteString(stdout, terminfoCmdUsage)
		return err
	}
	fs := flag.NewFlagSet("terminfo setup", flag.ContinueOnError)
	configureSubcommandFlagSet(fs, args, stderr)
	sshConfig := fs.String("ssh-config", "", "OpenSSH client config path (default: ~/.ssh/config)")
	terminfoDir := fs.String("terminfo-dir", "", "local terminfo directory (default: ~/.terminfo)")
	dryRun := fs.Bool("dry-run", false, "preview changes without compiling or writing files")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("terminfo setup takes no positional arguments (got %q)", pos[0])
	}

	res, err := terminfo.Setup(ctx, terminfo.SetupOptions{
		SSHConfigPath:   *sshConfig,
		TerminfoDir:     *terminfoDir,
		ExplicitTermDir: strings.TrimSpace(*terminfoDir) != "",
		DryRun:          *dryRun,
		Tools:           terminfoTools(),
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return writeIndentedJSON(stdout, res)
	}

	prefix := ""
	if res.DryRun {
		prefix = "[dry-run] "
	}
	switch res.Local.Action {
	case "compiled":
		if res.Local.CompiledPath != "" {
			fmt.Fprintf(stdout, "%sCompiled %s terminfo into %s\n", prefix, protocol.PrintableLine(res.Local.Term), protocol.PrintableLine(res.Local.CompiledPath))
		} else {
			fmt.Fprintf(stdout, "%sCompiled %s terminfo into %s\n", prefix, protocol.PrintableLine(res.Local.Term), protocol.PrintableLine(res.Local.TerminfoDir))
		}
	case "would_compile":
		fmt.Fprintf(stdout, "%sWould compile %s terminfo into %s\n", prefix, protocol.PrintableLine(res.Local.Term), protocol.PrintableLine(res.Local.TerminfoDir))
	case "skipped_already_present", "would_skip_already_present":
		fmt.Fprintf(stdout, "%s%s\n", prefix, protocol.PrintableLine(res.Local.Detail))
	}

	switch res.Guard.Action {
	case "configured":
		fmt.Fprintf(stdout, "%sConfigured OpenSSH fallback guard in %s (Include %s)\n", prefix, protocol.PrintableLine(res.Guard.SSHConfigPath), protocol.PrintableLine(res.Guard.GuardPath))
	case "updated":
		fmt.Fprintf(stdout, "%sUpdated OpenSSH fallback guard in %s\n", prefix, protocol.PrintableLine(res.Guard.SSHConfigPath))
	case "unchanged":
		fmt.Fprintf(stdout, "%sOpenSSH fallback guard already up to date in %s\n", prefix, protocol.PrintableLine(res.Guard.SSHConfigPath))
	case "would_configure":
		fmt.Fprintf(stdout, "%sWould configure OpenSSH fallback guard in %s (Include %s)\n", prefix, protocol.PrintableLine(res.Guard.SSHConfigPath), protocol.PrintableLine(res.Guard.GuardPath))
	case "would_update":
		fmt.Fprintf(stdout, "%sWould update OpenSSH fallback guard in %s\n", prefix, protocol.PrintableLine(res.Guard.SSHConfigPath))
	case "would_unchanged":
		fmt.Fprintf(stdout, "%sOpenSSH fallback guard already up to date in %s\n", prefix, protocol.PrintableLine(res.Guard.SSHConfigPath))
	}
	for _, w := range res.Guard.Warnings {
		fmt.Fprintf(stderr, "warning: %s\n", protocol.PrintableLine(w))
	}
	return nil
}

func terminfoRemoveCmd(args []string, stdout, stderr io.Writer) error {
	if hasHelpFlag(args) {
		_, err := io.WriteString(stdout, terminfoCmdUsage)
		return err
	}
	fs := flag.NewFlagSet("terminfo remove", flag.ContinueOnError)
	configureSubcommandFlagSet(fs, args, stderr)
	sshConfig := fs.String("ssh-config", "", "OpenSSH client config path (default: ~/.ssh/config)")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("terminfo remove takes no positional arguments (got %q)", pos[0])
	}

	res, err := terminfo.RemoveGuard(*sshConfig)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeIndentedJSON(stdout, res)
	}
	if res.Changed {
		fmt.Fprintf(stdout, "Removed OpenSSH terminfo fallback guard from %s\n", protocol.PrintableLine(res.SSHConfigPath))
	} else {
		fmt.Fprintf(stdout, "No OpenSSH terminfo fallback guard configured in %s\n", protocol.PrintableLine(res.SSHConfigPath))
	}
	return nil
}

func terminfoHostCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return terminfoHostListCmd(nil, stdout, stderr)
	}
	if isHelpArg(args[0]) {
		_, err := io.WriteString(stdout, terminfoCmdUsage)
		return err
	}
	switch args[0] {
	case "install":
		return terminfoHostInstallCmd(ctx, args[1:], stdout, stderr)
	case "list", "ls":
		return terminfoHostListCmd(args[1:], stdout, stderr)
	case "remove", "rm":
		return terminfoHostRemoveCmd(args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unknown terminfo host subcommand %q (want install, list, or remove)", args[0])
	}
}

func terminfoHostInstallCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if hasHelpFlag(args) {
		_, err := io.WriteString(stdout, terminfoCmdUsage)
		return err
	}
	fs := flag.NewFlagSet("terminfo host install", flag.ContinueOnError)
	configureSubcommandFlagSet(fs, args, stderr)
	sshConfig := fs.String("ssh-config", "", "OpenSSH client config path (default: ~/.ssh/config)")
	port := fs.Int("port", 0, "SSH port")
	identity := fs.String("identity", "", "SSH identity file path")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseFlagsBeforeDashDash(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return errors.New("terminfo host install requires at least one <host>")
	}
	if *port < 0 || *port > 65535 {
		return fmt.Errorf("--port %d must be 0 (default) or between 1 and 65535", *port)
	}

	res, err := terminfo.InstallHosts(ctx, pos, terminfo.HostInstallOptions{
		SSHConfigPath: *sshConfig,
		Port:          *port,
		IdentityFile:  *identity,
		Tools:         terminfoTools(),
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return writeIndentedJSON(stdout, res)
	}
	for _, item := range res.Installed {
		if item.Target == item.Pattern {
			fmt.Fprintf(stdout, "Installed %s on %s and registered in %s\n", terminfo.TermName, protocol.PrintableLine(item.Target), protocol.PrintableLine(res.Guard.SSHConfigPath))
		} else {
			fmt.Fprintf(stdout, "Installed %s on %s and registered host %s in %s\n", terminfo.TermName, protocol.PrintableLine(item.Target), protocol.PrintableLine(item.Pattern), protocol.PrintableLine(res.Guard.SSHConfigPath))
		}
	}
	return nil
}

type terminfoHostListReport struct {
	SSHConfigPath string   `json:"ssh_config_path"`
	GuardPath     string   `json:"guard_path"`
	GuardState    string   `json:"guard_state"`
	GuardActive   bool     `json:"guard_active"`
	Hosts         []string `json:"hosts"`
}

func terminfoHostListCmd(args []string, stdout, stderr io.Writer) error {
	if hasHelpFlag(args) {
		_, err := io.WriteString(stdout, terminfoCmdUsage)
		return err
	}
	fs := flag.NewFlagSet("terminfo host list", flag.ContinueOnError)
	configureSubcommandFlagSet(fs, args, stderr)
	sshConfig := fs.String("ssh-config", "", "OpenSSH client config path (default: ~/.ssh/config)")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("terminfo host list takes no positional arguments (got %q)", pos[0])
	}

	hosts, st, err := terminfo.ListHosts(*sshConfig)
	if err != nil {
		return err
	}
	if hosts == nil {
		hosts = []string{}
	}
	if *asJSON {
		return writeIndentedJSON(stdout, terminfoHostListReport{
			SSHConfigPath: st.SSHConfigPath,
			GuardPath:     st.GuardPath,
			GuardState:    st.State,
			GuardActive:   st.Active,
			Hosts:         hosts,
		})
	}
	if len(hosts) == 0 {
		fmt.Fprintln(stdout, "No hosts registered in SSH terminfo guard.")
		return nil
	}
	for _, h := range hosts {
		fmt.Fprintln(stdout, protocol.PrintableLine(h))
	}
	return nil
}

type terminfoHostRemoveReport struct {
	Removed   []string                     `json:"removed"`
	Remaining []string                     `json:"remaining"`
	Guard     terminfo.GuardMutationResult `json:"guard"`
}

func terminfoHostRemoveCmd(args []string, stdout, stderr io.Writer) error {
	if hasHelpFlag(args) {
		_, err := io.WriteString(stdout, terminfoCmdUsage)
		return err
	}
	fs := flag.NewFlagSet("terminfo host remove", flag.ContinueOnError)
	configureSubcommandFlagSet(fs, args, stderr)
	sshConfig := fs.String("ssh-config", "", "OpenSSH client config path (default: ~/.ssh/config)")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseFlagsBeforeDashDash(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return errors.New("terminfo host remove requires at least one <host>")
	}

	removed, remaining, guardRes, err := terminfo.RemoveHosts(*sshConfig, pos)
	if err != nil {
		return err
	}
	if removed == nil {
		removed = []string{}
	}
	if remaining == nil {
		remaining = []string{}
	}
	if *asJSON {
		return writeIndentedJSON(stdout, terminfoHostRemoveReport{
			Removed:   removed,
			Remaining: remaining,
			Guard:     guardRes,
		})
	}
	if len(removed) == 0 {
		fmt.Fprintf(stdout, "No matching registered hosts found in %s\n", protocol.PrintableLine(guardRes.SSHConfigPath))
		return nil
	}
	fmt.Fprintf(stdout, "Unregistered %s from %s\n", protocol.PrintableLine(strings.Join(removed, ", ")), protocol.PrintableLine(guardRes.SSHConfigPath))
	return nil
}
