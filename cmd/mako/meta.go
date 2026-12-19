package main

import (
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
`

func metaCmd(ctx context.Context, c *client.Client, nodeID, defaultProject string, args []string, stdout, stderr io.Writer) error {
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
	default:
		if strings.HasPrefix(sub, "-") {
			return metaListCmd(ctx, c, nodeID, defaultProject, args, stdout)
		}
		return fmt.Errorf("unknown meta command %q (expected list, show, check, or run)", sub)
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
		return notFoundErrorf("meta prompt %q not found", name)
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
	OK      bool             `json:"ok"`
	Results []metaCheckEntry `json:"results"`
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
			NodeId:         nodeID,
			ProjectDir:     projectDir,
			IncludeContent: true,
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
	for i := range args {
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
