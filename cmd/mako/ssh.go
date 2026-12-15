package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// sshCmd handles `mako ssh [list|add|remove|enable|disable|test|discover]`.
func sshCmd(args []string) error {
	if len(args) == 0 || args[0] == "list" || args[0] == "ls" {
		return sshList()
	}
	switch args[0] {
	case "add":
		return sshAdd(args[1:])
	case "remove", "rm":
		return sshRemove(args[1:])
	case "enable":
		return sshSetDisabled(args[1:], false)
	case "disable":
		return sshSetDisabled(args[1:], true)
	case "test":
		return sshTest(args[1:])
	case "install":
		return sshInstall(args[1:])
	case "discover":
		return sshDiscover()
	default:
		return fmt.Errorf("unknown ssh subcommand %q (want list, add, remove, enable, disable, test, install, or discover)", args[0])
	}
}

func sshList() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if len(cfg.SSHHosts) == 0 {
		fmt.Println("No SSH hosts configured.")
		fmt.Println("Add one with: mako ssh add <user@host>")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "NODE\tNAME\tTARGET\tMODE\tSTATE\tDEFAULT DIR")
	for _, h := range cfg.SSHHosts {
		state := "enabled"
		if h.Disabled {
			state = "disabled"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			h.NodeID(), h.DisplayName(), h.DisplayAddr(), h.EffectiveMode(), state, h.DefaultDir)
	}
	return w.Flush()
}

func sshAdd(args []string) error {
	fs := flag.NewFlagSet("mako ssh add", flag.ContinueOnError)
	configureSubcommandFlagSet(fs, args, os.Stderr)
	name := fs.String("name", "", "display name (defaults to host)")
	user := fs.String("user", "", "SSH username")
	port := fs.Int("port", 0, "SSH port (0 uses ~/.ssh/config or 22)")
	key := fs.String("key", "", "SSH identity file path")
	jump := fs.String("jump", "", "ProxyJump host")
	dir := fs.String("dir", "", "default remote working directory")
	mode := fs.String("mode", config.SSHModeAuto, "connection mode: auto, daemon, or direct")
	remoteBin := fs.String("remote-binary", "", "path to makod on the remote host")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) != 1 {
		return errors.New("ssh add takes one host argument: mako ssh add <host> [-name ...] [-port ...] [-key ...]")
	}
	h := config.SSHHost{
		ID:           config.NewSSHHostID(),
		Name:         strings.TrimSpace(*name),
		Host:         strings.TrimSpace(pos[0]),
		User:         strings.TrimSpace(*user),
		Port:         *port,
		IdentityFile: strings.TrimSpace(*key),
		ProxyJump:    strings.TrimSpace(*jump),
		DefaultDir:   strings.TrimSpace(*dir),
		Mode:         strings.TrimSpace(*mode),
		RemoteBinary: strings.TrimSpace(*remoteBin),
	}
	if h.Name == "" {
		h.Name = h.Host
	}
	if err := h.Validate(); err != nil {
		return err
	}
	var added config.SSHHost
	res, err := config.Edit(config.EditOptions{}, func(doc *config.Document) (config.MergeReport, error) {
		doc.Config.SSHHosts = config.NormalizeSSHHosts(append(doc.Config.SSHHosts, h))
		doc.MarkSection("ssh_hosts")
		added = doc.Config.SSHHosts[len(doc.Config.SSHHosts)-1]
		return config.MergeReport{}, nil
	})
	if err != nil {
		return err
	}
	_ = res
	fmt.Printf("Added SSH host %s (%s) as %s\n", added.DisplayName(), added.DisplayAddr(), added.NodeID())
	return nil
}

func matchSSHHost(hosts []config.SSHHost, query string) (int, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return -1, errors.New("SSH host ID or name is required")
	}
	qID := strings.TrimPrefix(q, config.SSHNodePrefix)
	for i, h := range hosts {
		if h.ID == qID || h.NodeID() == q || strings.EqualFold(h.Name, q) || strings.EqualFold(h.Host, q) {
			return i, nil
		}
	}
	return -1, notFoundErrorf("no SSH host matching %q", query)
}

