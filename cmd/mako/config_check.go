package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"text/tabwriter"
	"time"

	actionspec "github.com/ironpark/mako/internal/customactions/spec"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const configCmdUsage = `Usage:
  mako config check [--json]
`

type configFileDiagnosticJSON struct {
	Line    int    `json:"line,omitempty"`
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

type configFileCheckJSON struct {
	File    string                     `json:"file"`
	Path    string                     `json:"path"`
	Present bool                       `json:"present"`
	OK      bool                       `json:"ok"`
	Actions int                        `json:"actions,omitempty"`
	Events  int                        `json:"events,omitempty"`
	Timers  int                        `json:"timers,omitempty"`
	Errors  []configFileDiagnosticJSON `json:"errors,omitempty"`
}

type configCheckReportJSON struct {
	OK    bool                  `json:"ok"`
	Dir   string                `json:"dir"`
	Files []configFileCheckJSON `json:"files"`
}

func configCmd(ctx context.Context, daemonAddr string, args []string, stdout io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		_, err := io.WriteString(stdout, configCmdUsage)
		return err
	}
	switch args[0] {
	case "check":
		return configCheckCmd(ctx, daemonAddr, args[1:], stdout)
	default:
		return fmt.Errorf("unknown config command %q (expected check)", args[0])
	}
}

