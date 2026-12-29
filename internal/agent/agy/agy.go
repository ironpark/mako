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
	_ agent.Driver                 = (*Agent)(nil)
	_ agent.Launcher               = (*Agent)(nil)
	_ agent.Prompter               = (*Agent)(nil)
	_ agent.DirTaker               = (*Agent)(nil)
	_ agent.DirTruster             = (*Agent)(nil)
	_ agent.ModelFlag              = (*Agent)(nil)
	_ agent.EffortFlag             = (*Agent)(nil)
	_ agent.LaunchConfigurer       = (*Agent)(nil)
	_ agent.YoloArgsDetector       = (*Agent)(nil)
	_ agent.Servers                = (*Agent)(nil)
	_ agent.SharedMCPConfig        = (*Agent)(nil)
	_ agent.LeasedMCPConfig        = (*Agent)(nil)
	_ agent.LegacyCleaner          = (*Agent)(nil)
	_ agent.Hooks                  = (*Agent)(nil)
	_ agent.PreToolHooks           = (*Agent)(nil)
	_ agent.TurnInbox              = (*Agent)(nil)
	_ agent.FollowUpKeys           = (*Agent)(nil)
	_ agent.QueueSteer             = (*Agent)(nil)
	_ agent.StatusLine             = (*Agent)(nil)
	_ agent.SubAgentHooks          = (*Agent)(nil)
	_ agent.Logs                   = (*Agent)(nil)
	_ agent.LogAuthErrors          = (*Agent)(nil)
	_ agent.LogGoals               = (*Agent)(nil)
	_ agent.Folders                = (*Agent)(nil)
	_ agent.OpenFileLogs           = (*Agent)(nil)
	_ agent.SubAgents              = (*Agent)(nil)
	_ agent.TurnStateDecoder       = (*Agent)(nil)
	_ agent.Screen                 = (*Agent)(nil)
	_ agent.ScreenLive             = (*Agent)(nil)
	_ agent.ScreenUsage            = (*Agent)(nil)
	_ agent.Recaller               = (*Agent)(nil)
	_ agent.KeyedAnswers           = (*Agent)(nil)
	_ agent.Modes                  = (*Agent)(nil)
	_ agent.Models                 = (*Agent)(nil)
	_ agent.ModelCatalog           = (*Agent)(nil)
	_ agent.DefaultSettingsReader  = (*Agent)(nil)
	_ agent.Orchestrator           = (*Agent)(nil)
	_ agent.GoalCommands           = (*Agent)(nil)
	_ agent.SideQuestion           = (*Agent)(nil)
	_ agent.Tools                  = (*Agent)(nil)
	_ agent.SignInDiagnoser        = (*Agent)(nil)
	_ agent.OneShot                = (*Agent)(nil)
	_ agent.OneShotErrorClassifier = (*Agent)(nil)
	_ agent.Commands               = (*Agent)(nil)
	_ agent.BuiltinCommands        = (*Agent)(nil)
	_ agent.KeymapModes            = (*Agent)(nil)
	_ agent.KeymapRecaller         = (*Agent)(nil)
	_ agent.OverlayDetector        = (*Agent)(nil)
	_ agent.KeymapInterrupter      = (*Agent)(nil)
	_ agent.KeymapSideQuestion     = (*Agent)(nil)
	_ agent.TUIActions             = (*Agent)(nil)
	_ agent.DriverProber           = (*Agent)(nil)
	_ agent.InstructionDeliverer   = (*Agent)(nil)
	_ agent.WaitGuidanceProvider   = (*Agent)(nil)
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
		Name: "agy", DisplayName: "AGY", Programs: []string{"agy"}, Command: []string{"agy"},
		Icon: "agent-agy", Color: color.NRGBA{0x3e, 0x8b, 0xff, 0xff},
	}
}

// SignInDiagnostic implements agent.SignInDiagnoser for agy.
func (*Agent) SignInDiagnostic(env map[string]string) string {
	return SignInDiagnostic(env)
}
