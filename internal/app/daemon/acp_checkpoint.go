package daemon

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/router"
	"github.com/ironpark/mako/internal/wire/corewire"
)

// router.Agent retains the typed initialization result. Keep the original JSON
// alongside its connection as well, including extensions unknown to acp-go.
// Install it once during negotiation, before publishing the bridge.
type acpInitializedConnection struct {
	router.Connection
	raw json.RawMessage
}

func retainACPInitRaw(agent *router.Agent, raw json.RawMessage) {
	conn := agent.Connection
	if prev, ok := conn.(*acpInitializedConnection); ok {
		conn = prev.Connection
	}
	agent.Connection = &acpInitializedConnection{Connection: conn, raw: bytes.Clone(raw)}
}

func (b *acpBridge) checkpointInitRaw() (json.RawMessage, error) {
	if b.agent == nil {
		return nil, errors.New("ACP bridge has no initialize result")
	}
	if conn, ok := b.agent.Connection.(*acpInitializedConnection); ok {
		return bytes.Clone(conn.raw), nil
	}
	// Bridges negotiated through router.Connect/Spawn only have the SDK's
	// typed result. Its tagged unions require the v2 JSON marshaler.
	switch b.protoVersion {
	case "v1":
		if b.agent.V1Init != nil {
			return jsonv2.Marshal(b.agent.V1Init)
		}
	case "v2":
		if b.agent.V2Init != nil {
			return jsonv2.Marshal(b.agent.V2Init)
		}
	}
	return nil, errors.New("ACP bridge has no negotiated initialize result")
}

// These wire views express the controls the bridge currently exposes in the
// negotiated protocol's shape. Restore uses the same parsers as a live update.
type acpCheckpointControls[Option, Command any] struct {
	acpCheckpointSelections
	Modes             *acp1.SessionModeState `json:"modes,omitempty"`
	ConfigOptions     []Option               `json:"configOptions,omitempty"`
	AvailableCommands []Command              `json:"availableCommands,omitempty"`
}

type acpCheckpointSelections struct {
	CurrentMode     string `json:"currentMode,omitempty"`
	UserMode        string `json:"userMode,omitempty"`
	LastUsageModel  string `json:"lastUsageModel,omitempty"`
	LastUsageMode   string `json:"lastUsageMode,omitempty"`
	LastUsageEffort string `json:"lastUsageEffort,omitempty"`
}

type acpCheckpointOption struct {
	Type     string                           `json:"type"`
	ID       string                           `json:"id,omitempty"`
	ConfigID string                           `json:"configId,omitempty"`
	Category string                           `json:"category"`
	Current  string                           `json:"currentValue"`
	Options  []acp1.SessionConfigSelectOption `json:"options"`
}

type acpCheckpointCommand struct {
	Type        string                     `json:"type,omitempty"`
	Name        string                     `json:"name"`
	Description string                     `json:"description"`
	Input       *acpCheckpointCommandInput `json:"input,omitempty"`
}

type acpCheckpointCommandInput struct {
	Type string `json:"type,omitempty"`
	Hint string `json:"hint"`
}

func (b *acpBridge) checkpointControlsLocked() acpCheckpointControls[acpCheckpointOption, acpCheckpointCommand] {
	c := acpCheckpointControls[acpCheckpointOption, acpCheckpointCommand]{
		acpCheckpointSelections: acpCheckpointSelections{
			CurrentMode: b.currentMode, UserMode: b.userMode, LastUsageModel: b.lastUsageModel, LastUsageEffort: b.lastUsageEffort, LastUsageMode: b.lastUsageMode,
		},
	}
	if b.protoVersion == "v1" && b.legacyModes != nil {
		c.Modes = &acp1.SessionModeState{CurrentModeID: acp1.SessionModeID(b.currentMode)}
		for _, id := range b.legacyModes {
			c.Modes.AvailableModes = append(c.Modes.AvailableModes, acp1.SessionMode{ID: acp1.SessionModeID(id)})
		}
	}
	for _, entry := range []struct {
		category string
		choice   acpConfigChoice
	}{
		{"mode", b.modeOpt}, {"model", b.modelOpt}, {"thought_level", b.effortOpt},
	} {
		choice := entry.choice
		if choice.configID == "" {
			continue
		}
		opt := acpCheckpointOption{Type: "select", Category: entry.category, Current: choice.current}
		if b.protoVersion == "v1" {
			opt.ID = choice.configID
		} else {
			opt.ConfigID = choice.configID
		}
		for _, item := range choice.items {
			opt.Options = append(opt.Options, acp1.SessionConfigSelectOption{Value: acp1.SessionConfigValueID(item.value), Name: item.name})
		}
		c.ConfigOptions = append(c.ConfigOptions, opt)
	}
	for _, cmd := range b.commands {
		entry := acpCheckpointCommand{Name: cmd.Name, Description: cmd.Description}
		if cmd.Args != "" {
			entry.Input = &acpCheckpointCommandInput{Hint: cmd.Args}
		}
		if b.protoVersion == "v2" {
			entry.Type = "command"
			if entry.Input != nil {
				entry.Input.Type = "text"
			}
		}
		c.AvailableCommands = append(c.AvailableCommands, entry)
	}
	return c
}

