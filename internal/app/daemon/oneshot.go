package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

const (
	defaultOneShotTimeout = 3 * time.Minute
	maxOneShotPromptBytes = 128 << 10
	maxOneShotOutputBytes = 4 << 20
)

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < b.limit {
		avail := b.limit - b.buf.Len()
		if len(p) > avail {
			b.buf.Write(p[:avail])
			b.truncated = true
		} else {
			b.buf.Write(p)
		}
	} else {
		b.truncated = true
	}
	return len(p), nil
}

func (d *Daemon) handleRunAgentPrompt(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	req, err := protocol.Body[*protocol.RunAgentPrompt](env)
	if err != nil {
		return err
	}
	reqCtx, stop := requestContext(ctx, stream, env)
	defer stop()

	var reply *protocol.AgentPromptResult
	if d.local(req.GetNodeId()) {
		reply, err = d.runAgentPrompt(reqCtx, req)
	} else if err = d.refuseRemoteFromSandbox(req.GetParentSessionId()); err == nil {
		reply, err = forward[*protocol.AgentPromptResult](reqCtx, d, env.Type(), req)
	}
	stop()
	if err != nil {
		return err
	}
	return stream.Send(protocol.TypeAgentPromptResult, env.GetId(), reply)
}

type oneShotOptions struct {
	stripYolo        bool
	noTools          bool
	skipTemplateGate bool
	minSandbox       string
	ompSide          *ompSideLaunch
}

type ompSideLaunch struct {
	program string
}

func (d *Daemon) runAgentPrompt(ctx context.Context, req *protocol.RunAgentPrompt) (*protocol.AgentPromptResult, error) {
	return d.runAgentPromptWith(ctx, req, oneShotOptions{})
}

func (d *Daemon) runAgentPromptWith(ctx context.Context, req *protocol.RunAgentPrompt, opts oneShotOptions) (*protocol.AgentPromptResult, error) {
	o, err := d.planOneShot(req, opts)
	if err != nil {
		return nil, err
	}
	return d.runOneShot(ctx, o)
}

// A oneShot is a one-shot run of an agent, its launch resolved once from
// one configuration and checked (checkRunnable): what is done for the run
// before it (a checkout made, to run in) is done for the launch that runs.
type oneShot struct {
	req               *protocol.RunAgentPrompt
	opts              oneShotOptions
	agentName, format string
	workDir           string
	configured        map[string]agentspec.Agent
	launch            agentspec.Launch
}

// in has the one-shot run in dir, in place of the folder it was asked in,
// which its sandbox is checked in again.
func (o *oneShot) in(d *Daemon, dir string) error {
	o.workDir, o.launch.Dir = dir, dir
	return o.checkSandbox(d)
}

