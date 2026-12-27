// Package cloud is mako's driver for Claude Code's cloud sessions: agents
// that work on Anthropic's machines, on a clone of the folder's repository.
//
// Claude Code can start such a session from a terminal and send it messages,
// but not show it there, so the agent mako runs is a program of its own,
// mako-cloud (package runner), which the daemon installs: it starts the
// session, stays open to pass on what is typed or sent to it, and links to
// the page that shows the work.
package cloud

import (
	"image/color"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/agentcli"
)

// Name is the agent, as a launch target names it.
const Name = agentcli.CloudAgent

// Agent drives the program.
type Agent struct{}

var (
	_ agent.Driver    = (*Agent)(nil)
	_ agent.Prompter  = (*Agent)(nil)
	_ agent.Servers   = (*Agent)(nil)
	_ agent.Unwatched = (*Agent)(nil)
)

// New is the driver of Claude Code's cloud sessions.
func New() *Agent { return &Agent{} }

func (*Agent) Info() agent.Info {
	return agent.Info{
		Name: Name, Programs: []string{agentcli.CloudProgram}, Command: []string{agentcli.CloudProgram},
		Icon: "cloud", Color: color.NRGBA{0x6c, 0x9b, 0xd9, 0xff},
	}
}

// PromptArgs gives the session its first message, in the = form, as the
// text may start with a dash.
func (*Agent) PromptArgs(text string) []string {
	return []string{agentcli.CloudPromptFlag + "=" + text}
}

// WithServers takes the servers and leaves them out: they run on this
// machine, where the session in the cloud can't reach them. Being offered
// them is what lets other agents spawn the session and message it.
func (*Agent) WithServers(*agent.Launch, []agent.Server, string, string) (func(), error) {
	return func() {}, nil
}

// SpawnHint tells an agent that spawned the session what to expect of it.
func (*Agent) SpawnHint() string {
	return "This is a Claude Code cloud session. It works on a clone of the repository's pushed branch, not on this folder's files, and it cannot message you back or be read from here: ask in the prompt for its result as a pushed branch or pull request, and look there. send_message passes further messages on to it. If Claude Code asks to trust the folder or upload the repository, the user answers in the session's terminal."
}
