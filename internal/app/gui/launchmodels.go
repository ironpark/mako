package gui

import (
	"context"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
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
	signal.Set(s.picker.query, "")
	signal.Set(s.picker.open, false)
	signal.Set(s.catalog, nil)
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
		if !signal.Peek(available) {
			return
		}
		key := signal.Peek(target)
		pending := &launchModelCatalog{target: key, loading: true}
		signal.Set(state.catalog, pending)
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
			if m.sessions.peekLaunch(id) != l || signal.Peek(target) != key || signal.Peek(state.catalog) != pending {
				return
			}
			signal.Set(state.catalog, &launchModelCatalog{target: key, models: res.GetModels(), err: err})
		})
	}
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		key := read.Get(target)
		catalog := signal.Peek(state.catalog)
		if key == (launchModelTarget{}) || (catalog != nil && catalog.target != key) {
			state.reset()
			if catalog != nil && catalog.target.mode == agentspec.ProtocolOMPRPC {
				f := signal.Peek(l.Form)
				f.Model = ""
				signal.Set(l.Form, f)
			}
		} else if !read.Get(available) {
			signal.Set(state.picker.open, false)
		} else if read.Get(state.picker.open) && catalog == nil {
			load(false)
		}
		return nil
	})
	current := l.Form.Field(func(f *newSession) *string { return &f.Model })
	return ggui.If(available, func() ggui.Widget {
		trigger := ggui.Reactive(func() ggui.Widget {
			model := signal.Get(current)
			if catalog := signal.Get(state.catalog); catalog != nil && catalog.target == signal.Get(target) {
				return modelChip("omp", model, true, catalog.models...)
			}
			return modelChip("omp", model, true)
		})
		body := ggui.Reactive(func() ggui.Widget {
			catalog := signal.Get(state.catalog)
			if catalog == nil || catalog.loading || catalog.target != signal.Get(target) {
				return widget.Box(widget.Row(ui.Spinner().Size(14), muted(widget.Text(T("Loading models…")).Size(13))).Gap(8).Align(widget.AlignCenter)).Pad(12)
			}
			if len(catalog.models) > 0 {
				choose := func(id string) {
					if signal.Peek(available) && signal.Peek(target) == catalog.target && signal.Peek(state.catalog) == catalog {
						f := signal.Peek(l.Form)
						f.NodeID, f.Model = catalog.target.nodeID, id
						signal.Set(l.Form, f)
					}
				}
				if catalog.target.mode == agentspec.ProtocolOMPRPC {
					return widget.AutoFocus(ompRPCModelPickerList(state.picker, catalog.models, signal.Get(current), false, func(id, _ string) { choose(id) }))
				}
				return widget.AutoFocus(modelPickerList(state.picker, catalog.models, signal.Get(current), choose))
			}
			label := T("No models available")
			var detail ggui.Widget
			if catalog.err != nil {
				label = T("Could not load models")
				detail = muted(widget.Text(nodeErr(catalog.err)).Size(12))
			}
			return widget.Box(widget.Column(
				widget.Row(widget.Expanded(widget.Text(label).Size(13)), ui.Button(T("Retry"), func(ggui.UI) { load(true) }).Outline()).Gap(8).Align(widget.AlignCenter),
				detail,
			).Gap(6).Stretch()).Pad(12)
		})
		pop := pickerPopover(trigger, state.picker, body, T("Model"))
		if signal.Get(target).mode == agentspec.ProtocolOMPRPC {
			pop.Width(480)
		}
		return pop
	})
}
