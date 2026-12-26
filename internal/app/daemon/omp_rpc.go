package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const ompRPCStartupTimeout = 20 * time.Second

type ompRPCBridge struct {
	d        *Daemon
	run      *sessionstore.Run
	session  *session.Session
	client   *omprpc.Client
	commands omprpc.Commands

	sessionID   string
	sessionFile string

	ctx          context.Context
	cancel       context.CancelFunc
	initialized  chan struct{}
	readDone     chan struct{}
	workDone     chan struct{}
	closing      atomic.Bool
	refresh      chan struct{}
	catalogDirty atomic.Bool
	controlMu    sync.Mutex

	uiMu       sync.Mutex
	uiRequests map[string]context.CancelFunc
	uiWG       sync.WaitGroup

	btwMu     sync.Mutex
	btwActive *ompRPCBtwWait
	queue     ompRPCQueueState
	subagents ompRPCSubagentsState
	modelsUI  ompRPCModelsState
	btwUI     ompRPCBTWUIState
	workUI    ompRPCWorkState
	media     ompRPCMediaState
}

func (d *Daemon) openOMPRPC(ctx context.Context, s *session.Session, argv, env []string, dir string) (*ompRPCBridge, error) {
	if len(argv) == 0 {
		return nil, errors.New("missing OMP RPC command")
	}
	startup, cancelStartup := context.WithTimeout(ctx, ompRPCStartupTimeout)
	defer cancelStartup()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = dir, env
	if err := safeexec.Preflight(cmd); err != nil {
		return nil, fmt.Errorf("prepare OMP RPC: %w", err)
	}
	safeexec.HideConsole(cmd)
	client, err := omprpc.Start(startup, cmd)
	if err != nil {
		return nil, fmt.Errorf("start OMP RPC: %w", err)
	}
	lifetime, cancel := context.WithCancel(context.Background())
	b := &ompRPCBridge{
		d:           d,
		session:     s,
		client:      client,
		ctx:         lifetime,
		cancel:      cancel,
		initialized: make(chan struct{}),
		readDone:    make(chan struct{}),
		workDone:    make(chan struct{}),
		refresh:     make(chan struct{}, 1),
		uiRequests:  make(map[string]context.CancelFunc),
	}
	b.commands = omprpc.Commands{Transport: b}
	go b.readFrames()

	state, err := b.getState(startup)
	if err == nil && (state.SessionID == "" || state.SessionFile == nil || *state.SessionFile == "") {
		err = errors.New("OMP RPC did not provide a persistent session ID and path")
	}
	if err != nil {
		b.closing.Store(true)
		cancel()
		closeErr := client.Close()
		<-b.readDone
		b.uiWG.Wait()
		return nil, errors.Join(fmt.Errorf("read OMP RPC state: %w", err), closeErr)
	}
	b.sessionID, b.sessionFile = state.SessionID, *state.SessionFile
	b.ompQueueInitialize(state.SessionState)
	s.SetConversation(b.sessionID, b.sessionFile)
	s.SetAutoTitle(ompRPCValue(state.SessionName))
	b.applyState(state)
	if state.IsStreaming || state.IsCompacting {
		s.SetStatus(protocol.AgentWorking)
	}
	close(b.initialized)
	go b.watchProcess(cmd)
	go b.refreshControls()
	go b.subscribeOMPSubagents()
	return b, nil
}

func (b *ompRPCBridge) Close() error {
	b.closing.Store(true)
	b.cancel()
	err := b.client.Close()
	<-b.readDone
	<-b.workDone
	b.uiWG.Wait()
	return err
}

// Call bounds the SDK's whole request, including a write to a child that has
// stopped reading stdin. The SDK already bounds waiting for a response.
func (b *ompRPCBridge) Call(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	if timeout <= 0 {
		timeout = omprpc.DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	defer b.boundWrite(ctx)()
	return b.client.Call(ctx, method, params, timeout)
}

func (b *ompRPCBridge) boundWrite(ctx context.Context) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		grace := time.NewTimer(250 * time.Millisecond)
		defer grace.Stop()
		select {
		case <-done:
			return
		case <-grace.C:
			_ = b.client.Close()
		}
	})
	return func() {
		close(done)
		stop()
	}
}

