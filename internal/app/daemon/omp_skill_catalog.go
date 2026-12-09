package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	acp "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/sys/secretref"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	ompSkillTimeout     = 9 * time.Second
	ompSkillOutputLimit = 2 << 20
	ompSkillSettings    = `{"marketplace":{"autoUpdate":"off"},"telemetry":{"otlpExportEnabled":false},"gc":{"autoCompress":false},"disabledProviders":["apple","ollama","llama.cpp","lm-studio"]}`
	ompSkillDeadProxy   = "http://127.0.0.1:0"
)

type ompMetadataProbe uint8

const (
	ompMetadataACPSkills ompMetadataProbe = iota
	ompMetadataSkills
	ompMetadataModels
)

func (d *Daemon) listPrelaunchSkills(ctx context.Context, r *protocol.ListCommands) (*protocol.Commands, error) {
	const name = "omp"
	// Direct SSH has no protocol host; never probe the local installation for it.
	if r.GetAgent() != name || !d.local(r.GetNodeId()) {
		return &protocol.Commands{}, nil
	}
	configured := d.agents()
	a, ok := agentspec.Lookup(name, configured)
	if !ok {
		return &protocol.Commands{}, nil
	}
	if strings.EqualFold(strings.TrimSpace(a.Protocol), agentspec.ProtocolOMPRPC) {
		return withOMPMetadataProbe(ctx, d, r.GetProfile(), r.GetProject(), configured, ompMetadataSkills, probeOMPRPCSkills)
	}
	if !a.IsACP() {
		return &protocol.Commands{}, nil
	}
	transport, err := a.ACP.EffectiveTransport()
	if err != nil {
		return nil, err
	}
	if transport != agentspec.ACPTransportStdio {
		return &protocol.Commands{}, nil
	}
	return withOMPMetadataProbe(ctx, d, r.GetProfile(), r.GetProject(), configured, ompMetadataACPSkills, probeOMPSkillCommands)
}

// withOMPMetadataProbe restricts discovery to configured paths and arguments.
// The native list subcommands never create a conversation or accept a prompt.
func withOMPMetadataProbe[T any](ctx context.Context, d *Daemon, profile, project string, configured map[string]agentspec.Agent,
	probe ompMetadataProbe, query func(context.Context, string, []string, []string) (T, error),
) (T, error) {
	const name = "omp"
	var zero T
	ctx, cancel := context.WithTimeout(ctx, ompSkillTimeout)
	defer cancel()
	project = expandHome(strings.TrimSpace(project))
	if !filepath.IsAbs(project) {
		home, err := os.UserHomeDir()
		if err != nil {
			return zero, err
		}
		project = filepath.Join(home, project)
	}
	project, err := filepath.Abs(project)
	if err != nil {
		return zero, err
	}
	if runtime.GOOS == "windows" {
		if real, err := filepath.EvalSymlinks(project); err == nil && strings.EqualFold(real, project) {
			project = real
		}
	}
	if err := safeexec.CheckDir(project); err != nil {
		return zero, err
	}
	launch, err := agentspec.ResolveWith(name, profile, nil, nil, agentspec.ResolveOptions{WorkDir: project}, configured)
	if err != nil {
		return zero, err
	}
	p := launch.Command[0]
	ext := strings.ToLower(filepath.Ext(p))
	if !filepath.IsAbs(p) || !isNative(name, p) || (runtime.GOOS == "windows" && (ext == ".cmd" || ext == ".bat")) {
		return zero, errors.New("OMP metadata discovery requires a native omp executable")
	}

	home, err := d.withSandboxHome(name, &launch)
	if err != nil {
		return zero, err
	}
	var dir string
	var box *sandbox.Spec
	if launch.Sandbox != "" {
		spec, cleanup, err := d.newSandbox("omp-metadata-"+newSessionID(), name, launch.Sandbox, []string{project}, home, &launch.Launch)
		if err != nil {
			return zero, err
		}
		defer cleanup()
		box, dir = spec, spec.Temp
	} else {
		dir, err = os.MkdirTemp("", "mako-omp-metadata-")
		if err != nil {
			return zero, err
		}
		defer os.RemoveAll(dir)
	}
	flags := ompSkillFlags(launch.Command[1:])
	argv := []string{p}
	switch probe {
	case ompMetadataACPSkills:
		settings := filepath.Join(dir, "settings.yml")
		if err := os.WriteFile(settings, []byte(ompSkillSettings), 0o600); err != nil {
			return zero, err
		}
		argv = append(argv, flags...)
		// Some OMP versions create an ACP session manager even with --no-session.
		// Keep its files, if any, out of the user's session history.
		argv = append(argv, "--config="+settings, "--session-dir="+filepath.Join(dir, "sessions"), "--mode", "acp",
			"--allow-home", "--no-session", "--no-tools", "--no-extensions", "--no-lsp", "--no-title", "--offline")
	case ompMetadataModels:
		// Unlike RPC startup and models refresh, models ls disables command-backed credentials.
		argv = append(argv, "models", "ls", "--json", "--no-extensions")
		for _, flag := range flags {
			if strings.HasPrefix(flag, "--profile=") || strings.HasPrefix(flag, "--config=") {
				argv = append(argv, flag)
			}
		}
	case ompMetadataSkills:
		argv, err = prepareOMPSkillListing(argv, flags, dir, &launch)
		if err != nil {
			return zero, err
		}
		argv = append(argv, "skill", "list", "--json")
	}
	if probe != ompMetadataACPSkills {
		launch.SetEnv("TMPDIR", dir)
		launch.SetEnv("TEMP", dir)
		launch.SetEnv("TMP", dir)
	}
	if box != nil {
		argv, err = d.workspaceSandbox().Command(*box, argv)
		if err != nil {
			return zero, err
		}
	}
	return query(ctx, launch.Dir, argv, ompSkillEnv(launch.Env))
}

