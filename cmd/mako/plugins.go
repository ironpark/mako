package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"text/tabwriter"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	metaspec "github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/plugin/pack"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// plugins lists the node's plugins, or acts on one as the window would
// for the user: allowing what it asks for is the user's to do, from the
// window or from here.
func plugins(ctx context.Context, c *client.Client, nodeID string, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		if len(args) > 0 && (len(args) != 1 || !pluginJSONFlag(args[0])) {
			return fmt.Errorf("usage: mako plugins [--json]")
		}
		list, err := c.Plugins(ctx)
		if err != nil {
			return err
		}
		return printPlugins(os.Stdout, list, len(args) == 1)
	}
	op, rest := args[0], args[1:]
	if op == "inspect" {
		return inspectPlugin(ctx, c.Node().GetRevision(), c.InspectPlugin, rest, os.Stdout)
	}
	if op == "init" {
		return initPlugin(rest)
	}
	if op == "tools" {
		return listPluginTools(ctx, c, rest)
	}
	if op == "migrate" {
		return migratePluginsCmd(ctx, c, nodeID, rest, os.Stdout, os.Stderr)
	}
	if storeOps[op] {
		return pluginStore(ctx, c, op, rest)
	}
	var req *protocol.PluginAction
	switch op {
	case protocol.PluginSet:
		var err error
		req, err = parsePluginSetAction(rest)
		if err != nil {
			return err
		}
	case protocol.PluginRun:
		pos, scope, err := extractScopeFlag(rest)
		if err != nil {
			return err
		}
		if len(pos) == 0 {
			return fmt.Errorf("plugins %s needs a plugin's ID", op)
		}
		if len(pos) < 2 {
			return fmt.Errorf("plugins run needs a command")
		}
		req = &protocol.PluginAction{PluginId: pos[0], Op: op, Command: pos[1], Scope: scope}
	default:
		if len(rest) == 0 {
			return fmt.Errorf("plugins %s needs a plugin's ID", op)
		}
		req = &protocol.PluginAction{PluginId: rest[0], Op: op}
		switch op {
		case protocol.PluginGrant, protocol.PluginDeny, protocol.PluginEnable, protocol.PluginDisable, protocol.PluginReload:
		case "allow-agent", "deny-agent":
			// The ask answered is the one the plugin has waiting now.
			ask, err := waitingAsk(ctx, c, rest[0])
			if err != nil {
				return err
			}
			req.Op, req.Key = protocol.PluginDenyAgent, ask
			if op == "allow-agent" {
				if len(rest) < 2 || (rest[1] != protocol.AgentOnce && rest[1] != protocol.AgentAlways) {
					return fmt.Errorf("plugins allow-agent <id> once|always")
				}
				req.Op, req.Value = protocol.PluginAllowAgent, rest[1]
			}
		case "forget-agents":
			req.Op = protocol.PluginForgetAgents
		default:
			return fmt.Errorf("unknown plugins command %q", op)
		}
	}
	done, err := c.PluginAction(ctx, req)
	if err != nil {
		return err
	}
	if done.GetOpenUrl() != "" {
		fmt.Println(done.GetOpenUrl())
	}
	if done.GetToast() != "" {
		fmt.Println(done.GetToast())
	}
	return nil
}

