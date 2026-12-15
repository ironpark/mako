package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	acpinstall "github.com/ironpark/mako/internal/agent/acp/acpinstall"
	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const acpCmdUsage = `Usage:
  mako acp presets [--add <preset>] [--name <agent>] [--force] [--json]
  mako acp sessions <agent[:profile]> [--profile <name>] [--cwd <dir>] [--unimported] [--json]
  mako acp import <agent[:profile]> <acp-session-id> [--profile <name>] [--cwd <dir>] [--add-dir <dir>] [--title <title>] [--attach] [--json]
  mako acp install <name-or-preset> --url <https-url> --sha256 <hex> [--dir <dir>] [--format raw|tar.gz|zip] [--configure] [--force] [--allow-insecure-http] [--json]
`

type acpMultiStringFlag []string

func (f *acpMultiStringFlag) String() string { return strings.Join(*f, ",") }
func (f *acpMultiStringFlag) Set(v string) error {
	if s := strings.TrimSpace(v); s != "" {
		*f = append(*f, s)
	}
	return nil
}

func acpPresetCompletionChoices() []completionItem {
	presets := agentspec.ACPPresets()
	items := make([]completionItem, len(presets))
	for i, p := range presets {
		desc := p.Label
		if len(p.Command) > 0 {
			desc = fmt.Sprintf("%s (%s)", p.Label, agentspec.JoinArgs(p.Command))
		}
		items[i] = completionItem{Value: p.ID, Description: desc}
	}
	return items
}

type acpDaemonConn struct {
	client *client.Client
	nodeID string
	close  func()
}

type acpDaemonDialer func(ctx context.Context) (*acpDaemonConn, error)

func acpCmd(ctx context.Context, daemonAddr string, autoStart bool, nodeRef, defaultProject string, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		_, err := io.WriteString(stdout, acpCmdUsage)
		return err
	}
	sub, rest := args[0], args[1:]
	dial := func(ctx context.Context) (*acpDaemonConn, error) {
		c, err := dialOrStartDaemon(ctx, daemonAddr, autoStart, stderr)
		if err != nil {
			return nil, err
		}
		resolvedNode, err := resolveNode(ctx, c, nodeRef)
		if err != nil {
			c.Close()
			return nil, err
		}
		return &acpDaemonConn{
			client: c,
			nodeID: resolvedNode,
			close:  func() { c.Close() },
		}, nil
	}

	switch sub {
	case "-h", "--help", "help":
		_, err := io.WriteString(stdout, acpCmdUsage)
		return err
	case "presets":
		return acpPresetsCmd(rest, stdout)
	case "sessions":
		return acpSessionsCmd(ctx, dial, defaultProject, rest, stdout)
	case "import":
		return acpImportCmd(ctx, dial, defaultProject, rest, stdout)
	case "install":
		return acpInstallCmd(ctx, rest, stdout)
	default:
		return fmt.Errorf("unknown acp subcommand %q (expected presets, sessions, import, or install)", sub)
	}
}

type acpPresetStatusJSON struct {
	ID          string   `json:"id"`
	Label       string   `json:"label"`
	Description string   `json:"description"`
	Command     []string `json:"command"`
	Version     string   `json:"version"`
	Sandbox     string   `json:"sandbox,omitempty"`
	Binary      string   `json:"binary"`
	Installed   bool     `json:"installed"`
	Configured  bool     `json:"configured"`
}

