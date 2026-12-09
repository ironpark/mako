package gui

import (
	"context"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type launchModelState struct {
	picker  *modelPickerState
	catalog *ggui.StateValue[*launchModelCatalog]
}

type launchModelTarget struct{ nodeID, agent, mode, project string }

type launchModelCatalog struct {
	target  launchModelTarget
	loading bool
	models  []*protocol.AgentModel
	err     error
}

func newLaunchModelState() launchModelState {
	return launchModelState{
		picker:  newModelPickerState(),
		catalog: ggui.State[*launchModelCatalog](nil),
	}
}

func (s launchModelState) reset() {
	s.picker.query.Set("")
	s.picker.open.Set(false)
	s.catalog.Set(nil)
}

func ompTargetProtocol(conn connState, nodes []*protocol.Node, nodeID, target string) string {
	agent, profile := agentspec.SplitTarget(target)
	if !conn.OK || agent != "omp" {
		return ""
	}
	selfID := conn.Self.GetId()
	if nodeID == "" {
		nodeID = selfID
	}
	if nodeID == "" {
		return ""
	}
	node, ok := nodeIn(nodes, nodeID)
	if !ok && nodeID == selfID {
		node = conn.Self
	}
	if node == nil || (nodeID != selfID && (!reachable(node) || (linkDown(node) && node.GetVia() == ""))) {
		return ""
	}
	for _, info := range node.GetAgents() {
		if info.GetName() != agent || (profile != "" && !slices.Contains(info.GetProfiles(), profile)) {
			continue
		}
		if info.GetCaps()&protocol.CapOMPRPC != 0 && nodeSupportsRevision(conn, nodes, nodeID, protocol.RevisionOMPRPC) {
			return agentspec.ProtocolOMPRPC
		}
		if info.GetCaps()&protocol.CapACP != 0 {
			return agentspec.ProtocolACP
		}
	}
	return ""
}

func launchModelPicker(m *model, id string, l *launchState, target ggui.Readable[launchModelTarget], available ggui.Readable[bool]) ggui.Widget {
	state := l.Models
	load := func(refresh bool) {
		if !ggui.Peek(available) {
			return
		}
		key := ggui.Peek(target)
		pending := &launchModelCatalog{target: key, loading: true}
		state.catalog.Set(pending)
		agent, profile := agentspec.SplitTarget(key.agent)
		req := &protocol.ListAgentModels{NodeId: m.remoteID(key.nodeID), Agent: agent, Refresh: refresh}
		if key.mode == agentspec.ProtocolOMPRPC {
			req.Profile, req.Project = profile, key.project
		}
		fetch(m, 55*time.Second, func(ctx context.Context, c *client.Client) (*protocol.AgentModels, error) {
			res, err := c.ListAgentModels(ctx, req)
			if key.mode != agentspec.ProtocolOMPRPC && !refresh && err == nil && len(res.GetModels()) == 0 {
				// The user opened the picker; a cache miss may now probe the agent.
				req.Refresh = true
				return c.ListAgentModels(ctx, req)
			}
			return res, err
		}, func(res *protocol.AgentModels, err error) {
			if m.sessions.peekLaunch(id) != l || ggui.Peek(target) != key || ggui.Peek(state.catalog) != pending {
				return
			}
			state.catalog.Set(&launchModelCatalog{target: key, models: res.GetModels(), err: err})
		})
	}
	ggui.Effect(func() ggui.Cleanup {
		key := target.Get()
		catalog := ggui.Peek(state.catalog)
		if key == (launchModelTarget{}) || (catalog != nil && catalog.target != key) {
			state.reset()
			if catalog != nil && catalog.target.mode == agentspec.ProtocolOMPRPC {
				f := ggui.Peek(l.Form)
				f.Model = ""
				l.Form.Set(f)
			}
		} else if !available.Get() {
			state.picker.open.Set(false)
		} else if state.picker.open.Get() && catalog == nil {
			load(false)
		}
		return nil
	})
	current := l.Form.Field(func(f *newSession) *string { return &f.Model })
	return ggui.If(available, func() ggui.Widget {
		trigger := ggui.Reactive(func() ggui.Widget {
			model := current.Get()
			if catalog := state.catalog.Get(); catalog != nil && catalog.target == target.Get() {
				return modelChip("omp", model, true, catalog.models...)
			}
			return modelChip("omp", model, true)
		})
		body := ggui.Reactive(func() ggui.Widget {
			catalog := state.catalog.Get()
			if catalog == nil || catalog.loading || catalog.target != target.Get() {
				return widget.Box(widget.Row(ui.Spinner().Size(14), muted(widget.Text(T("Loading models…")).Size(13))).Gap(8).Align(widget.AlignCenter)).Pad(12)
			}
			if len(catalog.models) > 0 {
				choose := func(id string) {
					if ggui.Peek(available) && ggui.Peek(target) == catalog.target && ggui.Peek(state.catalog) == catalog {
						f := ggui.Peek(l.Form)
						f.NodeID, f.Model = catalog.target.nodeID, id
						l.Form.Set(f)
					}
				}
				if catalog.target.mode == agentspec.ProtocolOMPRPC {
					return widget.AutoFocus(ompRPCModelPickerList(state.picker, catalog.models, current.Get(), false, func(id, _ string) { choose(id) }))
				}
				return widget.AutoFocus(modelPickerList(state.picker, catalog.models, current.Get(), choose))
			}
			label := T("No models available")
			var detail ggui.Widget
			if catalog.err != nil {
				label = T("Could not load models")
				detail = muted(widget.Text(nodeErr(catalog.err)).Size(12))
			}
			return widget.Box(widget.Column(
				widget.Row(widget.Expanded(widget.Text(label).Size(13)), ui.Button(T("Retry"), func() { load(true) }).Outline()).Gap(8).Align(widget.AlignCenter),
				detail,
			).Gap(6).Stretch()).Pad(12)
		})
		pop := pickerPopover(trigger, state.picker, body, T("Model"))
		if target.Get().mode == agentspec.ProtocolOMPRPC {
			pop.Width(480)
		}
		return pop
	})
}