// planOneShot resolves and checks the one-shot run req asks for.
func (d *Daemon) planOneShot(req *protocol.RunAgentPrompt, opts oneShotOptions) (*oneShot, error) {
	if strings.TrimSpace(req.GetPrompt()) == "" {
		return nil, errors.New("prompt is required")
	}
	if len(req.GetPrompt()) > maxOneShotPromptBytes {
		return nil, fmt.Errorf("prompt exceeds %d bytes", maxOneShotPromptBytes)
	}
	format := strings.ToLower(strings.TrimSpace(req.GetFormat()))
	if format == "" {
		format = "text"
	}
	if format != "text" && format != "json" {
		return nil, fmt.Errorf("unsupported format %q (want \"text\" or \"json\")", format)
	}

	agentName := strings.TrimSpace(req.GetAgent())
	if agentName == "" {
		return nil, errors.New("agent is required")
	}
	configured := d.agents()
	if !opts.skipTemplateGate {
		if a, ok := agentspec.Lookup(agentName, configured); ok {
			if profName := strings.TrimSpace(req.GetProfile()); profName != "" {
				if p, ok := a.Profile(profName); ok && !p.MetaPromptAllowed() {
					return nil, fmt.Errorf("profile %q is not enabled for meta prompts", profName)
				}
			} else if !a.MetaPromptAllowed() {
				return nil, fmt.Errorf("agent %q default configuration is not enabled for meta prompts", agentName)
			}
		}
	}
	yolo := req.Yolo
	if opts.stripYolo {
		f := false
		yolo = &f
	}
	workDir := req.GetProject()
	var err error
	if workDir == "" {
		workDir, err = os.UserHomeDir()
		if err != nil {
			return nil, err
		}
	}
	workDir, err = filepath.Abs(workDir)
	if err != nil {
		return nil, err
	}
	if realDir, err := filepath.EvalSymlinks(workDir); runtime.GOOS == "windows" && err == nil && strings.EqualFold(realDir, workDir) {
		workDir = realDir
	}
	launch, err := agentspec.ResolveWith(agentName, req.GetProfile(), nil, nil, agentspec.ResolveOptions{
		Model:   req.GetModel(),
		Effort:  req.GetEffort(),
		Yolo:    yolo,
		WorkDir: workDir,
		OmpAcp:  opts.ompSide != nil,
	}, configured)
	if err != nil {
		return nil, err
	}
	if launch.Protocol == agentspec.ProtocolOMPRPC {
		// One-shot calls use OMP print mode even when new interactive sessions use RPC.
		launch.Command = append(launch.Command[:1:1], stripFlagWithValue(launch.Command[1:], "--mode")...)
	}
	if opts.ompSide != nil {
		transport, err := launch.ACP.EffectiveTransport()
		if err != nil || transport != agentspec.ACPTransportStdio || len(launch.Command) == 0 {
			return nil, errors.New("side questions require a local OMP ACP executable")
		}
		if program := opts.ompSide.program; program != "" && program != launch.Command[0] {
			return nil, errors.New("OMP configuration now resolves a different executable; reopen the session before asking a side question")
		}
	} else if opts.noTools && launch.IsACP() {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: fmt.Sprintf("agent %q: %v", agentName, agent.ErrNoToolsUnsupported),
		}
	}
	if opts.stripYolo {
		if launch.Permission == agentspec.PermissionYOLO {
			launch.Permission = ""
		}
		if len(launch.Command) > 1 {
			rest, _ := agentspec.LiftYoloArgs(agentName, launch.Command[1:])
			launch.Command = append(launch.Command[:1:1], rest...)
		}
	}
	// What a session in the sandbox asks runs in it too. Fail closed if a
	// non-empty parent session ID is unknown.
	parentID := strings.TrimSpace(req.GetParentSessionId())
	d.sessionMu.Lock()
	parentSandbox, known := d.sandboxModeLocked(parentID)
	d.sessionMu.Unlock()
	if !known {
		return nil, fmt.Errorf("unknown parent session %q: cannot determine sandbox", parentID)
	}
	if opts.minSandbox != "" {
		parentSandbox = agentspec.InheritedSandbox(opts.minSandbox, parentSandbox)
	}
	launch.Sandbox = agentspec.InheritedSandbox(parentSandbox, launch.Sandbox)
	if opts.noTools && launch.Sandbox == agentspec.SandboxWorkspaceSSH {
		launch.Sandbox = agentspec.SandboxWorkspace
	}
	if err := d.checkRunnable(agentspec.Target(agentName, req.GetProfile()), launch); err != nil {
		return nil, err
	}
	o := &oneShot{req: req, opts: opts, agentName: agentName, format: format, workDir: workDir, configured: configured, launch: launch}
	if err := o.checkSandbox(d); err != nil {
		return nil, err
	}
	if !launch.IsACP() || opts.ompSide != nil {
		if len(launch.Command) == 0 {
			return nil, fmt.Errorf("agent %q has an empty command", agentName)
		}
		entry, ok := agentreg.Native(agentName, launch.Command[0])
		if !ok {
			return nil, fmt.Errorf("agent %q cannot run one-shot prompts through a custom wrapper", agentName)
		}
		if _, ok := entry.Driver.(agent.OneShot); !ok {
			return nil, fmt.Errorf("agent %q does not support one-shot prompts", agentName)
		}
	}
	return o, nil
}