func printPlugins(out io.Writer, list *protocol.Plugins, asJSON bool) error {
	if asJSON {
		return printPluginJSON(out, list)
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tVERSION\tSTATE\tASKS FOR\tGRANTED\tFROM\tUPDATE\tERROR")
	for _, p := range list.GetPlugins() {
		from := "folder"
		if p.GetInstalled() {
			from = p.GetSource() + " " + pack.Fingerprint(p.GetKey())
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", p.GetId(), p.GetVersion(), p.GetState(),
			strings.Join(p.GetAsked(), ","), strings.Join(p.GetGranted(), ","), from, p.GetUpdate(), protocol.PrintableLine(p.GetError()))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for _, p := range list.GetPlugins() {
		if legacy := p.GetLegacyApi(); legacy != nil {
			fmt.Fprintf(out, "\n%s: %s\n", p.GetId(), legacyDiagnostic(legacy))
		}
		if a := p.GetAgentAsk(); a != nil {
			fmt.Fprintf(out, "\n%s asks to start %s in %s (%s): %s\n  mako plugins allow-agent %s once|always, or deny-agent %s\n",
				p.GetId(), a.GetAgent(), a.GetProject(), a.GetRoot(), oneLine(a.GetPrompt(), 200), p.GetId(), p.GetId())
		}
	}
	switch store := list.GetSecrets(); store {
	case "":
	case "file":
		fmt.Fprintf(out, "\nSecrets: kept in a file of each plugin's that only you can read; this node has no keychain (%s).\n", list.GetSecretsNote())
	default:
		fmt.Fprintf(out, "\nSecrets: kept in %s.\n", store)
	}
	return nil
}

func printPluginJSON(out io.Writer, message proto.Message) error {
	opts := protojson.MarshalOptions{UseProtoNames: true, EmitDefaultValues: true, Indent: "  "}
	data, err := opts.Marshal(message)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(data))
	return err
}

func legacyDiagnostic(legacy *protocol.PluginLegacyApi) string {
	return fmt.Sprintf("Legacy API %d (requires %d). %s", legacy.Got, legacy.Want, legacy.MigrationHint)
}

func pluginJSONFlag(arg string) bool {
	return arg == "--json" || arg == "-json"
}

func inspectPlugin(ctx context.Context, revision int64, inspect func(context.Context, string) (*protocol.PluginInspection, error), args []string, out io.Writer) error {
	var id string
	var asJSON bool
	for _, arg := range args {
		switch {
		case pluginJSONFlag(arg) && !asJSON:
			asJSON = true
		case id == "" && arg != "" && !strings.HasPrefix(arg, "-"):
			id = arg
		default:
			return fmt.Errorf("usage: mako plugins inspect <id> [--json]")
		}
	}
	if id == "" {
		return fmt.Errorf("usage: mako plugins inspect <id> [--json]")
	}
	if revision > 0 && revision < protocol.RevisionPluginInspection {
		return fmt.Errorf("local daemon runs protocol revision %d (need >= %d for plugin inspection); upgrade and restart makod", revision, protocol.RevisionPluginInspection)
	}
	snapshot, err := inspect(ctx, id)
	if err != nil {
		return err
	}
	if asJSON {
		return printPluginJSON(out, snapshot)
	}
	return printPluginInspection(out, snapshot)
}

func printPluginInspection(out io.Writer, snapshot *protocol.PluginInspection) error {
	// A field can contain a path, job error, or plugin-supplied text. Keep it
	// on its own line even when an instance ID contains a mailbox separator.
	line := protocol.PrintableLine
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	p := snapshot.GetPlugin()
	label := line(p.GetId())
	if version := p.GetVersion(); version != "" {
		label += " " + line(version)
	}
	fmt.Fprintf(w, "Status\n  Plugin\t%s\n  State\t%s\n  Install ID\t%d\n  Auth epoch\t%d\n", label, p.GetState(), p.GetInstallId(), p.GetAuthEpoch())
	fmt.Fprintf(w, "  Permissions\t%s\n  Granted\t%s\n  Asked\t%s\n", line(strings.Join(p.GetPermissions(), ", ")), line(strings.Join(p.GetGranted(), ", ")), line(strings.Join(p.GetAsked(), ", ")))
	if p.GetStale() {
		fmt.Fprintln(w, "  Stale\tyes")
	}
	if p.GetError() != "" {
		fmt.Fprintf(w, "  Error\t%s\n", line(p.GetError()))
	}
	if legacy := p.GetLegacyApi(); legacy != nil {
		fmt.Fprintf(w, "  %s\n", line(legacyDiagnostic(legacy)))
	}

	fmt.Fprintln(w, "\nSubscriptions")
	if len(snapshot.Subscriptions) == 0 {
		fmt.Fprintln(w, "  None")
	}
	for _, s := range snapshot.Subscriptions {
		fmt.Fprintf(w, "  %s (%s)\t%s\n", line(s.Id), s.Source, line(strings.Join(s.Topics, ", ")))
		fmt.Fprintf(w, "    enabled=%t optional=%t wake=%t\n", s.Enabled, s.Optional, s.Wake)
		if s.Block != "" {
			fmt.Fprintf(w, "    block=%s instance=%s\n", line(s.Block), line(s.InstanceKey))
		}
		f := s.GetFilter()
		for _, dimension := range []struct {
			name   string
			values []string
		}{
			{"scopes", f.GetScopes()}, {"nodes", f.GetNodes()}, {"projects", f.GetProjects()}, {"sessions", f.GetSessions()}, {"path globs", f.GetPathGlobs()},
		} {
			if len(dimension.values) > 0 {
				fmt.Fprintf(w, "    %s\t%s\n", dimension.name, line(strings.Join(dimension.values, ", ")))
			}
		}
	}
	b := snapshot.GetMailbox()
	fmt.Fprintf(w, "\nMailbox Stats\n  Queued\t%d guaranteed, %d ordered, %d merged\n  Merged\t%d\n  Dropped\t%d\n  Resync\t%d\n  Broken handlers\t%d\n", b.GetQueuedGuaranteed(), b.GetQueuedOrdered(), b.GetQueuedMerged(), b.GetMergedCount(), b.GetDroppedCount(), b.GetResyncCount(), b.GetBrokenHandlers())
	fmt.Fprintln(w, "\nActive Watchers")
	if len(snapshot.Watchers) == 0 {
		fmt.Fprintln(w, "  None")
	} else {
		fmt.Fprintln(w, "  KIND\tNODE\tPATH\tINSTANCE\tSTARTED")
		for _, watch := range snapshot.Watchers {
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n", watch.Kind, line(watch.Node), line(watch.Path), line(watch.InstanceKey), pluginTime(watch.StartedAtMs))
		}
	}
	fmt.Fprintln(w, "\nJobs")
	if len(snapshot.Jobs) == 0 {
		fmt.Fprintln(w, "  None")
	} else {
		fmt.Fprintln(w, "  ID\tKIND\tSTATUS\tSTORE\tTAG\tBLOCK\tSCOPE\tCREATED\tFINISHED\tERROR")
		for _, j := range snapshot.Jobs {
			detail := "-"
			if j.ErrorCode != "" || j.ErrorMessage != "" {
				detail = line(j.ErrorCode + ": " + j.ErrorMessage)
			}
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", line(j.JobId), j.Kind, j.Status, j.Store, line(j.Tag), line(j.OriginBlock), line(j.OriginScope), pluginTime(j.CreatedAtMs), pluginTime(j.FinishedAtMs), detail)
		}
	}
	return w.Flush()
}

func pluginTime(ms int64) string {
	if ms == 0 {
		return "-"
	}
	return time.UnixMilli(ms).Format(time.RFC3339)
}

// listPluginTools lists tools contributed by this node's plugins.
func listPluginTools(ctx context.Context, c *client.Client, args []string) error {
	filter := ""
	if len(args) > 0 {
		filter = args[0]
	}
	list, err := c.Plugins(ctx)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "PLUGIN\tTOOL\tSCOPE\tSTATE\tDESCRIPTION")
	count := 0
	for _, p := range list.GetPlugins() {
		if filter != "" && p.GetId() != filter {
			continue
		}
		for _, tl := range p.GetTools() {
			scope := tl.GetScope()
			if scope == "" {
				scope = "global"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", p.GetId(), tl.GetId(), scope, p.GetState(), tl.GetDescription())
			count++
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if count == 0 {
		fmt.Println("No plugin tools registered.")
	}
	return nil
}

// extractScopeFlag pulls --scope <val>, -scope <val>, --scope=<val>, or
// -scope=<val> from anywhere in args before "--", returning the remaining
// positional arguments and the scope value.
func extractScopeFlag(args []string) ([]string, string, error) {
	var pos []string
	var scope string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if a == "--scope" || a == "-scope" {
			if i+1 >= len(args) {
				return nil, "", fmt.Errorf("%s requires a scope value", a)
			}
			scope = args[i+1]
			i++
			continue
		}
		if v, ok := strings.CutPrefix(a, "--scope="); ok {
			scope = v
			continue
		}
		if v, ok := strings.CutPrefix(a, "-scope="); ok {
			scope = v
			continue
		}
		pos = append(pos, a)
	}
	return pos, scope, nil
}

// parsePluginSetAction parses `mako plugins set <id> <key> [value] [--scope <scope>]`,
// accepting --scope / -scope either before or after the positional arguments.
func parsePluginSetAction(rest []string) (*protocol.PluginAction, error) {
	pos, scope, err := extractScopeFlag(rest)
	if err != nil {
		return nil, err
	}
	if len(pos) == 0 {
		return nil, fmt.Errorf("plugins set needs a plugin's ID")
	}
	if len(pos) < 2 {
		return nil, fmt.Errorf("plugins set needs a setting's key")
	}
	return &protocol.PluginAction{
		PluginId: pos[0],
		Op:       protocol.PluginSet,
		Key:      pos[1],
		Value:    strings.Join(pos[2:], " "),
		Scope:    scope,
	}, nil
}

// waitingAsk is the ID of the agent the plugin asks to start now.
func waitingAsk(ctx context.Context, c *client.Client, id string) (string, error) {
	list, err := c.Plugins(ctx)
	if err != nil {
		return "", err
	}
	for _, p := range list.GetPlugins() {
		if p.GetId() == id && p.GetAgentAsk() != nil {
			return p.GetAgentAsk().GetId(), nil
		}
	}
	return "", fmt.Errorf("the plugin %s asks to start no agent now", id)
}

// oneLine is s on one line, cut at n bytes.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

var scaffoldPluginID = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`)

// initPlugin scaffolds a starter plugin folder under mako's plugins/ directory
// (or a custom directory passed as the second argument).
func initPlugin(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: mako plugins init <id> [dir]")
	}
	id := args[0]
	if !scaffoldPluginID.MatchString(id) || strings.HasPrefix(id, "mako") {
		return fmt.Errorf("plugin id %q must be lowercase letters, digits and hyphens, and not start with mako", id)
	}
	var dir string
	if len(args) >= 2 {
		dir = args[1]
	} else {
		cfgDir, err := config.Dir()
		if err != nil {
			return err
		}
		dir = filepath.Join(cfgDir, "plugins", id)
	}
	if _, err := os.Stat(dir); err == nil {
		return fmt.Errorf("directory %s already exists", dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	manifest := fmt.Sprintf(`id = %q
version = "0.1.0"
publisher = "local"
api = 2
entry = "main.js"
permissions = ["storage"]

[[contributes.events]]
id = "settings"
topics = ["settings.changed"]

[[contributes.block]]
id = "main"
title = %q
slots = ["right", "bottom"]

[[contributes.command]]
id = "ping"
title = "Ping %s"

[[contributes.tool]]
id = "status"
description = "Return the current status of the %s plugin"

[contributes.settings]
greeting = { type = "string", label = "Greeting", default = "Hello from %s" }
`, id, strings.ToUpper(id[:1])+id[1:], id, id, id)

	mainJS := fmt.Sprintf(`// Starter mako plugin: %s
async function readStatus(ctx) {
  const res = await ctx.settings.getSetting("greeting");
  const greeting = res.setting?.text || "Hello";
  const saved = await ctx.storage.getItem("count");
  return { greeting, count: Number(saved.value) || 0 };
}

function render(s, ui) {
  return ui.column([
    ui.card([
      ui.row([
        ui.icon("package", { tone: "accent" }),
        ui.text(s.greeting, { weight: "semibold" }).grow(),
        ui.pill(String(s.count), { tone: "accent" }),
      ], { gap: 8 }),
      ui.row([
        ui.input("1", { key: "step", placeholder: "Increment by" }),
        ui.button("Add", { icon: "plus", tone: "accent", onTap: ["inc"] }),
        ui.button("Reset", { onTap: ["reset"] }),
        ui.button("Copy count", { onTap: ["copy"] }),
      ], { gap: 8 }),
    ], { gap: 8 }),
  ], { gap: 8 });
}

export default {
  activate(mako) {
    mako.blocks.register("main", {
      state: { greeting: "", count: 0 },
      async load(s, ctx) {
        Object.assign(s, await readStatus(ctx));
      },
      render,
      on: {
        async inc(s, ctx) {
          const step = Number(ctx.values.step ?? 1);
          if (!Number.isSafeInteger(step) || !Number.isSafeInteger(s.count + step)) {
            return ctx.toast("Enter a whole number within range");
          }
          await ctx.storage.setItem("count", String(s.count + step));
          s.count += step;
          await mako.log.write({ level: "info", message: "incremented count to " + s.count });
        },
        async reset(s, ctx) {
          await ctx.storage.setItem("count", "0");
          s.count = 0;
          ctx.toast("Reset counter");
        },
        copy(s, ctx) {
          return ctx.window.copyText({ text: String(s.count) });
        },
      },
    });
    mako.events.on("settings.changed", (ev, ctx) => {
      mako.blocks.reload("main", ctx.scopeKey);
    });
    mako.commands.register("ping", (ctx) => {
      return ctx.toast("Pong from %s");
    });
    mako.tools.register("status", (args, ctx) => readStatus(ctx));
  },
};
`, id, id)

	jsConfig := `{
  "compilerOptions": {
    "target": "ES2022",
    "module": "ESNext",
    "checkJs": true
  }
}
`
	for name, content := range map[string]string{
		"plugin.toml":   manifest,
		"main.js":       mainJS,
		"jsconfig.json": jsConfig,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			return err
		}
	}
	fmt.Printf("Created plugin %s in %s\n", id, dir)
	fmt.Println("Next: allow permissions in Settings ▸ Plugins (or `mako plugins grant " + id + "`) and open the block from Settings ▸ Plugins or the command palette.")
	return nil
}

type pluginMigrateSessionJSON struct {
	Plugin    string `json:"plugin"`
	Path      string `json:"path,omitempty"`
	SessionID string `json:"session_id"`
	NodeID    string `json:"node_id,omitempty"`
	Agent     string `json:"agent"`
	Command   string `json:"command"`
}

type pluginMigrateReportJSON struct {
	Items    []metaMigrationJSON        `json:"items"`
	Sessions []pluginMigrateSessionJSON `json:"sessions,omitempty"`
}

// remoteOrLocalDir returns the parent directory of p, handling both POSIX
// paths and Windows backslash paths returned from remote nodes.
func remoteOrLocalDir(p string) string {
	if strings.Contains(p, `\`) && !strings.Contains(p, "/") {
		trimmed := strings.TrimRight(p, `\`)
		if i := strings.LastIndexByte(trimmed, '\\'); i > 0 {
			return trimmed[:i]
		}
		return trimmed
	}
	return filepath.Dir(p)
}

// migratePluginsCmd handles `mako plugins migrate [<id>] [--with-agent <agent[:profile]>] [--json]`.
func migratePluginsCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("plugins migrate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	withAgent := fs.String("with-agent", "", "start an agent session (agent or agent:profile) running //migrate kind=plugin")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako plugins migrate [<id>] [--with-agent <agent[:profile]>] [--json]", fs)
		}
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("usage: mako plugins migrate [<id>] [--with-agent <agent[:profile]>] [--json]")
	}
	targetID := ""
	if len(pos) == 1 {
		targetID = strings.TrimSpace(pos[0])
	}
	agentTarget := strings.TrimSpace(*withAgent)
	var agentName, profile string
	if agentTarget != "" {
		agentName, profile = agentspec.SplitTarget(agentTarget)
		if agentName == "" {
			return fmt.Errorf("invalid --with-agent target %q", agentTarget)
		}
	}
	if err := ensureRevisionSupport(ctx, c, nodeID, protocol.RevisionMetaPrompts, "plugins migrate"); err != nil {
		return err
	}

	res, err := c.MigrateMetaPrompts(ctx, &protocol.MigrateMetaPrompts{
		NodeId: nodeID,
		DryRun: true,
	})
	if err != nil {
		return err
	}
	var pluginItems []*protocol.MigrationItemInfo
	for _, it := range res.GetItems() {
		if it.GetKind() != "plugin" {
			continue
		}
		if targetID != "" && it.GetName() != targetID {
			continue
		}
		pluginItems = append(pluginItems, it)
	}
	if targetID != "" && len(pluginItems) == 0 {
		return notFoundErrorf("legacy api = 1 plugin %q not found", targetID)
	}

	report := pluginMigrateReportJSON{
		Items: make([]metaMigrationJSON, 0, len(pluginItems)),
	}
	for _, it := range pluginItems {
		report.Items = append(report.Items, migrationItemToJSON(it))
	}

	if len(report.Items) == 0 {
		if *asJSON {
			return writeIndentedJSON(stdout, report)
		}
		fmt.Fprintln(stdout, "No legacy api = 1 plugins found.")
		return nil
	}

	if !*asJSON {
		w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "PLUGIN\tSTATUS\tPATH")
		for _, it := range report.Items {
			fmt.Fprintf(w, "%s\t%s\t%s\n",
				protocol.PrintableLine(it.Name),
				it.Status,
				protocol.PrintableLine(it.Path),
			)
		}
		if err := w.Flush(); err != nil {
			return err
		}
		for _, it := range report.Items {
			if len(it.Diagnostics) == 0 {
				continue
			}
			fmt.Fprintf(stdout, "\n%s:\n", protocol.PrintableLine(it.Name))
			for _, d := range it.Diagnostics {
				fmt.Fprintf(stdout, "  - %s\n", protocol.PrintableLine(d))
			}
		}
	}

	if agentTarget != "" && len(pluginItems) > 0 {
		builtinSrc := metaspec.BuiltinSource(metaspec.MigrateName)
		if len(builtinSrc) == 0 {
			return fmt.Errorf("built-in //%s meta prompt source is unavailable", metaspec.MigrateName)
		}
		cols, rows := client.WindowSize()
		printedHeader := false
		for _, it := range pluginItems {
			migrateArgs := "kind=plugin target=" + quoteMetaCallWord(it.GetName())
			workDir := ""
			if p := strings.TrimSpace(it.GetPath()); p != "" {
				workDir = remoteOrLocalDir(p)
			} else if !isRemoteTargetNode(c, nodeID) {
				if cwd, err := os.Getwd(); err == nil {
					workDir = cwd
				}
			}
			ev, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
				NodeId: nodeID,
				Name:   metaspec.MigrateName,
				Source: builtinSrc,
				Args:   migrateArgs,
			}, func(progress *protocol.MetaPromptEvent) {
				if msg := progress.GetMessage(); msg != "" {
					fmt.Fprintf(stderr, "[meta] %s\n", protocol.PrintableLine(msg))
				}
			})
			if err != nil {
				if *asJSON && len(report.Sessions) > 0 {
					_ = writeIndentedJSON(stdout, report)
				}
				return fmt.Errorf("expand //%s for plugin %s: %w", metaspec.MigrateName, it.GetName(), err)
			}
			if ev.GetUntrustedFile() != nil {
				if *asJSON && len(report.Sessions) > 0 {
					_ = writeIndentedJSON(stdout, report)
				}
				return fmt.Errorf("expand //%s for plugin %s: unexpected repository trust block", metaspec.MigrateName, it.GetName())
			}
			prompt := strings.TrimSpace(ev.GetOutput())
			if prompt == "" {
				if *asJSON && len(report.Sessions) > 0 {
					_ = writeIndentedJSON(stdout, report)
				}
				return fmt.Errorf("expand //%s for plugin %s: empty expanded prompt", metaspec.MigrateName, it.GetName())
			}
			sess, err := c.Open(ctx, &protocol.OpenSession{
				NodeId:  nodeID,
				Agent:   agentName,
				Profile: profile,
				Project: workDir,
				Name:    "migrate-plugin-" + it.GetName(),
				Prompt:  prompt,
				Cols:    uint32(cols),
				Rows:    uint32(rows),
			})
			if err != nil {
				if *asJSON && len(report.Sessions) > 0 {
					_ = writeIndentedJSON(stdout, report)
				}
				return fmt.Errorf("start migration session for plugin %s: %w", it.GetName(), err)
			}
			entry := pluginMigrateSessionJSON{
				Plugin:    it.GetName(),
				Path:      it.GetPath(),
				SessionID: sess.GetId(),
				NodeID:    sess.GetNodeId(),
				Agent:     agentspec.Target(sess.GetAgent(), sess.GetProfile()),
				Command:   "//" + metaspec.MigrateName + " " + migrateArgs,
			}
			report.Sessions = append(report.Sessions, entry)
			if !*asJSON {
				if !printedHeader {
					fmt.Fprintln(stdout)
					printedHeader = true
				}
				fmt.Fprintf(stdout, "Started migration session %s (%s) for plugin %s (%s)\n",
					protocol.PrintableLine(entry.SessionID),
					protocol.PrintableLine(entry.Agent),
					protocol.PrintableLine(entry.Plugin),
					protocol.PrintableLine(entry.Command),
				)
				fmt.Fprintf(stdout, "  Attach with: mako attach %s\n", protocol.PrintableLine(entry.SessionID))
			}
		}
	}

	if *asJSON {
		return writeIndentedJSON(stdout, report)
	}
	if len(report.Sessions) == 0 {
		fmt.Fprintln(stdout, "\nRun `mako plugins migrate [<id>] --with-agent <agent[:profile]>` to migrate with an agent.")
	}
	return nil
}
