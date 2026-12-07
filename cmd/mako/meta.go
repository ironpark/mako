package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"text/tabwriter"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	metaspec "github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/sys/repotrust"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const metaCmdUsage = `Usage:
  mako meta [list] [--project <dir>] [--all] [--json]
  mako meta show <name> [--project <dir>] [--json]
  mako meta check [<name-or-file>...] [--project <dir>] [--json]
  mako meta run <name> [args...] [--dry-run] [--project <dir>] [--session <id>] [--json]
  mako meta migrate [--dry-run] [--force] [--with-agent <agent[:profile]>] [--yes] [--json]
`

const maxAgentMigrationRetries = 2

func metaCmd(ctx context.Context, c *client.Client, nodeID, defaultProject string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return metaListCmd(ctx, c, nodeID, defaultProject, nil, stdout)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "-h", "--help", "help":
		_, err := io.WriteString(stdout, metaCmdUsage)
		return err
	case "list", "ls":
		return metaListCmd(ctx, c, nodeID, defaultProject, rest, stdout)
	case "show":
		return metaShowCmd(ctx, c, nodeID, defaultProject, rest, stdout)
	case "check":
		return metaCheckCmd(ctx, c, nodeID, defaultProject, rest, stdout)
	case "run":
		return metaRunCmd(ctx, c, nodeID, defaultProject, rest, stdout, stderr)
	case "migrate":
		return metaMigrateCmd(ctx, c, nodeID, rest, stdin, stdout, stderr)
	default:
		if strings.HasPrefix(sub, "-") {
			return metaListCmd(ctx, c, nodeID, defaultProject, args, stdout)
		}
		return fmt.Errorf("unknown meta command %q (expected list, show, check, run, or migrate)", sub)
	}
}

func isRemoteTargetNode(c *client.Client, nodeID string) bool {
	if nodeID == "" {
		return false
	}
	if c == nil || c.Node() == nil {
		return true
	}
	return nodeID != c.Node().GetId()
}

// resolveMetaProjectDir determines the project_dir sent to daemon meta prompt
// RPCs. An explicit subcommand --project flag wins, then the global -project
// flag. When neither is given and sessionID is empty on a local node, cwd is
// used so project-scoped meta prompts in the active repository are discovered.
func resolveMetaProjectDir(c *client.Client, nodeID, flagProject, defaultProject, sessionID string) (string, error) {
	explicit := strings.TrimSpace(flagProject)
	if explicit == "" {
		explicit = strings.TrimSpace(defaultProject)
	}
	remote := isRemoteTargetNode(c, nodeID)
	if explicit != "" {
		p, _, err := resolveProjectPath(explicit, "", remote)
		return p, err
	}
	if strings.TrimSpace(sessionID) != "" || remote {
		return "", nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", nil
	}
	return filepath.Clean(cwd), nil
}

// --- JSON DTOs ---