func acpPresetsCmd(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("acp presets", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	addID := fs.String("add", "", "quick-add a built-in ACP preset to config.json")
	customName := fs.String("name", "", "override agent key when adding a preset")
	force := fs.Bool("force", false, "overwrite existing agent configuration when adding")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako acp presets [--add <preset>] [--name <agent>] [--force] [--json]", fs)
		}
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("acp presets takes no positional arguments (got %s)", strings.Join(pos, " "))
	}

	if presetKey := strings.TrimSpace(*addID); presetKey != "" {
		preset, ok := agentspec.LookupACPPreset(presetKey)
		if !ok {
			return fmt.Errorf("unknown ACP preset %q", presetKey)
		}
		targetName := cmp.Or(strings.TrimSpace(*customName), preset.ID)
		if !agentspec.ValidName(targetName) {
			return fmt.Errorf("invalid agent name %q", targetName)
		}
		ag := preset.Agent()
		if _, err := config.Edit(config.EditOptions{}, func(doc *config.Document) (config.MergeReport, error) {
			if doc.Config.Agents == nil {
				doc.Config.Agents = map[string]agentspec.Agent{}
			}
			if _, exists := doc.Config.Agents[targetName]; exists && !*force {
				return config.MergeReport{}, fmt.Errorf("agent %q is already configured (use --force to overwrite)", targetName)
			}
			if _, isBuiltin := agentspec.Builtin[targetName]; isBuiltin && !*force {
				return config.MergeReport{}, fmt.Errorf("%q is a built-in agent (use --force or --name to overwrite)", targetName)
			}
			doc.Config.Agents[targetName] = ag
			doc.MarkAgent(targetName)
			return config.MergeReport{}, nil
		}); err != nil {
			return err
		}
		if *asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(map[string]any{
				"agent":   targetName,
				"preset":  preset.ID,
				"command": ag.Command,
				"sandbox": ag.Sandbox,
			})
		}
		fmt.Fprintf(stdout, "Configured ACP preset %q as agent %q (%s)\n", preset.ID, targetName, agentspec.JoinArgs(ag.Command))
		return nil
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	presets := agentspec.ACPPresets()
	rows := make([]acpPresetStatusJSON, len(presets))
	for i, p := range presets {
		_, configured := cfg.Agents[p.ID]
		rows[i] = acpPresetStatusJSON{
			ID:          p.ID,
			Label:       p.Label,
			Description: p.Description,
			Command:     p.Command,
			Version:     p.Version,
			Sandbox:     p.EffectiveSandboxForOS(runtime.GOOS),
			Binary:      p.Binary,
			Installed:   p.Installed(),
			Configured:  configured,
		}
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rows)
	}

	tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "PRESET\tLABEL\tCOMMAND\tINSTALLED\tCONFIGURED\tSANDBOX")
	for _, r := range rows {
		inst := "no"
		if r.Installed {
			inst = "yes"
		}
		conf := "no"
		if r.Configured {
			conf = "yes"
		}
		sb := cmp.Or(r.Sandbox, "off")
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			r.ID, r.Label, agentspec.JoinArgs(r.Command), inst, conf, sb)
	}
	return tw.Flush()
}

type acpExternalSessionJSON struct {
	ACPSessionID          string   `json:"acp_session_id"`
	Cwd                   string   `json:"cwd"`
	AdditionalDirectories []string `json:"additional_directories,omitempty"`
	Title                 string   `json:"title,omitempty"`
	UpdatedAt             string   `json:"updated_at,omitempty"`
	Archived              bool     `json:"archived,omitempty"`
	AlreadyImported       bool     `json:"already_imported"`
	MakoSessionID         string   `json:"mako_session_id,omitempty"`
}

func splitACPTargetArg(rawTarget, flagProfile string) (agentName, profile string, err error) {
	trimmed := strings.TrimSpace(rawTarget)
	agentName, inlineProfile := agentspec.SplitTarget(trimmed)
	agentName = strings.TrimSpace(agentName)
	inlineProfile = strings.TrimSpace(inlineProfile)
	profile = strings.TrimSpace(flagProfile)
	if inlineProfile != "" && profile != "" && inlineProfile != profile {
		return "", "", fmt.Errorf("conflicting profile %q in %q and --profile %q", inlineProfile, trimmed, profile)
	}
	if profile == "" {
		profile = inlineProfile
	}
	return agentName, profile, nil
}