func (b *ompRPCBridge) watchProcess(cmd *exec.Cmd) {
	<-b.readDone
	if b.closing.Load() {
		return
	}
	b.cancel()
	code := 1 // transport failure, or no exit code after signal termination
	if err := b.client.Close(); err != nil {
		b.d.log.Warn("closing OMP RPC process", "session", b.session.ID(), "err", err)
	} else if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() >= 0 {
		code = cmd.ProcessState.ExitCode()
	}
	if !b.closing.Load() {
		b.d.noteOMPRPCTranscript(b)
		if code != 0 {
			b.session.PostNotice("OMP RPC disconnected", "The agent process stopped. Resume the session to reconnect.")
		}
		b.session.ExitHeadless(int64(code))
	}
}

func (b *ompRPCBridge) prompt(ctx context.Context, text string) error {
	return b.ompMediaPrompt(ctx, text, nil)
}

func (b *ompRPCBridge) abort(ctx context.Context) error {
	b.cancelDialogs()
	return b.commands.Abort(ctx)
}

func (b *ompRPCBridge) availableCommands(ctx context.Context) (*protocol.Commands, error) {
	catalog, err := b.commands.GetAvailableCommands(ctx)
	if err != nil {
		return nil, err
	}
	out := &protocol.Commands{Commands: make([]*protocol.Command, 0, len(catalog))}
	for _, cmd := range catalog {
		name := strings.TrimPrefix(cmd.Name, "/")
		if name == "" || ompRPCUnsupportedCommand(name) {
			continue
		}
		args := ""
		if cmd.Input != nil {
			args = ompRPCValue(cmd.Input.Hint)
		}
		out.Commands = append(out.Commands, &protocol.Command{
			Name: name, Description: ompRPCValue(cmd.Description), Args: args, Source: string(cmd.Source),
		})
	}
	return out, nil
}

func ompRPCSlashCommand(text string) (name, args string) {
	text, ok := strings.CutPrefix(strings.TrimFunc(text, ompRPCSpace), "/")
	if !ok {
		return "", ""
	}
	if end := strings.IndexFunc(text, func(r rune) bool { return r == ':' || ompRPCSpace(r) }); end >= 0 {
		return strings.ToLower(text[:end]), strings.TrimFunc(strings.TrimPrefix(text[end:], ":"), ompRPCSpace)
	}
	return strings.ToLower(text), ""
}

func ompRPCSpace(r rune) bool {
	return unicode.IsSpace(r) || r == '\ufeff'
}

func ompRPCPromptAllowed(text string) error {
	name, args := ompRPCSlashCommand(text)
	if ompRPCUnsupportedCommand(name) || name == "session" && strings.EqualFold(args, "delete") {
		return fmt.Errorf("/%s is not supported as a prompt in a Mako OMP RPC session", name)
	}
	return nil
}

// Mako owns the recorded conversation identity and the native side panel.
func ompRPCUnsupportedCommand(name string) bool {
	switch name {
	case "new", "delete", "resume", "fork", "branch", "rewind", "clone", "open-session", "switch-session",
		"move", "wt", "worktree", "quit", "q", "exit", "restart", "btw", "live", "voice", "dictation", "login", "logout", "slow":
		return true
	}
	return false
}

