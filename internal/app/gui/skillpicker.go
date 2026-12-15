package gui

import (
	"context"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const skillCommand = "/skill"

func isSkillPickerCommand(draft string) bool {
	switch strings.ToLower(strings.TrimSpace(draft)) {
	case skillCommand, skillCommand + "s", "/" + skillPrefix:
		return true
	}
	return false
}

func skillMenuItem(query string, open func(string)) (menuItem, bool) {
	name, search := skillCommand, ""
	switch {
	case strings.HasPrefix(query, skillPrefix):
		name, search = "/"+skillPrefix, strings.TrimPrefix(query, skillPrefix)
	case query == skillCommand[1:]+"s":
		name = skillCommand + "s"
	case strings.HasPrefix(skillCommand[1:], query):
	default:
		return menuItem{}, false
	}
	return menuItem{
		name: name, description: T("Browse skills"), tag: commandSource("mako"),
		passEnter: search != "", take: func() { open(search) },
	}, true
}

func (s *chatState) openSkillPicker(query string) {
	signal.Set(s.draft, "")
	signal.Set(s.skillPicker.query, query)
	signal.Set(s.skillPicker.open, true)
}

func prefillSkillDraft(input *widget.TextInputWidget, draft ggui.Binding[string], name string) {
	text := "/" + name + " "
	if input.IsDisabled() {
		signal.Set(draft, text)
		return
	}
	input.Select(0, len(signal.Peek(draft)))
	input.Replace(text)
	ggui.RequestFocus(input)
}

func liveSkillPicker(m *model, id string, state *chatState, input *widget.TextInputWidget, available, rpc ggui.Readable[bool]) ggui.Widget {
	picker := state.skillPicker
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		if !read.Get(available) {
			signal.Set(picker.open, false)
			signal.Set(picker.query, "")
		} else if read.Get(picker.open) {
			m.readCommands(id, state, false)
		}
		return nil
	})
	return ggui.If(available, func() ggui.Widget {
		return skillPicker(picker, rpc, func() ggui.Widget {
			return skillPickerList(picker, signal.Get(state.menu.load), signal.Get(state.menu.commands), func() {
				m.readCommands(id, state, true)
			}, func(name string) {
				prefillSkillDraft(input, state.draft, name)
			})
		})
	})
}

type launchSkillState struct {
	picker  *modelPickerState
	catalog *ggui.StateValue[*launchSkillCatalog]
}

type launchSkillTarget struct {
	launchModelTarget
	project string
}

type launchSkillCatalog struct {
	target   launchSkillTarget
	load     commandLoad
	commands []*protocol.Command
}

func newLaunchSkillState() launchSkillState {
	return launchSkillState{picker: newModelPickerState(), catalog: ggui.State[*launchSkillCatalog](nil)}
}

func launchSkillPicker(m *model, id string, l *launchState, target ggui.Readable[launchSkillTarget], available ggui.Readable[bool], choose func(string)) ggui.Widget {
	state := l.Skills
	load := func() {
		if !signal.Peek(available) {
			return
		}
		key := signal.Peek(target)
		if current := signal.Peek(state.catalog); current != nil && current.target == key && current.load.loading {
			return
		}
		pending := &launchSkillCatalog{target: key, load: commandLoad{loading: true}}
		signal.Set(state.catalog, pending)
		_, profile := agentspec.SplitTarget(key.agent)
		req := &protocol.ListCommands{NodeId: m.remoteID(key.nodeID), Agent: "omp", Profile: profile, Project: key.project}
		fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Commands, error) {
			return c.Commands(ctx, req)
		}, func(cmds *protocol.Commands, err error) {
			if m.sessions.peekLaunch(id) != l || signal.Peek(target) != key || signal.Peek(state.catalog) != pending {
				return
			}
			signal.Set(state.catalog, &launchSkillCatalog{target: key, commands: cmds.GetCommands(), load: commandLoad{err: err}})
		})
	}
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		key := read.Get(target)
		catalog := signal.Peek(state.catalog)
		switch {
		case key == (launchSkillTarget{}) || (catalog != nil && catalog.target != key):
			signal.Set(state.picker.open, false)
			signal.Set(state.picker.query, "")
			signal.Set(state.catalog, nil)
		case !read.Get(available):
			signal.Set(state.picker.open, false)
			signal.Set(state.picker.query, "")
		case read.Get(state.picker.open) && catalog == nil:
			load()
		}
		return nil
	})
	rpc := ggui.Map(target, func(t launchSkillTarget) bool { return t.mode == agentspec.ProtocolOMPRPC })
	return ggui.If(available, func() ggui.Widget {
		return skillPicker(state.picker, rpc, func() ggui.Widget {
			catalog := signal.Get(state.catalog)
			if catalog == nil || catalog.target != signal.Get(target) {
				return skillPickerList(state.picker, nil, nil, load, choose)
			}
			return skillPickerList(state.picker, &catalog.load, catalog.commands, load, func(name string) {
				if signal.Peek(available) && signal.Peek(target) == catalog.target && signal.Peek(state.catalog) == catalog {
					choose(name)
				}
			})
		})
	})
}

func skillPicker(state *modelPickerState, rpc ggui.Readable[bool], build func() ggui.Widget) ggui.Widget {
	label := T("Skills")
	return ggui.View(rpc, func(asDialog bool) ggui.Widget {
		body := ggui.If(state.open, func() ggui.Widget { return ggui.Reactive(build) })
		if asDialog {
			return surface.Present(state.open, ui.Dialog(label, body).Width(500).OnDismiss(func() { signal.Set(state.query, "") }))
		}
		return pickerPopover(composerChip("sparkles", label, true), state, body, label)
	})
}

func skillPickerList(state *modelPickerState, load *commandLoad, commands []*protocol.Command, retry func(), choose func(string)) ggui.Widget {
	if load == nil || load.loading {
		return widget.Box(widget.Row(ui.Spinner().Size(14), muted(widget.Text(T("Loading skills…")).Size(13))).Gap(8).Align(widget.AlignCenter)).Pad(12)
	}
	if load.err == nil {
		var entries []ui.CommandEntry
		for _, cmd := range commands {
			if !isSkillCommand(cmd) {
				continue
			}
			name := cmd.GetName()
			entries = append(entries, ui.CommandItem(strings.TrimPrefix(name, skillPrefix), func(turn ggui.UI) {
				turn.Set(state.open, false)
				turn.Set(state.query, "")
				choose(name)
			}).Keywords(cmd.GetDescription()))
		}
		if len(entries) > 0 {
			label := T("Search skills")
			return widget.AutoFocus(ui.Command(signal.Bind(signal.Getter(state.query), signal.Setter(state.query)), entries...).
				Borderless().Placeholder(label).Name(label).Empty(T("No matching skills")))
		}
	}
	label := T("No skills available")
	if load.err != nil {
		label = T("Could not load skills")
	}
	rows := []ggui.Widget{
		widget.Row(widget.Expanded(widget.Text(label).Size(13)), ui.Button(T("Retry"), signal.Action(retry)).Outline()).Gap(8).Align(widget.AlignCenter),
	}
	if load.err != nil {
		rows = append(rows, muted(widget.Text(nodeErr(load.err)).Size(12)))
	}
	return widget.Box(widget.Column(rows...).Gap(6).Stretch()).Pad(12)
}