func ompSkillFlags(configured []string) []string {
	var out []string
	for i := 0; i < len(configured); i++ {
		flag, value, inline := strings.Cut(configured[i], "=")
		switch flag {
		case "--":
			return out
		case "--no-skills":
			out = append(out, flag)
		case "--profile", "--config", "--skills":
			if !inline && i+1 < len(configured) && !strings.HasPrefix(configured[i+1], "-") {
				i++
				value = configured[i]
			}
			if value != "" && !strings.HasPrefix(value, "-") && !secretref.IsRef(value) {
				out = append(out, flag+"="+value)
			}
		}
	}
	return out
}

func prepareOMPSkillListing(argv, flags []string, dir string, launch *agentspec.Launch) ([]string, error) {
	var configs, includes []string
	enabled := true
	for _, arg := range flags {
		flag, value, _ := strings.Cut(arg, "=")
		switch flag {
		case "--profile":
			argv = append(argv, arg)
		case "--config":
			configs = append(configs, value)
		case "--no-skills":
			enabled = false
		case "--skills":
			includes = strings.Split(value, ",")
		}
	}
	if !enabled || len(includes) > 0 {
		settings := filepath.Join(dir, "skills.yml")
		skills := make(map[string]any, 2)
		if !enabled {
			skills["enabled"] = false
		}
		if len(includes) > 0 {
			skills["includeSkills"] = includes
		}
		data, err := json.Marshal(map[string]any{"skills": skills})
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(settings, data, 0o600); err != nil {
			return nil, err
		}
		configs = append(configs, settings)
	}
	if len(configs) > 0 {
		value, ok := launch.Env["PI_CONFIG_FILES"]
		if !ok {
			value = os.Getenv("PI_CONFIG_FILES")
		}
		if secretref.IsRef(value) {
			value = ""
		}
		launch.SetEnv("PI_CONFIG_FILES", strings.Join(append(filepath.SplitList(value), configs...), string(os.PathListSeparator)))
	}
	return argv, nil
}

func ompSkillEnv(configured map[string]string) []string {
	// Pass discovery paths, not agent credentials, startup hooks, or an
	// environment supplied by the caller. Metadata never resolves secret refs.
	var env []string
	for key := range strings.FieldsSeq("HOME USERPROFILE HOMEDRIVE HOMEPATH APPDATA LOCALAPPDATA XDG_CONFIG_HOME XDG_DATA_HOME XDG_CACHE_HOME XDG_STATE_HOME PI_CONFIG_DIR PI_CONFIG_FILES PI_CODING_AGENT_DIR OMP_PROFILE PI_PROFILE TMPDIR TMP TEMP") {
		value, ok := configured[key]
		if !ok {
			value, ok = os.LookupEnv(key)
		}
		if ok && !secretref.IsRef(value) {
			env = append(env, key+"="+value)
		}
	}
	// A native installation may have an env shebang. Relative PATH entries
	// would resolve an interpreter from the project chosen by the caller.
	var path []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.IsAbs(dir) {
			path = append(path, dir)
		}
	}
	return append(env, "PATH="+strings.Join(path, string(os.PathListSeparator)),
		"HTTP_PROXY="+ompSkillDeadProxy, "HTTPS_PROXY="+ompSkillDeadProxy, "ALL_PROXY="+ompSkillDeadProxy,
		"NO_PROXY=mako-skill-probe.invalid", "OTEL_SDK_DISABLED=true")
}

type ompSkillUpdate struct {
	session  acp1.SessionID
	commands []acp1.AvailableCommand
}

type ompSkillClient struct {
	acp1.UnimplementedClient
	updates chan ompSkillUpdate
}

func (c ompSkillClient) SessionUpdate(_ context.Context, n *acp1.SessionNotification) error {
	if u, ok := n.Update.Variant().(acp1.SessionUpdateAvailableCommandsUpdate); ok {
		select {
		case c.updates <- ompSkillUpdate{session: n.SessionID, commands: u.AvailableCommands}:
		default:
		}
	}
	return nil
}