type metaArgJSON struct {
	Name        string   `json:"name"`
	Type        string   `json:"type,omitempty"`
	Description string   `json:"description,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Default     *string  `json:"default_value,omitempty"`
	Options     []string `json:"options,omitempty"`
	Rest        bool     `json:"rest,omitempty"`
}

type metaPromptJSON struct {
	Name             string        `json:"name"`
	Scope            string        `json:"scope"`
	Mode             string        `json:"mode"`
	Description      string        `json:"description,omitempty"`
	Agents           []string      `json:"agents,omitempty"`
	Tags             []string      `json:"tags,omitempty"`
	Args             []metaArgJSON `json:"args,omitempty"`
	Path             string        `json:"path,omitempty"`
	Sha256           string        `json:"sha256,omitempty"`
	NeedsTrust       bool          `json:"needs_trust,omitempty"`
	Trusted          bool          `json:"trusted"`
	RepoRoot         string        `json:"repo_root,omitempty"`
	RelPath          string        `json:"rel_path,omitempty"`
	OverridesBuiltin bool          `json:"overrides_builtin,omitempty"`
	ShadowedBy       string        `json:"shadowed_by,omitempty"`
	ParseError       string        `json:"parse_error,omitempty"`
	Content          string        `json:"content,omitempty"`
}

func metaPromptToJSON(it *protocol.MetaPromptInfo, includeContent bool) metaPromptJSON {
	out := metaPromptJSON{
		Name:             it.GetName(),
		Scope:            it.GetScope(),
		Mode:             cmp.Or(it.GetMode(), string(metaspec.ModePrompt)),
		Description:      it.GetDescription(),
		Agents:           it.GetAgents(),
		Tags:             it.GetTags(),
		Path:             it.GetPath(),
		Sha256:           it.GetSha256(),
		NeedsTrust:       it.GetNeedsTrust(),
		Trusted:          it.GetTrusted(),
		RepoRoot:         it.GetRepoRoot(),
		RelPath:          it.GetRelPath(),
		OverridesBuiltin: it.GetOverridesBuiltin(),
		ShadowedBy:       it.GetShadowedBy(),
		ParseError:       it.GetParseError(),
	}
	if includeContent && len(it.GetContent()) > 0 {
		out.Content = string(it.GetContent())
	}
	if args := it.GetArgs(); len(args) > 0 {
		out.Args = make([]metaArgJSON, len(args))
		for i, a := range args {
			entry := metaArgJSON{
				Name:        a.GetName(),
				Type:        a.GetType(),
				Description: a.GetDescription(),
				Required:    a.GetRequired(),
				Options:     a.GetOptions(),
				Rest:        a.GetRest(),
			}
			if a.DefaultValue != nil {
				v := a.GetDefaultValue()
				entry.Default = &v
			}
			out.Args[i] = entry
		}
	}
	return out
}

type metaMigrationJSON struct {
	Kind        string   `json:"kind"`
	Name        string   `json:"name"`
	Path        string   `json:"path,omitempty"`
	Status      string   `json:"status"`
	Diagnostics []string `json:"diagnostics,omitempty"`
}

func migrationItemToJSON(it *protocol.MigrationItemInfo) metaMigrationJSON {
	return metaMigrationJSON{
		Kind:        it.GetKind(),
		Name:        it.GetName(),
		Path:        it.GetPath(),
		Status:      it.GetStatus(),
		Diagnostics: it.GetDiagnostics(),
	}
}

func writeIndentedJSON(out io.Writer, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(data))
	return err
}

func writeFlagUsage(out io.Writer, usageLine string, fs *flag.FlagSet) error {
	if _, err := fmt.Fprintln(out, usageLine); err != nil {
		return err
	}
	fs.SetOutput(out)
	fs.PrintDefaults()
	return nil
}

// --- meta list ---

func metaListCmd(ctx context.Context, c *client.Client, nodeID, defaultProject string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("meta list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	project := fs.String("project", "", "project directory")
	all := fs.Bool("all", false, "include shadowed meta prompts")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako meta [list] [--project <dir>] [--all] [--json]", fs)
		}
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("meta list takes no positional arguments (got %s)", strings.Join(pos, " "))
	}
	if err := ensureRevisionSupport(ctx, c, nodeID, protocol.RevisionMetaPrompts, "meta list"); err != nil {
		return err
	}
	projectDir, err := resolveMetaProjectDir(c, nodeID, *project, defaultProject, "")
	if err != nil {
		return err
	}
	res, err := c.ListMetaPrompts(ctx, &protocol.ListMetaPrompts{
		NodeId:          nodeID,
		ProjectDir:      projectDir,
		IncludeShadowed: *all,
	})
	if err != nil {
		return err
	}

	if *asJSON {
		items := make([]metaPromptJSON, 0, len(res.GetItems()))
		for _, it := range res.GetItems() {
			items = append(items, metaPromptToJSON(it, false))
		}
		return writeIndentedJSON(stdout, struct {
			Items []metaPromptJSON `json:"items"`
		}{Items: items})
	}

	if len(res.GetItems()) == 0 {
		fmt.Fprintln(stdout, "no meta prompts found")
		return nil
	}
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSCOPE\tMODE\tARGS\tDESCRIPTION")
	for _, it := range res.GetItems() {
		scope := formatMetaScope(it)
		mode := cmp.Or(it.GetMode(), string(metaspec.ModePrompt))
		argSummary := formatMetaPromptArgs(it.GetArgs())
		desc := protocol.PrintableLine(it.GetDescription())
		if pe := it.GetParseError(); pe != "" {
			note := "[parse error: " + protocol.PrintableLine(pe) + "]"
			if desc != "" {
				desc += " " + note
			} else {
				desc = note
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n",
			protocol.PrintableLine(it.GetName()),
			scope,
			protocol.PrintableLine(mode),
			argSummary,
			desc,
		)
	}
	return w.Flush()
}

func formatMetaScope(it *protocol.MetaPromptInfo) string {
	scope := it.GetScope()
	var notes []string
	if by := it.GetShadowedBy(); by != "" {
		notes = append(notes, "shadowed by "+by)
	}
	if scope == string(metaspec.ScopeProject) && it.GetNeedsTrust() && !it.GetTrusted() {
		notes = append(notes, "untrusted")
	}
	if len(notes) == 0 {
		return scope
	}
	return scope + " (" + strings.Join(notes, ", ") + ")"
}

func formatMetaPromptArgs(args []*protocol.MetaPromptArg) string {
	if len(args) == 0 {
		return "-"
	}
	parts := make([]string, len(args))
	for i, a := range args {
		label := a.GetName()
		if a.GetRest() {
			label += "..."
		}
		if a.GetRequired() {
			parts[i] = "<" + label + ">"
		} else {
			parts[i] = "[" + label + "]"
		}
	}
	return strings.Join(parts, " ")
}

// --- meta show ---

func metaShowCmd(ctx context.Context, c *client.Client, nodeID, defaultProject string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("meta show", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	project := fs.String("project", "", "project directory")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako meta show <name> [--project <dir>] [--json]", fs)
		}
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: mako meta show <name> [--project <dir>] [--json]")
	}
	name := strings.TrimPrefix(strings.TrimSpace(pos[0]), "//")
	if name == "" {
		return errors.New("meta show needs a meta prompt name")
	}
	if err := ensureRevisionSupport(ctx, c, nodeID, protocol.RevisionMetaPrompts, "meta show"); err != nil {
		return err
	}
	projectDir, err := resolveMetaProjectDir(c, nodeID, *project, defaultProject, "")
	if err != nil {
		return err
	}
	res, err := c.ListMetaPrompts(ctx, &protocol.ListMetaPrompts{
		NodeId:         nodeID,
		ProjectDir:     projectDir,
		IncludeContent: true,
	})
	if err != nil {
		return err
	}
	var found *protocol.MetaPromptInfo
	for _, it := range res.GetItems() {
		if it.GetName() == name {
			found = it
			break
		}
	}
	if found == nil {
		return fmt.Errorf("meta prompt %q not found", name)
	}

	if *asJSON {
		return writeIndentedJSON(stdout, metaPromptToJSON(found, true))
	}

	scopeLine := found.GetScope()
	if found.GetOverridesBuiltin() {
		scopeLine += " (overrides builtin)"
	}
	fmt.Fprintf(stdout, "Name:        %s\n", protocol.PrintableLine(found.GetName()))
	fmt.Fprintf(stdout, "Scope:       %s\n", scopeLine)
	fmt.Fprintf(stdout, "Mode:        %s\n", cmp.Or(found.GetMode(), string(metaspec.ModePrompt)))
	if p := found.GetPath(); p != "" {
		fmt.Fprintf(stdout, "Path:        %s\n", protocol.PrintableLine(p))
	} else {
		fmt.Fprintln(stdout, "Path:        (builtin)")
	}
	if found.GetScope() == string(metaspec.ScopeProject) {
		switch {
		case !found.GetNeedsTrust():
			fmt.Fprintln(stdout, "Trust:       not required (plain)")
		case found.GetTrusted():
			fmt.Fprintln(stdout, "Trust:       trusted")
		default:
			allowPath := found.GetPath()
			if allowPath == "" && found.GetRepoRoot() != "" && found.GetRelPath() != "" {
				allowPath = nodePath(found.GetRepoRoot(), found.GetRelPath())
			}
			fmt.Fprintf(stdout, "Trust:       untrusted (allow with: %s)\n",
				protocol.PrintableLine(repotrust.AllowCommand(nodeID, allowPath)))
		}
	}
	if h := found.GetSha256(); h != "" {
		fmt.Fprintf(stdout, "SHA256:      %s\n", h)
	}
	if tags := found.GetTags(); len(tags) > 0 {
		fmt.Fprintf(stdout, "Tags:        %s\n", protocol.PrintableLine(strings.Join(tags, ", ")))
	}
	if agents := found.GetAgents(); len(agents) > 0 {
		fmt.Fprintf(stdout, "Agents:      %s\n", protocol.PrintableLine(strings.Join(agents, ", ")))
	}
	if desc := found.GetDescription(); desc != "" {
		fmt.Fprintf(stdout, "Description: %s\n", protocol.PrintableLine(desc))
	}
	if len(found.GetArgs()) > 0 {
		fmt.Fprintf(stdout, "Args:        %s\n", formatMetaPromptArgs(found.GetArgs()))
	}
	if pe := found.GetParseError(); pe != "" {
		fmt.Fprintf(stdout, "Parse Error: %s\n", protocol.PrintableLine(pe))
	}
	fmt.Fprintln(stdout, "----")
	text := protocol.Printable(string(found.GetContent()))
	fmt.Fprint(stdout, text)
	if text != "" && !strings.HasSuffix(text, "\n") {
		fmt.Fprintln(stdout)
	}
	return nil
}

// --- meta check ---

type metaCheckEntry struct {
	Target string `json:"target"`
	Name   string `json:"name,omitempty"`
	Scope  string `json:"scope,omitempty"`
	Path   string `json:"path,omitempty"`
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
}

type metaCheckReport struct {
	OK         bool                `json:"ok"`
	Results    []metaCheckEntry    `json:"results"`
	NeedsAgent []metaMigrationJSON `json:"needs_agent,omitempty"`
}

func looksLikeLocalMetaFile(arg string) bool {
	if fi, err := os.Stat(arg); err == nil && !fi.IsDir() {
		return true
	}
	return strings.HasSuffix(strings.ToLower(arg), ".md") ||
		strings.ContainsAny(arg, `/\`) ||
		strings.HasPrefix(arg, ".")
}

func metaCheckCmd(ctx context.Context, c *client.Client, nodeID, defaultProject string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("meta check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	project := fs.String("project", "", "project directory")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako meta check [<name-or-file>...] [--project <dir>] [--json]", fs)
		}
		return err
	}
	if err := ensureRevisionSupport(ctx, c, nodeID, protocol.RevisionMetaPrompts, "meta check"); err != nil {
		return err
	}
	projectDir, err := resolveMetaProjectDir(c, nodeID, *project, defaultProject, "")
	if err != nil {
		return err
	}

	report := metaCheckReport{
		OK:      true,
		Results: []metaCheckEntry{},
	}

	checkContentOnDaemon := func(scope, name string, content []byte) error {
		checkScope := string(metaspec.ScopeUser)
		if scope == string(metaspec.ScopeProject) {
			checkScope = string(metaspec.ScopeProject)
		}
		_, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
			NodeId:     nodeID,
			ProjectDir: projectDir,
			Scope:      checkScope,
			Name:       name,
			Content:    content,
			CheckOnly:  true,
		})
		return err
	}

	if len(pos) == 0 {
		res, err := c.ListMetaPrompts(ctx, &protocol.ListMetaPrompts{
			NodeId:           nodeID,
			ProjectDir:       projectDir,
			IncludeContent:   true,
			IncludeMigration: true,
		})
		if err != nil {
			return err
		}
		for _, it := range res.GetItems() {
			entry := metaCheckEntry{
				Target: it.GetName(),
				Name:   it.GetName(),
				Scope:  it.GetScope(),
				Path:   it.GetPath(),
				OK:     true,
			}
			if pe := it.GetParseError(); pe != "" {
				entry.OK = false
				entry.Error = pe
			} else if it.GetScope() == string(metaspec.ScopeUser) || it.GetScope() == string(metaspec.ScopeProject) {
				if cerr := checkContentOnDaemon(it.GetScope(), it.GetName(), it.GetContent()); cerr != nil {
					entry.OK = false
					entry.Error = cerr.Error()
				}
			}
			if !entry.OK {
				report.OK = false
			}
			report.Results = append(report.Results, entry)
		}
		for _, mi := range res.GetMigrationItems() {
			if mi.GetStatus() == "needs_agent" {
				report.NeedsAgent = append(report.NeedsAgent, migrationItemToJSON(mi))
			}
		}
	} else {
		var cachedList *protocol.MetaPrompts
		loadList := func() (*protocol.MetaPrompts, error) {
			if cachedList != nil {
				return cachedList, nil
			}
			res, err := c.ListMetaPrompts(ctx, &protocol.ListMetaPrompts{
				NodeId:         nodeID,
				ProjectDir:     projectDir,
				IncludeContent: true,
			})
			if err != nil {
				return nil, err
			}
			cachedList = res
			return cachedList, nil
		}

		for _, target := range pos {
			if looksLikeLocalMetaFile(target) {
				entry := metaCheckEntry{
					Target: target,
					Path:   target,
					Scope:  "file",
				}
				data, rerr := os.ReadFile(target)
				if rerr != nil {
					entry.OK = false
					entry.Error = rerr.Error()
					report.OK = false
					report.Results = append(report.Results, entry)
					continue
				}
				stem := strings.TrimSuffix(filepath.Base(target), filepath.Ext(target))
				entry.Name = stem
				checkName := stem
				var nameErr string
				if !metaspec.ValidName(stem) {
					checkName = "check-file"
					nameErr = fmt.Sprintf("filename stem %q is not a valid //name (must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$)", stem)
				}
				cerr := checkContentOnDaemon(string(metaspec.ScopeUser), checkName, data)
				switch {
				case cerr != nil && nameErr != "":
					entry.OK = false
					entry.Error = nameErr + "; " + cerr.Error()
					report.OK = false
				case cerr != nil:
					entry.OK = false
					entry.Error = cerr.Error()
					report.OK = false
				case nameErr != "":
					entry.OK = false
					entry.Error = nameErr
					report.OK = false
				default:
					entry.OK = true
				}
				report.Results = append(report.Results, entry)
				continue
			}

			name := strings.TrimPrefix(strings.TrimSpace(target), "//")
			list, lerr := loadList()
			if lerr != nil {
				return lerr
			}
			var found *protocol.MetaPromptInfo
			for _, it := range list.GetItems() {
				if it.GetName() == name {
					found = it
					break
				}
			}
			if found == nil {
				report.OK = false
				report.Results = append(report.Results, metaCheckEntry{
					Target: target,
					Name:   name,
					OK:     false,
					Error:  fmt.Sprintf("meta prompt %q not found", name),
				})
				continue
			}
			entry := metaCheckEntry{
				Target: target,
				Name:   found.GetName(),
				Scope:  found.GetScope(),
				Path:   found.GetPath(),
				OK:     true,
			}
			if pe := found.GetParseError(); pe != "" {
				entry.OK = false
				entry.Error = pe
			} else if cerr := checkContentOnDaemon(found.GetScope(), found.GetName(), found.GetContent()); cerr != nil {
				entry.OK = false
				entry.Error = cerr.Error()
			}
			if !entry.OK {
				report.OK = false
			}
			report.Results = append(report.Results, entry)
		}
	}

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
	for _, r := range report.Results {
		status := "OK"
		detail := ""
		if !r.OK {
			status = "FAIL"
			detail = protocol.PrintableLine(r.Error)
		}
		scope := r.Scope
		if scope == "" {
			scope = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", status, protocol.PrintableLine(r.Target), scope, detail)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if len(report.NeedsAgent) > 0 {
		fmt.Fprintf(stdout, "\nNeeds agent migration (%d):\n", len(report.NeedsAgent))
		for _, mi := range report.NeedsAgent {
			fmt.Fprintf(stdout, "  [%s] %s (%s)\n", mi.Kind, protocol.PrintableLine(mi.Name), protocol.PrintableLine(mi.Path))
			for _, d := range mi.Diagnostics {
				fmt.Fprintf(stdout, "    - %s\n", protocol.PrintableLine(d))
			}
		}
		fmt.Fprintln(stdout, "Run `mako meta migrate --with-agent <agent[:profile]>` or `mako plugins migrate --with-agent <agent[:profile]>` to migrate.")
	}
	if !report.OK {
		return &exitCodeError{code: 1}
	}
	return nil
}

// --- meta run ---

type metaRunSpawnedJSON struct {
	SessionID string `json:"session_id"`
	NodeID    string `json:"node_id,omitempty"`
	Agent     string `json:"agent"`
	Profile   string `json:"profile,omitempty"`
	Name      string `json:"name,omitempty"`
	Project   string `json:"project,omitempty"`
}

type metaRunTraceJSON struct {
	Method     string `json:"method"`
	Summary    string `json:"summary,omitempty"`
	Stubbed    bool   `json:"stubbed"`
	DurationMs int64  `json:"duration_ms"`
}

type metaUntrustedJSON struct {
	Root         string `json:"root,omitempty"`
	Path         string `json:"path"`
	FullPath     string `json:"full_path"`
	Sha256       string `json:"sha256"`
	AllowCommand string `json:"allow_command"`
}

type metaRunResultJSON struct {
	Output        string               `json:"output"`
	Mode          string               `json:"mode,omitempty"`
	DryRun        bool                 `json:"dry_run,omitempty"`
	Spawned       []metaRunSpawnedJSON `json:"spawned,omitempty"`
	Trace         []metaRunTraceJSON   `json:"trace,omitempty"`
	UntrustedFile *metaUntrustedJSON   `json:"untrusted_file,omitempty"`
}

// quoteMetaCallWord quotes s so metaprompt/spec (which uses agentspec.SplitArgs)
// reads s back as a single literal word.
func quoteMetaCallWord(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\n'\"\\$") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func isJSONArrayLiteral(s string) bool {
	return len(s) >= 2 && s[0] == '[' && s[len(s)-1] == ']' && json.Valid([]byte(s))
}

func protoArgsToSpec(args []*protocol.MetaPromptArg) []metaspec.Arg {
	if len(args) == 0 {
		return nil
	}
	out := make([]metaspec.Arg, len(args))
	for i, a := range args {
		typ := metaspec.Type(a.GetType())
		if typ == "" {
			if len(a.GetOptions()) > 0 {
				typ = metaspec.Select
			} else {
				typ = metaspec.String
			}
		}
		out[i] = metaspec.Arg{
			Name:     a.GetName(),
			Type:     typ,
			Required: a.GetRequired(),
			Options:  a.GetOptions(),
			Rest:     a.GetRest(),
		}
	}
	return out
}

func resolveMetaPromptArgDefs(ctx context.Context, c *client.Client, nodeID, sessionID, projectDir, name string) []metaspec.Arg {
	if c != nil {
		res, err := c.ListMetaPrompts(ctx, &protocol.ListMetaPrompts{
			NodeId:     nodeID,
			SessionId:  sessionID,
			ProjectDir: projectDir,
		})
		if err == nil {
			for _, it := range res.GetItems() {
				if it.GetName() == name {
					return protoArgsToSpec(it.GetArgs())
				}
			}
		}
	}
	if b := metaspec.BuiltinMetaPrompt(name); b != nil {
		return b.Args
	}
	return nil
}

func encodeMultiRestArgs(rem []string) string {
	if len(rem) == 0 {
		return ""
	}
	if len(rem) == 1 && isJSONArrayLiteral(rem[0]) {
		return rem[0]
	}
	plain := true
	for i, tok := range rem {
		if tok == "" || strings.ContainsAny(tok, " \t\n\r,'\"\\") || (i == 0 && strings.HasPrefix(tok, "[")) {
			plain = false
			break
		}
	}
	if plain {
		return strings.Join(rem, " ")
	}
	b, _ := json.Marshal(rem)
	return string(b)
}

// encodeMetaPromptArgs joins CLI positional/named arguments into the call
// argument string expected by metaprompt/spec.BindArgs, honoring rest: true
// arguments and scalar vs multi-value (files/list) JSON array tokens.
func encodeMetaPromptArgs(argDefs []metaspec.Arg, args []string) string {
	if len(args) == 0 {
		return ""
	}
	var restArg *metaspec.Arg
	if n := len(argDefs); n > 0 && argDefs[n-1].Rest {
		restArg = &argDefs[n-1]
	}
	argByName := func(name string) *metaspec.Arg {
		for i := range argDefs {
			if argDefs[i].Name == name {
				return &argDefs[i]
			}
		}
		return nil
	}
	bound := make(map[string]bool, len(argDefs))
	next := 0
	nextPositional := func() *metaspec.Arg {
		for next < len(argDefs) {
			if !bound[argDefs[next].Name] {
				return &argDefs[next]
			}
			next++
		}
		return nil
	}
	waitingBeforeRest := func() bool {
		if restArg == nil {
			return false
		}
		for i := 0; i < len(argDefs)-1; i++ {
			if !bound[argDefs[i].Name] {
				return true
			}
		}
		return false
	}
	encodeValue := func(target *metaspec.Arg, val string) string {
		if target != nil && target.Type.IsMulti() && isJSONArrayLiteral(val) {
			return val
		}
		return quoteMetaCallWord(val)
	}

	parts := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if restArg != nil && !waitingBeforeRest() {
			rem := args[i:]
			if restArg.Type.IsMulti() {
				parts = append(parts, encodeMultiRestArgs(rem))
			} else {
				parts = append(parts, strings.Join(rem, " "))
			}
			break
		}
		tok := args[i]
		if eq := strings.IndexByte(tok, '='); eq > 0 && metaspec.IsName(tok[:eq]) {
			name, val := tok[:eq], tok[eq+1:]
			if len(argDefs) > 0 {
				if a := argByName(name); a != nil && !a.Rest {
					parts = append(parts, name+"="+encodeValue(a, val))
					bound[a.Name] = true
					continue
				}
			} else {
				parts = append(parts, name+"="+quoteMetaCallWord(val))
				continue
			}
		}
		target := nextPositional()
		parts = append(parts, encodeValue(target, tok))
		if target != nil {
			bound[target.Name] = true
			next++
		}
	}
	return strings.Join(parts, " ")
}

func metaRunCmd(ctx context.Context, c *client.Client, nodeID, defaultProject string, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("meta run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("dry-run", false, "run read-only calls and stub side-effectful host calls")
	project := fs.String("project", "", "project directory")
	sessionID := fs.String("session", "", "session ID context")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako meta run <name> [args...] [--dry-run] [--project <dir>] [--session <id>] [--json]", fs)
		}
		return err
	}
	if len(pos) < 1 {
		return errors.New("usage: mako meta run <name> [args...] [--dry-run] [--project <dir>] [--session <id>] [--json]")
	}
	name := strings.TrimPrefix(strings.TrimSpace(pos[0]), "//")
	if name == "" {
		return errors.New("meta run needs a meta prompt name")
	}
	sid := strings.TrimSpace(*sessionID)
	if sid != "" {
		nodeID, err = sessionNode(ctx, c, nodeID, sid)
		if err != nil {
			return err
		}
	}

	if err := ensureRevisionSupport(ctx, c, nodeID, protocol.RevisionMetaPrompts, "meta run"); err != nil {
		return err
	}
	projectDir, err := resolveMetaProjectDir(c, nodeID, *project, defaultProject, sid)
	if err != nil {
		return err
	}

	var callArgs string
	if len(pos) > 1 {
		argDefs := resolveMetaPromptArgDefs(ctx, c, nodeID, sid, projectDir, name)
		callArgs = encodeMetaPromptArgs(argDefs, pos[1:])
	}

	runCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt)
	defer stopSig()

	ev, err := c.RunMetaPrompt(runCtx, &protocol.RunMetaPrompt{
		NodeId:     nodeID,
		SessionId:  sid,
		ProjectDir: projectDir,
		Name:       name,
		Args:       callArgs,
		DryRun:     *dryRun,
	}, func(progress *protocol.MetaPromptEvent) {
		if msg := progress.GetMessage(); msg != "" {
			fmt.Fprintf(stderr, "[meta] %s\n", protocol.PrintableLine(msg))
		}
	})
	if err != nil {
		return err
	}

	if tf := ev.GetUntrustedFile(); tf != nil {
		fullPath := tf.GetPath()
		if tf.GetRoot() != "" {
			fullPath = nodePath(tf.GetRoot(), tf.GetPath())
		}
		allowCmd := repotrust.AllowCommand(nodeID, fullPath)
		fmt.Fprintf(stderr, "meta prompt requires repository trust before running:\n  path:   %s\n  sha256: %s\n  allow:  %s\n",
			protocol.PrintableLine(fullPath),
			protocol.PrintableLine(tf.GetSha256()),
			protocol.PrintableLine(allowCmd),
		)
		if *asJSON {
			_ = writeIndentedJSON(stdout, metaRunResultJSON{
				DryRun: *dryRun,
				UntrustedFile: &metaUntrustedJSON{
					Root:         tf.GetRoot(),
					Path:         tf.GetPath(),
					FullPath:     fullPath,
					Sha256:       tf.GetSha256(),
					AllowCommand: allowCmd,
				},
			})
		}
		return &exitCodeError{code: 1}
	}

	if *asJSON {
		out := metaRunResultJSON{
			Output: ev.GetOutput(),
			Mode:   cmp.Or(ev.GetMode(), string(metaspec.ModePrompt)),
			DryRun: *dryRun,
		}
		for _, s := range ev.GetSpawned() {
			out.Spawned = append(out.Spawned, metaRunSpawnedJSON{
				SessionID: s.GetId(),
				NodeID:    s.GetNodeId(),
				Agent:     s.GetAgent(),
				Profile:   s.GetProfile(),
				Name:      s.GetName(),
				Project:   s.GetProject(),
			})
		}
		for _, tr := range ev.GetTrace() {
			out.Trace = append(out.Trace, metaRunTraceJSON{
				Method:     tr.GetMethod(),
				Summary:    tr.GetSummary(),
				Stubbed:    tr.GetStubbed(),
				DurationMs: tr.GetDurationMs(),
			})
		}
		return writeIndentedJSON(stdout, out)
	}

	output := ev.GetOutput()
	if output != "" {
		if _, err := io.WriteString(stdout, output); err != nil {
			return err
		}
		if !strings.HasSuffix(output, "\n") {
			if _, err := io.WriteString(stdout, "\n"); err != nil {
				return err
			}
		}
	}
	if *dryRun && len(ev.GetTrace()) > 0 {
		if output != "" {
			fmt.Fprintln(stdout)
		}
		fmt.Fprintln(stdout, "Dry-run trace:")
		for _, tr := range ev.GetTrace() {
			kind := "live"
			if tr.GetStubbed() {
				kind = "stubbed"
			}
			summary := protocol.PrintableLine(tr.GetSummary())
			if summary != "" {
				fmt.Fprintf(stdout, "  [%s] %s (%dms): %s\n", kind, protocol.PrintableLine(tr.GetMethod()), tr.GetDurationMs(), summary)
			} else {
				fmt.Fprintf(stdout, "  [%s] %s (%dms)\n", kind, protocol.PrintableLine(tr.GetMethod()), tr.GetDurationMs())
			}
		}
	}
	for _, s := range ev.GetSpawned() {
		fmt.Fprintf(stderr, "[meta] spawned session %s (%s)\n",
			protocol.PrintableLine(s.GetId()),
			protocol.PrintableLine(agentspec.Target(s.GetAgent(), s.GetProfile())),
		)
	}
	return nil
}

// --- meta migrate ---

type metaAgentMigrationResult struct {
	Name     string `json:"name"`
	Status   string `json:"status"` // "migrated", "validated" (dry-run), "skipped", "failed"
	Attempts int    `json:"attempts"`
	Path     string `json:"path,omitempty"`
	Error    string `json:"error,omitempty"`
}

type metaMigrateReport struct {
	DryRun       bool                       `json:"dry_run,omitempty"`
	Force        bool                       `json:"force,omitempty"`
	Items        []metaMigrationJSON        `json:"items"`
	AgentResults []metaAgentMigrationResult `json:"agent_results,omitempty"`
}

func metaMigrateCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("meta migrate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("dry-run", false, "preview migration without writing files")
	force := fs.Bool("force", false, "overwrite existing v2 user meta prompts")
	withAgent := fs.String("with-agent", "", "rewrite remaining items using agent[:profile]")
	yes := fs.Bool("yes", false, "skip confirmation prompt before invoking the agent")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako meta migrate [--dry-run] [--force] [--with-agent <agent[:profile]>] [--yes] [--json]", fs)
		}
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("meta migrate takes no positional arguments (got %s)", strings.Join(pos, " "))
	}
	if err := ensureRevisionSupport(ctx, c, nodeID, protocol.RevisionMetaPrompts, "meta migrate"); err != nil {
		return err
	}

	res, err := c.MigrateMetaPrompts(ctx, &protocol.MigrateMetaPrompts{
		NodeId: nodeID,
		DryRun: *dryRun,
		Force:  *force,
	})
	if err != nil {
		return err
	}

	report := metaMigrateReport{
		DryRun: *dryRun,
		Force:  *force,
		Items:  make([]metaMigrationJSON, 0, len(res.GetItems())),
	}
	var needsAgent []*protocol.MigrationItemInfo
	for _, it := range res.GetItems() {
		report.Items = append(report.Items, migrationItemToJSON(it))
		if it.GetKind() == "meta-prompt" && it.GetStatus() == "needs_agent" {
			needsAgent = append(needsAgent, it)
		}
	}

	agentTarget := strings.TrimSpace(*withAgent)
	anyAgentFailed := false
	if agentTarget != "" && len(needsAgent) > 0 {
		agentName, profile := agentspec.SplitTarget(agentTarget)
		if agentName == "" {
			return fmt.Errorf("invalid --with-agent target %q", agentTarget)
		}
		var validNeedsAgent []*protocol.MigrationItemInfo
		for _, it := range needsAgent {
			if !metaspec.ValidName(it.GetName()) {
				ar := invalidNameAgentSkipResult(it)
				fmt.Fprintf(stderr, "[meta] skipping %s: %s\n", protocol.PrintableLine(it.GetName()), protocol.PrintableLine(ar.Error))
				report.AgentResults = append(report.AgentResults, ar)
				continue
			}
			validNeedsAgent = append(validNeedsAgent, it)
		}
		if len(validNeedsAgent) > 0 {
			proceed := *yes
			if !proceed {
				if *dryRun {
					fmt.Fprintf(stderr, "Invoke %s to dry-run rewrite %d legacy meta prompt(s) (no files will be saved)? [y/N] ", agentTarget, len(validNeedsAgent))
				} else {
					fmt.Fprintf(stderr, "Invoke %s to rewrite %d legacy meta prompt(s) and save to user scope? [y/N] ", agentTarget, len(validNeedsAgent))
				}
				var answer string
				if stdin != nil {
					line, _ := bufio.NewReader(stdin).ReadString('\n')
					answer = strings.ToLower(strings.TrimSpace(line))
				}
				if answer == "y" || answer == "yes" {
					proceed = true
				} else {
					fmt.Fprintln(stderr, "Skipped agent-assisted migration (pass --yes to run non-interactively).")
				}
			}
			if proceed {
				runCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt)
				defer stopSig()
				for _, it := range validNeedsAgent {
					ar := migrateMetaPromptWithAgent(runCtx, c, nodeID, agentName, profile, it, *dryRun, stderr)
					if ar.Status == "failed" {
						anyAgentFailed = true
					}
					report.AgentResults = append(report.AgentResults, ar)
				}
			}
		}
	}

	if *asJSON {
		if err := writeIndentedJSON(stdout, report); err != nil {
			return err
		}
		if anyAgentFailed {
			return &exitCodeError{code: 1}
		}
		return nil
	}

	if len(report.Items) == 0 {
		fmt.Fprintln(stdout, "No legacy templates or plugins found to migrate.")
		return nil
	}

	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "KIND\tNAME\tSTATUS\tPATH")
	for _, it := range report.Items {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n",
			it.Kind,
			protocol.PrintableLine(it.Name),
			it.Status,
			protocol.PrintableLine(it.Path),
		)
	}
	if err := w.Flush(); err != nil {
		return err
	}

	hasDiag := false
	for _, it := range report.Items {
		if len(it.Diagnostics) == 0 {
			continue
		}
		if !hasDiag {
			fmt.Fprintln(stdout, "\nDiagnostics:")
			hasDiag = true
		}
		fmt.Fprintf(stdout, "  [%s] %s (%s):\n", it.Kind, protocol.PrintableLine(it.Name), it.Status)
		for _, d := range it.Diagnostics {
			fmt.Fprintf(stdout, "    - %s\n", protocol.PrintableLine(d))
		}
	}

	if len(report.AgentResults) > 0 {
		fmt.Fprintln(stdout, "\nAgent-assisted migration:")
		aw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(aw, "NAME\tSTATUS\tATTEMPTS\tDETAIL")
		for _, ar := range report.AgentResults {
			detail := ar.Path
			if ar.Error != "" {
				detail = protocol.PrintableLine(ar.Error)
			}
			fmt.Fprintf(aw, "%s\t%s\t%d\t%s\n", protocol.PrintableLine(ar.Name), ar.Status, ar.Attempts, detail)
		}
		if err := aw.Flush(); err != nil {
			return err
		}
	} else if len(needsAgent) > 0 && agentTarget == "" {
		fmt.Fprintf(stdout, "\n%d meta prompt(s) require agent-assisted migration. Run `mako meta migrate --with-agent <agent[:profile]>`.\n", len(needsAgent))
	}

	if anyAgentFailed {
		return &exitCodeError{code: 1}
	}
	return nil
}

func invalidNameAgentSkipResult(item *protocol.MigrationItemInfo) metaAgentMigrationResult {
	detail := fmt.Sprintf("invalid v2 name %q: manually rename to a valid //name (matching ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$) before migrating", item.GetName())
	if p := strings.TrimSpace(item.GetPath()); p != "" {
		detail = fmt.Sprintf("invalid v2 name %q (%s): manually rename file to a valid //name (matching ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$) before migrating", item.GetName(), filepath.Base(p))
	}
	return metaAgentMigrationResult{
		Name:     item.GetName(),
		Status:   "skipped",
		Attempts: 0,
		Error:    detail,
	}
}

func migrateMetaPromptWithAgent(ctx context.Context, c *client.Client, nodeID, agentName, profile string, item *protocol.MigrationItemInfo, dryRun bool, stderr io.Writer) metaAgentMigrationResult {
	if !metaspec.ValidName(item.GetName()) {
		return invalidNameAgentSkipResult(item)
	}
	res := metaAgentMigrationResult{
		Name:   item.GetName(),
		Status: "failed",
	}
	var lastCandidate string
	var lastErr string
	noYolo := false

	for attempt := 1; attempt <= maxAgentMigrationRetries+1; attempt++ {
		res.Attempts = attempt
		fmt.Fprintf(stderr, "[meta] migrating %s with %s (attempt %d/%d)...\n",
			protocol.PrintableLine(item.GetName()),
			protocol.PrintableLine(agentspec.Target(agentName, profile)),
			attempt,
			maxAgentMigrationRetries+1,
		)
		prompt := buildMetaMigrationPrompt(item, lastCandidate, lastErr)
		reply, err := c.RunAgentPrompt(ctx, &protocol.RunAgentPrompt{
			NodeId:  nodeID,
			Agent:   agentName,
			Profile: profile,
			Yolo:    &noYolo,
			Prompt:  prompt,
			Format:  "text",
		})
		if err != nil {
			res.Error = fmt.Sprintf("agent run failed: %v", err)
			return res
		}
		candidate := extractRewrittenMetaPrompt(reply.GetOutput())
		if strings.TrimSpace(candidate) == "" {
			lastCandidate = reply.GetOutput()
			lastErr = "agent returned empty meta prompt content"
			res.Error = lastErr
			continue
		}

		_, valErr := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
			NodeId:    nodeID,
			Scope:     string(metaspec.ScopeUser),
			Name:      item.GetName(),
			Content:   []byte(candidate),
			Replace:   true,
			CheckOnly: true,
		})
		if valErr != nil {
			lastCandidate = candidate
			lastErr = valErr.Error()
			res.Error = fmt.Sprintf("validation failed: %v", valErr)
			continue
		}

		if dryRun {
			res.Status = "validated"
			res.Error = ""
			return res
		}

		saved, saveErr := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
			NodeId:    nodeID,
			Scope:     string(metaspec.ScopeUser),
			Name:      item.GetName(),
			Content:   []byte(candidate),
			Replace:   true,
			CheckOnly: false,
		})
		if saveErr != nil {
			res.Error = fmt.Sprintf("save failed: %v", saveErr)
			return res
		}
		res.Status = "migrated"
		res.Path = saved.GetItem().GetPath()
		res.Error = ""
		return res
	}
	return res
}

func buildMetaMigrationPrompt(item *protocol.MigrationItemInfo, prevCandidate, validationErr string) string {
	var b strings.Builder
	b.WriteString("Rewrite the following legacy Mako v1 prompt template into a valid Mako Meta Prompt v2 Markdown file.\n\n")
	fmt.Fprintf(&b, "Name: %s\n", item.GetName())
	if len(item.GetDiagnostics()) > 0 {
		b.WriteString("\nMigration diagnostics:\n")
		for _, d := range item.GetDiagnostics() {
			fmt.Fprintf(&b, "- %s\n", d)
		}
	}
	b.WriteString("\nMeta Prompts v2 rules:\n")
	b.WriteString("- Front matter: replace `type: choice` with `type: select`; allowed front matter keys are `description`, `agents`, `tags`, `mode`, `args`.\n")
	b.WriteString("- Shared-scope `js run` blocks: declare shared variables with top-level `const`/`let`/`function` instead of `globalThis.<name> = ...`; never use top-level `return` inside `js run`; do not redeclare top-level `const`/`let`/`class` or shadow argument/built-in names.\n")
	b.WriteString("- Host API v2: replace `mako.prompt(...)` with `mako.ask(...)`, `.allowTemplate` with `.allowMetaPrompt`, and `save_template` with `save_meta_prompt`.\n")
	b.WriteString("- Return ONLY the complete Meta Prompt v2 file content (optional YAML front matter between `---` lines followed by the body) with no surrounding explanation.\n")

	b.WriteString("\nOriginal legacy template:\n````markdown\n")
	b.WriteString(item.GetOriginal())
	if !strings.HasSuffix(item.GetOriginal(), "\n") {
		b.WriteByte('\n')
	}
	b.WriteString("````\n")

	if validationErr != "" {
		b.WriteString("\nYour previous rewrite failed validation with this exact error:\n")
		b.WriteString(validationErr)
		b.WriteString("\n\nPrevious rewrite:\n````markdown\n")
		b.WriteString(prevCandidate)
		if !strings.HasSuffix(prevCandidate, "\n") {
			b.WriteByte('\n')
		}
		b.WriteString("````\n\nFix the exact validation error and return ONLY the complete valid Meta Prompt v2 file.\n")
	}
	return b.String()
}

// extractRewrittenMetaPrompt extracts the complete Meta Prompt v2 markdown file
// from an agent reply, safely handling nested ```js fenced blocks inside an
// outer markdown fence (whether 3 backticks or 4+ backticks/tildes).
func extractRewrittenMetaPrompt(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	// If the reply starts directly with YAML front matter, return it directly.
	if strings.HasPrefix(trimmed, "---\n") {
		return ensureTrailingNewline(trimmed)
	}

	lines := strings.Split(trimmed, "\n")
	// Scan for an opening markdown/plain fence.
	openIdx := -1
	var fenceChar byte
	fenceLen := 0
	for i, line := range lines {
		ch, n, info, ok := parseFenceOpen(line)
		if !ok {
			continue
		}
		lowerInfo := strings.ToLower(strings.TrimSpace(info))
		if lowerInfo == "" || lowerInfo == "markdown" || lowerInfo == "md" {
			openIdx = i
			fenceChar = ch
			fenceLen = n
			break
		}
	}
	if openIdx < 0 {
		return ensureTrailingNewline(trimmed)
	}

	// Find the matching closing fence:
	// - For 4+ fence chars (e.g. ````markdown), find the first closing fence of at least fenceLen chars.
	// - For 3 fence chars (```markdown), scan to the LAST standalone closing fence so nested ```js blocks inside the meta prompt stay intact.
	closeIdx := -1
	if fenceLen >= 4 {
		for i := openIdx + 1; i < len(lines); i++ {
			if isFenceClose(lines[i], fenceChar, fenceLen) {
				closeIdx = i
				break
			}
		}
	} else {
		for i := len(lines) - 1; i > openIdx; i-- {
			if isFenceClose(lines[i], fenceChar, fenceLen) {
				closeIdx = i
				break
			}
		}
	}
	if closeIdx <= openIdx {
		return ensureTrailingNewline(strings.Join(lines[openIdx+1:], "\n"))
	}
	return ensureTrailingNewline(strings.Join(lines[openIdx+1:closeIdx], "\n"))
}

func parseFenceOpen(line string) (ch byte, count int, info string, ok bool) {
	t := strings.TrimLeft(line, " \t")
	if len(t) < 3 || (t[0] != '`' && t[0] != '~') {
		return 0, 0, "", false
	}
	ch = t[0]
	for count < len(t) && t[count] == ch {
		count++
	}
	if count < 3 {
		return 0, 0, "", false
	}
	info = strings.TrimSpace(t[count:])
	if ch == '`' && strings.ContainsRune(info, '`') {
		return 0, 0, "", false
	}
	return ch, count, info, true
}

func isFenceClose(line string, ch byte, minCount int) bool {
	t := strings.TrimSpace(line)
	if len(t) < minCount {
		return false
	}
	for i := 0; i < len(t); i++ {
		if t[i] != ch {
			return false
		}
	}
	return true
}

func ensureTrailingNewline(s string) string {
	if s == "" || strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}
