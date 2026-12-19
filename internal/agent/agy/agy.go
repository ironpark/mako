// Package agy is mako's driver for Antigravity's CLI, agy: its options,
// the hooks it reads from its global hooks.json, and the transcripts it
// keeps in a folder for each conversation.
package agy

import (
	"image/color"
	"strings"

	"github.com/ironpark/mako/internal/agent"
)

// Agent is agy.
type Agent struct {
	agent.Flags
}

var (
	_ agent.SignInDiagnoser            = (*Agent)(nil)
	_ agent.SharedMCPConfig            = (*Agent)(nil)
	_ agent.LeasedMCPConfig            = (*Agent)(nil)
	_ agent.SidecarInstaller           = (*Agent)(nil)
	_ agent.YoloArgsDetector           = (*Agent)(nil)
	_ agent.PreToolHooks               = (*Agent)(nil)
	_ agent.PreToolValidator           = (*Agent)(nil)
	_ agent.LogAuthErrors              = (*Agent)(nil)
	_ agent.OneShotErrorClassifier     = (*Agent)(nil)
	_ agent.LogGoals                   = (*Agent)(nil)
	_ agent.GoalSetter                 = (*Agent)(nil)
	_ agent.DriverProber               = (*Agent)(nil)
	_ agent.ScreenUsage                = (*Agent)(nil)
	_ agent.DefaultSettingsReader      = (*Agent)(nil)
	_ agent.OrchestratorFlag           = (*Agent)(nil)
	_ agent.OrchestratorSettingsReader = (*Agent)(nil)
	_ agent.OrchestratorSetter         = (*Agent)(nil)
)

// New is the agy driver. agy picks a new conversation's ID itself.
func New() *Agent {
	return &Agent{
		PromptFlag:  "--prompt-interactive",
		ResumeFlags: []string{"--conversation", "--resume", "-r"},
		PickerFlags: []string{"--continue", "-c"},
		// What starts the conversation, which a resumed one already has.
		Inputs: strings.Fields("--prompt-interactive -i --print -p --prompt"),
		Values: strings.Fields("--add-dir --agent --effort --mode --model --project --settings --log-file --print-timeout --input-format --output-format --json-schema")}
}

func (*Agent) Info() agent.Info {
	return agent.Info{
		Name: "agy", Programs: []string{"agy"}, Command: []string{"agy"},
		Icon: "agent-agy", Color: color.NRGBA{0x3e, 0x8b, 0xff, 0xff},
	}
}

// SignInDiagnostic implements agent.SignInDiagnoser for agy.
func (*Agent) SignInDiagnostic(env map[string]string) string {
	return SignInDiagnostic(env)
}