// extraDirs are the folders, besides its own, that o runs in: its
// project's, unless it runs without tools.
func (o *oneShot) extraDirs(d *Daemon) []string {
	if o.opts.noTools {
		return nil
	}
	return d.projectDirs(o.workDir)
}

// checkSandbox refuses a sandboxed o that its sandbox, in the folders it
// runs in, could not run.
func (o *oneShot) checkSandbox(d *Daemon) error {
	if o.launch.Sandbox == "" {
		return nil
	}
	launch := o.launch
	return d.checkSandbox("oneshot-"+newSessionID(), o.agentName, &launch, sandboxRoots(o.workDir, o.extraDirs(d)))
}

// runOneShot runs o.
func (d *Daemon) runOneShot(ctx context.Context, o *oneShot) (*protocol.AgentPromptResult, error) {
	req, opts, agentName, format, workDir, configured, launch := o.req, o.opts, o.agentName, o.format, o.workDir, o.configured, o.launch
	if err := d.resolveLaunchSecretsWith(ctx, agentName, req.GetProfile(), nil, configured, &launch); err != nil {
		return nil, err
	}
	launch.SetEnv("AGENT_MAKO_PROJECT", workDir)
	launch.SetEnv("AGENT_MAKO_MODE", "subagent")
	if nodeID := d.config().NodeID; nodeID != "" {
		launch.SetEnv("AGENT_MAKO_NODE", nodeID)
	}
	if profName := strings.TrimSpace(req.GetProfile()); profName != "" {
		launch.SetEnv("AGENT_MAKO_PROFILE", profName)
	}
	if parentID := strings.TrimSpace(req.GetParentSessionId()); parentID != "" {
		launch.SetEnv("AGENT_MAKO_PARENT", parentID)
	}
	// Its sandbox, in these folders, was checked as it was planned (or
	// moved: in).
	extraDirs := o.extraDirs(d)
	if !opts.noTools && !launch.IsACP() {
		launch.Command = withProjectDirs(agentName, launch.Command, extraDirs)
	}
	runID := "oneshot-" + newSessionID()
	sandboxHome, err := d.withSandboxHome(agentName, &launch)
	if err != nil {
		return nil, err
	}

	if launch.IsACP() && opts.ompSide == nil {
		return d.runACPOneShot(ctx, req, agentName, format, &launch, workDir, extraDirs, runID, sandboxHome)
	}

	entry, _ := agentreg.Native(agentName, launch.Command[0]) // planOneShot checked it
	osDriver := entry.Driver.(agent.OneShot)

	if !opts.noTools {
		if _, isPreTool := entry.Driver.(agent.PreToolHooks); isPreTool {
			if d.hookCommand != "" && d.hookRun != "" {
				d.registerOneShotHook(runID, agentName, workDir)
				defer d.unregisterOneShotHook(runID)
				if err := d.giveHookToken(runID); err != nil {
					if gateErr := d.checkPreToolGateFailure(agentName, workDir, fmt.Sprintf("failed to write hook token (%v)", err)); gateErr != nil {
						return nil, gateErr
					}
					d.log.Warn("hooks: no token for one-shot run", "id", runID, "err", err)
				} else {
					launch.SetEnv("MAKO_SESSION", runID)
					launch.SetEnv("AGENT_MAKO_SESSION", runID)
					if err := d.attachHooksWithPreToolGate(ctx, agentName, workDir, &launch.Launch, entry.Driver, false); err != nil {
						return nil, err
					}
				}
			} else {
				if err := d.attachHooksWithPreToolGate(ctx, agentName, workDir, &launch.Launch, entry.Driver, false); err != nil {
					return nil, err
				}
			}
		}
	}

	var box *sandbox.Spec
	var tempDir string
	if launch.Sandbox != "" {
		spec, removeTemp, err := d.newSandbox(runID, agentName, launch.Sandbox, sandboxRoots(workDir, extraDirs), sandboxHome, &launch.Launch)
		if err != nil {
			return nil, err
		}
		defer removeTemp()
		box, tempDir = spec, spec.Temp
		if cleaner, ok := agentreg.As[agent.SandboxArgCleaner](agentName); ok {
			launch.Command = cleaner.WithoutOwnSandboxTopLevel(launch.Command)
		}
	} else {
		runDir, err := d.runDir()
		if err != nil {
			return nil, err
		}
		tempDir, err = os.MkdirTemp(runDir, "oneshot-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(tempDir)
	}

	var prep agent.OneShotPrepared
	if opts.ompSide != nil {
		sideDriver, ok := entry.Driver.(agent.SideQuestionOneShot)
		if !ok {
			return nil, errors.New("side questions require a native OMP executable")
		}
		prep = sideDriver.PrepareSideQuestion(&launch.Launch, req.GetPrompt(), launch.Model, launch.Effort)
	} else {
		prep, err = osDriver.PrepareOneShot(&launch.Launch, agent.OneShotRequest{
			Prompt:     req.GetPrompt(),
			Format:     format,
			JSONSchema: req.GetJsonSchema(),
			NoTools:    opts.noTools,
		}, workDir, tempDir)
		if err != nil {
			if errors.Is(err, agent.ErrNoToolsUnsupported) {
				return nil, &protocol.CodedError{Code: protocol.CodeUnsupported, Message: err.Error()}
			}
			return nil, err
		}
	}
	if prep.Cleanup != nil {
		defer prep.Cleanup()
	}
	if box != nil {
		if launch.Command, err = d.workspaceSandbox().Command(*box, launch.Command); err != nil {
			return nil, err
		}
	}

	runCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, defaultOneShotTimeout)
		defer cancel()
	}

	cmd := exec.CommandContext(runCtx, launch.Command[0], launch.Command[1:]...)
	cmd.Dir = workDir
	cmd.Env = agent.BuildChildEnv(os.Environ(), launch.Env)
	if prep.Stdin != "" {
		cmd.Stdin = strings.NewReader(prep.Stdin)
	}
	stdout := &limitedBuffer{limit: maxOneShotOutputBytes}
	stderr := &limitedBuffer{limit: maxOneShotOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := safeexec.Run(cmd); err != nil {
		if runCtx.Err() != nil {
			return nil, runCtx.Err()
		}
		if authErr := classifyOneShotAuthError(agentName, launch.Env, stdout.buf.Bytes(), stderr.buf.Bytes()); authErr != nil {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeAuthError,
				Message: authErr.GetSummary() + ". " + authErr.GetGuidance(),
			}
		}
		snippet := strings.TrimSpace(stderr.buf.String())
		if snippet == "" {
			snippet = strings.TrimSpace(stdout.buf.String())
		}
		if len(snippet) > 512 {
			snippet = snippet[:512] + "..."
		}
		if snippet != "" {
			return nil, fmt.Errorf("%s failed: %w: %s", agentName, err, snippet)
		}
		return nil, fmt.Errorf("%s failed: %w", agentName, err)
	}

	out, err := prep.Parse(stdout.buf.Bytes(), stderr.buf.Bytes())
	if err != nil {
		if authErr := classifyOneShotAuthError(agentName, launch.Env, stdout.buf.Bytes(), stderr.buf.Bytes()); authErr != nil {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeAuthError,
				Message: authErr.GetSummary() + ". " + authErr.GetGuidance(),
			}
		}
		return nil, fmt.Errorf("%s output parse failed: %w", agentName, err)
	}
	return &protocol.AgentPromptResult{Output: out, Format: format}, nil
}