func acpSessionsCmd(ctx context.Context, dial acpDaemonDialer, defaultProject string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("acp sessions", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	profileFlag := fs.String("profile", "", "agent profile name")
	cwdFlag := fs.String("cwd", "", "filter external sessions by workspace directory")
	unimported := fs.Bool("unimported", false, "omit sessions already imported into Mako")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako acp sessions <agent[:profile]> [--profile <name>] [--cwd <dir>] [--unimported] [--json]", fs)
		}
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: mako acp sessions <agent[:profile]> [--profile <name>] [--cwd <dir>] [--unimported] [--json]")
	}
	agentName, profile, err := splitACPTargetArg(pos[0], *profileFlag)
	if err != nil {
		return fmt.Errorf("acp sessions: %w", err)
	}
	if agentName == "" {
		return errors.New("acp sessions: agent name is required")
	}

	conn, err := dial(ctx)
	if err != nil {
		return err
	}
	defer conn.close()

	if err := ensureRevisionSupport(ctx, conn.client, conn.nodeID, protocol.RevisionACPSessionDiscovery, "acp sessions"); err != nil {
		return err
	}

	cwd := strings.TrimSpace(*cwdFlag)
	if cwd == "" {
		cwd = strings.TrimSpace(defaultProject)
	}
	if cwd != "" && !isRemoteTargetNode(conn.client, conn.nodeID) {
		if abs, aerr := filepath.Abs(cwd); aerr == nil {
			cwd = filepath.Clean(abs)
		}
	}

	res, err := conn.client.ListExternalACPSessions(ctx, &protocol.ListExternalACPSessions{
		NodeId:          conn.nodeID,
		Agent:           agentName,
		Profile:         profile,
		Cwd:             cwd,
		ExcludeImported: *unimported,
	})
	if err != nil {
		return err
	}

	items := make([]acpExternalSessionJSON, 0, len(res.GetSessions()))
	for _, s := range res.GetSessions() {
		updated := s.GetRawUpdatedAt()
		if ts := s.GetUpdatedAt(); ts != nil && ts.IsValid() {
			updated = ts.AsTime().UTC().Format(time.RFC3339)
		}
		items = append(items, acpExternalSessionJSON{
			ACPSessionID:          s.GetAcpSessionId(),
			Cwd:                   s.GetCwd(),
			AdditionalDirectories: slices.Clone(s.GetAdditionalDirectories()),
			Title:                 s.GetTitle(),
			UpdatedAt:             updated,
			Archived:              s.GetArchived(),
			AlreadyImported:       s.GetAlreadyImported(),
			MakoSessionID:         s.GetMakoSessionId(),
		})
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		payload := map[string]any{
			"agent":            res.GetAgent(),
			"protocol_version": res.GetProtocolVersion(),
			"sessions":         items,
		}
		if effProfile := cmp.Or(res.GetProfile(), profile); effProfile != "" {
			payload["profile"] = effProfile
		}
		return enc.Encode(payload)
	}

	if len(items) == 0 {
		fmt.Fprintf(stdout, "No external ACP sessions reported by %s.\n", agentspec.Target(agentName, profile))
		return nil
	}
	tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ACP SESSION\tIMPORTED\tMAKO SESSION\tUPDATED\tCWD\tTITLE")
	for _, it := range items {
		imp := "no"
		if it.AlreadyImported {
			imp = "yes"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			it.ACPSessionID,
			imp,
			cmp.Or(it.MakoSessionID, "-"),
			cmp.Or(it.UpdatedAt, "-"),
			cmp.Or(it.Cwd, "-"),
			it.Title,
		)
	}
	return tw.Flush()
}

