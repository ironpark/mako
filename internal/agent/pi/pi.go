// Package pi is mako's driver for pi and for the agents built on it: omp,
// oh-my-pi, and OmO's own edition, omo, on senpi. It knows their options,
// the extension mako has them load to hear their events, and their
// session logs, which have the same shape.
package pi

import (
	"fmt"
	"image/color"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
)

// Agent is pi or one built on it: what tells one from another.
type Agent struct {
	agent.Flags
	agent.CommonHooks
	info  agent.Info
	place agent.Place
	// settled is the extension event that says a prompt's work is done,
	// with no retry or continuation left.
	settled string
}

// Pi is pi, or omo, which also take MCP servers from an extension.
type Pi struct{ *Agent }

// OMP is oh-my-pi, which has a YOLO approval mode flag.
type OMP struct{ *Agent }

// EffortArgs starts pi, omo, or omp with its thinking level overridden to effort.
func (*Agent) EffortArgs(effort string) []string {
	return []string{"--thinking", effort}
}

var (
	_ agent.Driver               = (*Pi)(nil)
	_ agent.Launcher             = (*Pi)(nil)
	_ agent.Prompter             = (*Pi)(nil)
	_ agent.ModelFlag            = (*Pi)(nil)
	_ agent.EffortFlag           = (*Pi)(nil)
	_ agent.Servers              = (*Pi)(nil)
	_ agent.Hooks                = (*Pi)(nil)
	_ agent.Logs                 = (*Pi)(nil)
	_ agent.Tools                = (*Pi)(nil)
	_ agent.OneShot              = (*Pi)(nil)
	_ agent.InstructionDeliverer = (*Pi)(nil)
	_ agent.Driver               = (*OMP)(nil)
	_ agent.LaunchConfigurer     = (*OMP)(nil)
	_ agent.SideQuestionOneShot  = (*OMP)(nil)
	_ agent.DriverProber         = (*OMP)(nil)
	_ agent.InstructionDeliverer = (*OMP)(nil)
)

// LaunchCapabilities declares oh-my-pi's structured startup options.
func (*OMP) LaunchCapabilities() agent.LaunchCapabilities {
	return agent.LaunchCapabilities{
		Yolo:      true,
		YoloFlags: []string{"--yolo", "--auto-approve"},
	}
}

// NormalizeModelEffort leaves oh-my-pi model and effort selections as-is.
func (*OMP) NormalizeModelEffort(model, effort string) (string, string) {
	return model, effort
}

// ConfigureLaunch applies oh-my-pi's YOLO flag when requested.
func (o *OMP) ConfigureLaunch(l *agent.Launch, opts agent.LaunchOptions) []string {
	if opts.Yolo {
		o.WithYolo(l)
	}
	return opts.RequestArgs
}

// WithYolo adds --yolo for oh-my-pi.
func (*OMP) WithYolo(l *agent.Launch) {
	l.Command = agent.AppendFlagOnce(l.Command, "--yolo")
}

// PrepareOneShot runs pi, omo, or omp non-interactively with -p and --no-session.
func (a *Agent) PrepareOneShot(l *agent.Launch, req agent.OneShotRequest, _, _ string) (agent.OneShotPrepared, error) {
	if req.NoTools {
		return agent.OneShotPrepared{}, fmt.Errorf("%s: %w", a.info.Name, agent.ErrNoToolsUnsupported)
	}
	return preparePrint(l, slices.Clone(l.Command), req), nil
}

// PrepareSideQuestion rebuilds OMP's argv for a tool-free print-mode run.
// --no-tools still enables tools explicitly named with --tools, so only
// inference and authentication flags may survive the ACP launch's argv.
func (*OMP) PrepareSideQuestion(l *agent.Launch, prompt, model, effort string) agent.OneShotPrepared {
	cmd := []string{l.Command[0], "--no-tools", "--no-extensions", "--no-skills", "--no-rules", "--no-context-files", "--offline", "--no-lsp", "--no-title", "--no-prewalk"}
	for i := 1; i < len(l.Command); i++ {
		arg := l.Command[i]
		if arg == "--" {
			break
		}
		name, value, inline := strings.Cut(arg, "=")
		switch name {
		case "--api-key", "--profile", "--provider", "--service-tier", "--thinking":
		default:
			continue
		}
		if !inline {
			if i+1 >= len(l.Command) || strings.HasPrefix(l.Command[i+1], "-") {
				continue
			}
			i++
			value = l.Command[i]
		}
		if name == "--provider" && strings.Contains(model, "/") || name == "--thinking" && effort != "" {
			continue
		}
		cmd = append(cmd, name+"="+value)
	}
	cmd = append(cmd, "--model="+model)
	if effort != "" {
		cmd = append(cmd, "--thinking="+effort)
	}
	return preparePrint(l, cmd, agent.OneShotRequest{Prompt: prompt, Format: "text"})
}