func (b *ompRPCBridge) configure(ctx context.Context, req *protocol.ConfigureAgent) error {
	if req.GetMode() != "" {
		return errors.New("OMP RPC does not expose a permission mode switch")
	}
	level := omprpc.ConfiguredThinkingLevel(req.GetEffort())
	switch level {
	case "", omprpc.ConfiguredThinkingLevelAuto, omprpc.ConfiguredThinkingLevelInherit,
		omprpc.ConfiguredThinkingLevelOff, omprpc.ConfiguredThinkingLevelMinimal, omprpc.ConfiguredThinkingLevelLow,
		omprpc.ConfiguredThinkingLevelMedium, omprpc.ConfiguredThinkingLevelHigh, omprpc.ConfiguredThinkingLevelXhigh,
		omprpc.ConfiguredThinkingLevelMax:
	default:
		return fmt.Errorf("unknown OMP thinking level %q", level)
	}
	provider, model, hasModel := strings.Cut(req.GetModel(), "/")
	if req.GetModel() != "" && (!hasModel || provider == "" || model == "") {
		return errors.New("OMP RPC requires a provider-qualified model ID")
	}
	if req.GetModelRole() != "" && !hasModel {
		return errors.New("an OMP model role requires a model ID")
	}

	b.controlMu.Lock()
	defer b.controlMu.Unlock()

	if hasModel {
		p := omprpc.SetModelCommand{Provider: provider, ModelID: model}
		if role := req.GetModelRole(); role != "" {
			p.Role = &role
			if level == "" {
				rows, err := ompRPCModelRows(ctx, b.commands, "@"+role)
				if err != nil {
					return err
				}
				for _, row := range rows {
					if row.Provider == provider && row.ID == model && ompRPCValue(row.Role) == role {
						level = ompRPCValue(row.ThinkingLevel)
						break
					}
				}
			}
		}
		if level != "" {
			p.ThinkingLevel = &level
		}
		if _, err := b.commands.SetModel(ctx, p); err != nil {
			return err
		}
		b.requestRefresh(true)
	} else if level != "" {
		if err := b.commands.SetThinkingLevel(ctx, omprpc.SetThinkingLevelCommand{Level: level}); err != nil {
			return err
		}
	}
	if req.FastMode != nil {
		result, err := b.commands.SetFastMode(ctx, omprpc.SetFastModeCommand{Enabled: req.GetFastMode()})
		if err != nil {
			return err
		}
		b.session.ReportFastMode(result.Enabled)
	}
	state, err := b.getState(ctx)
	if err != nil {
		return err
	}
	b.applyState(state)
	return nil
}

func (b *ompRPCBridge) requestRefresh(catalog bool) {
	if catalog {
		b.catalogDirty.Store(true)
	}
	select {
	case b.refresh <- struct{}{}:
	default:
	}
}

func (b *ompRPCBridge) refreshControls() {
	defer close(b.workDone)
	if _, err := b.commands.SetAskDialog(b.ctx, omprpc.SetAskDialogCommand{Enabled: true}); err != nil && b.ctx.Err() == nil {
		b.d.log.Debug("OMP RPC ask dialog unavailable", "session", b.session.ID(), "err", err)
	}
	_, _ = b.Call(b.ctx, "set_event_filter", struct {
		Events         []string              `json:"events"`
		MessageUpdates omprpc.MessageUpdates `json:"messageUpdates"`
	}{MessageUpdates: omprpc.MessageUpdatesDelta}, 0)
	b.requestRefresh(true)
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-b.refresh:
			b.controlMu.Lock()
			state, err := b.getState(b.ctx)
			if err == nil {
				b.applyState(state)
			}
			b.controlMu.Unlock()
			if b.ctx.Err() != nil {
				return
			}
			if !b.catalogDirty.Swap(false) {
				continue
			}
			models, err := ompRPCModels(b.ctx, b.commands)
			if err != nil {
				if b.ctx.Err() == nil {
					b.d.log.Debug("OMP RPC model catalog unavailable", "session", b.session.ID(), "err", err)
				}
				continue
			}
			ids := make([]string, 0, len(models))
			for _, model := range models {
				ids = append(ids, model.GetId())
			}
			b.session.SetDynamicModels(ids)
			b.session.SetDynamicModelCatalog(models)
		}
	}
}

type ompRPCState struct {
	omprpc.SessionState
	fastSupported bool
}