func acpImportCmd(ctx context.Context, dial acpDaemonDialer, defaultProject string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("acp import", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	profileFlag := fs.String("profile", "", "agent profile name")
	cwdFlag := fs.String("cwd", "", "workspace directory (auto-resolved via session/list when omitted)")
	var addDirs acpMultiStringFlag
	fs.Var(&addDirs, "add-dir", "additional workspace directory (repeatable)")
	titleFlag := fs.String("title", "", "custom session title override")
	attach := fs.Bool("attach", false, "resume and attach to the imported session immediately")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako acp import <agent[:profile]> <acp-session-id> [--profile <name>] [--cwd <dir>] [--add-dir <dir>] [--title <title>] [--attach] [--json]", fs)
		}
		return err
	}
	if len(pos) != 2 {
		return errors.New("usage: mako acp import <agent[:profile]> <acp-session-id> [--profile <name>] [--cwd <dir>] [--add-dir <dir>] [--title <title>] [--attach] [--json]")
	}
	if *attach && *asJSON {
		return errors.New("acp import: --attach and --json cannot be combined")
	}

	agentName, profile, err := splitACPTargetArg(pos[0], *profileFlag)
	if err != nil {
		return fmt.Errorf("acp import: %w", err)
	}
	acpSessionID := strings.TrimSpace(pos[1])
	if agentName == "" || acpSessionID == "" {
		return errors.New("acp import: both <agent[:profile]> and <acp-session-id> are required")
	}

	conn, err := dial(ctx)
	if err != nil {
		return err
	}
	defer conn.close()

	if err := ensureRevisionSupport(ctx, conn.client, conn.nodeID, protocol.RevisionACPSessionDiscovery, "acp import"); err != nil {
		return err
	}

	remoteTarget := isRemoteTargetNode(conn.client, conn.nodeID)
	cwd := strings.TrimSpace(*cwdFlag)
	if cwd == "" {
		cwd = strings.TrimSpace(defaultProject)
	}
	if cwd != "" && !remoteTarget {
		if abs, aerr := filepath.Abs(cwd); aerr == nil {
			cwd = filepath.Clean(abs)
		}
	}
	var cleanedAddDirs []string
	if len(addDirs) > 0 {
		cleanedAddDirs = make([]string, 0, len(addDirs))
		for _, d := range addDirs {
			if !remoteTarget {
				if abs, aerr := filepath.Abs(d); aerr == nil {
					d = filepath.Clean(abs)
				}
			}
			cleanedAddDirs = append(cleanedAddDirs, d)
		}
	}

	res, err := conn.client.ImportExternalACPSession(ctx, &protocol.ImportExternalACPSession{
		NodeId:                conn.nodeID,
		Agent:                 agentName,
		Profile:               profile,
		AcpSessionId:          acpSessionID,
		Cwd:                   cwd,
		Title:                 strings.TrimSpace(*titleFlag),
		AdditionalDirectories: cleanedAddDirs,
	})
	if err != nil {
		return err
	}

	info := res.GetSession()
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{
			"session_id":      info.GetId(),
			"node_id":         info.GetNodeId(),
			"agent":           info.GetAgent(),
			"profile":         info.GetProfile(),
			"acp_session_id":  acpSessionID,
			"project":         info.GetProject(),
			"title":           cmp.Or(info.GetName(), info.GetAutoTitle(), info.GetTitle()),
			"already_existed": res.GetAlreadyExisted(),
		})
	}

	if res.GetAlreadyExisted() {
		fmt.Fprintf(stdout, "External ACP session %q is already tracked as Mako session %s (%s)\n",
			acpSessionID, info.GetId(), info.GetProject())
	} else {
		fmt.Fprintf(stdout, "Imported external ACP session %q as Mako session %s (%s)\n",
			acpSessionID, info.GetId(), info.GetProject())
	}

	if *attach {
		if _, err := conn.client.Resume(ctx, &protocol.ResumeSession{
			NodeId:    conn.nodeID,
			SessionId: info.GetId(),
		}); err != nil {
			return err
		}
		return conn.client.Attach(ctx, &protocol.Attach{
			NodeId:    conn.nodeID,
			SessionId: info.GetId(),
			Replay:    true,
		})
	}
	return nil
}

