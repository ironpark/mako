package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/ironpark/mako/internal/agent/skills"
)

const skillCmdUsage = `Usage:
  mako skill [status] [-agent <name>] [--json]
  mako skill setup [-agent <name>] [--all] [--force] [--json]
  mako skill remove [-agent <name>] [--force] [--json]

Manage Mako's built-in skill tree and external startup/lifecycle hooks for
Claude Code (claude), Codex (codex), OpenCode (opencode), and Pi (pi).
`

type skillAgentFlag []string

func (f *skillAgentFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *skillAgentFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}

type skillReportJSON struct {
	Agents []skills.AgentIntegrationStatus `json:"agents"`
}

func skillCmd(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return skillStatusCmd(nil, stdout, stderr)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "-h", "--help", "help":
		_, err := io.WriteString(stdout, skillCmdUsage)
		return err
	case "status":
		return skillStatusCmd(rest, stdout, stderr)
	case "setup":
		return skillSetupCmd(rest, stdout, stderr)
	case "remove", "rm":
		return skillRemoveCmd(rest, stdout, stderr)
	default:
		if strings.HasPrefix(sub, "-") {
			return skillStatusCmd(args, stdout, stderr)
		}
		return fmt.Errorf("unknown skill command %q (expected status, setup, or remove)", sub)
	}
}

func skillStatusCmd(args []string, stdout, _ io.Writer) error {
	fs := flag.NewFlagSet("skill status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var agents skillAgentFlag
	fs.Var(&agents, "agent", "target external agent (claude, codex, opencode, pi; repeatable or comma-separated)")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako skill [status] [-agent <name>] [--json]", fs)
		}
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("skill status takes no positional arguments (got %s)", strings.Join(pos, " "))
	}

	items, err := skills.StatusExternal(skills.ExternalOptions{
		Agents: agents,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		if items == nil {
			items = []skills.AgentIntegrationStatus{}
		}
		return writeIndentedJSON(stdout, skillReportJSON{Agents: items})
	}
	return writeSkillStatusTable(stdout, items, false)
}

func skillSetupCmd(args []string, stdout, _ io.Writer) error {
	fs := flag.NewFlagSet("skill setup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var agents skillAgentFlag
	fs.Var(&agents, "agent", "target external agent (claude, codex, opencode, pi; repeatable or comma-separated)")
	all := fs.Bool("all", false, "install for all supported agents even when not detected")
	force := fs.Bool("force", false, "overwrite locally modified Mako skill or hook files")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako skill setup [-agent <name>] [--all] [--force] [--json]", fs)
		}
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("skill setup takes no positional arguments (got %s)", strings.Join(pos, " "))
	}

	items, err := skills.SetupExternal(skills.ExternalOptions{
		Agents: agents,
		All:    *all,
		Force:  *force,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		if items == nil {
			items = []skills.AgentIntegrationStatus{}
		}
		return writeIndentedJSON(stdout, skillReportJSON{Agents: items})
	}
	if err := writeSkillStatusTable(stdout, items, true); err != nil {
		return err
	}
	allSkipped := len(items) > 0
	for _, it := range items {
		if it.Action != "skipped" {
			allSkipped = false
			break
		}
	}
	if allSkipped {
		fmt.Fprintln(stdout, "no external agents detected; pass --all or -agent <name> to install anyway")
	}
	return nil
}

func skillRemoveCmd(args []string, stdout, _ io.Writer) error {
	fs := flag.NewFlagSet("skill remove", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var agents skillAgentFlag
	fs.Var(&agents, "agent", "target external agent (claude, codex, opencode, pi; repeatable or comma-separated)")
	force := fs.Bool("force", false, "also remove locally modified Mako skill or hook files")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako skill remove [-agent <name>] [--force] [--json]", fs)
		}
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("skill remove takes no positional arguments (got %s)", strings.Join(pos, " "))
	}

	items, err := skills.RemoveExternal(skills.ExternalOptions{
		Agents: agents,
		Force:  *force,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		if items == nil {
			items = []skills.AgentIntegrationStatus{}
		}
		return writeIndentedJSON(stdout, skillReportJSON{Agents: items})
	}
	return writeSkillStatusTable(stdout, items, true)
}

func writeSkillStatusTable(stdout io.Writer, items []skills.AgentIntegrationStatus, includeAction bool) error {
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	if includeAction {
		fmt.Fprintln(w, "AGENT\tACTION\tSTATUS\tSKILL\tHOOKS\tSKILL DIR")
	} else {
		fmt.Fprintln(w, "AGENT\tDETECTED\tSTATUS\tSKILL\tHOOKS\tSKILL DIR")
	}
	for _, it := range items {
		col2 := "no"
		if it.Detected {
			col2 = "yes"
		}
		if includeAction {
			col2 = it.Action
			if col2 == "" {
				col2 = "-"
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			it.Agent,
			col2,
			it.Status,
			it.SkillStatus,
			it.HookStatus,
			it.SkillDir,
		)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for _, it := range items {
		for _, detail := range it.Details {
			fmt.Fprintf(stdout, "note [%s]: %s\n", it.Agent, detail)
		}
	}
	return nil
}