// The generated state binding omits the model's identity and fast-tier facts.
// Decode those alongside the typed state; set_fast_mode is still authoritative.
func (b *ompRPCBridge) getState(ctx context.Context) (ompRPCState, error) {
	var state ompRPCState
	raw, err := b.Call(ctx, "get_state", nil, 0)
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(raw, &state.SessionState); err != nil {
		return state, fmt.Errorf("decode OMP RPC state: %w", err)
	}
	var metadata struct {
		Model struct {
			Identity struct {
				Class string `json:"class"`
			} `json:"identity"`
			ServiceTiers []string        `json:"serviceTiers"`
			PriorityLane json.RawMessage `json:"priorityLane"`
		} `json:"model"`
	}
	if err := json.Unmarshal(raw, &metadata); err != nil {
		return state, fmt.Errorf("decode OMP RPC model capabilities: %w", err)
	}
	m := state.Model
	if m != nil {
		state.fastSupported = ompRPCFastSupported(m, metadata.Model.Identity.Class, metadata.Model.ServiceTiers,
			len(metadata.Model.PriorityLane) > 0 && string(metadata.Model.PriorityLane) != "null" && string(metadata.Model.PriorityLane) != "false")
	}
	return state, nil
}

func ompRPCUnsettledReason(state omprpc.SessionState) string {
	switch {
	case state.IsCompacting:
		return "OMP is compacting the conversation"
	case state.HasPendingAsyncWork:
		return "OMP has pending background work"
	case !state.IsSettled:
		return "OMP has unfinished work"
	default:
		return ""
	}
}

// unsettled queries the live OMP RPC process and reports why stopping it now
// would interrupt in-flight compaction, background work, or unsettled turns.
// Callers fail closed on either a non-empty reason or an error.
func (b *ompRPCBridge) unsettled(ctx context.Context) (string, error) {
	if b == nil || b.closing.Load() || b.client == nil {
		return "", errors.New("OMP RPC bridge is unavailable")
	}
	state, err := b.getState(ctx)
	if err != nil {
		return "", fmt.Errorf("check OMP RPC state: %w", err)
	}
	if state.SessionID != b.sessionID || ompRPCValue(state.SessionFile) != b.sessionFile || b.closing.Load() {
		return "", errors.New("OMP conversation changed")
	}
	return ompRPCUnsettledReason(state.SessionState), nil
}

func (d *Daemon) checkOMPRPCSettled(ctx context.Context, sessionID string) error {
	why, err := d.ompRPCBridge(sessionID).unsettled(ctx)
	if err != nil {
		return err
	}
	if why != "" {
		return &protocol.CodedError{Code: protocol.CodeBusy, Message: why}
	}
	return nil
}

// liveOMPRPCLeaf queries a live OMP RPC bridge for its current active tree
// leaf ID. ok is true when get_tree succeeded (so leaf == "" means the user
// explicitly navigated to the empty root).
func (d *Daemon) liveOMPRPCLeaf(ctx context.Context, sessionID string) (leaf string, ok bool, err error) {
	b := d.ompRPCBridge(sessionID)
	if b == nil || b.closing.Load() || b.client == nil {
		return "", false, errors.New("OMP RPC bridge is unavailable")
	}
	tree, err := b.readOMPTree(ctx)
	if err != nil {
		return "", false, err
	}
	return tree.Leaf, true, nil
}

func ompRPCFastSupported(m *omprpc.ModelInfo, identity string, tiers []string, priorityLane bool) bool {
	switch {
	case m.API == "devin-agent":
		return priorityLane
	case m.Provider == "fireworks" || m.Provider == "github-copilot":
		return false
	case m.API == "openai-codex-responses" && len(tiers) != 0 && !slices.Contains(tiers, "priority"):
		return false
	case m.Provider == "openrouter":
		return identity == "anthropic" || identity == "gemini" || identity == "openai"
	case m.Provider == "openai" || m.Provider == "openai-codex", m.API == "anthropic-messages", m.Provider == "google" || m.Provider == "google-vertex":
		return true
	default:
		return identity == "openai" && (m.API == "openai-responses" || m.API == "openai-completions" || m.API == "openai-codex-responses")
	}
}

