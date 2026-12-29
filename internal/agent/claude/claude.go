// Package claude is mako's driver for Claude Code: its options, its MCP
// configuration, its settings hooks and status line, its project logs and
// the subagents' logs beside them.
package claude

import (
	"encoding/json"
	"image/color"
	"os"
	"path/filepath"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/pkg/fsutil"
)

// Agent is Claude Code.
type Agent struct {
	agent.Flags
	agent.CommonHooks
}

var (
	_ agent.Driver                 = (*Agent)(nil)
	_ agent.Launcher               = (*Agent)(nil)
	_ agent.Prompter               = (*Agent)(nil)
	_ agent.DirTaker               = (*Agent)(nil)
	_ agent.DirTruster             = (*Agent)(nil)
	_ agent.ModelFlag              = (*Agent)(nil)
	_ agent.EffortFlag             = (*Agent)(nil)
	_ agent.LaunchConfigurer       = (*Agent)(nil)
	_ agent.Servers                = (*Agent)(nil)
	_ agent.LiveReplies            = (*Agent)(nil)
	_ agent.Hooks                  = (*Agent)(nil)
	_ agent.StatusLine             = (*Agent)(nil)
	_ agent.HookAnswers            = (*Agent)(nil)
	_ agent.ApprovalOptions        = (*Agent)(nil)
	_ agent.Logs                   = (*Agent)(nil)
	_ agent.LogAuthErrors          = (*Agent)(nil)
	_ agent.BackgroundTasks        = (*Agent)(nil)
	_ agent.LogGoals               = (*Agent)(nil)
	_ agent.SubAgents              = (*Agent)(nil)
	_ agent.SubAgentLogs           = (*Agent)(nil)
	_ agent.TranscriptForker       = (*Agent)(nil)
	_ agent.Screen                 = (*Agent)(nil)
	_ agent.ScreenGhost            = (*Agent)(nil)
	_ agent.ScreenUsage            = (*Agent)(nil)
	_ agent.Recaller               = (*Agent)(nil)
	_ agent.Modes                  = (*Agent)(nil)
	_ agent.Models                 = (*Agent)(nil)
	_ agent.ModelCatalog           = (*Agent)(nil)
	_ agent.FastMode               = (*Agent)(nil)
	_ agent.DefaultSettingsReader  = (*Agent)(nil)
	_ agent.GoalCommands           = (*Agent)(nil)
	_ agent.SideQuestion           = (*Agent)(nil)
	_ agent.Tools                  = (*Agent)(nil)
	_ agent.OneShot                = (*Agent)(nil)
	_ agent.NoToolsOneShot         = (*Agent)(nil)
	_ agent.OneShotErrorClassifier = (*Agent)(nil)
	_ agent.Commands               = (*Agent)(nil)
	_ agent.BuiltinCommands        = (*Agent)(nil)
	_ agent.LoggedCommands         = (*Agent)(nil)
	_ agent.KeymapModes            = (*Agent)(nil)
	_ agent.KeymapRecaller         = (*Agent)(nil)
	_ agent.OverlayDetector        = (*Agent)(nil)
	_ agent.KeymapInterrupter      = (*Agent)(nil)
	_ agent.KeymapSideQuestion     = (*Agent)(nil)
	_ agent.QueueSteer             = (*Agent)(nil)
	_ agent.TUIActions             = (*Agent)(nil)
	_ agent.DriverProber           = (*Agent)(nil)
	_ agent.InstructionDeliverer   = (*Agent)(nil)
	_ agent.InstructionRecorder    = (*Agent)(nil)
	_ agent.WaitGuidanceProvider   = (*Agent)(nil)
)

var claudeValueFlags = strings.Fields("--model --effort --settings --setting-sources --system-prompt --system-prompt-file --append-system-prompt --append-system-prompt-file --permission-mode --permission-prompts --permission-prompt-tool --plugin-dir --plugin-url --agent --agents --name -n --debug-file --input-format --output-format --json-schema --max-budget-usd --max-turns --fallback-model --system-prompt-snapshot --remote-control-session-name-prefix")

// New is the Claude Code driver.
func New() *Agent {
	return &Agent{
		PinFlag: "--session-id", ResumeFlags: []string{"--resume", "-r"}, ForkFlag: "--fork-session",
		PickerValues: []string{"--from-pr"}, PickerFlags: []string{"--continue", "-c"},
		Values:   claudeValueFlags,
		Variadic: strings.Fields("--add-dir --allowedTools --allowed-tools --disallowedTools --disallowed-tools --tools --mcp-config --betas --file")}
}

func (*Agent) Info() agent.Info {
	return agent.Info{
		Name: "claude", DisplayName: "Claude Code", Programs: []string{"claude"}, Command: []string{"claude"},
		// The local install it made before its native installer, whose
		// ~/.local/bin every agent's search takes in.
		Dirs: []string{filepath.Join(".claude", "local")},
		Icon: "agent-claude", Color: color.NRGBA{0xd9, 0x77, 0x57, 0xff},
	}
}

// WithServers writes the servers as Claude Code's .mcp.json reads them, in
// dir and named for session, and names the file on the command line;
// cleanup removes it. It holds the servers' keys, so only the user reads it.
func (*Agent) WithServers(l *agent.Launch, servers []agent.Server, dir, session string) (func(), error) {
	type stdio struct {
		Type    string            `json:"type"`
		Command string            `json:"command"`
		Args    []string          `json:"args"`
		Env     map[string]string `json:"env,omitempty"`
	}
	type remote struct {
		Type    string            `json:"type"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers,omitempty"`
	}
	cfg := struct {
		Servers map[string]any `json:"mcpServers"`
	}{map[string]any{}}
	hasLoopbackHTTP := false
	for _, s := range servers {
		switch {
		case s.URL != "":
			srv := remote{Type: "http", URL: s.URL}
			if s.BearerToken != "" {
				srv.Headers = map[string]string{"Authorization": "Bearer " + s.BearerToken}
			}
			cfg.Servers[s.ID] = srv
			if agent.IsLoopbackURL(s.URL) {
				hasLoopbackHTTP = true
			}
		case s.Command != "":
			cfg.Servers[s.ID] = stdio{Type: "stdio", Command: s.Command, Args: s.ArgList(), Env: s.Env}
		}
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "mcp-"+session+".json")
	if err := fsutil.Write(path, b); err != nil {
		return nil, err
	}
	if hasLoopbackHTTP {
		agent.EnsureLocalProxyBypass(l)
	}
	// The = form, as the flag takes any number of values otherwise and
	// would swallow the arguments after it.
	l.Command = append([]string{l.Command[0], "--mcp-config=" + path}, l.Command[1:]...)
	return func() { os.Remove(path) }, nil
}
