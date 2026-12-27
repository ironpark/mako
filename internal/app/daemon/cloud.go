package daemon

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/wire/agentcli"
	"github.com/ironpark/mako/pkg/fsutil"
)

// writeCloudTool installs the program of Claude Code's cloud sessions in the
// bin folder of dir, mako's own, where agents' programs are looked for: a
// script that runs program, with the folder it keeps its state in.
func writeCloudTool(dir, program string) error {
	if runtime.GOOS == "windows" || dir == "" || program == "" {
		return nil
	}
	script := "#!/bin/sh\nexec " + agentspec.JoinArgs([]string{program, agentcli.ArgCloud, filepath.Join(dir, "cloud-sessions")}) + " \"$@\"\n"
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return err
	}
	return fsutil.WriteMode(filepath.Join(bin, agentcli.CloudProgram), []byte(script), 0o700)
}

// spawnTask is the first prompt of an agent called name that the session
// parent, on the node parentNode names ("" for this one), gives prompt: with
// how to report to it, unless the agent can't.
func spawnTask(name, parent, parentNode, prompt string) string {
	if _, ok := agentreg.As[agent.Unwatched](name); ok {
		return prompt
	}
	return projectTaskPromptFromNode(parent, parentNode, prompt)
}

// spawnHint tells the agent that spawned one called name what comes next:
// usual, unless the agent says otherwise.
func spawnHint(name, usual string) string {
	if a, ok := agentreg.As[agent.Unwatched](name); ok {
		return a.SpawnHint()
	}
	return usual
}

// messagePrompt is what is typed into the agent called name for messages.
func (d *Daemon) messagePrompt(name string, messages []agentMessage) string {
	if _, ok := agentreg.As[agent.Unwatched](name); !ok {
		return d.agentPrompt(messages)
	}
	// It has no send_message to answer with, nor knows any session.
	texts := make([]string, len(messages))
	for i, m := range messages {
		text := typable(m.Text)
		switch {
		case m.Event:
			text = "[Window event] " + text
		case strings.HasPrefix(m.From, "plugin:"):
			text = "[Plugin " + strings.TrimPrefix(m.From, "plugin:") + "] " + text
		}
		texts[i] = text
	}
	return strings.Join(texts, "\n\n")
}
