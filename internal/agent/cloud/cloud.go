// Package cloud is mako's driver for Claude Code's cloud sessions: agents
// that work on Anthropic's machines, on a clone of the folder's repository.
//
// Claude Code can start such a session from a terminal, send it messages and
// copy it to this computer, but not show it there as it goes, so the agent
// mako runs is a program of its own, mako-cloud (package runner), which the
// daemon installs. It starts the session, stays open to pass on what is
// typed or sent to it, and keeps the conversation in a log of Claude Code's
// format, which the chat reads as it reads Claude's.
package cloud

import (
	"path/filepath"
	"slices"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/claude"
	"github.com/ironpark/mako/internal/wire/agentcli"
)

// Name is the agent, as a launch target names it.
const Name = agentcli.CloudAgent

// Agent drives the program.
type Agent struct {
	agent.Flags
	claude *claude.Agent // whose log format it is
}

var (
	_ agent.Driver    = (*Agent)(nil)
	_ agent.Launcher  = (*Agent)(nil)
	_ agent.Prompter  = (*Agent)(nil)
	_ agent.Logs      = (*Agent)(nil)
	_ agent.Servers   = (*Agent)(nil)
	_ agent.Unwatched = (*Agent)(nil)

	_ agent.LaunchConfigurer = (*Agent)(nil)
)

// New is the driver of Claude Code's cloud sessions.
func New() *Agent {
	return &Agent{
		// The program finds the cloud session of a mako session by itself,
		// so a conversation is continued with the option that starts one.
		Flags: agent.Flags{
			PinFlag: agentcli.CloudSessionFlag, ResumeFlags: []string{agentcli.CloudSessionFlag},
			Inputs: []string{agentcli.CloudPromptFlag},
			Values: []string{agentcli.CloudPermissionFlag},
		},
		claude: claude.New(),
	}
}

// Info shows the sessions as Claude's, which they are.
func (a *Agent) Info() agent.Info {
	of := a.claude.Info()
	return agent.Info{
		Name: Name, DisplayName: "Claude Cloud", Programs: []string{agentcli.CloudProgram}, Command: []string{agentcli.CloudProgram},
		Icon: of.Icon, Color: of.Color,
	}
}

// PromptArgs gives the session its first message, in the = form, as the
// text may start with a dash.
func (*Agent) PromptArgs(text string) []string {
	return []string{agentcli.CloudPromptFlag + "=" + text}
}

// LaunchCapabilities are the permission modes a cloud session can start in.
// Claude Code has no way to bypass permissions there, so there is no YOLO.
func (*Agent) LaunchCapabilities() agent.LaunchCapabilities {
	return agent.LaunchCapabilities{PermissionModes: slices.Clone(agentcli.CloudPermissionModes)}
}

func (*Agent) NormalizeModelEffort(model, effort string) (string, string) { return model, effort }

// ConfigureLaunch passes the permission mode on. The program uses it only as
// it creates the cloud session, so a resumed launch may keep it.
func (*Agent) ConfigureLaunch(l *agent.Launch, opts agent.LaunchOptions) []string {
	if slices.Contains(agentcli.CloudPermissionModes, opts.Permission) {
		l.Command = append(slices.Clone(l.Command), agentcli.CloudPermissionFlag, opts.Permission)
	}
	return opts.RequestArgs
}

func (*Agent) Place() agent.Place {
	return agent.Place{HomeDir: filepath.FromSlash(agentcli.CloudLogs)}
}

func (a *Agent) LogName(id string) string { return a.claude.LogName(id) }

func (a *Agent) Identity(line []byte) (string, string, time.Time, bool) {
	return a.claude.Identity(line)
}

func (a *Agent) NewDecoder() agent.Decoder { return a.claude.NewDecoder() }

func (a *Agent) NewUsage() agent.Usage { return a.claude.NewUsage() }

// WithServers takes the servers and leaves them out: they run on this
// machine, where the session in the cloud can't reach them. Being offered
// them is what lets other agents spawn the session and message it.
func (*Agent) WithServers(*agent.Launch, []agent.Server, string, string) (func(), error) {
	return func() {}, nil
}

// SpawnHint tells an agent that spawned the session what to expect of it.
func (*Agent) SpawnHint() string {
	return "This is a Claude cloud session. It works on a clone of the repository's pushed branch, not on this folder's files, and it has none of Mako's tools, so it won't message you: end your turn after watch_agent, which tells you when its turn ends, then read its reply with read_agent. Ask in the prompt for changes as a pushed branch or pull request. send_message passes further messages on to it. If Claude Code asks to trust the folder or upload the repository, the user answers in the session's terminal."
}