func configCheckCmd(ctx context.Context, daemonAddr string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("config check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako config check [--json]", fs)
		}
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("config check takes no positional arguments (got %q)", pos[0])
	}

	dir, err := config.Dir()
	if err != nil {
		return err
	}
	cfgPath, err := config.Path()
	if err != nil {
		return err
	}
	guiPath, err := config.GuiPath()
	if err != nil {
		return err
	}
	actionsPath, err := config.ActionsPath()
	if err != nil {
		return err
	}

	report := configCheckReportJSON{
		OK:    true,
		Dir:   dir,
		Files: make([]configFileCheckJSON, 0, 3),
	}

	// 1. config.json
	cfgEntry := configFileCheckJSON{File: "config.json", Path: cfgPath, OK: true}
	if data, rerr := os.ReadFile(cfgPath); errors.Is(rerr, os.ErrNotExist) {
		cfgEntry.Present = false
	} else if rerr != nil {
		cfgEntry.Present = true
		cfgEntry.OK = false
		cfgEntry.Errors = []configFileDiagnosticJSON{{Message: rerr.Error()}}
	} else {
		cfgEntry.Present = true
		for _, d := range config.CheckConfigJSON(data) {
			cfgEntry.OK = false
			cfgEntry.Errors = append(cfgEntry.Errors, configFileDiagnosticJSON{
				Line:    d.Line,
				Field:   d.Field,
				Message: d.Message,
			})
		}
	}
	if !cfgEntry.OK {
		report.OK = false
	}
	report.Files = append(report.Files, cfgEntry)

	// 2. gui.json
	guiEntry := configFileCheckJSON{File: "gui.json", Path: guiPath, OK: true}
	if data, rerr := os.ReadFile(guiPath); errors.Is(rerr, os.ErrNotExist) {
		guiEntry.Present = false
	} else if rerr != nil {
		guiEntry.Present = true
		guiEntry.OK = false
		guiEntry.Errors = []configFileDiagnosticJSON{{Message: rerr.Error()}}
	} else {
		guiEntry.Present = true
		for _, d := range actionspec.CheckGUIJSON(data) {
			guiEntry.OK = false
			guiEntry.Errors = append(guiEntry.Errors, configFileDiagnosticJSON{
				Line:    d.Line,
				Field:   d.Field,
				Message: d.Message,
			})
		}
	}
	if !guiEntry.OK {
		report.OK = false
	}
	report.Files = append(report.Files, guiEntry)

	// 3. actions.js — prefer isolated QuickJS dry-run via makod when running,
	// falling back to offline pure-Go lexical/spec validation only when makod is
	// unreachable or predates RevisionCustomActions.
	actEntry := configFileCheckJSON{File: "actions.js", Path: actionsPath, OK: true}
	if data, rerr := os.ReadFile(actionsPath); errors.Is(rerr, os.ErrNotExist) {
		actEntry.Present = false
	} else if rerr != nil {
		actEntry.Present = true
		actEntry.OK = false
		actEntry.Errors = []configFileDiagnosticJSON{{Message: rerr.Error()}}
	} else {
		actEntry.Present = true
		checkedByDaemon, daemonErr := tryDaemonActionsCheck(ctx, daemonAddr, data, &actEntry)
		if checkedByDaemon {
			if daemonErr != "" {
				actEntry.OK = false
				actEntry.Errors = append(actEntry.Errors, configFileDiagnosticJSON{
					Message: daemonErr,
				})
			}
		} else {
			specRes := actionspec.ValidateSource(string(data))
			actEntry.Actions = len(specRes.Actions)
			actEntry.Events = len(specRes.Events)
			actEntry.Timers = len(specRes.Timers)
			for _, d := range specRes.Errors {
				actEntry.OK = false
				actEntry.Errors = append(actEntry.Errors, configFileDiagnosticJSON{
					Line:    d.Line,
					Field:   d.Field,
					Message: d.Message,
				})
			}
		}
	}
	if !actEntry.OK {
		report.OK = false
	}
	report.Files = append(report.Files, actEntry)

	if *asJSON {
		if err := writeIndentedJSON(stdout, report); err != nil {
			return err
		}
		if !report.OK {
			return &exitCodeError{code: 1}
		}
		return nil
	}

	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	for _, f := range report.Files {
		switch {
		case !f.Present:
			fmt.Fprintf(w, "%s\tabsent\t%s\n", f.File, f.Path)
		case f.OK:
			fmt.Fprintf(w, "%s\tOK\t%s\n", f.File, f.Path)
		default:
			fmt.Fprintf(w, "%s\tFAIL\t%s\n", f.File, f.Path)
			for _, d := range f.Errors {
				switch {
				case d.Line > 0 && d.Field != "":
					fmt.Fprintf(w, "  line %d (%s): %s\n", d.Line, d.Field, d.Message)
				case d.Line > 0:
					fmt.Fprintf(w, "  line %d: %s\n", d.Line, d.Message)
				case d.Field != "":
					fmt.Fprintf(w, "  %s: %s\n", d.Field, d.Message)
				default:
					fmt.Fprintf(w, "  %s\n", d.Message)
				}
			}
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if !report.OK {
		return &exitCodeError{code: 1}
	}
	return nil
}

// tryDaemonActionsCheck attempts to dry-check src via a running local makod's
// isolated QuickJS runtime. It returns checked=false ONLY when makod is
// unreachable or older than RevisionCustomActions; once connected to a capable
// daemon, timeouts and RPC errors are reported honestly rather than swallowed.
func tryDaemonActionsCheck(ctx context.Context, daemonAddr string, src []byte, entry *configFileCheckJSON) (checked bool, errMsg string) {
	dialCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	c, err := client.Dial(dialCtx, daemonAddr)
	if err != nil {
		return false, ""
	}
	defer c.Close()

	if rev := c.Node().GetRevision(); rev > 0 && rev < protocol.RevisionCustomActions {
		return false, ""
	}

	// Allow comfortably more than the daemon's 5s QuickJS step budget so infinite
	// loops in actions.js return the daemon's step-timeout LoadError instead of
	// racing a shorter client timeout.
	reqCtx, rcancel := context.WithTimeout(ctx, 15*time.Second)
	defer rcancel()
	res, err := c.ListCustomActions(reqCtx, &protocol.ListCustomActions{
		CheckOnly:   true,
		CheckSource: src,
	})
	if err != nil {
		if protocol.HasCode(err, protocol.CodeUnsupported) {
			return false, ""
		}
		return true, err.Error()
	}
	if res.GetLoadError() != "" {
		return true, res.GetLoadError()
	}
	entry.Actions = len(res.GetActions())
	entry.Events = len(res.GetEvents())
	entry.Timers = int(res.GetTimerCount())
	return true, ""
}