func acpInstallCmd(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("acp install", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	rawURL := fs.String("url", "", "HTTPS download URL for the binary or archive")
	sha := fs.String("sha256", "", "expected 64-character hex SHA-256 checksum")
	destDir := fs.String("dir", "", "installation directory (default: <mako-config-dir>/bin)")
	format := fs.String("format", "", "payload format: raw, tar.gz, or zip (auto-detected when omitted)")
	configure := fs.Bool("configure", false, "register or update the ACP agent in config.json")
	force := fs.Bool("force", false, "overwrite an existing or built-in agent entry when --configure is set")
	insecure := fs.Bool("allow-insecure-http", false, "permit plain http:// URLs for non-loopback mirrors")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako acp install <name-or-preset> --url <https-url> --sha256 <hex> [--dir <dir>] [--format raw|tar.gz|zip] [--configure] [--force] [--allow-insecure-http] [--json]", fs)
		}
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: mako acp install <name-or-preset> --url <https-url> --sha256 <hex> [--dir <dir>] [--format raw|tar.gz|zip] [--configure] [--force] [--json]")
	}
	if strings.TrimSpace(*rawURL) == "" {
		return errors.New("acp install: --url is required")
	}
	if strings.TrimSpace(*sha) == "" {
		return errors.New("acp install: --sha256 is required")
	}

	target := strings.TrimSpace(pos[0])
	preset, isPreset := agentspec.LookupACPPreset(target)
	binName := target
	agentKey := target
	if isPreset {
		binName = preset.Binary
		agentKey = preset.ID
	}
	if *configure {
		if !agentspec.ValidName(agentKey) {
			return fmt.Errorf("acp install: invalid agent name %q for --configure", agentKey)
		}
		if !*force {
			cfg, cerr := config.Load()
			if cerr != nil {
				return cerr
			}
			if _, exists := cfg.Agents[agentKey]; exists {
				return fmt.Errorf("acp install: agent %q is already configured (use --force to overwrite)", agentKey)
			}
			if _, isBuiltin := agentspec.Builtin[agentKey]; isBuiltin {
				return fmt.Errorf("acp install: %q is a built-in agent (use --force or a distinct name to overwrite)", agentKey)
			}
		}
	}

	dir := strings.TrimSpace(*destDir)
	if dir == "" {
		cfgDir, cerr := config.Dir()
		if cerr != nil {
			return cerr
		}
		dir = acpinstall.DefaultBinDir(cfgDir)
	}

	res, err := acpinstall.InstallBinary(ctx, acpinstall.InstallOptions{
		Name:              binName,
		URL:               strings.TrimSpace(*rawURL),
		SHA256:            strings.TrimSpace(*sha),
		DestDir:           dir,
		ArchiveFormat:     strings.TrimSpace(*format),
		AllowInsecureHTTP: *insecure,
	})
	if err != nil {
		return err
	}

	if *configure {
		var ag agentspec.Agent
		if isPreset {
			ag = preset.Agent()
			if len(ag.Command) > 0 {
				ag.Command[0] = res.Path
			} else {
				ag.Command = []string{res.Path}
			}
		} else {
			ag = agentspec.Agent{
				Command:  []string{res.Path},
				Protocol: agentspec.ProtocolACP,
			}
		}
		if _, err := config.Edit(config.EditOptions{}, func(doc *config.Document) (config.MergeReport, error) {
			if doc.Config.Agents == nil {
				doc.Config.Agents = map[string]agentspec.Agent{}
			}
			if !*force {
				if _, exists := doc.Config.Agents[agentKey]; exists {
					return config.MergeReport{}, fmt.Errorf("acp install: agent %q is already configured (use --force to overwrite)", agentKey)
				}
				if _, isBuiltin := agentspec.Builtin[agentKey]; isBuiltin {
					return config.MergeReport{}, fmt.Errorf("acp install: %q is a built-in agent (use --force or a distinct name to overwrite)", agentKey)
				}
			}
			doc.Config.Agents[agentKey] = ag
			doc.MarkAgent(agentKey)
			return config.MergeReport{}, nil
		}); err != nil {
			return err
		}
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{
			"name":           binName,
			"agent":          agentKey,
			"path":           res.Path,
			"format":         res.Format,
			"sha256":         res.SHA256,
			"bytes":          res.Bytes,
			"archive_sha256": res.ArchiveSHA256,
			"archive_bytes":  res.ArchiveBytes,
			"binary_sha256":  res.BinarySHA256,
			"binary_bytes":   res.BinaryBytes,
			"configured":     *configure,
		})
	}
	if res.Format != "" && res.Format != "raw" {
		fmt.Fprintf(stdout, "Installed %s (%d bytes binary sha256:%s; from %s archive %d bytes, sha256:%s) -> %s\n",
			binName, res.BinaryBytes, res.BinarySHA256, res.Format, res.ArchiveBytes, res.ArchiveSHA256, res.Path)
	} else {
		fmt.Fprintf(stdout, "Installed %s (%d bytes, sha256:%s) -> %s\n", binName, res.BinaryBytes, res.BinarySHA256, res.Path)
	}
	if *configure {
		fmt.Fprintf(stdout, "Configured ACP agent %q in config.json\n", agentKey)
	}
	return nil
}