func sshRemove(args []string) error {
	if len(args) != 1 {
		return errors.New("ssh remove takes one host ID or name")
	}
	var removed config.SSHHost
	if _, err := config.Edit(config.EditOptions{}, func(doc *config.Document) (config.MergeReport, error) {
		idx, err := matchSSHHost(doc.Config.SSHHosts, args[0])
		if err != nil {
			return config.MergeReport{}, err
		}
		removed = doc.Config.SSHHosts[idx]
		doc.Config.SSHHosts = slices.Delete(doc.Config.SSHHosts, idx, idx+1)
		doc.MarkSection("ssh_hosts")
		return config.MergeReport{}, nil
	}); err != nil {
		return err
	}
	fmt.Printf("Removed SSH host %s (%s)\n", removed.DisplayName(), removed.NodeID())
	return nil
}

func sshSetDisabled(args []string, disabled bool) error {
	if len(args) != 1 {
		return errors.New("expected one host ID or name")
	}
	var updated config.SSHHost
	if _, err := config.Edit(config.EditOptions{}, func(doc *config.Document) (config.MergeReport, error) {
		idx, err := matchSSHHost(doc.Config.SSHHosts, args[0])
		if err != nil {
			return config.MergeReport{}, err
		}
		doc.Config.SSHHosts[idx].Disabled = disabled
		updated = doc.Config.SSHHosts[idx]
		doc.MarkSection("ssh_hosts")
		return config.MergeReport{}, nil
	}); err != nil {
		return err
	}
	verb := "Enabled"
	if disabled {
		verb = "Disabled"
	}
	fmt.Printf("%s SSH host %s (%s)\n", verb, updated.DisplayName(), updated.NodeID())
	return nil
}

func sshTest(args []string) error {
	if len(args) != 1 {
		return errors.New("ssh test takes one configured host ID/name or an SSH target")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	var host config.SSHHost
	if idx, err := matchSSHHost(cfg.SSHHosts, args[0]); err == nil {
		host = cfg.SSHHosts[idx]
	} else {
		host = config.SSHHost{Host: strings.TrimSpace(args[0])}
		if err := host.Validate(); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := sshremote.TestConnection(ctx, host)
	if err != nil {
		return err
	}
	platform := (&protocol.Node{Os: res.OS, Arch: res.Arch}).Platform()
	mode := "direct SSH"
	if res.MakodPath != "" && host.EffectiveMode() != config.SSHModeDirect {
		mode = "remote makod (" + res.MakodPath + ")"
	}
	fmt.Printf("Connected to %s in %dms\n", host.DisplayAddr(), max(res.Latency.Milliseconds(), 1))
	fmt.Printf("  Platform: %s (%s)\n", platform, res.Hostname)
	fmt.Printf("  Home:     %s\n", res.Home)
	fmt.Printf("  Mode:     %s\n", mode)
	if len(res.Agents) > 0 {
		fmt.Printf("  Agents:   %s\n", strings.Join(res.Agents, ", "))
	} else {
		fmt.Printf("  Agents:   shell only\n")
	}
	return nil
}

func sshInstall(args []string) error {
	fs := flag.NewFlagSet("mako ssh install", flag.ContinueOnError)
	configureSubcommandFlagSet(fs, args, os.Stderr)
	localBin := fs.String("binary", "", "local makod binary to upload instead of auto-detecting/cross-compiling")
	dest := fs.String("dest", "", "remote install path (default: host remote_binary or ~/.mako/bin/makod)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) != 1 {
		return errors.New("ssh install takes one configured host ID/name or an SSH target: mako ssh install <host> [-binary <path>] [-dest <remote-path>]")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	var host config.SSHHost
	if idx, err := matchSSHHost(cfg.SSHHosts, pos[0]); err == nil {
		host = cfg.SSHHosts[idx]
	} else {
		host = config.SSHHost{Host: strings.TrimSpace(pos[0])}
		if err := host.Validate(); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	res, err := sshremote.InstallMakod(ctx, host, sshremote.InstallOptions{
		LocalBinary: *localBin,
		DestPath:    *dest,
		OnProgress: func(step string) {
			fmt.Println("  " + step)
		},
	})
	if err != nil {
		return err
	}
	fmt.Printf("Installed %s (%s/%s) to %s via %s in %s\n",
		res.Version, res.OS, res.Arch, res.RemotePath, res.Method, res.Duration.Round(time.Millisecond))
	return nil
}

func sshDiscover() error {
	hosts := sshremote.DiscoverConfigHosts()
	if len(hosts) == 0 {
		fmt.Println("No concrete Host entries found in ~/.ssh/config.")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "ALIAS\tTARGET\tIDENTITY\tJUMP")
	for _, h := range hosts {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", h.Alias, h.Summary(), h.IdentityFile, h.ProxyJump)
	}
	return w.Flush()
}