func preparePrint(l *agent.Launch, cmd []string, req agent.OneShotRequest) agent.OneShotPrepared {
	prompt := agent.JSONPromptSuffix(req.Prompt, req.Format, req.JSONSchema)
	l.Command = append(cmd, "--no-session", "-p", prompt)
	return agent.OneShotPrepared{
		Parse: func(stdout, _ []byte) (string, error) {
			clean := strings.TrimSpace(agent.StripANSI(string(stdout)))
			if req.Format == "json" {
				return agent.ExtractJSON(clean)
			}
			return clean, nil
		},
	}
}

// newAgent is the agent called name, with its options, keeping its state
// in ~/.<name>/agent unless rootEnv says.
func newAgent(name, displayName, rootEnv string, c color.NRGBA, flags agent.Flags, settled string) *Agent {
	return &Agent{
		Flags: flags,
		info: agent.Info{
			Name: name, DisplayName: displayName, Programs: []string{name}, Command: []string{name},
			Icon: "agent-" + name, Color: c,
		},
		place:   agent.Place{RootEnv: rootEnv, HomeDir: filepath.Join("."+name, "agent"), Dirs: []string{"sessions", "*"}},
		settled: settled,
	}
}

// piFlags are pi's options, and omo's.
var piFlags = agent.Flags{
	PinFlag: "--session-id", ResumeFlags: []string{"--session"},
	PickerValues: []string{"--fork"}, PickerFlags: []string{"--continue", "-c", "--resume", "-r", "--no-session"},
	Values: strings.Fields("--provider --model --api-key --thinking --models --tools -t --exclude-tools -xt --extension -e --skill --prompt-template --theme --use-theme --system-prompt --append-system-prompt --tui-mode --session-dir --name -n --mode"),
}

// New is the pi driver.
func New() *Pi {
	return &Pi{newAgent("pi", "Pi", "PI_CODING_AGENT_DIR", color.NRGBA{0x5b, 0xa3, 0x7c, 0xff}, piFlags, "agent_settled")}
}

// NewOMO is the driver for OmO's own edition, omo: pi's options and
// events, with OmO's tools.
func NewOMO() *Pi {
	return &Pi{newAgent("omo", "OMO", "OMO_CODING_AGENT_DIR", color.NRGBA{0xf2, 0xa2, 0x3a, 0xff}, piFlags, "agent_settled")}
}

// NewOMP is the omp driver. omp picks a new session's ID itself, and has
// no event after the last of a prompt's runs. On Linux and macOS a
// $XDG_DATA_HOME/omp that exists holds its sessions instead, which mako
// does not follow.
func NewOMP() *OMP {
	return &OMP{newAgent("omp", "OMP", "PI_CODING_AGENT_DIR", color.NRGBA{0xe0, 0x6c, 0x9f, 0xff}, agent.Flags{
		ResumeFlags:  []string{"--resume", "-r", "--session"},
		PickerValues: []string{"--fork", "--restore"}, PickerFlags: []string{"--continue", "-c", "--no-session"},
		Values: strings.Fields("--cwd --config --add-dir --mode --provider --model --smol --slow --goal --plan --max-time --warn-cost --max-cost --service-tier --api-key --system-prompt --system-prompt-template --append-system-prompt --provider-session-id --prompt-cache-key --session-dir --models --tools --thinking --hook --extension -e --trusted-extension --plugin-dir --skills --approval-mode --profile --alias"),
	}, "agent_end")}
}

func (a *Agent) Info() agent.Info { return a.info }