func (b *ompRPCBridge) applyState(state ompRPCState) {
	s := b.session
	if state.SessionID != b.sessionID || (state.SessionFile != nil && *state.SessionFile != b.sessionFile) {
		s.PostNotice("OMP changed conversations", "This Mako session cannot adopt a different OMP conversation. Resume it to return to the saved conversation.")
		go b.client.Close()
		return
	}
	b.reportOMPWorkGoal(state.Goal)
	s.SetFastModeSupported(state.fastSupported)
	s.ReportFastMode(state.FastModeEnabled)
	s.SetDynamicEfforts(ompRPCEfforts(state.ThinkingLevels))
	u := &protocol.Usage{Effort: string(ompRPCValue(state.ConfiguredThinkingLevel))}
	if u.Effort == "" {
		u.Effort = string(ompRPCValue(state.ThinkingLevel))
	}
	if state.Model != nil {
		u.Model = state.Model.Provider + "/" + state.Model.ID
	}
	if state.ContextUsage != nil {
		u.Context, u.Window = state.ContextUsage.Tokens, state.ContextUsage.ContextWindow
	}
	s.Report(u)
}

func ompRPCEfforts(levels []omprpc.ConfiguredThinkingLevel) []string {
	out := make([]string, 0, len(levels))
	for _, level := range levels {
		out = append(out, string(level))
	}
	return out
}

func ompRPCModels(ctx context.Context, commands omprpc.Commands) ([]*protocol.AgentModel, error) {
	// Ask for the full listing, keeping the native order and provider-qualified IDs.
	// The API has a limit, not a cursor, so use its total if the list grows past it.
	rows, err := ompRPCModelRows(ctx, commands, "")
	if err != nil {
		return nil, err
	}
	out := make([]*protocol.AgentModel, 0, len(rows))
	byID := make(map[string]*protocol.AgentModel, len(rows))
	for _, row := range rows {
		if row.Provider == "" || row.ID == "" {
			continue
		}
		id := row.Provider + "/" + row.ID
		if byID[id] != nil {
			continue
		}
		model := &protocol.AgentModel{Id: id, Name: row.Name, Efforts: ompRPCEfforts(row.Thinking), Overflow: ompRPCValue(row.OverContext)}
		for _, role := range row.Roles {
			if role.Role != "" && !slices.Contains(model.Roles, role.Role) {
				model.Roles = append(model.Roles, role.Role)
			}
		}
		byID[id] = model
		out = append(out, model)
	}
	quick, err := ompRPCModelRows(ctx, commands, "@")
	if err != nil {
		// Role discovery is optional; a working model list is still useful.
		if ctx.Err() != nil || errors.Is(err, omprpc.ErrClosed) {
			return nil, err
		}
		return out, nil
	}
	for _, row := range quick {
		model, role := byID[row.Provider+"/"+row.ID], ompRPCValue(row.Role)
		if model != nil && role != "" && !slices.Contains(model.QuickRoles, role) {
			model.QuickRoles = append(model.QuickRoles, role)
		}
	}
	return out, nil
}

func ompRPCModelRows(ctx context.Context, commands omprpc.Commands, query string) ([]omprpc.ModelPickerRow, error) {
	p := omprpc.GetModelPickerCommand{Query: &query, Limit: new(int64(4096))}
	result, err := commands.GetModelPicker(ctx, p)
	if err != nil || result.Total <= *p.Limit {
		return result.Rows, err
	}
	p.Limit = new(result.Total)
	result, err = commands.GetModelPicker(ctx, p)
	if err == nil && result.Total > *p.Limit {
		return nil, errors.New("OMP model catalog changed while reading it")
	}
	return result.Rows, err
}

func ompRPCValue[T any](p *T) (result T) {
	if p != nil {
		return *p
	}
	return result
}