type acpCheckpointTool struct {
	ID, Name, Title, ACPKind, MakoKind, Detail string
	RawInput                                   map[string]any
	Locations                                  []string
	Content, TermID                            string
	Emitted, Finished                          bool
}

type acpCheckpointTurn struct {
	Seq                                int64
	StepNum                            uint64
	Step, MessageID, Text, Thought     string
	Images                             []string
	TextIndex, ThoughtIndex, ToolIndex int32
	Tools                              map[string]acpCheckpointTool
	TerminalOutput                     map[string][]byte
	TerminalCodes                      map[string]*int32
	TerminalOrder                      []string
}

func (b *acpBridge) checkpointTurnLocked() acpCheckpointTurn {
	t := acpCheckpointTurn{
		Seq: b.seq, StepNum: b.stepNum, Step: b.curStep, MessageID: b.curMsgID,
		Text: b.curText.String(), Thought: b.curThought.String(), Images: b.curImages,
		TextIndex: b.textIdx, ThoughtIndex: b.thoughtIdx, ToolIndex: b.toolBlockIdx,
		Tools:          make(map[string]acpCheckpointTool, len(b.tools)),
		TerminalOutput: make(map[string][]byte, len(b.v2Terms)), TerminalCodes: b.v2TermCodes, TerminalOrder: b.v2TermOrder,
	}
	for id, st := range b.tools {
		t.Tools[id] = acpCheckpointTool{ID: st.id, Name: st.name, Title: st.title, ACPKind: st.acpKind, MakoKind: st.makoKind,
			Detail: st.detail, RawInput: st.rawInput, Locations: st.locations, Content: st.content.String(),
			TermID: st.termID, Emitted: st.emitted, Finished: st.finished}
	}
	for id, term := range b.v2Terms {
		t.TerminalOutput[id] = []byte(term.String())
	}
	return t
}

// seq is the last RPC reflected in the bridge, independent of transport ACKs.
// A bridge that cannot produce a complete snapshot returns the zero payload.
// Use buildACPCheckpoint to propagate the cause when sending a checkpoint.
func (b *acpBridge) captureACPCheckpoint(seq uint64) corewire.ACPCheckpointPayload {
	p, _ := b.buildACPCheckpoint(seq)
	return p
}

// The transport should use the checked form when sending the final checkpoint.
func (b *acpBridge) buildACPCheckpoint(seq uint64) (corewire.ACPCheckpointPayload, error) {
	p := corewire.ACPCheckpointPayload{Seq: seq, ProtocolVer: b.protoVersion, AgentSessID: b.acpSessionID.Load()}
	if p.AgentSessID == "" {
		return corewire.ACPCheckpointPayload{}, errors.New("ACP checkpoint missing agent session ID")
	}
	var err error
	if p.InitRaw, err = b.checkpointInitRaw(); err != nil {
		return corewire.ACPCheckpointPayload{}, err
	}
	b.cfgMu.RLock()
	defer b.cfgMu.RUnlock()
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	if p.ControlState, err = json.Marshal(b.checkpointControlsLocked()); err != nil {
		return corewire.ACPCheckpointPayload{}, err
	}
	if p.OpenTurnState, err = json.Marshal(b.checkpointTurnLocked()); err != nil {
		return corewire.ACPCheckpointPayload{}, err
	}
	return p, nil
}