func probeOMPSkillCommands(ctx context.Context, cwd string, argv, env []string) (*protocol.Commands, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = cwd, env
	bridgehost.PrepareProcessGroup(cmd)
	cmd.Cancel = func() error {
		bridgehost.KillProcessGroup(cmd.Process.Pid, nil, 0)
		return nil
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	defer stdout.Close()
	if err := safeexec.Start(cmd); err != nil {
		return nil, fmt.Errorf("start OMP skill discovery: %w", err)
	}
	updates := make(chan ompSkillUpdate, 4)
	transport := acp.NewStdioTransport(io.LimitReader(stdout, ompSkillOutputLimit), stdin)
	conn := acp1.ConnectAgent(ctx, transport, func(*acp1.ClientSideConnection) acp1.Client {
		return ompSkillClient{updates: updates}
	}, acp.WithShutdownTimeout(250*time.Millisecond))
	defer func() {
		cancel()
		_ = stdout.Close()
		_ = stdin.Close()
		_ = conn.Close()
		_ = cmd.Wait()
	}()

	init, err := conn.Initialize(ctx, &acp1.InitializeRequest{ProtocolVersion: acp1.ProtocolVersion})
	if err != nil || init.ProtocolVersion != acp1.ProtocolVersion {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("OMP skill discovery could not initialize ACP")
	}
	session, err := conn.NewSession(ctx, &acp1.NewSessionRequest{Cwd: cmd.Dir, MCPServers: []acp1.MCPServer{}})
	if err != nil || session.SessionID == "" {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("OMP skill discovery could not open an ephemeral ACP session")
	}
	for {
		select {
		case update := <-updates:
			if update.session == session.SessionID {
				return ompSkillCommands(update.commands), nil
			}
		case <-conn.Done():
			return nil, errors.New("OMP closed ACP without publishing a skill catalog")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func readOMPMetadata(ctx context.Context, cwd string, argv, env []string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = cwd, env
	bridgehost.PrepareProcessGroup(cmd)
	cmd.WaitDelay = 250 * time.Millisecond
	cmd.Cancel = func() error {
		bridgehost.KillProcessGroup(cmd.Process.Pid, nil, 0)
		return nil
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	defer stdout.Close()
	if err := safeexec.Start(cmd); err != nil {
		return nil, fmt.Errorf("start OMP metadata discovery: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(stdout, limit+1))
	overLimit := int64(len(data)) > limit
	if err != nil || overLimit {
		cancel()
	}
	waitErr := cmd.Wait()
	switch {
	case err != nil:
		return nil, err
	case overLimit:
		return nil, errors.New("OMP metadata discovery exceeded its output limit")
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case waitErr != nil:
		return nil, fmt.Errorf("OMP metadata discovery: %w", waitErr)
	default:
		return data, nil
	}
}

func probeOMPRPCSkills(ctx context.Context, cwd string, argv, env []string) (*protocol.Commands, error) {
	// Skill listing includes loaded skills even when slash commands are disabled.
	configArgv := slices.Concat(argv[:len(argv)-3], []string{"config", "get", "skills.enableSkillCommands", "--json"})
	configData, err := readOMPMetadata(ctx, cwd, configArgv, env, 8<<10)
	if err != nil {
		return nil, err
	}
	var setting struct {
		Value *bool `json:"value"`
	}
	if err := json.Unmarshal(configData, &setting); err != nil {
		return nil, err
	}
	if setting.Value == nil {
		return nil, errors.New("OMP did not report whether skill commands are enabled")
	}
	if !*setting.Value {
		return &protocol.Commands{}, nil
	}
	data, err := readOMPMetadata(ctx, cwd, argv, env, ompSkillOutputLimit)
	if err != nil {
		return nil, err
	}
	var result struct {
		Skills []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"skills"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, err
	}
	out := &protocol.Commands{}
	for _, s := range result.Skills {
		command, valid := ompSkillCommandName("skill:" + s.Name)
		if valid {
			out.Commands = append(out.Commands, &protocol.Command{Name: command, Description: s.Description, Args: "arguments", Source: "skill"})
		}
	}
	return out, nil
}

func ompSkillCommandName(raw string) (string, bool) {
	command := strings.TrimPrefix(raw, "/")
	name, skill := strings.CutPrefix(command, "skill:")
	return command, skill && name != "" && !strings.ContainsFunc(name, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

func ompSkillCommands(commands []acp1.AvailableCommand) *protocol.Commands {
	out := &protocol.Commands{}
	for _, c := range commands {
		command, valid := ompSkillCommandName(c.Name)
		if !valid {
			continue
		}
		var args string
		if input := c.GetInput(); input != nil {
			args = input.Hint
		}
		out.Commands = append(out.Commands, &protocol.Command{Name: command, Description: c.Description, Args: args, Source: "skill"})
	}
	return out
}
