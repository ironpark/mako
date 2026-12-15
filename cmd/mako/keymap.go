package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/keymap"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const keymapCmdUsage = `Usage:
  mako keymap [list|inspect] [--config <gui.json>] [--platform <os>] [--mode <name>] [--conflicts] [--check] [--json]
  mako keymap conflicts [--config <gui.json>] [--platform <os>] [--mode <name>] [--json]
  mako keymap modes [--config <gui.json>] [--platform <os>] [--json]

Inspect resolved GUI keyboard shortcuts, multi-step '>' key sequences, and named
modal key modes, and detect conflicts or invalid bindings without starting a daemon.

Subcommands:
  list, inspect   Show resolved normal and modal bindings (default)
  conflicts       List exact-duplicate, prefix-shadowing, and validation issues
                  (exits 1 when any conflict or invalid binding exists)
  modes           List configured named modal key modes

Flags:
  --config <path>     Path to gui.json (default: $MAKO_HOME/gui.json)
  --platform <os>     Platform modifier resolution: darwin, linux, or windows
  --mode <name>       Filter to "normal" or a specific modal key mode
  --conflicts         Show only bindings with conflicts and validation issues
  --check             Exit non-zero if any conflicts or invalid bindings exist
  --json              Print structured JSON output
`

type keymapJSONReport struct {
	Platform          string                   `json:"platform"`
	ConfigPath        string                   `json:"config_path"`
	ConfigLoaded      bool                     `json:"config_loaded"`
	SequenceTimeoutMs int                      `json:"sequence_timeout_ms"`
	Clean             bool                     `json:"clean"`
	Bindings          []keymap.ResolvedBinding `json:"bindings"`
	Modes             []keymap.ResolvedMode    `json:"modes"`
	Issues            []keymap.Issue           `json:"issues"`
}

type keymapConflictsJSONReport struct {
	Platform     string         `json:"platform"`
	ConfigPath   string         `json:"config_path"`
	ConfigLoaded bool           `json:"config_loaded"`
	Clean        bool           `json:"clean"`
	Issues       []keymap.Issue `json:"issues"`
}

type keymapModesJSONReport struct {
	Platform     string                `json:"platform"`
	ConfigPath   string                `json:"config_path"`
	ConfigLoaded bool                  `json:"config_loaded"`
	Modes        []keymap.ResolvedMode `json:"modes"`
}

func keymapCmd(args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help", "help":
			_, err := io.WriteString(stdout, keymapCmdUsage)
			return err
		case "list", "ls", "inspect":
			return keymapInspectCmd(args[1:], stdout, stderr)
		case "conflicts":
			return keymapConflictsCmd(args[1:], stdout, stderr)
		case "modes":
			return keymapModesCmd(args[1:], stdout, stderr)
		}
		if !strings.HasPrefix(args[0], "-") {
			return fmt.Errorf("unknown keymap subcommand %q (want list, inspect, conflicts, or modes)", args[0])
		}
	}
	return keymapInspectCmd(args, stdout, stderr)
}

func keymapInspectCmd(args []string, stdout, stderr io.Writer) error {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			_, err := io.WriteString(stdout, keymapCmdUsage)
			return err
		}
	}
	fs := flag.NewFlagSet("keymap", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPathFlag := fs.String("config", "", "path to gui.json")
	platformFlag := fs.String("platform", "", "target platform (darwin, linux, windows)")
	modeFlag := fs.String("mode", "", "filter to normal or a named modal mode")
	conflictsOnly := fs.Bool("conflicts", false, "show only conflicted bindings and issues")
	checkFlag := fs.Bool("check", false, "exit non-zero when conflicts or invalid bindings exist")
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("keymap takes no positional arguments (got %q)", pos[0])
	}

	resolved, err := loadAndResolveKeymap(*cfgPathFlag, *platformFlag)
	if err != nil {
		return err
	}
	bindings, modes, issues, err := filterResolvedKeymap(resolved, *modeFlag, *conflictsOnly)
	if err != nil {
		return err
	}

	if *asJSON {
		rep := keymapJSONReport{
			Platform:          resolved.Platform,
			ConfigPath:        resolved.ConfigPath,
			ConfigLoaded:      resolved.ConfigLoaded,
			SequenceTimeoutMs: resolved.SequenceTimeoutMs,
			Clean:             len(issues) == 0,
			Bindings:          bindings,
			Modes:             modes,
			Issues:            issues,
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return err
		}
	} else {
		if err := renderKeymapInspectText(stdout, bindings, issues, *conflictsOnly); err != nil {
			return err
		}
	}

	if *checkFlag && len(issues) > 0 {
		return &exitCodeError{code: 1}
	}
	return nil
}

func keymapConflictsCmd(args []string, stdout, stderr io.Writer) error {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			_, err := io.WriteString(stdout, keymapCmdUsage)
			return err
		}
	}
	fs := flag.NewFlagSet("keymap conflicts", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPathFlag := fs.String("config", "", "path to gui.json")
	platformFlag := fs.String("platform", "", "target platform (darwin, linux, windows)")
	modeFlag := fs.String("mode", "", "filter to normal or a named modal mode")
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("keymap conflicts takes no positional arguments (got %q)", pos[0])
	}

	resolved, err := loadAndResolveKeymap(*cfgPathFlag, *platformFlag)
	if err != nil {
		return err
	}
	_, _, issues, err := filterResolvedKeymap(resolved, *modeFlag, true)
	if err != nil {
		return err
	}

	if *asJSON {
		rep := keymapConflictsJSONReport{
			Platform:     resolved.Platform,
			ConfigPath:   resolved.ConfigPath,
			ConfigLoaded: resolved.ConfigLoaded,
			Clean:        len(issues) == 0,
			Issues:       issues,
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return err
		}
	} else {
		if err := renderKeymapIssuesText(stdout, issues); err != nil {
			return err
		}
	}

	if len(issues) > 0 {
		return &exitCodeError{code: 1}
	}
	return nil
}

func keymapModesCmd(args []string, stdout, stderr io.Writer) error {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			_, err := io.WriteString(stdout, keymapCmdUsage)
			return err
		}
	}
	fs := flag.NewFlagSet("keymap modes", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPathFlag := fs.String("config", "", "path to gui.json")
	platformFlag := fs.String("platform", "", "target platform (darwin, linux, windows)")
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("keymap modes takes no positional arguments (got %q)", pos[0])
	}

	resolved, err := loadAndResolveKeymap(*cfgPathFlag, *platformFlag)
	if err != nil {
		return err
	}
	if *asJSON {
		rep := keymapModesJSONReport{
			Platform:     resolved.Platform,
			ConfigPath:   resolved.ConfigPath,
			ConfigLoaded: resolved.ConfigLoaded,
			Modes:        resolved.Modes,
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	if len(resolved.Modes) == 0 {
		_, err := fmt.Fprintln(stdout, "no modal key modes configured")
		return err
	}
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "MODE\tEXCLUSIVE\tONE-SHOT\tEXIT\tBINDINGS\tDESCRIPTION")
	for _, m := range resolved.Modes {
		desc := m.Description
		if desc == "" {
			desc = "-"
		}
		fmt.Fprintf(w, "%s\t%t\t%t\t%s\t%d\t%s\n",
			protocol.PrintableLine(m.Name),
			m.Exclusive,
			m.OneShot,
			m.ExitKey,
			len(m.Bindings),
			protocol.PrintableLine(desc),
		)
	}
	return w.Flush()
}

func resolveKeymapConfigPath(explicit string) (string, error) {
	p := strings.TrimSpace(explicit)
	if p != "" {
		if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				if p == "~" {
					return home, nil
				}
				return filepath.Join(home, p[2:]), nil
			}
		}
		return filepath.Clean(p), nil
	}
	dir, err := config.Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "gui.json"), nil
}

func loadAndResolveKeymap(explicitConfig, platform string) (keymap.ResolvedKeymap, error) {
	cfgPath, err := resolveKeymapConfigPath(explicitConfig)
	if err != nil {
		return keymap.ResolvedKeymap{}, err
	}
	if strings.TrimSpace(explicitConfig) != "" {
		if _, statErr := os.Stat(cfgPath); statErr != nil {
			return keymap.ResolvedKeymap{}, fmt.Errorf("read keymap config %s: %w", cfgPath, statErr)
		}
	}
	fileCfg, loaded, err := keymap.LoadFile(cfgPath)
	if err != nil {
		return keymap.ResolvedKeymap{}, err
	}
	resolved, err := keymap.Resolve(fileCfg, platform)
	if err != nil {
		return keymap.ResolvedKeymap{}, err
	}
	resolved.ConfigPath = cfgPath
	resolved.ConfigLoaded = loaded
	return resolved, nil
}

func filterResolvedKeymap(resolved keymap.ResolvedKeymap, modeFilter string, conflictsOnly bool) ([]keymap.ResolvedBinding, []keymap.ResolvedMode, []keymap.Issue, error) {
	modeName := strings.TrimSpace(modeFilter)
	allBindings := make([]keymap.ResolvedBinding, 0, len(resolved.Bindings))
	var modes []keymap.ResolvedMode

	if modeName == "" {
		allBindings = append(allBindings, resolved.Bindings...)
		for _, m := range resolved.Modes {
			modes = append(modes, m)
			allBindings = append(allBindings, m.Bindings...)
		}
	} else if strings.EqualFold(modeName, "normal") {
		modeName = "normal"
		allBindings = append(allBindings, resolved.Bindings...)
	} else {
		m, ok := resolved.Mode(modeName)
		hasIssueForMode := false
		for _, iss := range resolved.Issues {
			if iss.Mode == modeName {
				hasIssueForMode = true
				break
			}
		}
		if !ok && !hasIssueForMode {
			return nil, nil, nil, fmt.Errorf("unknown key mode %q", modeName)
		}
		if ok {
			modes = []keymap.ResolvedMode{m}
			allBindings = append(allBindings, m.Bindings...)
		}
	}

	bindings := make([]keymap.ResolvedBinding, 0, len(allBindings))
	for _, b := range allBindings {
		if conflictsOnly && len(b.Conflicts) == 0 {
			continue
		}
		bindings = append(bindings, b)
	}

	issues := make([]keymap.Issue, 0, len(resolved.Issues))
	for _, iss := range resolved.Issues {
		if modeName != "" && iss.Mode != modeName {
			continue
		}
		issues = append(issues, iss)
	}
	return bindings, modes, issues, nil
}

func renderKeymapInspectText(stdout io.Writer, bindings []keymap.ResolvedBinding, issues []keymap.Issue, conflictsOnly bool) error {
	if len(bindings) > 0 {
		w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "MODE\tSEQUENCE\tDISPLAY\tACTION\tSOURCE\tSTATUS")
		for _, b := range bindings {
			status := "ok"
			if len(b.Conflicts) > 0 {
				status = "CONFLICT: " + strings.Join(b.Conflicts, "; ")
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
				protocol.PrintableLine(b.Mode),
				protocol.PrintableLine(b.Sequence),
				protocol.PrintableLine(b.Display),
				protocol.PrintableLine(b.Action),
				protocol.PrintableLine(b.Source),
				protocol.PrintableLine(status),
			)
		}
		if err := w.Flush(); err != nil {
			return err
		}
	} else if conflictsOnly && len(issues) == 0 {
		_, err := fmt.Fprintln(stdout, "no keymap conflicts")
		return err
	}

	if len(issues) > 0 {
		if len(bindings) > 0 {
			if _, err := fmt.Fprintln(stdout); err != nil {
				return err
			}
		}
		return renderKeymapIssuesText(stdout, issues)
	}
	return nil
}

func renderKeymapIssuesText(stdout io.Writer, issues []keymap.Issue) error {
	if len(issues) == 0 {
		_, err := fmt.Fprintln(stdout, "no keymap conflicts")
		return err
	}
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "KIND\tMODE\tSEQUENCE\tMESSAGE")
	for _, iss := range issues {
		seq := iss.Sequence
		if seq == "" {
			seq = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n",
			iss.Kind,
			protocol.PrintableLine(iss.Mode),
			protocol.PrintableLine(seq),
			protocol.PrintableLine(iss.Message),
		)
	}
	return w.Flush()
}