// Restore into a newly constructed bridge before admitting replay or attaching
// its session. Decode in isolation so malformed checkpoints cannot leave the
// destination partially initialized or produce duplicate transcript records.
func (b *acpBridge) restoreACPCheckpoint(p corewire.ACPCheckpointPayload) error {
	if p.AgentSessID == "" {
		return errors.New("ACP checkpoint missing agent session ID")
	}
	var turn acpCheckpointTurn
	if len(p.OpenTurnState) > 0 {
		if err := json.Unmarshal(p.OpenTurnState, &turn); err != nil {
			return fmt.Errorf("ACP checkpoint open turn: %w", err)
		}
	}
	var selections acpCheckpointSelections
	staged := &acpBridge{}
	agent := b.agent
	if agent == nil {
		agent = &router.Agent{}
	}
	switch p.ProtocolVer {
	case "v1":
		var init acp1.InitializeResponse
		if err := jsonv2.Unmarshal(p.InitRaw, &init); err != nil {
			return fmt.Errorf("ACP v1 initialize checkpoint: %w", err)
		}
		if init.ProtocolVersion != acp1.ProtocolVersion || agent.V2 != nil {
			return errors.New("ACP checkpoint protocol mismatch for v1")
		}
		var c acpCheckpointControls[acp1.SessionConfigOption, acp1.AvailableCommand]
		if err := jsonv2.Unmarshal(p.ControlState, &c); err != nil {
			return fmt.Errorf("ACP v1 checkpoint controls: %w", err)
		}
		selections = c.acpCheckpointSelections
		staged.applyV1Modes(c.Modes)
		staged.applyV1ConfigOptions(c.ConfigOptions)
		staged.applyV1Commands(c.AvailableCommands)
		caps := init.GetAgentCapabilities()
		s := caps.GetSessionCapabilities()
		staged.supportsRes = caps.GetLoadSession() || s.GetResume() != nil
		staged.supportsFork = s.GetFork() != nil
		staged.supportsCls = s.GetClose() != nil
		staged.supportsDel = s.GetDelete() != nil
		agent.V1Init = &init
	case "v2":
		var init acp2.InitializeResponse
		if err := jsonv2.Unmarshal(p.InitRaw, &init); err != nil {
			return fmt.Errorf("ACP v2 initialize checkpoint: %w", err)
		}
		if init.ProtocolVersion != acp2.ProtocolVersion || agent.V1 != nil {
			return errors.New("ACP checkpoint protocol mismatch for v2")
		}
		var c acpCheckpointControls[acp2.SessionConfigOption, acp2.AvailableCommand]
		if err := jsonv2.Unmarshal(p.ControlState, &c); err != nil {
			return fmt.Errorf("ACP v2 checkpoint controls: %w", err)
		}
		selections = c.acpCheckpointSelections
		staged.applyV2ConfigOptions(c.ConfigOptions)
		staged.applyV2Commands(c.AvailableCommands)
		s := init.GetCapabilities().GetSession()
		staged.supportsRes = s != nil
		staged.supportsFork = s.GetFork() != nil
		staged.supportsCls = s != nil
		staged.supportsDel = s.GetDelete() != nil
		agent.V2Init = &init
	default:
		return fmt.Errorf("unknown ACP checkpoint protocol %q", p.ProtocolVer)
	}
	retainACPInitRaw(agent, p.InitRaw)
	b.agent, b.protoVersion = agent, p.ProtocolVer
	b.acpSessionID.Store(p.AgentSessID)
	b.cfgMu.Lock()
	defer b.cfgMu.Unlock()
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	b.legacyModes, b.currentMode = staged.legacyModes, staged.currentMode
	if selections.CurrentMode != "" {
		b.currentMode = selections.CurrentMode
	}
	if selections.UserMode != "" {
		b.userMode = selections.UserMode
	}
	b.modeOpt, b.modelOpt, b.effortOpt = staged.modeOpt, staged.modelOpt, staged.effortOpt
	b.supportsRes, b.supportsFork, b.supportsCls, b.supportsDel = staged.supportsRes, staged.supportsFork, staged.supportsCls, staged.supportsDel
	b.lastUsageModel, b.lastUsageEffort, b.lastUsageMode = selections.LastUsageModel, selections.LastUsageEffort, selections.LastUsageMode
	b.commands = staged.commands
	b.seq, b.stepNum, b.curStep, b.curMsgID = turn.Seq, turn.StepNum, turn.Step, turn.MessageID
	b.curText.Reset()
	b.curText.WriteString(turn.Text)
	b.curThought.Reset()
	b.curThought.WriteString(turn.Thought)
	b.curImages = turn.Images
	b.textIdx, b.thoughtIdx, b.toolBlockIdx = turn.TextIndex, turn.ThoughtIndex, turn.ToolIndex
	b.tools = make(map[string]*acpToolState, len(turn.Tools))
	for id, st := range turn.Tools {
		t := &acpToolState{id: st.ID, name: st.Name, title: st.Title, acpKind: st.ACPKind, makoKind: st.MakoKind,
			detail: st.Detail, rawInput: st.RawInput, locations: st.Locations, termID: st.TermID, emitted: st.Emitted, finished: st.Finished}
		t.content.WriteString(st.Content)
		b.tools[id] = t
	}
	b.v2Terms = make(map[string]*strings.Builder, len(turn.TerminalOutput))
	for id, data := range turn.TerminalOutput {
		buf := &strings.Builder{}
		buf.Write(data)
		b.v2Terms[id] = buf
	}
	b.v2TermOrder, b.v2TermCodes = turn.TerminalOrder, turn.TerminalCodes
	if b.v2TermCodes == nil {
		b.v2TermCodes = make(map[string]*int32)
	}
	return nil
}
